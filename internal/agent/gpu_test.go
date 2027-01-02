package agent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// fakePCI makes a tree like /sys/bus/pci. Each line has the path of a device below
// its root port, its maker, chip and class, and the IOMMU group or "-".
func fakePCI(t *testing.T, lines string) string {
	root := t.TempDir()
	os.MkdirAll(root+"/devices", 0o755)
	for _, l := range strings.Split(strings.TrimSpace(lines), "\n") {
		f := strings.Fields(l)
		dir, addr := filepath.Join(root, "tree", f[0]), filepath.Base(f[0])
		os.MkdirAll(dir, 0o755)
		for n, s := range map[string]string{"vendor": "0x" + f[1], "device": "0x" + f[2], "class": "0x" + f[3], "config": "\x86\x80"} {
			if n == "config" && len(f) > 5 && f[5] == "dead" {
				s = "\xff\xff"
			}
			os.WriteFile(filepath.Join(dir, n), []byte(s), 0o644)
		}
		if len(f) > 5 && f[5] == "main" {
			os.WriteFile(filepath.Join(dir, "boot_vga"), []byte("1\n"), 0o644)
		}
		os.Symlink(dir, filepath.Join(root, "devices", addr))
		if f[4] != "-" {
			g := filepath.Join(root, "groups", f[4])
			os.MkdirAll(g+"/devices", 0o755)
			os.Symlink(dir, filepath.Join(g, "devices", addr))
			os.Symlink(g, filepath.Join(dir, "iommu_group"))
		}
	}
	return root
}

func TestGraphicsCards(t *testing.T) {
	root := fakePCI(t, `
0000:00:02.0 8086 a780 030000 0 main
0000:00:01.0 8086 a70d 060400 1
0000:00:01.0/0000:01:00.0 8086 e2ff 060400 2
0000:00:01.0/0000:01:00.0/0000:02:01.0 8086 e2f0 060400 3
0000:00:01.0/0000:01:00.0/0000:02:02.0 8086 e2f1 060400 4
0000:00:01.0/0000:01:00.0/0000:02:01.0/0000:03:00.0 8086 e20b 030000 5
0000:00:01.0/0000:01:00.0/0000:02:02.0/0000:04:00.0 8086 e2f7 040300 6
0000:00:1b.0 8086 7ac0 060400 7
0000:00:1b.0/0000:05:00.0 10de 2c58 030000 7
0000:00:1b.0/0000:05:00.1 10de 22e9 040300 7
0000:00:1c.0 8086 7ac4 060400 8
0000:00:1c.0/0000:06:00.0 1002 744c 030000 8
0000:00:1c.0/0000:06:00.1 1002 ab30 040300 8
0000:00:1c.0/0000:07:00.0 10ec 8125 020000 8
0000:00:1d.0 8086 7ac8 060400 9
0000:00:1d.0/0000:08:00.0 1002 13c0 030000 9
0000:00:1d.0/0000:08:00.2 1022 1649 108000 9
0000:00:1e.0/0000:09:00.0 10de 2b85 030000 10 dead
0000:00:1f.0/0000:0a:00.0 10de 2b85 030000 -`)
	names := func(a string) string { return map[string]string{"0000:07:00.0": "Realtek RTL8125"}[a] }
	l := graphicsCardsIn(root, "intel_iommu=on", names)
	got := map[string]proto.GraphicsCard{}
	for _, c := range l {
		got[c.ID] = c
	}
	for id, want := range map[string]string{"0000:00:02.0": "built in", "0000:03:00.0": "", "0000:05:00.0": "", "0000:06:00.0": "Realtek RTL8125", "0000:08:00.0": "built in",
		"0000:09:00.0": "does not answer", "0000:0a:00.0": "VT-d"} {
		if p := got[id].Problem; want == "" && p != "" || !strings.Contains(p, want) {
			t.Errorf("%s: %q", id, p)
		}
	}
	if len(l) != 7 || !got["0000:00:02.0"].Main || got["0000:03:00.0"].Main || got["0000:03:00.0"].Kind != "8086:e20b" {
		t.Errorf("%+v", l)
	}
	if p := graphicsCardsIn(root, "", names); !strings.Contains(p[len(p)-1].Problem, "only known") {
		t.Error(p[len(p)-1].Problem)
	}
	// The sound of an Arc card is behind another port of the card's own switch.
	if c := findCard(root, "0000:03:00.0"); !slices.Equal(c.parts, []string{"0000:03:00.0", "0000:04:00.0"}) {
		t.Error(c.parts)
	}
	if c := findCard(root, "0000:05:00.0"); !slices.Equal(c.parts, []string{"0000:05:00.0", "0000:05:00.1"}) {
		t.Error(c.parts)
	}

	pick := func(g proto.GPURef, taken ...string) string {
		c, err := pickCard(l, &g, taken)
		if err != nil {
			return err.Error()
		}
		return c.ID
	}
	for _, x := range [][2]string{
		{pick(proto.GPURef{}), "0000:03:00.0"},
		{pick(proto.GPURef{}, "0000:03:00.0"), "0000:05:00.0"},
		{pick(proto.GPURef{ID: "0000:03:00.0"}, "0000:03:00.0"), "another running VM"},
		{pick(proto.GPURef{ID: "0000:03:00.0", Kind: "10de:1"}), "another one now"},
		{pick(proto.GPURef{ID: "0000:0b:00.0", Name: "Old card"}), "Old card is not in this client"},
		{pick(proto.GPURef{ID: "0000:06:00.0"}), "Realtek"},
	} {
		if !strings.Contains(x[0], x[1]) {
			t.Errorf("%q, want %q", x[0], x[1])
		}
	}
}

