package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/image"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

var (
	backupDirRE = regexp.MustCompile(`^/mnt/[a-z0-9][a-z0-9-]{0,40}$`)
	progressRE  = regexp.MustCompile(`\((\d+(?:\.\d+)?)/100%\)`) // qemu-img -p and drive-image
	ddRE        = regexp.MustCompile(`^(\d+) bytes .*copied`)
	ddCountRE   = regexp.MustCompile(`^\d+\+\d+ records (in|out)$`)
)

// backup copies a drive to a share or to another local drive, by running the
// administrator's command.
func (a *Agent) backup(ctx context.Context, j *job, in *proto.StartBackup) (err error) {
	if !backupDirRE.MatchString(in.Dir) || in.File != filepath.Base(in.File) || strings.HasPrefix(in.File, ".") {
		return errors.New("the backup target is not valid")
	}
	info := image.Info{Method: in.Method, Client: in.Client, Drive: in.Drive, Made: in.Time, Source: in.Source, ClientID: in.ClientID, Schedule: in.Schedule, TPM: in.TPM}
	if in.VMDisk != nil {
		info.Source = in.VMDisk.Drive
	} else if err := describe(in.Source, &info); err != nil {
		return err
	}
	a.step(j, "Connecting the target")
	if err := openStore(ctx, in.Share, in.Device, in.Dir, "rw"); err != nil {
		return err
	}
	file := filepath.Join(in.Dir, in.File)
	mine := false // whether this job made the backup
	var disk *diskDevice
	defer func() {
		if disk != nil && err != nil && !errors.Is(err, errCanceled) {
			if why := disk.check(); why != nil {
				err = why // the rest only follows from that
			}
		}
		disk.Close()
		if err != nil && mine {
			os.RemoveAll(file) // half a backup is no backup
			os.Remove(file + ".json")
		}
		a.step(j, "Writing the last data")
		if cerr := closeStore(ctx, in.Dir); err == nil && cerr != nil {
			err = errors.New("the target could not be closed cleanly, so the backup may be incomplete")
		}
	}()
	if in.VMDisk != nil {
		a.step(j, "Opening the disk")
		if disk, err = a.attachDisk(ctx, in.VMDisk, false, in.Dir); err != nil {
			return err
		}
		if err := describe(in.Source, &info); err != nil {
			return err
		}
	}
	// After mounting, so that a drive is never backed up to itself.
	if err := checkFree(ctx, in.Source); err != nil {
		return err
	}

	probe := filepath.Join(in.Dir, ".orchestration-write-test")
	if werr := os.WriteFile(probe, []byte("x"), 0o644); werr != nil {
		return fmt.Errorf("the target can't be written to: %w", errors.Unwrap(werr))
	}
	os.Remove(probe)
	for _, p := range []string{in.File, in.File + ".json"} {
		if _, serr := os.Lstat(filepath.Join(in.Dir, p)); serr == nil {
			return fmt.Errorf("there is already a file %s on it. Choose another name", p)
		}
	}
	mine = true

	a.step(j, "Copying")
	if err := runCopy(ctx, j, in.Dir, in.Command, info.DriveBytes); err != nil {
		var sp syscall.Statfs_t
		if !errors.Is(err, errCanceled) && syscall.Statfs(in.Dir, &sp) == nil && sp.Bavail*uint64(sp.Bsize) < 64<<20 {
			return errors.New("the target is full")
		}
		return err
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
	if err := finishInfo(file, fi.IsDir(), info); err != nil {
		return fmt.Errorf("the description of the backup could not be saved: %w", err)
	}
	if in.Check {
		// What is still in memory would not tell how it got onto the target.
		a.step(j, "Checking the backup")
		dropCaches(file)
		cmd := checkCommand(in.Method, in.Source, file)
		if err := runCopy(ctx, j, in.Dir, cmd, info.DriveBytes); errors.Is(err, errCanceled) {
			return err
		} else if err != nil {
			return fmt.Errorf("the backup was written, but reading it again failed, so it was deleted: %w", err)
		}
	}
	if disk != nil {
		if err := disk.check(); err != nil {
			return err
		}
	}
	size, boot := uint64(fi.Size()), info.Boot
	if root, err := os.OpenRoot(in.Dir); err == nil {
		if f, err := image.Read(root, in.File); err == nil {
			size, boot = f.Size, f.Boot
		}
		root.Close()
	}
	j.update(func(st *proto.JobStatus) { st.Bytes, st.Boot = size, boot })
	return nil
}

// checkCommand reads a backup again. VHDX files and full copies are compared with
// the drive, partclone's files with the checksums of what was read from it.
func checkCommand(method, source, file string) string {
	source, file = quote(source), quote(file)
	switch method {
	case image.QemuImg:
		return "qemu-img compare -p -f raw -F vhdx " + source + " " + file
	case image.Partclone:
		return "drive-image check " + file
	}
	return "zstd -q -d -c " + file + " | dd bs=4M iflag=fullblock status=progress | cmp - " + source
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// dropCaches makes the next reads come from the target itself. On a share the
// server may still answer from its memory.
func dropCaches(file string) {
	filepath.WalkDir(file, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if f, err := os.Open(p); err == nil {
			f.Sync()
			unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED)
			f.Close()
		}
		return nil
	})
}

