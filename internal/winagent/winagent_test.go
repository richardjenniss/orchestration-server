package winagent

import (
	"bufio"
	"context"
	"errors"
	"os"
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
	c := updateCriteria(proto.WinUpdateOptions{Optional: true, Drivers: true})
	if strings.Count(c, " or ") != 2 || strings.Count(c, "IsInstalled=0") != 3 || strings.Count(c, "(") != 3 {
		t.Error(c)
	}
}

// fake is a PC where each call of a program is answered by do.
type fake struct {
	dir   string
	users []string
	apps  map[string]bool
	power []string
	do    func(ctx context.Context, line func(string), name string, args []string) int
}

func (f *fake) hello() proto.WinHello { return proto.WinHello{} }
func (f *fake) status() proto.WinStatus {
	return proto.WinStatus{Users: f.users}
}
func (f *fake) run(ctx context.Context, _ []string, line func(string), name string, args ...string) (int, error) {
	return f.do(ctx, line, name, args), nil
}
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

func (f powerFake) power(restart bool, d time.Duration, _ string) error {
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
