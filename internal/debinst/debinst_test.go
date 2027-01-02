package debinst

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func write(t *testing.T, p, text string) {
	t.Helper()
	if os.MkdirAll(filepath.Dir(p), 0o755) != nil || os.WriteFile(p, []byte(text), 0o644) != nil {
		t.Fatal("can't write", p)
	}
}

func TestChecks(t *testing.T) {
	for v, want := range map[string]bool{"deb-1": true, "": false, "-a": false, "A": false, "a.b": false, "a b": false, strings.Repeat("a", 64): false} {
		if (CheckHostname(v) == nil) != want {
			t.Errorf("hostname %q", v)
		}
	}
	for v, want := range map[string]bool{"sysadm": true, "admin": false, "root": false, "1a": false, "a\nd-i x": false, "systemd-x": false} {
		if (CheckUser(v) == nil) != want {
			t.Errorf("user %q", v)
		}
	}
	for v, want := range map[string]bool{"Correct-Horse-77": true, "Short-1": false, "alllowercaseletters": false, "Correct-Horse-7\n": false, "Großes Wort 12345": true} {
		if (CheckPassword(v) == nil) != want {
			t.Errorf("password %q", v)
		}
	}
	for v, want := range map[string]bool{`Boot$'"&#Load%77`: true, "with a space 1234": false, `back\slash-123456`: false, "short": false} {
		if (CheckGrubPassword(v) == nil) != want {
			t.Errorf("boot loader password %q", v)
		}
	}
}

var opts = Options{Hostname: "deb", Domain: "lan", DNS: []string{"10.77.0.1", "9.9.9.9"}, User: "sysadm", PasswordHash: "$6$salt$" + strings.Repeat("a", 86), GrubPassword: "Boot-Loader-77x"}

func TestPreseed(t *testing.T) {
	disc := "# note \\\nd-i time/zone string Etc/UTC\nd-i preseed/late_command string sh a; \\\n  sh b\nd-i x/recipe string one \\\n  two\nd-i cdrom-detect/eject boolean true\n"
	p, err := preseed(disc, &opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"d-i time/zone string Etc/UTC\n", "d-i x/recipe string one \\\n  two\n", "d-i preseed/late_command string sh /orch/late.sh\n", "d-i partman-lvm/confirm boolean true\n", "d-i cis/grub-password password Boot-Loader-77x\n",
		"d-i netcfg/choose_interface select auto\n", "d-i netcfg/no_default_route boolean true\n", "d-i netcfg/get_nameservers string 10.77.0.1 9.9.9.9\n"} {
		if !strings.Contains(p, want) {
			t.Errorf("%q is missing in\n%s", want, p)
		}
	}
	for _, bad := range []string{"sh b", "eject boolean true"} {
		if strings.Contains(p, bad) {
			t.Errorf("%q is still there", bad)
		}
	}
	x := opts
	x.PasswordHash = "$6$a\nd-i preseed/run string evil"
	if _, err := preseed(disc, &x); err == nil {
		t.Error("a broken hash was accepted")
	}
}

// The archive is read with the real cpio, as the kernel would.
func TestCpio(t *testing.T) {
	disc := t.TempDir()
	write(t, filepath.Join(disc, ".disk/info"), "Debian")
	write(t, filepath.Join(disc, "pool/a.deb"), strings.Repeat("x", 70001))
	os.Symlink("a.deb", filepath.Join(disc, "pool/b.deb"))
	l, err := Disc(disc)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := WriteCpio(&b, l); err != nil {
		t.Fatal(err)
	}
	if int64(b.Len()) != CpioSize(l) {
		t.Errorf("size %d, announced %d", b.Len(), CpioSize(l))
	}
	if _, err := exec.LookPath("cpio"); err != nil {
		t.Skip("no cpio here")
	}
	out := t.TempDir()
	cmd := exec.Command("cpio", "-idm", "--quiet")
	cmd.Dir, cmd.Stdin = out, &b
	if m, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err, string(m))
	}
	for f, n := range map[string]int{"cdrom/.disk/info": 6, "cdrom/pool/b.deb": 70001} {
		if x, err := os.ReadFile(filepath.Join(out, f)); err != nil || len(x) != n {
			t.Error(f, len(x), err)
		}
	}
}