// finishInfo saves where a backup came from. drive-image has already written
// down the rest.
func finishInfo(file string, dir bool, info image.Info) error {
	if !dir {
		return info.Write(file + ".json")
	}
	p := filepath.Join(file, image.InfoFile)
	b, err := os.ReadFile(p)
	if err != nil {
		if info.Method != image.Partclone {
			return nil // the administrator's own kind of folder
		}
		return err
	}
	var x image.Info
	if err := json.Unmarshal(b, &x); err != nil {
		return err
	}
	x.Client, x.Drive, x.Made, x.Source, x.ClientID, x.Schedule = info.Client, info.Drive, info.Made, info.Source, info.ClientID, info.Schedule
	x.TPM = info.TPM
	return x.Write(p)
}

// restore writes a backup to a drive, the reverse of backup.
func (a *Agent) restore(ctx context.Context, j *job, in *proto.StartRestore) (err error) {
	if !backupDirRE.MatchString(in.Dir) || !filepath.IsLocal(in.File) {
		return errors.New("the place of the backup is not valid")
	}
	j.update(func(st *proto.JobStatus) { st.Untouched = true })
	if in.VMDisk == nil && !slices.ContainsFunc(disks(), func(d proto.Disk) bool {
		return d.Path == in.Target && !d.BootDrive && d.SizeBytes == in.TargetLen
	}) {
		return errors.New("the drive that you confirmed is not in this client any more. Refresh the hardware and choose again")
	}
	a.step(j, "Connecting the storage")
	if err := openStore(ctx, in.Share, in.Device, in.Dir, "ro"); err != nil {
		return err
	}
	started := false
	var disk *diskDevice
	defer func() {
		disk.Close()
		closeStore(ctx, in.Dir)
		if err != nil && started && !errors.Is(err, errCanceled) {
			err = fmt.Errorf("%w. The drive holds only part of the backup now", err)
		}
		if started {
			select { // its partitions are different now
			case a.rescan <- struct{}{}:
			default:
			}
		}
	}()
	if in.VMDisk != nil {
		a.step(j, "Opening the disk")
		if disk, err = a.attachDisk(ctx, in.VMDisk, true, ""); err != nil {
			return err
		}
		in.TargetLen = disk.size
	}
	// After mounting, so that this also finds a backup on the drive itself.
	if err := checkFree(ctx, in.Target); err != nil {
		return err
	}
	root, err := os.OpenRoot(in.Dir)
	if err != nil {
		return err
	}
	found, err := image.Read(root, in.File)
	root.Close()
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("the backup %s is not there any more", in.File)
	} else if err != nil {
		return err
	}
	dev, err := filepath.EvalSymlinks(in.Target)
	if err != nil {
		return err
	}
	if err := fits(found.Info, in.TargetLen, sectorSize(dev)); err != nil {
		return err
	}

	total := found.DriveBytes
	if found.Method == image.QemuImg {
		total = min(found.Size, found.DriveBytes) // qemu-img passes over the empty parts
	}
	a.step(j, "Copying")
	started = true
	j.update(func(st *proto.JobStatus) { st.Untouched = false })
	if err := runCopy(ctx, j, in.Dir, in.Command, total); err != nil {
		return err
	}
	a.step(j, "Writing the last data")
	if err := syncDrive(dev); err != nil {
		return fmt.Errorf("the drive reported a write error: %w", err)
	}
	if found.Table == "gpt" && found.Method != image.Partclone && in.TargetLen > found.DriveBytes {
		// The second copy of the partition table belongs at the end of the drive.
		if err := run(context.Background(), "sfdisk", "--no-reread", "--relocate", "gpt-bak-std", dev); err != nil {
			j.update(func(st *proto.JobStatus) { st.Output += "\n" + err.Error() })
		}
	}
	run(context.Background(), "blockdev", "--rereadpt", dev)
	run(context.Background(), "udevadm", "settle")
	return nil
}

