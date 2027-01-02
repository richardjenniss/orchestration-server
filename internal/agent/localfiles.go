package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// Files on the client's own drives, which its VM can use as disks.

func (a *Agent) diskQuestion(ctx context.Context, m proto.Message) (json.RawMessage, error) {
	if a.boot.Mode != proto.ModeHypervisor {
		return nil, errors.New("this client is not running the QEMU hypervisor")
	}
	var answer any
	if m.Name == proto.CmdDiskTest {
		var in proto.DiskSource
		err := json.Unmarshal(m.Data, &in)
		if err == nil {
			err = a.jobs.busy() // a job may have disks open, and this closes all
		}
		if err == nil {
			answer, err = a.vm.testDisk(ctx, &in)
		}
		if err != nil {
			return nil, err
		}
	} else {
		var in proto.LocalFile
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return nil, err
		}
		err := a.onDevice(ctx, in.Device, false, func(dir string) (err error) {
			answer, err = readFolder(dir, in.Path)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return json.Marshal(answer)
}

// onDevice runs f with the folder where a file system of the client is
// mounted. The VM may be using it already.
func (a *Agent) onDevice(ctx context.Context, device string, write bool, f func(dir string) error) error {
	a.vm.op.Lock()
	defer a.vm.op.Unlock()
	real, err := filepath.EvalSymlinks(device)
	if err != nil {
		return errors.New("that drive is not in this client any more")
	}
	if out, _ := trace.Plain(ctx, "findmnt", "-n", "-o", "TARGET", "--source", real).Output(); len(out) > 0 {
		dir := strings.SplitN(string(out), "\n", 2)[0]
		if write && !mountedWritable(dir) {
			return errors.New("the drive is in use on this client, only for reading")
		}
		return f(dir)
	}
	if err := a.jobs.busy(); err != nil {
		return err
	}
	if err := checkFree(ctx, device); err != nil {
		return err
	}
	dir := a.vm.file("browse")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	mode := "ro"
	if write {
		mode = "rw"
	}
	if err := mountDevice(ctx, device, dir, mode); err != nil {
		return fmt.Errorf("the client could not open this drive. If Windows used it last, shut that down fully first: %w", err)
	}
	return errors.Join(f(dir), closeStore(ctx, dir))
}

func readFolder(dir, p string) ([]proto.FileEntry, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if p == "" {
		p = "."
	}
	d, err := root.Open(p)
	if err != nil {
		return nil, errors.New("that folder is not there any more")
	}
	defer d.Close()
	l, err := d.Readdir(5000)
	if err != nil && err != io.EOF {
		return nil, err
	}
	out := []proto.FileEntry{}
	for _, fi := range l {
		n := fi.Name()
		if strings.HasPrefix(n, ".") || strings.HasPrefix(n, "$") || n == "System Volume Information" || !fi.IsDir() && !fi.Mode().IsRegular() {
			continue
		}
		e := proto.FileEntry{Name: n, Dir: fi.IsDir(), Modified: fi.ModTime()}
		if !e.Dir {
			e.Size = fi.Size()
		}
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b proto.FileEntry) int {
		if a.Dir != b.Dir {
			if a.Dir {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return out, nil
}

func (a *Agent) makeLocalDisk(ctx context.Context, in *proto.LocalFile) error {
	if !filepath.IsLocal(in.Path) {
		return errors.New("the file name is not valid")
	}
	return a.onDevice(ctx, in.Device, true, func(dir string) error {
		root, err := os.OpenRoot(dir)
		if err != nil {
			return err
		}
		defer root.Close()
		if err := root.MkdirAll(filepath.Dir(in.Path), 0o755); err != nil {
			return err
		}
		if _, err := root.Lstat(in.Path); err == nil {
			return errors.New("a file with that name is already there")
		}
		return makeDiskFile(ctx, filepath.Join(dir, in.Path), in.Format, in.Bytes)
	})
}

// makeDiskFile makes an empty disk that grows as the VM writes to it.
func makeDiskFile(ctx context.Context, path, format string, size uint64) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := run(ctx, "qemu-img", "create", "-q", "-f", format, path, fmt.Sprint(size)); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}
