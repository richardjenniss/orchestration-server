package unzip

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"
)

func read(p string) string { b, _ := os.ReadFile(p); return string(b) }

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
	if err := File(pack("0/sub/x.inf"), to, 100); err != nil || read(to+"/0/sub/x.inf") != "hello" {
		t.Error(err)
	}
	if File(pack("../evil"), to, 100) == nil {
		t.Error("a file outside the folder was written")
	}
	if File(pack("0/y"), to, 3) == nil {
		t.Error("no limit")
	}
}