// fits checks a drive before anything on it is erased.
func fits(in image.Info, size uint64, sector int) error {
	if in.DriveBytes > size {
		return fmt.Errorf("the drive is too small. The backup is from a drive of %d bytes, and this one has %d", in.DriveBytes, size)
	}
	if in.SectorBytes != 0 && sector != 0 && in.SectorBytes != sector {
		return fmt.Errorf("the backup is from a drive with sectors of %d bytes, and this one has %d. Its partitions would not be found", in.SectorBytes, sector)
	}
	return nil
}

// listBackups looks for backups on one of the client's own drives.
func (a *Agent) listBackups(ctx context.Context, data []byte) (json.RawMessage, error) {
	var in proto.ListBackups
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, err
	}
	a.gate.Lock()
	defer a.gate.Unlock()
	if err := a.drivesOff([]string{in.Device}); err != nil && ownMount(in.Device) == "" {
		return nil, err
	}
	if err := a.jobs.busy(); err != nil {
		return nil, err
	}
	if err := a.san.busy(); err != nil {
		return nil, err
	}
	back, err := a.shares.hold(ctx, []string{in.Device})
	if err != nil {
		return nil, err
	}
	defer back()
	const dir = "/mnt/orch-look"
	if err := openStore(ctx, nil, in.Device, dir, "ro"); err != nil {
		return nil, err
	}
	defer closeStore(ctx, dir)
	l, err := image.List(dir)
	if err != nil {
		return nil, err
	}
	return json.Marshal(l)
}

func (a *Agent) step(j *job, s string) {
	j.update(func(st *proto.JobStatus) { st.Step = s })
	a.jobs.changed()
}

// runCopy runs a backup or restore command and follows its progress. total is
// what a progress of 100% stands for.
func runCopy(ctx context.Context, j *job, dir, command string, total uint64) error {
	var out tail
	var sp speedometer
	problem := ""
	err := tool(ctx, dir, func(l string) {
		l, redo := strings.CutSuffix(l, "\r")
		pct := -1.0
		if m := progressRE.FindStringSubmatch(l); m != nil {
			pct, _ = strconv.ParseFloat(m[1], 64)
		} else if m := ddRE.FindStringSubmatch(l); m != nil {
			if n, _ := strconv.ParseFloat(m[1], 64); total > 0 {
				pct = min(100, n/float64(total)*100)
			}
		} else if !redo && !ddCountRE.MatchString(l) {
			problem = l
		}
		out.add(l, redo || pct >= 0)
		j.update(func(st *proto.JobStatus) {
			st.Output = out.String()
			if pct >= 0 {
				st.Percent = pct
				st.Rate, st.Left = sp.add(time.Now(), pct, total)
			}
		})
	}, "/bin/bash", "-o", "pipefail", "-c", command)
	j.update(func(st *proto.JobStatus) { st.Rate, st.Left = 0, 0 })
	if err == nil || errors.Is(err, errCanceled) {
		return err
	}
	if problem != "" {
		return errors.New(problem)
	}
	return fmt.Errorf("the command failed: %w", err)
}

// speedometer works out the speed of the last half minute.
type speedometer struct{ s []speedSample }

type speedSample struct {
	at  time.Time
	pct float64
}

