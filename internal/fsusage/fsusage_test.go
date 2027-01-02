package fsusage

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// image makes a file system in a file, and returns nil when its tool is not here.
func image(t *testing.T, size int64, cmd ...string) *os.File {
	t.Helper()
	if _, err := exec.LookPath(cmd[0]); err != nil {
		t.Skip(cmd[0] + " is not installed")
	}
	p := filepath.Join(t.TempDir(), "fs")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	f.Truncate(size)
	if out, err := exec.Command(cmd[0], append(cmd[1:], p)...).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return f
}

func near(a, b, by uint64) bool { return a <= b+by && b <= a+by }

func TestEmpty(t *testing.T) {
	const mb = 1 << 20
	for _, x := range []struct {
		name, kind string
		size, most uint64 // most is what an empty one may use
		cmd        string
	}{
		{"ext4", "ext4", 300 * mb, 40 * mb, "mkfs.ext4 -q -F"},
		{"ext4 1k", "ext4", 100 * mb, 16 * mb, "mkfs.ext4 -q -F -b 1024"},
		{"ext4 meta_bg", "ext4", 300 * mb, 40 * mb, "mkfs.ext4 -q -F -O meta_bg,^resize_inode"},
		{"ext4 bigalloc", "ext4", 300 * mb, 40 * mb, "mkfs.ext4 -q -F -O bigalloc -C 65536"},
		{"ext2", "ext2", 50 * mb, 10 * mb, "mkfs.ext2 -q -F"},
		{"fat12", "vfat", 4 * mb, mb / 10, "mkfs.vfat -F 12"},
		{"fat16", "vfat", 100 * mb, mb / 10, "mkfs.vfat -F 16"},
		{"fat32", "vfat", 600 * mb, mb / 10, "mkfs.vfat -F 32"},
		{"ntfs", "ntfs", 200 * mb, 10 * mb, "mkfs.ntfs -q -Q -F"},
		{"ntfs 64k", "ntfs", 3000 * mb, 80 * mb, "mkfs.ntfs -q -Q -F -c 65536"},
		{"exfat", "exfat", 200 * mb, mb, "mkfs.exfat -q"},
		{"xfs", "xfs", 400 * mb, 30 * mb, "mkfs.xfs -q -f"},
		{"btrfs", "btrfs", 300 * mb, mb, "mkfs.btrfs -q -f"},
	} {
		t.Run(x.name, func(t *testing.T) {
			f := image(t, int64(x.size), strings.Fields(x.cmd)...)
			total, used, err := Read(f, x.kind)
			if err != nil {
				t.Fatal(err)
			}
			if total > x.size || total < x.size*80/100 || used > x.most {
				t.Errorf("%d of %d used in a drive of %d", used, total, x.size)
			}
		})
	}
}

func TestFiles(t *testing.T) {
	const size = 40 << 20
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "big"), bytes.Repeat([]byte("0123456789abcdef"), size/16), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Run("ext4", func(t *testing.T) {
		_, before, err := Read(image(t, 200<<20, "mkfs.ext4", "-q", "-F"), "ext4")
		if err != nil {
			t.Fatal(err)
		}
		_, after, err := Read(image(t, 200<<20, "mkfs.ext4", "-q", "-F", "-d", dir), "ext4")
		if err != nil || !near(after-before, size, 1<<20) {
			t.Errorf("%d before, %d after: %v", before, after, err)
		}
	})
	t.Run("ntfs", func(t *testing.T) {
		if _, err := exec.LookPath("ntfscp"); err != nil {
			t.Skip("ntfscp is not installed")
		}
		f := image(t, 200<<20, "mkfs.ntfs", "-q", "-Q", "-F")
		_, before, err := Read(f, "ntfs")
		if err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("ntfscp", "-f", f.Name(), filepath.Join(dir, "big"), "big").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		_, after, err := Read(f, "ntfs")
		if err != nil || !near(after-before, size, 1<<20) {
			t.Errorf("%d before, %d after: %v", before, after, err)
		}
	})
}

// A damaged or foreign file system gives an error, and never a crash.
func TestDamaged(t *testing.T) {
	for kind := range readers {
		for _, fill := range []byte{0, 0xff, 0x41} {
			if _, _, err := Read(bytes.NewReader(bytes.Repeat([]byte{fill}, 1<<20)), kind); err == nil {
				t.Errorf("%s in a drive full of %x", kind, fill)
			}
		}
	}
	if _, _, err := Read(bytes.NewReader(nil), "zfs"); !errors.Is(err, ErrUnknown) {
		t.Error(err)
	}
}

func FuzzRead(f *testing.F) {
	for kind := range readers {
		f.Add(bytes.Repeat([]byte{1}, 1<<13), kind)
	}
	f.Fuzz(func(t *testing.T, b []byte, kind string) { Read(bytes.NewReader(b), kind) })
}