func TestCardArgs(t *testing.T) {
	arc := &takenCard{ID: "0000:03:00.0", Parts: []string{"0000:03:00.0", "0000:04:00.0"}, Sound: []string{"0000:04:00.0"}}
	a := strings.Join(arc.args(&proto.GPURef{}), "\n")
	for _, w := range []string{`"addr":"0.0","bus":"card0","driver":"vfio-pci","host":"0000:03:00.0"`, `"bus":"card1","driver":"vfio-pci","host":"0000:04:00.0"`, "usb-mouse", "usb-tablet,bus=usb.0,display=webvga"} {
		if !strings.Contains(a, w) {
			t.Errorf("missing %s in\n%s", w, a)
		}
	}
	radeon := &takenCard{Parts: []string{"0000:06:00.0", "0000:06:00.1"}, Sound: []string{"0000:06:00.1"}}
	if a = strings.Join(radeon.args(&proto.GPURef{}), "\n"); !strings.Contains(a, `"addr":"0.1","bus":"card0"`) || strings.Contains(a, "card1") {
		t.Error(a)
	}
	if a = strings.Join(radeon.args(&proto.GPURef{NoSound: true, Only: true}), "\n"); strings.Contains(a, "06:00.1") || strings.Contains(a, "usb-tablet") {
		t.Error(a)
	}
	c := &proto.VMConfig{Cores: 1, GPU: &proto.GPURef{}}
	if a = strings.Join(qemuArgs(c, nil, "/r", true, (&vmManager{}).tap), "\n"); strings.Contains(a, "usb-tablet") || !strings.Contains(a, "host,hv-relaxed=on") {
		t.Error(a)
	}
	c.GPU = nil
	if a = strings.Join(qemuArgs(c, nil, "/r", true, (&vmManager{}).tap), "\n"); !strings.Contains(a, "usb-tablet") || strings.Contains(a, "hv-") {
		t.Error(a)
	}
	d := t.TempDir()
	os.MkdirAll(d+"/dmar0/intel-iommu", 0o755)
	os.WriteFile(d+"/dmar0/intel-iommu/cap", []byte("19ed008c40780c66\n"), 0o644)
	if n := iommuBits(d); n != 0x38+1-0 && n != 57 && n < 32 {
		t.Error(n)
	}
}

func TestRelativeMouse(t *testing.T) {
	l := newLocalInput(nil, nil)
	l.relative = true
	l.move(3, -0.5)
	l.move(0, -0.75)
	ev := l.position()
	if s := jsonArg(ev); s != `[{"data":{"axis":"x","value":3},"type":"rel"},{"data":{"axis":"y","value":-1},"type":"rel"}]` {
		t.Error(s)
	}
	if ev = l.position(); len(ev) != 0 {
		t.Error(ev)
	}
}

func TestDropFirmwareScreen(t *testing.T) {
	root := t.TempDir()
	d := filepath.Join(root, "devices", "0000:03:00.0", "efi-framebuffer.0", "driver")
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	unbind := filepath.Join(d, "unbind")
	os.WriteFile(unbind, nil, 0o600)
	for addr, want := range map[string]string{"0000:04:00.0": "", "0000:03:00.0": "efi-framebuffer.0"} {
		os.Truncate(unbind, 0)
		if err := dropFirmwareScreen(t.Context(), root, addr); err != nil || readFile(unbind) != want {
			t.Errorf("%s: %q, %v", addr, readFile(unbind), err)
		}
	}
}
