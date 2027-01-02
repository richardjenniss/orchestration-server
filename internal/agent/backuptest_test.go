package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestTestedFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(p, s string) {
		t.Helper()
		p = filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if s := systemIn(dir); s != "" {
		t.Errorf("an empty folder is %q", s)
	}
	outside := filepath.Join(t.TempDir(), "os-release")
	os.WriteFile(outside, []byte("PRETTY_NAME=Outside\n"), 0o644)
	os.MkdirAll(filepath.Join(dir, "etc"), 0o755)
	os.Symlink(outside, filepath.Join(dir, "etc/os-release"))
	if s := systemIn(dir); s != "" {
		t.Errorf("followed a link out of the drive: %q", s)
	}
	os.Remove(filepath.Join(dir, "etc/os-release"))
	write("usr/lib/os-release", "ID=debian\nPRETTY_NAME=\"Debian GNU/Linux 13\"\n")
	for i := range testSample + 50 {
		write("home/"+strings.Repeat("x", i%50+1)+string(rune('a'+i%26))+time.Duration(i).String(), "data")
	}
	os.Symlink("/dev/zero", filepath.Join(dir, "home/endless"))
	var f testedFiles
	f.look(context.Background(), dir, "root")
	if f.system != "Debian GNU/Linux 13" || f.read != testSample || f.files != testSample+51 || len(f.damaged) > 0 {
		t.Errorf("%+v", f)
	}
	if s, err := f.result(true); err != nil || s != "Debian GNU/Linux 13, 451 files, 400 of them read in full" {
		t.Error(s, err)
	}
	for _, x := range []struct {
		f      testedFiles
		starts bool
		good   bool
	}{
		{testedFiles{}, false, false},
		{testedFiles{}, true, false},
		{testedFiles{volumes: 1}, false, false},
		{testedFiles{volumes: 1, files: 1, read: 1}, false, true},
		{testedFiles{volumes: 1, files: 9, read: 8, damaged: []string{"x"}}, false, false},
		{testedFiles{hidden: 1, notes: []string{"locked"}}, false, false}, // nothing was proven
		{testedFiles{hidden: 1, notes: []string{"locked"}}, true, true},   // starting it will tell
	} {
		if s, err := x.f.result(x.starts); (err == nil) != x.good {
			t.Errorf("%+v: %q, %v", x, s, err)
		}
	}
}

func TestBackupTestRefuses(t *testing.T) {
	a := &Agent{runDir: t.TempDir(), jobs: &jobManager{changed: func() {}}}
	for _, in := range []proto.StartBackupTest{
		{Dir: "/etc", File: "x", Folder: ".orchestration-test-1", Bytes: 1},
		{Dir: "/mnt/x", File: "../x", Folder: ".orchestration-test-1", Bytes: 1},
		{Dir: "/mnt/x", File: "x", Folder: "Users", Bytes: 1},
		{Dir: "/mnt/x", File: "x", Folder: ".orchestration-test-1/..", Bytes: 1},
		{Dir: "/mnt/x", File: "x", Folder: ".orchestration-test-1"},
	} {
		if err := a.testBackup(context.Background(), &job{}, &in); err == nil || !strings.Contains(err.Error(), "incomplete") {
			t.Errorf("%+v: %v", in, err)
		}
	}
	if err := roomFor(t.TempDir(), 1<<60); err == nil {
		t.Error("there is room for everything")
	}
}

// TestRealBackupVM starts disks in QEMU. ORCH_TEST_DISKS is a folder with
// good.qcow2, which turns off when its power button is pressed, loop.qcow2, which
// restarts all the time, and dead.qcow2, which has no boot program.
func TestRealBackupVM(t *testing.T) {
	disks := os.Getenv("ORCH_TEST_DISKS")
	if disks == "" {
		t.Skip("ORCH_TEST_DISKS is not set")
	}
	short := testTimes{poll: time.Second, nothing: 40 * time.Second, least: 10 * time.Second, quiet: 6 * time.Second, most: 4 * time.Minute, press: 5 * time.Second, off: time.Minute}
	for _, x := range []struct{ name, up, down string }{{"good", "", ""}, {"dead", "nothing started", ""}, {"loop", "restarts again and again", ""}} {
		t.Run(x.name, func(t *testing.T) {
			t.Parallel()
			a := &Agent{runDir: t.TempDir()}
			if err := os.MkdirAll(a.testDir(), 0o700); err != nil {
				t.Fatal(err)
			}
			v := a.newTestVM()
			cfg, err := testConfig(&proto.StartBackupTest{Boot: "bios"}, filepath.Join(disks, x.name+".qcow2"), "Linux")
			if err != nil {
				t.Fatal(err)
			}
			cfg.Config.MemoryMB, cfg.Config.Cores = 1024, 1
			if err := v.start(context.Background(), cfg); err != nil {
				t.Fatal(err)
			}
			defer v.stop(context.Background())
			w := &bootWatch{v: v, times: short}
			text, err := w.up()
			if b := v.shot(960); b != nil {
				os.WriteFile(filepath.Join(disks, x.name+".jpg"), b, 0o644)
			}
			t.Log(text, err)
			if (err == nil) != (x.up == "") || err != nil && !strings.Contains(err.Error(), x.up) {
				t.Fatal(text, err)
			}
			if err == nil {
				text, err = w.down()
				t.Log(text, err)
				if err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
