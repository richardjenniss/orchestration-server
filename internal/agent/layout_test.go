package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func partsText(l []proto.LayoutPart) string {
	var out []string
	for _, p := range l {
		if p.Free {
			out = append(out, fmt.Sprintf("free %dM", p.Size>>20))
		} else {
			out = append(out, strings.TrimSpace(fmt.Sprintf("%d %s %dM %s", p.Number, p.FSType, p.Size>>20, p.Role)))
		}
	}
	return strings.Join(out, ", ")
}

func TestLayoutParts(t *testing.T) {
	for _, x := range []struct{ name, in, want string }{
		{"windows", `{"name":"sda","size":107374182400,"pttype":"gpt","children":[
			{"name":"sda3","type":"part","partn":3,"start":239616,"size":85899345920,"fstype":"ntfs","parttype":"ebd0a0a2-b9e5-4433-87c0-68b6b72699c7"},
			{"name":"sda1","type":"part","partn":1,"start":2048,"size":104857600,"fstype":"vfat","parttype":"C12A7328-f81f-11d2-ba4b-00a0c93ec93b"},
			{"name":"sda2","type":"part","partn":2,"start":206848,"size":16777216,"parttype":"e3c9e316-0b5c-4db8-817d-f92df00215ae"}]}`,
			"1 vfat 100M EFI system, 2  16M Microsoft reserved, 3 ntfs 81920M, free 20363M"},
		{"extended", `{"name":"sda","size":1073741824,"pttype":"dos","children":[
			{"name":"sda1","type":"part","partn":1,"start":2048,"size":104857600,"fstype":"ext4","parttype":"0x83"},
			{"name":"sda2","type":"part","partn":2,"start":206848,"size":1024,"parttype":"0x5"},
			{"name":"sda5","type":"part","partn":5,"start":411648,"size":104857600,"fstype":"swap","parttype":"0x82"}]}`,
			"1 ext4 100M, free 100M, 5 swap 100M Swap, free 723M"},
		{"no table", `{"name":"sdb","size":1073741824,"fstype":"exfat"}`, "0 exfat 1024M"},
		{"empty", `{"name":"sdb","size":1073741824}`, "free 1023M"},
	} {
		var d layoutDev
		if err := json.Unmarshal([]byte(x.in), &d); err != nil {
			t.Fatal(err)
		}
		if got := partsText(layoutParts(&d)); got != x.want {
			t.Errorf("%s: %s", x.name, got)
		}
	}
}

func TestLVMVolumes(t *testing.T) {
	l, used := lvmVolumes([]map[string]string{
		{"lv_name": "pool", "lv_size": "1000", "data_percent": "25.00", "pool_lv": "", "lv_layout": "thin,pool"},
		{"lv_name": "a", "lv_size": "5000", "data_percent": "2.00", "pool_lv": "pool", "lv_layout": "thin,sparse"},
		{"lv_name": "root", "lv_size": "300", "data_percent": "", "pool_lv": "", "lv_layout": "linear"}})
	if used != 550 || len(l) != 3 || l[1].Used != 100 || !l[1].Thin || !l[0].Pool {
		t.Errorf("%d %+v", used, l)
	}
}

func TestFolderSizes(t *testing.T) {
	d := t.TempDir()
	for p, kb := range map[string]int{"Users/anna/Videos/holiday/a.mp4": 400, "Users/anna/b": 100, "Windows/c": 200, "top": 900} {
		p = filepath.Join(d, p)
		os.MkdirAll(filepath.Dir(p), 0o700)
		if err := os.WriteFile(p, []byte(strings.Repeat("x", kb<<10)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	os.Link(filepath.Join(d, "Windows/c"), filepath.Join(d, "Windows/d"))
	r, err := folderSizes(t.Context(), d)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range r.Folders {
		got = append(got, fmt.Sprint(f.Path, " ", f.Bytes>>10))
	}
	if s := strings.Join(got, ", "); s != "Users 500, Users/anna 500, Users/anna/Videos 400, Windows 200" || r.Files != 4 || r.Total>>10 != 1600 || r.Partial {
		t.Error(s, r)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if r, err := folderSizes(ctx, d); err != nil || !r.Partial {
		t.Error(r, err)
	}
}
