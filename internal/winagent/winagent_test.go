package winagent

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestSMBIOSUUID(t *testing.T) {
	bios := append([]byte{0, 5, 0, 0, 1}, "Vendor\x00\x00"...)
	sys := append([]byte{1, 27, 1, 0, 1, 2, 3, 4, 0x44, 0x45, 0x4c, 0x4c, 0x42, 0, 0x10, 0x35, 0x80, 0x52, 0xb4, 0xc0, 0x4f, 0x4d, 0x52, 0x32, 6, 0, 0}, 0, 0)
	if u := smbiosUUID(append(bios, sys...)); u != "4c4c4544-0042-3510-8052-b4c04f4d5232" {
		t.Error(u)
	}
	for _, bad := range [][]byte{nil, {1, 200, 0, 0}, {0, 4, 0, 0}, {0, 1, 0, 0, 0, 0}} {
		if u := smbiosUUID(bad); u != "" {
			t.Error(u)
		}
	}
}

func TestConfigInProgram(t *testing.T) {
	c := proto.WinAgentConfig{Server: "10.77.0.1", Fingerprint: strings.Repeat("ab", 32), EnrollKey: "k"}
	b, err := AppendConfig([]byte("MZprogram"), c)
	if err != nil {
		t.Fatal(err)
	}
	p, got, err := splitConfig(b)
	if err != nil || string(p) != "MZprogram" || *got != c {
		t.Error(string(p), got, err)
	}
	if _, got, err := splitConfig([]byte("MZprogram")); got != nil || err != nil {
		t.Error("found a configuration where there is none")
	}
	if _, _, err := splitConfig(append([]byte{0xff, 0xff, 0xff, 0xff}, trailerMark...)); err == nil {
		t.Error("a damaged program was accepted")
	}
}