func TestPickDisk(t *testing.T) {
	root := t.TempDir()
	for n, s := range map[string]string{"sda": "A1", "sdb": "B2", "sdc": "B2"} {
		size := "100"
		if n == "sdc" {
			size = "300"
		}
		write(t, filepath.Join(root, "sys/block", n, "size"), size+"\n")
		write(t, filepath.Join(root, "sys/block", n, "device/serial"), s+"\n")
		write(t, filepath.Join(root, "dev", n), "")
	}
	os.MkdirAll(filepath.Join(root, "dev/disk/by-id"), 0o755)
	os.Symlink("../../sdb", filepath.Join(root, "dev/disk/by-id/ata-x"))
	for _, c := range []struct {
		proto.LinuxSetup
		want string
	}{
		{proto.LinuxSetup{Disk: "/dev/disk/by-id/ata-x", Bytes: 51200, Serial: "B2"}, "/dev/sdb"},
		{proto.LinuxSetup{Disk: "/dev/disk/by-id/ata-x", Bytes: 153600, Serial: "B2"}, ""}, // another size
		{proto.LinuxSetup{Disk: "/dev/disk/by-id/gone", Bytes: 51200, Serial: "A1"}, "/dev/sda"},
		{proto.LinuxSetup{Disk: "/dev/disk/by-id/gone", Bytes: 51200, Serial: "C3"}, ""},
		{proto.LinuxSetup{Disk: "/dev/disk/by-id/gone", Bytes: 51200}, ""}, // two fit
		{proto.LinuxSetup{Disk: "/dev/disk/by-id/gone", Bytes: 153600}, "/dev/sdc"},
		{proto.LinuxSetup{Disk: "/dev/disk/by-id/gone"}, ""},
		{proto.LinuxSetup{Only: true}, ""}, // there are three
	} {
		if got, err := pickDisk(&c.LinuxSetup, root); got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("%+v: %q %v", c.LinuxSetup, got, err)
		}
	}
}

func TestPickOnlyDisk(t *testing.T) {
	root := t.TempDir()
	for _, n := range []string{"vda", "sr0", "loop0"} {
		write(t, filepath.Join(root, "sys/block", n, "size"), "100\n")
	}
	if got, err := pickDisk(&proto.LinuxSetup{Only: true}, root); got != "/dev/vda" || err != nil {
		t.Error(got, err)
	}
}

func TestBootOrder(t *testing.T) {
	dir := t.TempDir()
	put := func(name string, b []byte) {
		if err := os.WriteFile(filepath.Join(dir, name+efiGlobal), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i, name := range []string{"UiApp", "UEFI PXEv4", "debian", "USB"} {
		b := []byte{7, 0, 0, 0, 1, 0, 0, 0, 4, 0}
		for _, r := range name + "\x00" {
			b = append(b, byte(r), 0)
		}
		put(fmt.Sprintf("Boot000%d", i), append(b, 0x7f, 0xff, 4, 0))
	}
	// Entry 9 has no name. The client started from entry 1.
	put("BootOrder", []byte{7, 0, 0, 0, 2, 0, 9, 0, 3, 0, 1, 0, 0, 0})
	put("BootCurrent", []byte{6, 0, 0, 0, 1, 0})
	want := []byte{7, 0, 0, 0, 1, 0, 9, 0, 3, 0, 0, 0, 2, 0}
	for range 2 {
		if err := serverFirst(dir); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, "BootOrder"+efiGlobal)); !bytes.Equal(b, want) {
			t.Errorf("% x", b)
		}
	}
	if serverFirst(t.TempDir()) == nil {
		t.Error("no boot order, but no error")
	}
}

// The text is from a real installation.
func TestParseDisk(t *testing.T) {
	d, err := parseDisk("DEVNAME=/dev/sda\nPTUUID=2C27066b\nPTTYPE=dos\n\nDEVNAME=/dev/sda1\nTYPE=ext4\nPART_ENTRY_SCHEME=dos\nPART_ENTRY_UUID=2c27066b-01\nPART_ENTRY_TYPE=0x83\n\n"+
		"DEVNAME=/dev/sda5\nTYPE=LVM2_member\nPART_ENTRY_UUID=2c27066b-05\nPART_ENTRY_TYPE=0x8e\n", map[string]uint64{"sda1": 5})
	if err != nil || d.Table != "dos" || d.TableID != "2c27066b" || len(d.Partitions) != 2 || d.Partitions[0].ID != "2c27066b-01" || d.Partitions[0].SizeBytes != 5 || d.Partitions[1].FSType != "LVM2_member" {
		t.Errorf("%+v %v", d, err)
	}
	if _, err := parseDisk("DEVNAME=/dev/sda\n", nil); err == nil {
		t.Error("an empty drive was accepted")
	}
}

// Lines as the installer writes them.
func TestProgress(t *testing.T) {
	p := Progress{}
	at := "Jan  1 03:17:08 main-menu[2260]: INFO: "
	p.Line(at + "Menu item 'bootstrap-base' selected")
	if p.Step != "Installing the base system" || p.Percent != 12 {
		t.Errorf("%+v", p)
	}
	for range 5000 {
		p.Line("Jan  1 03:18:08 debootstrap: unpacking")
	}
	if p.Percent != 39 {
		t.Error("ran past its stage:", p.Percent)
	}
	p.Line(at + "Menu item 'apt-setup-udeb' selected")
	if p.Percent != 40 || p.Failed != "" {
		t.Errorf("%+v", p)
	}
	p.Line(at + "Menu item 'apt-setup-udeb' succeeded but requested to be left unconfigured.")
	if !strings.Contains(p.Failed, "Setting up the package manager") {
		t.Error(p.Failed)
	}
	p = Progress{}
	p.Line("Jan  1 03:18:08 main-menu[1]: WARNING **: Configuring 'grub-installer' failed with error code 1")
	if !strings.Contains(p.Failed, "boot loader") {
		t.Error(p.Failed)
	}
}
