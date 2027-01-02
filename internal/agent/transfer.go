package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/files"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Files for a container go straight into its file system. A VM without our
// agent gets them on a small extra drive, which is out of the VM whenever the
// client reads or writes it.

func (a *Agent) openFiles(in *proto.FilesOpen) error {
	var s *files.System
	done := func() {}
	if in.VM != nil {
		v, err := a.vms.get(*in.VM)
		if err != nil {
			return err
		}
		if s, done, err = v.driveFiles(); err != nil {
			return err
		}
	} else {
		c := a.ct.get(in.CT)
		if c == nil {
			return errors.New("the container is not running")
		}
		a.ct.mu.Lock()
		init, user := c.init, c.in.Config.User
		a.ct.mu.Unlock()
		if init <= 0 {
			return errors.New("the container is not running")
		}
		s = insideFiles(fmt.Sprintf("/proc/%d/root", init), user)
	}
	go func() {
		defer guard("files")
		defer done()
		c, err := a.tunnel(in.Tunnel)
		if err != nil {
			return
		}
		defer c.Close()
		s.Serve(c)
	}()
	return nil
}

// insideFiles reaches the files below base, where somebody else decides what
// the links say. They count from base on, like they do for whoever is inside.
func insideFiles(base, user string) *files.System {
	open := func(name string, flags uint64) (int, error) {
		root, err := unix.Open(base, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return -1, err
		}
		defer unix.Close(root)
		fd, err := unix.Openat2(root, name, &unix.OpenHow{Flags: flags | unix.O_CLOEXEC, Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS})
		if err != nil {
			return -1, &os.PathError{Op: "open", Path: name, Err: err}
		}
		return fd, nil
	}
	folder := func(dir string) (*os.Root, error) {
		fd, err := open(path.Clean("/"+dir), unix.O_PATH|unix.O_DIRECTORY)
		if err != nil {
			return nil, err
		}
		defer unix.Close(fd)
		return os.OpenRoot(fmt.Sprintf("/proc/self/fd/%d", fd))
	}
	return &files.System{
		Open: folder,
		Own:  ownLikeFolder,
		Free: func(dir string) int64 {
			r, err := folder(dir)
			if err != nil {
				return 0
			}
			defer r.Close()
			f, err := r.Open(".")
			if err != nil {
				return 0
			}
			defer f.Close()
			return freeSpace(int(f.Fd()))
		},
		Places: func(a *files.Answer) error {
			fd, err := open("/etc/passwd", unix.O_RDONLY|unix.O_NONBLOCK)
			if err != nil {
				return err
			}
			f := os.NewFile(uintptr(fd), "passwd")
			defer f.Close()
			b, _ := io.ReadAll(io.LimitReader(f, 1<<20))
			a.Places = homes(string(b), user)
			a.Places = slices.DeleteFunc(a.Places, func(p files.Place) bool {
				fd, err := open(p.Path, unix.O_PATH|unix.O_DIRECTORY)
				if err == nil {
					unix.Close(fd)
				}
				return err != nil
			})
			a.Places = append(a.Places, files.Place{Name: "All folders", Path: "/"})
			return nil
		},
	}
}

// homes lists the home folders of people, first the one of user, last that of root.
func homes(passwd, user string) []files.Place {
	var l []files.Place
	root := files.Place{Name: "Home folder of root", Path: "/root"}
	for _, x := range strings.Split(passwd, "\n") {
		f := strings.Split(x, ":")
		if len(f) < 7 || !path.IsAbs(f[5]) {
			continue
		}
		id, err := strconv.Atoi(f[2])
		switch p := (files.Place{Name: "Home folder of " + f[0], Path: path.Clean(f[5])}); {
		case err != nil || id > 0 && id < 1000 || id >= 60000:
		case id == 0:
			if f[0] == "root" {
				root = p
			}
		case f[0] == user:
			l = slices.Insert(l, 0, p)
		default:
			l = append(l, p)
		}
	}
	return append(l, root)
}