func TestLines(t *testing.T) {
	s := bufio.NewScanner(strings.NewReader("a\r\n  10%\r  20%\rdone\nlast"))
	s.Split(splitLines)
	var l []string
	for s.Scan() {
		if x := cleanLine(s.Text()); x != "" {
			l = append(l, x)
		}
	}
	if got := strings.Join(l, "|"); got != "a|10%|20%|done|last" {
		t.Error(got)
	}
	s = bufio.NewScanner(iotest.OneByteReader(strings.NewReader("a\r\nb\r\n\r\nc")))
	s.Split(splitLines)
	l = nil
	for s.Scan() {
		l = append(l, s.Text())
	}
	if got := strings.Join(l, "|"); got != "a|b||c" {
		t.Error(got)
	}
	for _, x := range []string{"  ██████▒▒▒  1.2 MB / 3 MB", " - ", `\`} {
		if cleanLine(x) != "" {
			t.Errorf("%q was kept", x)
		}
	}
}

func TestUntilTime(t *testing.T) {
	now := time.Date(2027, 1, 5, 22, 30, 0, 0, time.UTC)
	for at, want := range map[string]time.Duration{"23:00": 30 * time.Minute, "03:00": 4*time.Hour + 30*time.Minute, "22:30": 24 * time.Hour} {
		if d, err := untilTime(now, at); err != nil || d != want {
			t.Error(at, d, err)
		}
	}
	if _, err := untilTime(now, "25:00"); err == nil {
		t.Error("a wrong time was accepted")
	}
}

func TestUpdateCriteria(t *testing.T) {
	if c := updateCriteria(proto.WinUpdateOptions{}); strings.Contains(c, "Driver") || strings.Contains(c, " or ") {
		t.Error(c)
	}
	if c := updateCriteria(proto.WinUpdateOptions{OnlyDrivers: true, Optional: true}); strings.Contains(c, "Software") || !strings.Contains(c, "Driver") {
		t.Error(c)
	}
	c := updateCriteria(proto.WinUpdateOptions{Optional: true, Drivers: true})
	if strings.Count(c, " or ") != 2 || strings.Count(c, "IsInstalled=0") != 3 || strings.Count(c, "(") != 3 {
		t.Error(c)
	}
}

// fake is a PC where each call of a program is answered by do.
type fake struct {
	dir     string
	users   []string
	apps    map[string]bool
	power   []string
	version int
	env     []string
	do      func(ctx context.Context, line func(string), name string, args []string) int
}

func (f *fake) hello() proto.WinHello { return proto.WinHello{} }
func (f *fake) status() proto.WinStatus {
	return proto.WinStatus{Users: f.users}
}
func (f *fake) run(ctx context.Context, env []string, line func(string), name string, args ...string) (int, error) {
	f.env = env
	return f.do(ctx, line, name, args), nil
}
func (f *fake) runLine(ctx context.Context, line func(string), name, args string) (int, error) {
	return f.do(ctx, line, name, []string{args}), nil
}
func (f *fake) build() int                     { return f.version }
func (f *fake) wingetPath() (string, []string) { return "winget.exe", []string{"libs"} }
func (f *fake) userApps() map[string]bool {
	out := map[string]bool{}
	for k := range f.apps {
		out[k] = true
	}
	return out
}
func (f *fake) tempDir() string { return f.dir }

type powerFake struct{ *fake }

func (f powerFake) files() (io.ReadWriteCloser, error) { return nil, errors.New("no files") }

func (f powerFake) power(_ context.Context, restart bool, d time.Duration, _ string) error {
	if !restart {
		return errors.New("turned off")
	}
	f.fake.power = append(f.fake.power, d.String())
	return nil
}

func wait(t *testing.T, r *jobRunner) proto.WinJobStatus {
	t.Helper()
	for range 500 {
		if s := r.status(); s != nil && !s.Running() {
			return *s
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the job does not end")
	return proto.WinJobStatus{}
}

func has(args []string, x string) bool { return strings.Contains(strings.Join(args, " "), x) }

func TestSoftware(t *testing.T) {
	f := &fake{dir: t.TempDir(), apps: map[string]bool{}}
	var removed bool
	f.do = func(_ context.Context, line func(string), name string, a []string) int {
		line("output of " + a[2])
		code := func(c uint32) int { return int(c) }
		switch {
		case has(a, "uninstall"):
			removed = has(a, "For.User")
		case has(a, "Whole.PC"):
			if !has(a, "--scope machine") || !has(a, "--silent") || !has(a, "--accept-package-agreements") {
				t.Error("wrong call:", a)
			}
		case has(a, "Does.NotSay") || has(a, "For.User"):
			if has(a, "--scope machine") {
				return code(wgNoInstaller)
			}
			if has(a, "For.User") {
				f.apps["For.User_x"] = true
			}
		case has(a, "Is.There"):
			return code(wgUpToDate)
		case has(a, "Not.There"):
			return code(wgNotFound)
		}
		return 0
	}
	r := newJobRunner(f.dir, powerFake{f})
	j := proto.WinJob{ID: "1", Kind: proto.WinSoftware}
	for _, id := range []string{"Whole.PC", "Does.NotSay", "For.User", "Is.There", "Not.There"} {
		j.Packages = append(j.Packages, proto.WinPackage{ID: id, Name: id})
	}
	if err := r.start(j); err != nil {
		t.Fatal(err)
	}
	s := wait(t, r)
	want := []struct{ state, detail string }{{"passed", "Installed"}, {"passed", "Installed"}, {"failed", onlyForUser}, {"passed", "Already installed"}, {"failed", "winget knows no package with this ID"}}
	for i, w := range want {
		if x := s.Items[i]; x.State != w.state || x.Detail != w.detail || x.Output == "" {
			t.Errorf("%+v", x)
		}
	}
	if s.State != proto.JobFailed || s.Error != "2 of 5 packages were not installed" || !removed {
		t.Errorf("%+v removed=%v", s, removed)
	}
}

func TestJobsSurviveRestart(t *testing.T) {
	f := &fake{dir: t.TempDir()}
	stuck := make(chan struct{})
	f.do = func(ctx context.Context, _ func(string), _ string, a []string) int {
		if has(a, "B.B") {
			close(stuck)
			<-ctx.Done()
		}
		return 0
	}
	r := newJobRunner(f.dir, powerFake{f})
	ctx, stop := context.WithCancel(context.Background())
	r.resume(ctx)
	job := proto.WinJob{ID: "1", Kind: proto.WinSoftware, Packages: []proto.WinPackage{{ID: "A.A"}, {ID: "B.B"}, {ID: "C.C"}}}
	if err := r.start(job); err != nil {
		t.Fatal(err)
	}
	<-stuck
	stop() // as when Windows restarts
	time.Sleep(50 * time.Millisecond)

	var ran []string
	f.do = func(_ context.Context, _ func(string), _ string, a []string) int { ran = append(ran, a[2]); return 0 }
	r = newJobRunner(f.dir, powerFake{f})
	r.resume(context.Background())
	s := wait(t, r)
	if s.Items[0].State != "passed" || s.Items[1].State != "failed" || s.Items[2].State != "passed" || strings.Join(ran, " ") != "C.C" {
		t.Errorf("%+v ran %v", s, ran)
	}
	if err := r.start(job); err != nil || r.status().State != proto.JobFailed {
		t.Error("the same job ran twice")
	}
	// A command may have done half of its work, so it is not repeated.
	os.WriteFile(r.file(), []byte(`{"job":{"id":"2","kind":"command","script":"x"},"status":{"id":"2","kind":"command","state":"running"}}`), 0o600)
	r = newJobRunner(f.dir, powerFake{f})
	r.resume(context.Background())
	if s := r.status(); s.State != proto.JobFailed || s.Error == "" {
		t.Errorf("%+v", s)
	}
}

func TestCommand(t *testing.T) {
	f := &fake{dir: t.TempDir()}
	f.do = func(ctx context.Context, line func(string), name string, a []string) int {
		if name != "powershell.exe" {
			t.Error(name)
		}
		line("hello")
		return 3
	}
	r := newJobRunner(f.dir, powerFake{f})
	r.start(proto.WinJob{ID: "1", Kind: proto.WinCommand, Script: "exit 3", Minutes: 1})
	if s := wait(t, r); s.State != proto.JobFailed || *s.ExitCode != 3 || s.Output != "hello\n" {
		t.Errorf("%+v", s)
	}
	f.do = func(ctx context.Context, _ func(string), _ string, _ []string) int { <-ctx.Done(); return 1 }
	r.start(proto.WinJob{ID: "2", Kind: proto.WinCommand, Script: "x", Minutes: 1})
	if err := r.start(proto.WinJob{ID: "3", Kind: proto.WinCommand}); err == nil {
		t.Error("two jobs at once")
	}
	if err := r.cancel("2"); err != nil {
		t.Fatal(err)
	}
	if s := wait(t, r); s.State != proto.JobCanceled {
		t.Errorf("%+v", s)
	}
}

func TestUpdates(t *testing.T) {
	f := &fake{dir: t.TempDir()}
	f.do = func(_ context.Context, line func(string), _ string, _ []string) int {
		for _, l := range []string{`@@{"event":"found","id":"a","title":"KB1","bytes":5}`, `@@{"event":"found","id":"b","title":"KB2"}`,
			`@@{"event":"state","id":"a","state":"running","step":"Downloading"}`, `@@{"event":"state","id":"a","state":"passed","detail":"Installed"}`,
			`@@{"event":"state","id":"b","state":"failed","code":-2145107924}`, `@@{"event":"restart","restart":true}`} {
			line(l)
		}
		return 0
	}
	run := func(id, restart string, users ...string) proto.WinJobStatus {
		f.users, f.power = users, nil
		r := newJobRunner(f.dir, powerFake{f})
		if err := r.start(proto.WinJob{ID: id, Kind: proto.WinUpdates, Updates: &proto.WinUpdateOptions{Restart: restart, At: "03:00"}}); err != nil {
			t.Fatal(err)
		}
		return wait(t, r)
	}
	s := run("1", proto.RestartAuto)
	if len(s.Items) != 2 || s.Items[0].State != "passed" || !strings.Contains(s.Items[1].Detail, "internet") || s.Error != "1 of 2 updates were not installed" {
		t.Errorf("%+v", s)
	}
	if s.Restart != proto.RestartStarted || len(f.power) != 1 {
		t.Error("nobody is signed in, so it should restart:", s.Restart, f.power)
	}
	if s := run("2", proto.RestartAuto, "Rich"); s.Restart != proto.RestartNeeded || len(f.power) != 0 {
		t.Error("it must not restart while somebody is signed in:", s.Restart, f.power)
	}
	if s := run("3", proto.RestartAlways, "Rich"); s.Restart != proto.RestartStarted || len(f.power) != 1 {
		t.Error(s.Restart, f.power)
	}
	if s := run("4", proto.RestartWait); s.Restart != proto.RestartNeeded || len(f.power) != 0 {
		t.Error(s.Restart, f.power)
	}
	if s := run("5", proto.RestartAt); s.Restart != proto.RestartScheduled || len(f.power) != 1 {
		t.Error(s.Restart, f.power)
	}
}

func TestPackagesFromFiles(t *testing.T) {
	retryWait = time.Millisecond
	f := &fake{dir: t.TempDir(), version: 26200}
	pc := powerFake{f}
	r := newJobRunner(t.TempDir(), pc)
	files := map[string]string{"up/a.msu": "first", "up/b.msu": "second", "x/setup.exe": "program", "x/options.ini": "i", "x/y.msi": "m"}
	opens := 0
	r.open = func(_ context.Context, w proto.WinFile, from int64) (io.ReadCloser, int64, error) {
		b, ok := files[w.Path]
		if !ok {
			return nil, 0, errRefused("there is no such file")
		}
		if opens++; opens%2 == 1 { // every other connection breaks
			return io.NopCloser(io.MultiReader(strings.NewReader(b[from:from+1]), iotest.ErrReader(errors.New("reset")))), int64(len(b)), nil
		}
		return io.NopCloser(strings.NewReader(b[from:])), int64(len(b)), nil
	}
	var calls []string
	code, list := map[string]int{}, 0
	f.do = func(_ context.Context, line func(string), name string, args []string) int {
		all := filepath.Base(name) + " " + strings.Join(args, " ")
		if has(args, "/Get-Packages") {
			list++
			line("list")
			if code["same"] == 0 {
				line(strconv.Itoa(list))
			}
			return 0
		}
		for p, b := range files {
			if i := strings.Index(all, filepath.Base(p)); i >= 0 && strings.Contains(all, "job-") {
				dir := strings.Trim(all[strings.Index(all, f.dir):i], `"`)
				if got, err := os.ReadFile(dir + filepath.Base(p)); err != nil || string(got) != b {
					t.Errorf("%s: %q %v", p, got, err)
				}
				if p == "x/setup.exe" {
					if _, err := os.Stat(dir + "options.ini"); err != nil {
						t.Error(err)
					}
				}
				all = strings.ReplaceAll(all, dir, "")
				calls = append(calls, all)
				return code[filepath.Base(p)]
			}
		}
		calls = append(calls, all)
		return 0
	}
	n := 0
	do := func(p ...proto.WinPackage) proto.WinJobStatus {
		t.Helper()
		n++
		calls = nil
		if err := r.start(proto.WinJob{ID: strconv.Itoa(n), Kind: proto.WinSoftware, Packages: p, Restart: proto.RestartAuto}); err != nil {
			t.Fatal(err)
		}
		return wait(t, r)
	}
	up := proto.WinPackage{ID: "f1", Name: "KB", Files: []proto.WinFile{{Path: "up/a.msu"}, {Path: "up/b.msu"}}}
	s := do(up)
	if s.State != "passed" || s.Items[0].Detail != "Installed" || s.Restart != "" || len(calls) != 2 || !strings.HasSuffix(calls[0], "a.msu") || !strings.HasPrefix(calls[1], "dism.exe /Online") {
		t.Errorf("%+v %q", s, calls)
	}
	code["same"] = 1
	if s = do(up); !strings.HasPrefix(s.Items[0].Detail, "Nothing to install") {
		t.Errorf("%+v", s)
	}
	// An earlier update that does not fit any more is no problem, the last one is.
	code["a.msu"], code["b.msu"] = 0x800F081E, 3010
	if s = do(up); s.State != "passed" || s.Restart != proto.RestartStarted || len(f.power) != 1 {
		t.Errorf("%+v %v", s, f.power)
	}
	f.users = []string{"Rich"}
	if s = do(up); s.Restart != proto.RestartNeeded || len(f.power) != 1 {
		t.Errorf("%+v %v", s, f.power)
	}
	code["b.msu"] = 0x800F081E
	if s = do(up); s.State != "failed" || s.Items[0].Detail != errNotFitting.Error() {
		t.Errorf("%+v", s)
	}
	f.version = 19045
	code["a.msu"], code["b.msu"] = updateInstalled, updateInstalled
	if s = do(up); s.State != "passed" || !strings.HasPrefix(calls[0], "wusa.exe a.msu /quiet") || !strings.HasPrefix(s.Items[0].Detail, "Nothing") {
		t.Errorf("%+v %q", s, calls)
	}
	s = do(proto.WinPackage{ID: "f2", Name: "S", Files: []proto.WinFile{{Path: "x/setup.exe"}, {Path: "x/options.ini"}}, Args: `/S /D=C:\A b`}, proto.WinPackage{ID: "f3", Name: "M", Files: []proto.WinFile{{Path: "x/y.msi"}}, Args: "A=1"},
		proto.WinPackage{ID: "f4", Name: "Gone", Files: []proto.WinFile{{Path: "gone.exe"}}})
	if calls[0] != `setup.exe /S /D=C:\A b` || calls[1] != `msiexec.exe /i "y.msi" /qn /norestart ALLUSERS=1 A=1` || s.State != "failed" || s.Items[1].State != "passed" || !strings.Contains(s.Items[2].Detail, "no such file") {
		t.Errorf("%+v %q", s, calls)
	}
	if l, _ := filepath.Glob(f.dir + "/job-*"); len(l) != 0 {
		t.Error("left behind", l)
	}
}