func (m *speedometer) add(now time.Time, pct float64, total uint64) (rate float64, left int64) {
	m.s = append(m.s, speedSample{now, pct})
	for len(m.s) > 2 && now.Sub(m.s[1].at) >= 30*time.Second {
		m.s = m.s[1:]
	}
	dt, dp := now.Sub(m.s[0].at).Seconds(), pct-m.s[0].pct
	if dt < 5 || dp <= 0 {
		return 0, 0
	}
	return dp / 100 * float64(total) / dt, int64((100-pct)/dp*dt + 0.5)
}

// describe fills in what a drive's own sectors tell.
func describe(path string, in *image.Info) error {
	dev, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("drive %s is not in this client any more", filepath.Base(path))
	}
	f, err := os.Open(dev)
	if err != nil {
		return err
	}
	defer f.Close()
	n, err := f.Seek(0, 2)
	if err != nil {
		return err
	}
	in.DriveBytes, in.SectorBytes = uint64(n), sectorSize(dev)
	in.Layout = image.ReadLayout(f, max(in.SectorBytes, 512))
	return nil
}

func sectorSize(dev string) int {
	return int(counter("/sys/class/block/" + filepath.Base(dev) + "/queue/logical_block_size"))
}

func syncDrive(dev string) error {
	f, err := os.OpenFile(dev, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func isMounted(dir string) bool { return run(context.Background(), "mountpoint", "-q", dir) == nil }

// openStore mounts the place where backups are: a share, or a file system on
// one of the client's own drives. mode is "ro" or "rw".
func openStore(ctx context.Context, share *proto.ISOSource, device, dir, mode string) (err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if isMounted(dir) {
		return fmt.Errorf("%s is already in use on this client", dir)
	}
	defer func() {
		if err != nil {
			os.Remove(dir)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if share == nil {
		// A running VM can have files on the same drive.
		if old := ownMount(device); old != "" {
			if mode == "rw" && !mountedWritable(old) {
				return errors.New("the drive is in use on this client, only for reading")
			}
			return run(ctx, "mount", "--bind", old, dir)
		}
		if err := checkFree(ctx, device); err != nil {
			return err
		}
		if err := mountDevice(ctx, device, dir, mode); err != nil {
			return fmt.Errorf("the client could not open the drive with the backups. If it came from a Windows machine, shut that down fully first: %w", err)
		}
		return nil
	}
	if share.Kind == proto.SourceLocal {
		return run(ctx, "mount", "--bind", "--", share.Path, dir)
	}
	cmd, done, err := proto.MountCommand(ctx, *share, dir, mode, false)
	if err != nil {
		return err
	}
	defer done()
	if out, err := trace.Wrap(ctx, cmd).CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("the client can't reach %s", share.Server)
		}
		return fmt.Errorf("the client could not open the share on %s: %s", share.Server, strings.TrimSpace(string(out)))
	}
	return nil
}

// mountDevice mounts a file system on one of the client's own drives.
func mountDevice(ctx context.Context, device, dir, mode string) error {
	opts := mode + ",nosuid,nodev,noexec,noatime"
	if t, _ := trace.Command(ctx, "blkid", "-o", "value", "-s", "TYPE", device).Output(); mode == "rw" && strings.TrimSpace(string(t)) == "ntfs" {
		// The default is ntfs-3g, which gives every growing file the sparse
		// flag, and Windows refuses to attach a VHDX file that has it. The
		// kernel's own driver, which -i chooses, can do without.
		if run(ctx, "mount", "-i", "-t", "ntfs", "-o", opts+",disable_sparse", "--", device, dir) == nil {
			return nil
		}
	}
	return run(ctx, "mount", "-o", opts, "--", device, dir)
}

// closeStore returns when everything is on the target, which takes a while on
// a slow drive.
func closeStore(ctx context.Context, dir string) error {
	all := context.WithoutCancel(ctx)
	ctx, cancel := context.WithTimeout(all, 20*time.Minute)
	defer cancel()
	// If a VM has files there too, umount alone doesn't wait for the data.
	err := errors.Join(trace.Command(ctx, "sync", "-f", dir).Run(), trace.Command(ctx, "umount", dir).Run())
	if err != nil && isMounted(dir) {
		run(all, "umount", "-l", dir)
	} else {
		err = nil
	}
	os.Remove(dir)
	return err
}