// ownLikeFolder gives a file to whoever has the folder that it is in.
func ownLikeFolder(dir *os.Root, name string) error {
	i, err := dir.Stat(filepath.Dir(name))
	if err != nil {
		return err
	}
	s, ok := i.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	return dir.Lchown(name, int(s.Uid), int(s.Gid))
}

func freeSpace(fd int) int64 {
	var s unix.Statfs_t
	if unix.Fstatfs(fd, &s) != nil {
		return 0
	}
	return int64(s.Bavail) * s.Bsize
}

// ---- the extra drive ----

const (
	filesNode, filesDev = "filesdriven", "filesdrive"
	filesLabel          = "FILES"
	filesSpare          = 1 << 30 // also for what the VM copies onto it
)

func (v *vmManager) setFiles(s string) {
	v.mu.Lock()
	v.filesState = s
	v.mu.Unlock()
	v.notify()
}

func (v *vmManager) filesAt() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.filesState
}

func (v *vmManager) filesDrive(ctx context.Context, in *proto.FilesDrive) error {
	ctx = context.WithoutCancel(ctx)
	v.filesMu.Lock()
	defer v.filesMu.Unlock()
	q, err := v.conn()
	if err != nil {
		return err
	}
	if in.In {
		if v.filesAt() == proto.DriveIn {
			return nil
		}
		if err := v.takeOut(ctx, q, 0); err != nil { // makes one if there is none
			return err
		}
		return v.putIn(ctx, q)
	}
	return v.takeOut(ctx, q, in.Need)
}

func (v *vmManager) filesFolder(n string) string { return filepath.Join(v.file("files"), n) }

// putIn gives the drive to the VM.
func (v *vmManager) putIn(ctx context.Context, q *qmp) error {
	if err := run(ctx, "umount", v.filesFolder("mnt")); err != nil {
		return errors.New("files are still being copied onto the drive")
	}
	_, err := q.call(ctx, "blockdev-add", obj{"driver": "raw", "node-name": filesNode, "file": obj{"driver": "file", "filename": v.filesFolder("drive.img")}})
	if err == nil {
		if _, err = q.call(ctx, "device_add", obj{"driver": "usb-storage", "id": filesDev, "bus": "usb.0", "drive": filesNode, "removable": true, "serial": "orch-files"}); err != nil {
			q.call(ctx, "blockdev-del", obj{"node-name": filesNode})
		}
	}
	if err != nil {
		v.mountFiles(ctx)
		return fmt.Errorf("the drive could not be put into the VM: %w", err)
	}
	v.setFiles(proto.DriveIn)
	return nil
}

func (v *vmManager) mountFiles(ctx context.Context) error {
	return run(ctx, "mount", "-t", "vfat", "-o", "loop,nosuid,nodev,noexec,utf8=1,umask=0077", v.filesFolder("drive.img"), v.filesFolder("mnt"))
}