func TestSettingsBecomeItems(t *testing.T) {
	f := &fake{dir: t.TempDir()}
	r := newJobRunner(t.TempDir(), powerFake{f})
	f.do = func(_ context.Context, line func(string), _ string, _ []string) int {
		for _, l := range []string{"Windows 11 Pro", "[changed] Guest account | Was on, is off", "[ok] Firewall", "[differs] A | Is 0, not 1", "[skipped] B | needs a TPM", "[failed] C | no"} {
			line(l)
		}
		return 0
	}
	r.start(proto.WinJob{ID: "1", Kind: proto.WinCommand, Script: "x", Settings: true})
	s := wait(t, r)
	got := ""
	for _, x := range s.Items {
		got += x.Name + "=" + x.State + ":" + x.Detail + ";"
	}
	if got != "Guest account=passed:Was on, is off;Firewall=passed:;A=differs:Is 0, not 1;B=skipped:needs a TPM;C=failed:no;" || s.State != "failed" || !strings.Contains(s.Error, "1 of 5") || s.Output != "Windows 11 Pro\n" {
		t.Errorf("%q %+v", got, s)
	}
}

func TestUpdateNames(t *testing.T) {
	for name, fits := range map[string]bool{"windows11.0-kb5143579-x64_16114f.msu": true, "windows11.0-kb5126052-arm64-ndp481_5678.msu": false, "windows10.0-kb5031539-x64_de23.msu": false, "Windows11.0-KB1-x86.msu": false, "update.cab": true, "kb5143579.msu": true} {
		if nameFits(name, "amd64", 26200) != fits {
			t.Error(name)
		}
	}
	if !nameFits("windows10.0-kb5031539-x64.msu", "amd64", 19045) || nameFits("windows11.0-kb5031539-x64.msu", "amd64", 19045) {
		t.Error("Windows 10")
	}
}

func (f *fake) screen(context.Context, int) (*proto.ScreenPicture, error) {
	return &proto.ScreenPicture{Note: "no screen"}, nil
}

func (f *fake) record(context.Context) (proto.Windows, []string, error) {
	return proto.Windows{Product: "Windows 11 Pro"}, nil, nil
}

func (f *fake) noFastStartup() error                     { return nil }
func (f *fake) resolution(context.Context, string) error { return nil }
