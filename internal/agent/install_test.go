package agent

import (
	"os"
	"testing"
)

func TestMatchEDD(t *testing.T) {
	d := t.TempDir()
	add := func(n, sig, sectors string) {
		os.MkdirAll(d+"/int13_dev"+n, 0o755)
		os.WriteFile(d+"/int13_dev"+n+"/mbr_signature", []byte(sig+"\n"), 0o644)
		os.WriteFile(d+"/int13_dev"+n+"/sectors", []byte(sectors+"\n"), 0o644)
	}
	add("80", "0x0000abcd", "100")
	add("81", "0x00000000", "500")
	add("82", "0x00000000", "900")
	add("83", "0x00000000", "900")
	for _, c := range []struct {
		sig     uint32
		sectors uint64
		want    string
	}{{0xabcd, 100, "0x80"}, {0, 500, "0x81"}, {0, 900, ""}, {1, 500, ""}} {
		if got := matchEDD(d, c.sig, c.sectors); got != c.want {
			t.Errorf("%+v: got %q", c, got)
		}
	}
}

func TestNewBootEntry(t *testing.T) {
	before := "BootCurrent: 0001\nBootOrder: 0001,0000\nBoot0000* UiApp\tx\nBoot0001* USB\tx\n"
	if n := newBootEntry(before, before+"Boot000A* Windows Boot Manager\tHD(1)\n"); n != "000A" {
		t.Error(n)
	}
	if m := bootOrderRE.FindStringSubmatch(before); m == nil || m[1] != "0001,0000" {
		t.Error(m)
	}
}