// takeOut brings the drive to the client, with enough space for what comes.
func (v *vmManager) takeOut(ctx context.Context, q *qmp, need int64) error {
	if v.filesAt() == proto.DriveIn {
		q.call(ctx, "device_del", obj{"id": filesDev})
		var err error
		for range 40 {
			if _, err = q.call(ctx, "blockdev-del", obj{"node-name": filesNode}); err == nil {
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
		if err != nil {
			return errors.New("the VM does not let go of the drive. Eject it in the VM first")
		}
		if err := v.mountFiles(ctx); err != nil {
			// Whatever the VM made of it, it is of no use here any more.
			v.removeFiles()
			v.setFiles("")
			return errors.New("the drive can't be read. A new one is made next time")
		}
		v.setFiles(proto.DriveOut)
	}
	has := v.filesAt() == proto.DriveOut
	if has {
		f, err := os.Open(v.filesFolder("mnt"))
		if err != nil {
			return err
		}
		free := freeSpace(int(f.Fd()))
		f.Close()
		if free >= need+need/50 {
			return nil
		}
	}
	// A new one. It only takes as much memory as there are files on it.
	if room := int64(meminfo()["MemAvailable"]) / 2; need > room {
		return fmt.Errorf("that is too much: the drive is kept in the client's memory, which has room for %s now", memText(room))
	}
	if !has {
		v.removeFiles()
		if err := os.MkdirAll(v.file("files"), 0o700); err != nil {
			return err
		}
		if err := run(ctx, "mount", "-t", "tmpfs", "-o", "mode=0700,nosuid,nodev,noexec,size=75%", "files", v.file("files")); err != nil {
			return err
		}
	}
	old, tmp := v.filesFolder("mnt"), v.filesFolder("new")
	used := int64(0)
	if has {
		if i, err := os.Stat(v.filesFolder("drive.img")); err == nil {
			used = i.Size()
		}
	}
	img := v.filesFolder("new.img")
	err := func() error {
		f, err := os.Create(img)
		if err != nil {
			return err
		}
		if err := errors.Join(f.Truncate(used+need+need/20+filesSpare), f.Close()); err != nil {
			return err
		}
		return run(ctx, "mkfs.vfat", "-F", "32", "-n", filesLabel, img)
	}()
	if err == nil && has {
		if err = os.MkdirAll(tmp, 0o700); err == nil {
			if err = run(ctx, "mount", "-t", "vfat", "-o", "loop,utf8=1", img, tmp); err == nil {
				err = errors.Join(run(ctx, "cp", "-rT", "--preserve=timestamps", old, tmp), run(ctx, "umount", tmp))
			}
		}
		if err == nil {
			err = run(ctx, "umount", old)
		}
	}
	if err == nil {
		err = errors.Join(os.Rename(img, v.filesFolder("drive.img")), os.MkdirAll(old, 0o700))
	}
	if err == nil {
		err = v.mountFiles(ctx)
	}
	if err != nil {
		os.Remove(img)
		return fmt.Errorf("the drive could not be made: %w", err)
	}
	v.setFiles(proto.DriveOut)
	return nil
}

func memText(n int64) string { return fmt.Sprintf("%.1f GB", float64(n)/(1<<30)) }

func (v *vmManager) removeFiles() {
	for _, d := range []string{v.filesFolder("new"), v.filesFolder("mnt"), v.file("files")} {
		for range 5 { // also one that was mounted twice
			if syscall.Unmount(d, syscall.MNT_DETACH) != nil {
				break
			}
		}
	}
	os.RemoveAll(v.file("files"))
}

// dropFiles is for a VM that has ended.
func (v *vmManager) dropFiles() {
	v.filesMu.Lock()
	defer v.filesMu.Unlock()
	v.removeFiles()
	v.mu.Lock()
	v.filesState = ""
	v.mu.Unlock()
}

// findFiles is for an agent that was started again.
func (v *vmManager) findFiles() {
	if _, err := os.Stat(v.filesFolder("drive.img")); err != nil {
		return
	}
	s := proto.DriveIn
	if strings.Contains(readFile("/proc/self/mounts"), " "+v.filesFolder("mnt")+" ") {
		s = proto.DriveOut
	}
	v.setFiles(s)
}

// driveFiles reads and writes the drive. It stays out of the VM until done is called.
func (v *vmManager) driveFiles() (*files.System, func(), error) {
	v.filesMu.Lock()
	defer v.filesMu.Unlock()
	if v.filesAt() != proto.DriveOut {
		return nil, nil, errors.New("the VM has the drive now. Take it out first")
	}
	root, err := os.OpenRoot(v.filesFolder("mnt")) // what is open can't be unmounted
	if err != nil {
		return nil, nil, err
	}
	s := &files.System{
		WindowsNames: true,
		Open: func(dir string) (*os.Root, error) {
			dir = strings.TrimPrefix(path.Clean("/"+dir), "/")
			if dir == "" {
				dir = "."
			}
			return root.OpenRoot(dir)
		},
		Free: func(string) int64 {
			f, err := root.Open(".")
			if err != nil {
				return 0
			}
			defer f.Close()
			return freeSpace(int(f.Fd()))
		},
		Places: func(a *files.Answer) error {
			a.Places = []files.Place{{Name: "Extra drive " + filesLabel, Path: "/"}}
			return nil
		},
	}
	return s, func() { root.Close() }, nil
}
