package linread

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"testing/fstest"
	"time"
)

func TestRead(t *testing.T) {
	file := func(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }
	for name, x := range map[string]struct {
		fs      fstest.MapFS
		rpm     func() ([]byte, error)
		product string
		first   string
		count   int
		notes   int
	}{
		"Debian": {fs: fstest.MapFS{"usr/lib/os-release": file("PRETTY_NAME=\"Debian GNU/Linux 13 (trixie)\"\nNAME=\"Debian GNU/Linux\"\nVERSION=\"13 (trixie)\"\n"),
			"var/lib/dpkg/status": file("Package: vim\nStatus: install ok installed\nVersion: 2:9.1\nDescription: editor\n Package: x\n\nPackage: gone\nStatus: deinstall ok config-files\nVersion: 1\n\nPackage: bash\nStatus: hold ok installed\nVersion: 5.2\n")},
			product: "Debian GNU/Linux 13 (trixie)", first: "bash 5.2", count: 2},
		"Alpine": {fs: fstest.MapFS{"etc/os-release": file("NAME=\"Alpine Linux\"\nVERSION_ID=3.22.1\n"), "lib/apk/db/installed": file("C:Q1\nP:musl\nV:1.2.5-r9\n\nP:busybox\nV:1.37\n\n")},
			product: "Alpine Linux 3.22.1", first: "busybox 1.37", count: 2},
		"Arch": {fs: fstest.MapFS{"etc/os-release": file("NAME=\"Arch Linux\"\nBUILD_ID=rolling\n"), "var/lib/pacman/local/zlib-1/desc": file("%NAME%\nzlib\n\n%VERSION%\n1:1.3\n\n%DESC%\nx\n")},
			product: "Arch Linux rolling", first: "zlib 1:1.3", count: 1},
		"Rocky": {fs: fstest.MapFS{"etc/os-release": file("NAME=\"Rocky Linux\"\nVERSION=\"9\"\n"), "var/lib/rpm/rpmdb.sqlite": file("")},
			rpm:     func() ([]byte, error) { return []byte("glibc\t2.34-1\nglibc\t2.34-1\ngpg-pubkey\t1-2\n"), nil },
			product: "Rocky Linux 9", first: "glibc 2.34-1", count: 1},
		"Rocky that is off": {fs: fstest.MapFS{"etc/os-release": file("NAME=\"Rocky Linux\"\nVERSION=\"9\"\n"), "var/lib/rpm/rpmdb.sqlite": file("")}, product: "Rocky Linux 9", notes: 1},
		"Rocky without rpm": {fs: fstest.MapFS{"etc/os-release": file("NAME=\"Rocky Linux\"\nVERSION=\"9\"\n"), "var/lib/rpm/rpmdb.sqlite": file("")},
			rpm: func() ([]byte, error) { return nil, errors.New("no") }, product: "Rocky Linux 9", notes: 1},
	} {
		w, notes, err := Read(x.fs, x.rpm)
		if err != nil || !w.Linux || w.Product+" "+w.Release != x.product || len(w.Software) != x.count || len(notes) != x.notes {
			t.Errorf("%s: %+v %q %v", name, w, notes, err)
			continue
		}
		if x.count > 0 && w.Software[0].Name+" "+w.Software[0].Version != x.first {
			t.Errorf("%s: %+v", name, w.Software)
		}
	}
	if _, _, err := Read(fstest.MapFS{}, nil); err == nil {
		t.Error("found a Linux in nothing")
	}
}

// Whoever is root in a container can put anything in place of these files.
func TestHostileFiles(t *testing.T) {
	out, dir := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(out, "secret"), []byte("NAME=secret\n"), 0o600)
	os.MkdirAll(filepath.Join(dir, "etc"), 0o755)
	os.MkdirAll(filepath.Join(dir, "usr/lib"), 0o755)
	os.Symlink(filepath.Join(out, "secret"), filepath.Join(dir, "etc/os-release"))
	if err := syscall.Mkfifo(filepath.Join(dir, "usr/lib/os-release"), 0o644); err != nil {
		t.Skip(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	done := make(chan bool)
	go func() {
		defer close(done)
		if w, _, err := Read(Dir{root}, nil); err == nil {
			t.Errorf("read %+v", w)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a pipe holds it up")
	}
}

// The lists of a distribution are about what a package was built from.
func TestSource(t *testing.T) {
	l := dpkg("Package: libssl3\nStatus: install ok installed\nSource: openssl\nVersion: 3.0-1\n\nPackage: gcc\nStatus: install ok installed\nSource: gcc-defaults (1.220)\nVersion: 4:14.2.0-1\n")
	if len(l) != 2 || l[0].Source != "openssl" || l[0].SourceVersion != "" || l[1].Source != "gcc-defaults" || l[1].SourceVersion != "1.220" {
		t.Errorf("%+v", l)
	}
	if l = apk("P:libcrypto3\nV:3.3.1-r0\no:openssl\n\nP:busybox\nV:1-r0\no:busybox\n"); l[0].Source != "openssl" || l[1].Source != "" {
		t.Errorf("%+v", l)
	}
	l = lines([]byte("openssl-libs\t3.0.7-27.el9\t1\topenssl-3.0.7-27.el9.src.rpm\nbash\t5.1.8-9.el9\t0\tbash-5.1.8-9.el9.src.rpm\ngpg-pubkey\t1-2\t0\t(none)\n"))
	if len(l) != 2 || l[0].Source != "openssl" || l[0].SourceVersion != "1:3.0.7-27.el9" || l[0].Version != "3.0.7-27.el9" || l[1].Source+l[1].SourceVersion != "" {
		t.Errorf("%+v", l)
	}
}
