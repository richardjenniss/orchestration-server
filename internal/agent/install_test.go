package agent

import (
	"archive/zip"
	"os"
	"path/filepath"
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

func TestDriverLog(t *testing.T) {
	added, failed := driverLog("Deployment Image Servicing and Management tool\r\nVersion: 10.0\r\n\r\nFound 2 driver package(s) to install.\r\n" +
		"Installing 1 of 2 - E:\\drivers\\0\\viostor.inf: The driver package was successfully installed.\r\n" +
		"Installing 2 of 2 - E:\\drivers\\more\\0\\bad.inf: Error - An error occurred. The driver package could not be installed.\r\n")
	if added != 1 || len(failed) != 1 || failed[0] != "bad.inf" {
		t.Error(added, failed)
	}
}

func TestUnzip(t *testing.T) {
	dir := t.TempDir()
	pack := func(name string) string {
		p := filepath.Join(dir, "x.zip")
		f, _ := os.Create(p)
		z := zip.NewWriter(f)
		w, _ := z.Create(name)
		w.Write([]byte("hello"))
		z.Close()
		f.Close()
		return p
	}
	to := filepath.Join(dir, "a")
	if err := unzip(pack("0/sub/x.inf"), to, 100); err != nil || readFile(to+"/0/sub/x.inf") != "hello" {
		t.Error(err)
	}
	if unzip(pack("../evil"), to, 100) == nil {
		t.Error("a file outside the folder was written")
	}
	if unzip(pack("0/y"), to, 3) == nil {
		t.Error("no limit")
	}
}
