package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

var (
	backupDirRE = regexp.MustCompile(`^/mnt/[a-z0-9][a-z0-9-]{0,40}$`)
	progressRE  = regexp.MustCompile(`\((\d+(?:\.\d+)?)/100%\)`) // qemu-img -p
)

// backup copies a drive to a file on a share or on another local drive, by
// running the administrator's command.
func (a *Agent) backup(ctx context.Context, j *job, in *proto.StartBackup) (err error) {
	step := func(s string) { j.update(func(st *proto.JobStatus) { st.Step = s }); a.jobs.changed() }
	if !backupDirRE.MatchString(in.Dir) || in.File != filepath.Base(in.File) {
		return errors.New("the backup target is not valid")
	}
	if err := checkFree(in.Source); err != nil {
		return err
	}
	step("Connecting the target")
	if err := os.MkdirAll(in.Dir, 0o755); err != nil {
		return err
	}
	if err := mountTarget(ctx, in); err != nil {
		return err
	}
	file := filepath.Join(in.Dir, in.File)
	mine := false // whether this job made the file
	defer func() {
		if err != nil && mine {
			os.Remove(file) // half a backup is no backup
		}
		step("Writing the last data")
		// This returns when everything is on the target, which takes a while on a slow drive.
		uctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		defer cancel()
		if uerr := exec.CommandContext(uctx, "umount", in.Dir).Run(); uerr != nil && isMounted(in.Dir) {
			run(context.Background(), "umount", "-l", in.Dir)
			if err == nil {
				err = errors.New("the target could not be closed cleanly, so the backup may be incomplete")
			}
		}
		os.Remove(in.Dir)
	}()

	probe := filepath.Join(in.Dir, ".orchestration-write-test")
	if werr := os.WriteFile(probe, []byte("x"), 0o644); werr != nil {
		return fmt.Errorf("the target can't be written to: %w", errors.Unwrap(werr))
	}
	os.Remove(probe)
	if _, serr := os.Lstat(file); serr == nil {
		return fmt.Errorf("there is already a file %s on it. Choose another name", in.File)
	}
	mine = true

	step("Copying")
	var out tail
	cerr := tool(ctx, in.Dir, func(l string) {
		l, redo := strings.CutSuffix(l, "\r")
		m := progressRE.FindStringSubmatch(l)
		out.add(l, redo || m != nil)
		j.update(func(st *proto.JobStatus) {
			st.Output = out.String()
			if m != nil {
				st.Percent, _ = strconv.ParseFloat(m[1], 64)
			}
		})
	}, "/bin/bash", "-c", in.Command)
	if errors.Is(cerr, errCanceled) {
		return cerr
	}
	if cerr != nil {
		var fs syscall.Statfs_t
		if syscall.Statfs(in.Dir, &fs) == nil && fs.Bavail*uint64(fs.Bsize) < 64<<20 {
			return errors.New("the target is full")
		}
		if l := out.last(); l != "" {
			return errors.New(l)
		}
		return fmt.Errorf("the command failed: %w", cerr)
	}
	fi, serr := os.Stat(file)
	if serr != nil {
		// The administrator may have changed the name in the command.
		mine = false
		if !strings.Contains(in.Command, in.File) {
			return nil
		}
		return fmt.Errorf("the command ended without an error, but %s is not there", in.File)
	}
	j.update(func(st *proto.JobStatus) { st.Bytes = uint64(fi.Size()) })
	return nil
}

func isMounted(dir string) bool { return run(context.Background(), "mountpoint", "-q", dir) == nil }

func mountTarget(ctx context.Context, in *proto.StartBackup) error {
	if isMounted(in.Dir) {
		return fmt.Errorf("%s is already in use on this client", in.Dir)
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if in.Share == nil {
		if err := checkFree(in.Device); err != nil {
			return err
		}
		if err := run(ctx, "mount", "-o", "rw,nosuid,nodev,noexec,noatime", "--", in.Device, in.Dir); err != nil {
			return fmt.Errorf("the client could not open the target drive. If it came from a Windows machine, shut that down fully first: %w", err)
		}
		return nil
	}
	cmd, done, err := proto.MountCommand(ctx, *in.Share, in.Dir, "rw", false)
	if err != nil {
		return err
	}
	defer done()
	if out, err := cmd.CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("the client can't reach %s", in.Share.Server)
		}
		return fmt.Errorf("the client could not open the share on %s: %s", in.Share.Server, strings.TrimSpace(string(out)))
	}
	return nil
}
