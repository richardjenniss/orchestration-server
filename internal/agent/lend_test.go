package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// A disk file that one client lends, seen from another one: readable and
// writable with the key only, and gone when it is not lent any more.
func TestLend(t *testing.T) {
	for _, p := range []string{"qemu-nbd", "qemu-img", "qemu-io"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip(p, " is not here")
		}
	}
	files := t.TempDir()
	if out, err := exec.Command("qemu-img", "create", "-f", "qcow2", filepath.Join(files, "a.qcow2"), "64M").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	first := newVMManager(t.TempDir(), "52:54:00:00:00:01", "")
	m := newLends(t.TempDir(), first)
	free := func(*proto.VMDisk) error { return nil }
	l := proto.Lend{ID: "0123456789ab", Disk: proto.VMDisk{ID: "disk0", Kind: proto.DiskLocal, Path: "/dev/sda1", File: "a.qcow2"},
		Source: proto.DiskSource{Label: "a.qcow2", Local: files, File: "a.qcow2", Format: "qcow2"}, Port: 10987, Key: strings.Repeat("ab", 32)}
	if err := m.apply(t.Context(), []proto.Lend{l}, free); err != nil {
		t.Fatal(err)
	}
	defer m.apply(t.Context(), nil, free)
	if s := m.status(); len(s) != 1 || s[0] != l.ID || m.disks()[0].Path != "/dev/sda1" {
		t.Fatal("not lent: ", s)
	}

	other := newVMManager(t.TempDir(), "52:54:00:00:00:02", "")
	open := func(key string) *vmDisk {
		d, err := other.openDisk(t.Context(), proto.VMDisk{ID: "disk0", Kind: proto.DiskLent, Format: "raw"}, &proto.DiskSource{NBD: &proto.NBDDisk{Host: "127.0.0.1", Port: l.Port, Key: key}})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	d := open(l.Key)
	if i, err := imageInfo(t.Context(), d); err != nil || i.Bytes != 64<<20 || i.Format != "raw" {
		t.Fatal(i, err)
	}
	objects, name := d.imgArgs()
	io := func(cmds ...string) (string, error) {
		a := append([]string{}, objects...)
		for _, c := range cmds {
			a = append(a, "-c", c)
		}
		out, err := exec.Command("qemu-io", append(a, name)...).CombinedOutput()
		return string(out), err
	}
	if out, err := io("write -P 7 1M 64k", "flush", "read -P 7 1M 64k"); err != nil || strings.Contains(out, "failed") {
		t.Fatal(out, err)
	}
	if _, err := imageInfo(t.Context(), open(strings.Repeat("cd", 32))); err == nil {
		t.Fatal("a wrong key was good enough")
	}
	open(l.Key)

	// A VM that stays gets a copy.
	a := &Agent{vm: other, jobs: &jobManager{changed: func() {}}}
	j := &job{}
	if err := a.copyDisk(t.Context(), j, &proto.CopyDisk{From: proto.VMDisk{Kind: proto.DiskLent, Format: "raw"}, Read: proto.DiskSource{NBD: &proto.NBDDisk{Host: "127.0.0.1", Port: l.Port, Key: l.Key}},
		To: proto.DiskSource{Local: files, File: "copy.qcow2", Format: "qcow2", Create: 64 << 20}, Bytes: 64 << 20, Blank: true, Plain: true}); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("qemu-io", "-r", "-f", "qcow2", "-c", "read -P 7 1M 64k", filepath.Join(files, "copy.qcow2")).CombinedOutput(); err != nil || strings.Contains(string(out), "failed") {
		t.Fatal("the copy differs: ", string(out))
	}

	open(l.Key)
	// The same list again changes nothing, an empty one ends it.
	before := m.open[l.ID]
	if err := m.apply(t.Context(), []proto.Lend{l}, free); err != nil || m.open[l.ID] != before {
		t.Fatal("opened again: ", err)
	}
	if err := m.apply(t.Context(), nil, free); err != nil || len(m.status()) != 0 {
		t.Fatal(err, m.status())
	}
	if _, err := os.Stat(before.v.dir); err == nil {
		t.Fatal("the key is still there")
	}
	if _, err := imageInfo(t.Context(), d); err == nil {
		t.Fatal("still lent")
	}
	if out, err := exec.Command("qemu-io", "-r", "-f", "qcow2", "-c", "read -P 7 1M 64k", filepath.Join(files, "a.qcow2")).CombinedOutput(); err != nil || strings.Contains(string(out), "failed") {
		t.Fatal("what was written is not in the file: ", string(out))
	}

	// One that ends by itself is not reported any more, so that the server asks again.
	if err := m.apply(t.Context(), []proto.Lend{l}, free); err != nil {
		t.Fatal(err)
	}
	m.open[l.ID].stop()
	for range 50 {
		if len(m.status()) == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(m.status()) != 0 {
		t.Fatal("still reported")
	}

	l.Source.File = "b.qcow2"
	if err := m.apply(t.Context(), []proto.Lend{l}, free); err == nil || !strings.Contains(err.Error(), "not there any more") {
		t.Fatal(err)
	}
	l.Source.File, l.Source.ReadOnly = "a.qcow2", true
	if err := m.apply(t.Context(), []proto.Lend{l}, free); err != nil {
		t.Fatal(err)
	}
	if out, _ := io("write -P 9 1M 64k"); !strings.Contains(out, "ead-only") && !strings.Contains(out, "not permitted") {
		t.Fatal("written to a read-only disk: ", out)
	}
}
