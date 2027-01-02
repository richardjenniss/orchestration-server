package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/richardjenniss/orchestration-server/internal/linread"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// A Linux on the drives of a client or VM. Only its version and its list of
// packages are read, like the Windows on the other volumes.

// How each file system is opened without writing anything, not even to repair itself.
var linuxMounts = map[string]string{"ext2": "ro,noload", "ext3": "ro,noload", "ext4": "ro,noload", "xfs": "ro,norecovery,nouuid", "btrfs": "ro,rescue=nologreplay", "f2fs": "ro,norecovery"}

// linuxPlaces are the folders of a volume where its root can be: that of the
// file system itself, and the names that installers give to parts of a btrfs.
var linuxPlaces = []string{".", "@", "@rootfs", "root", "@/.snapshots/1/snapshot"}

type linuxVolume struct {
	path string
	root *os.Root
}

// withVar is a system whose /var is on a volume of its own.
type withVar struct{ root, vars fs.FS }

func (w withVar) Open(name string) (fs.File, error) {
	if v, ok := strings.CutPrefix(name, "var/"); ok {
		return w.vars.Open(v)
	}
	return w.root.Open(name)
}

func has(f fs.FS, names ...string) bool {
	return slices.ContainsFunc(names, func(n string) bool { _, err := fs.Stat(f, n); return err == nil })
}

func holdsVar(f fs.FS) bool { return has(f, "lib/dpkg/status", "lib/rpm", "lib/pacman/local") }

// readLinuxDrives looks for Linux on all volumes, because its parts can be on several.
func readLinuxDrives(ctx context.Context, r *proto.Record, drives []block) {
	var open []linuxVolume
	var vars []fs.FS
	note := func(format string, a ...any) { r.Notes = append(r.Notes, fmt.Sprintf(format, a...)) }
	for _, d := range drives {
		d.each(func(p block) {
			switch {
			case p.FSType == "LVM2_member" && len(p.Children) == 0:
				note("%s belongs to an LVM group that is not open here, so a Linux in it was not read. Install our agent in it and read it while it runs.", p.Path)
				return
			case p.FSType == "crypto_LUKS" && len(p.Children) == 0:
				note("%s is encrypted with LUKS, so a Linux on it was not read.", p.Path)
				return
			case linuxMounts[p.FSType] == "" || len(p.Children) > 0 || p.Type == "crypt":
				return
			}
			dir, done, err := mountLinux(ctx, p.Path, p.FSType)
			if err != nil {
				note("%s could not be read: %v", p.Path, err)
				return
			}
			defer done() // what is open below keeps it usable until it is closed
			top, err := os.OpenRoot(dir)
			if err != nil {
				return
			}
			defer top.Close()
			for _, n := range linuxPlaces {
				x, err := top.OpenRoot(n)
				if err != nil {
					continue
				}
				f := linread.Dir{Root: x}
				if has(f, "etc/os-release", "usr/lib/os-release") {
					open = append(open, linuxVolume{p.Path, x})
					continue
				}
				if holdsVar(f) {
					open = append(open, linuxVolume{"", x})
					vars = append(vars, f)
					continue
				}
				x.Close()
			}
			if x, err := top.OpenRoot("@var"); err == nil {
				open, vars = append(open, linuxVolume{"", x}), append(vars, linread.Dir{Root: x})
			}
		})
	}
	defer func() {
		for _, v := range open {
			v.root.Close()
		}
	}()
	for _, v := range open {
		if v.path == "" || ctx.Err() != nil {
			continue
		}
		var f fs.FS = linread.Dir{Root: v.root}
		if !has(f, "var/lib/dpkg/status", "var/lib/rpm", "usr/lib/sysimage/rpm", "var/lib/pacman/local", "lib/apk/db/installed", "usr/lib/apk/db/installed") && len(vars) == 1 {
			f = withVar{f, vars[0]}
		}
		w, notes, err := linread.Read(f, nil)
		if err != nil {
			continue
		}
		w.Volume = v.path
		r.Windows, r.Notes = append(r.Windows, w), append(r.Notes, notes...)
	}
}

// mountLinux opens a volume through a loop device that is read-only, like readVolume.
// done takes it away again. Files that are open then stay readable.
func mountLinux(ctx context.Context, path, kind string) (dir string, done func(), err error) {
	bg := context.WithoutCancel(ctx)
	b, err := trace.Command(ctx, "losetup", "--read-only", "--find", "--show", "--", path).Output()
	dev := strings.TrimSpace(string(b))
	if err != nil || dev == "" {
		return "", nil, errors.New("the drive can't be opened")
	}
	free := func() { run(bg, "losetup", "-d", dev) } // takes effect once nothing uses it
	if dir, err = os.MkdirTemp("/run", "record-"); err != nil {
		free()
		return "", nil, err
	}
	if run(ctx, "mount", "-t", kind, "-o", linuxMounts[kind]+",nosuid,nodev,noexec", dev, dir) != nil {
		os.Remove(dir)
		free()
		return "", nil, errors.New("its file system is damaged or not known")
	}
	return dir, func() {
		run(bg, "umount", "-l", dir)
		os.Remove(dir)
		free()
	}, nil
}
