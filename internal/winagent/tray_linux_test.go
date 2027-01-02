package winagent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSetupDesktop(t *testing.T) {
	root := t.TempDir()
	in := func(p string) string { return filepath.Join(root, p) }
	os.MkdirAll(filepath.Dir(in(linuxProgram)), 0o755)
	os.WriteFile(in(linuxProgram), nil, 0o700)
	if err := setupDesktop(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(in(trayAuto)); err == nil {
		t.Error("a Linux without a desktop got the files of one")
	}
	os.MkdirAll(in("/usr/share/xsessions"), 0o755)
	os.WriteFile(in("/usr/share/xsessions/xfce.desktop"), nil, 0o644)
	for range 2 {
		if err := setupDesktop(root); err != nil {
			t.Fatal(err)
		}
	}
	for p, want := range map[string]os.FileMode{linuxProgram: 0o755, trayAuto: 0o644, trayApp: 0o644, trayPNG: 0o644, filepath.Dir(trayAuto): 0o755, filepath.Dir(trayPNG): 0o755} {
		if i, err := os.Stat(in(p)); err != nil || i.Mode().Perm() != want {
			t.Errorf("%s: %v %v", p, i, err)
		}
	}
}
