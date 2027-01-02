package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Needs root and loop devices. Debian with a /var of its own, and Ubuntu as a whole.
func TestReadLinuxDrives(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	make := func(files map[string]string) string {
		dir, img := t.TempDir(), filepath.Join(t.TempDir(), "disk.img")
		for n, s := range files {
			os.MkdirAll(filepath.Dir(filepath.Join(dir, n)), 0o755)
			os.WriteFile(filepath.Join(dir, n), []byte(s), 0o644)
		}
		f, err := os.Create(img)
		if err != nil {
			t.Fatal(err)
		}
		f.Truncate(8 << 20)
		f.Close()
		if b, err := exec.Command("mkfs.ext4", "-q", "-d", dir, img).CombinedOutput(); err != nil {
			t.Skip("no mkfs.ext4: ", string(b))
		}
		return img
	}
	const pkgs = "Package: openssl\nStatus: install ok installed\nVersion: 3.5.1-1\n\nPackage: libssl3t64\nStatus: install ok installed\nSource: openssl (3.5.1-1)\nVersion: 3.5.1-1+b1\n"
	root := make(map[string]string{"etc/os-release": "ID=debian\nVERSION_ID=\"13\"\nNAME=\"Debian GNU/Linux\"\n", "etc/hostname": "one\n"})
	vars := make(map[string]string{"lib/dpkg/status": pkgs})
	if _, done, err := mountLinux(context.Background(), root, "ext4"); err != nil {
		t.Skip("no loop devices: ", err)
	} else {
		done()
	}
	before, _ := os.ReadFile(root)
	r := &proto.Record{}
	readLinuxDrives(context.Background(), r, []block{{Path: "/dev/x", Type: "disk", Children: []block{{Path: root, Type: "part", FSType: "ext4"}, {Path: vars, Type: "part", FSType: "ext4"}, {Path: "/dev/x3", Type: "part", FSType: "crypto_LUKS"}}}})
	if len(r.Windows) != 1 || len(r.Notes) != 1 {
		t.Fatalf("%+v", r)
	}
	w := r.Windows[0]
	if w.Distro != "debian" || w.DistroVersion != "13" || w.Hostname != "one" || w.Volume != root || len(w.Software) != 2 || w.Software[0].Source != "openssl" || w.Software[0].SourceVersion != "3.5.1-1" {
		t.Errorf("%+v", w)
	}
	if after, _ := os.ReadFile(root); string(after) != string(before) {
		t.Error("the disk was changed")
	}
	if b, _ := exec.Command("losetup", "-j", root).Output(); len(b) > 0 {
		t.Error("still in use: ", string(b))
	}
}
