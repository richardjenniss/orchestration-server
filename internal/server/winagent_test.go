package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/unattend"
)

// fakePC is the Windows agent's side of the connection.
type fakePC struct {
	t   *testing.T
	ws  *websocket.Conn
	wel proto.WinWelcome
}

func connectPC(t *testing.T, s *Server, url, token string, h proto.WinHello) *fakePC {
	t.Helper()
	ctx := t.Context()
	ws, _, err := websocket.Dial(ctx, strings.Replace(url, "http", "ws", 1)+"/winagent", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ws.CloseNow()
		until(t, "still connected", func() bool { return s.win.pc(100) == nil })
		time.Sleep(20 * time.Millisecond) // a job may still be on its way
	})
	ws.SetReadLimit(16 << 20) // as the agent
	p := &fakePC{t: t, ws: ws}
	b, _ := json.Marshal(h)
	wsjson.Write(ctx, ws, proto.Message{Type: proto.MsgHello, Data: b})
	var m proto.Message
	if err := wsjson.Read(ctx, ws, &m); err != nil {
		t.Fatal(err)
	}
	if m.Err != "" {
		p.ws = nil
		return p
	}
	json.Unmarshal(m.Data, &p.wel)
	return p
}

func (p *fakePC) status(st proto.WinStatus) {
	b, _ := json.Marshal(st)
	wsjson.Write(p.t.Context(), p.ws, proto.Message{Type: proto.MsgStatus, Data: b})
}

// command waits for the next command and accepts it.
func (p *fakePC) command(v any) string {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(p.t.Context(), 5*time.Second)
	defer cancel()
	var m proto.Message
	if err := wsjson.Read(ctx, p.ws, &m); err != nil {
		p.t.Fatal("no command came: ", err)
	}
	json.Unmarshal(m.Data, v)
	wsjson.Write(ctx, p.ws, proto.Message{Type: proto.MsgResult, ID: m.ID})
	return m.Name
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 300 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(what)
}

const officeList = `{"packages":[{"id":"7zip.7zip","name":""},{"id":"Notepad++.Notepad++","name":"Notepad++"}],"lists":[{"id":"","name":"Office PC","packages":["7zip.7zip","Notepad++.Notepad++"]}],"commands":[{"id":"","name":"Hi","script":"'hi'"}]}`

func TestWindowsAgentEnrolls(t *testing.T) {
	s, ts := testServer(t)
	key := s.store.Get().WinKey
	h := proto.WinHello{Hostname: "PC1", UUID: strings.ToUpper(uuidA), MACs: []string{strings.ToUpper(macA)}, OS: "Windows 11"}
	if p := connectPC(t, s, ts.URL, "", h); p.ws != nil {
		t.Fatal("a PC without the key was let in")
	}
	h.EnrollKey = key
	p := connectPC(t, s, ts.URL, key, h)
	if p.wel.ClientID != 100 || !tokenRE.MatchString(p.wel.Token) {
		t.Fatalf("%+v", p.wel)
	}
	// The same machine, now from its iPXE drive, is the same client.
	r := registration{}
	s.store.Update(func(st *State) error {
		var err error
		r, err = register(st, hello(uuidA, proto.ModeHypervisor, macA, macA2), st.client(100).Token, "10.77.0.100", time.Now())
		return err
	})
	if c := s.store.Get().client(100); r.id != 100 || r.created || c.Windows.Hostname != "PC1" || c.first().Config.UUID == "" || len(c.first().Config.NICs) != 1 {
		t.Errorf("%+v %+v", r, c)
	}
	// So is a Windows that was installed by hand in its VM.
	in := h
	in.UUID, in.MACs, in.Hostname = strings.ToUpper(s.store.Get().client(100).first().Config.UUID), []string{s.store.Get().client(100).first().Config.NICs[0].MAC}, "PC1"
	if q := connectPC(t, s, ts.URL, key, in); q.wel.ClientID != 100 {
		t.Errorf("%+v", q.wel)
	}
	h.EnrollKey = ""
	if q := connectPC(t, s, ts.URL, p.wel.Token, h); q.wel.ClientID != 100 || q.wel.Token != "" {
		t.Errorf("%+v", q.wel)
	}
	if v := do(t, s.localOnly(s.api()), "GET", "/api/state", "").Body.String(); strings.Contains(v, p.wel.Token) || strings.Contains(v, key) || !strings.Contains(v, `"PC1"`) {
		t.Error("the state is wrong or shows a key")
	}
	b, _ := json.Marshal(s.store.Get())
	if in, err := decodeState(b); err != nil || checkBackup(in) != nil {
		t.Error("a backup can't be restored:", err, checkBackup(in))
	}
}

func TestWindowsJobs(t *testing.T) {
	s, ts := testServer(t)
	api, key := s.localOnly(s.api()), s.store.Get().WinKey
	if w := do(t, api, "PUT", "/api/windows/software", officeList); w.Code != 200 {
		t.Fatal(w.Body)
	}
	for _, bad := range []string{`{"packages":[{"id":"--help","name":""}]}`, `{"packages":[{"id":"a b.c","name":""}]}`, `{"packages":[{"id":"A.B","name":"","version":"-x"}]}`,
		`{"packages":[{"id":"A.B","name":""},{"id":"a.b","name":""}]}`, `{"packages":[],"lists":[{"id":"","name":"x","packages":["A.B"]}]}`} {
		if w := do(t, api, "PUT", "/api/windows/software", bad); w.Code != 400 {
			t.Error("accepted: ", bad)
		}
	}
	list := s.store.Get().Software.Lists[0].ID
	p := connectPC(t, s, ts.URL, key, proto.WinHello{EnrollKey: key, MACs: []string{macA}, UUID: uuidA})
	post := func(body string) int { return do(t, api, "POST", "/api/windows/jobs", body).Code }
	for _, bad := range []string{`{"clients":[],"kind":"software","list":"` + list + `"}`, `{"clients":[100],"kind":"software","packages":["No.Such"]}`, `{"clients":[7],"kind":"command","script":"x"}`,
		`{"clients":[100],"kind":"updates","updates":{"restart":"at","at":"3 am"}}`, `{"clients":[100],"kind":"command","script":" "}`} {
		if post(bad) != 400 {
			t.Error("accepted: ", bad)
		}
	}
	if post(`{"clients":[100,100],"kind":"software","list":"`+list+`"}`) != 200 || post(`{"clients":[100],"kind":"updates","updates":{"restart":"auto","optional":true}}`) != 200 {
		t.Fatal("jobs refused")
	}
	jobs := func() []*WinRecord { return s.store.Get().client(100).Windows.Jobs }
	p.status(proto.WinStatus{Setup: true, UptimeSec: 100})
	time.Sleep(50 * time.Millisecond)
	if len(jobs()) != 2 || jobs()[0].Status.State != "waiting" {
		t.Fatal("a job started while Windows sets itself up")
	}
	p.status(proto.WinStatus{UptimeSec: 100})
	var j proto.WinJob
	if n := p.command(&j); n != proto.CmdWinJob || len(j.Packages) != 2 || j.Packages[0].Name != "7zip.7zip" {
		t.Fatalf("%s %+v", n, j)
	}
	if err := s.windowsPower(t.Context(), pcOf(100), true, false); err == nil {
		t.Error("restarted in the middle of a job")
	}
	p.status(proto.WinStatus{UptimeSec: 100, Job: &proto.WinJobStatus{ID: j.ID, Kind: j.Kind, State: "running", Step: "Installing 7-Zip"}})
	until(t, "no live state", func() bool {
		v := s.winView(pcOf(100), s.store.Get().client(100).Windows)
		return v.Jobs[1].Step == "Installing 7-Zip"
	})
	done := &proto.WinJobStatus{ID: j.ID, Kind: j.Kind, State: "passed", Items: []proto.WinItem{{ID: "7zip.7zip", State: "passed", Output: "x"}}}
	p.status(proto.WinStatus{UptimeSec: 100, Job: done})
	var u proto.WinJob
	p.command(&u)
	if jobs()[0].Status.State != "passed" || u.Updates == nil || !u.Updates.Optional {
		t.Fatalf("%+v %+v", jobs()[0], u)
	}
	// The PC restarts by itself, so the search for more waits for that.
	done = &proto.WinJobStatus{ID: u.ID, Kind: u.Kind, State: "passed", Restart: proto.RestartStarted, Items: []proto.WinItem{{ID: "1", State: "passed"}}}
	p.status(proto.WinStatus{UptimeSec: 100, Job: done})
	until(t, "no second round", func() bool { return len(jobs()) == 3 && jobs()[2].AfterStart })
	p.status(proto.WinStatus{UptimeSec: 102, Job: done})
	time.Sleep(50 * time.Millisecond)
	if jobs()[2].Status.State != "waiting" {
		t.Fatal("did not wait for the restart")
	}
	p.status(proto.WinStatus{UptimeSec: 0, Job: done})
	p.command(&u)
	if u.ID != jobs()[2].Job.ID {
		t.Error("another job came")
	}
	// Canceling a job that waits needs no PC.
	post(`{"clients":[100],"kind":"command","script":"'x'"}`)
	c := jobs()[3]
	if w := do(t, api, "DELETE", "/api/clients/100/windows/jobs/"+c.Job.ID, ""); w.Code != 200 || jobs()[3].Status.State != "canceled" || c.Name != "Command: 'x'" {
		t.Error(w.Body, c.Name)
	}
	b, _ := json.Marshal(s.store.Get())
	if w := do(t, api, "POST", "/api/restore", string(b)); w.Code != 200 {
		t.Fatal(w.Body)
	}
	for _, r := range jobs() {
		if r.open() {
			t.Error("a job of an old backup would still run")
		}
	}
}

func TestLostHandoverIsRepeated(t *testing.T) {
	s, ts := testServer(t)
	key := s.store.Get().WinKey
	p := connectPC(t, s, ts.URL, key, proto.WinHello{EnrollKey: key, MACs: []string{macA}, UUID: uuidA})
	s.queueWindows(t.Context(), []sysID{pcOf(100)}, "x", proto.WinJob{Kind: proto.WinCommand, Script: "x"})
	id := s.store.Get().client(100).Windows.Jobs[0].Job.ID
	// The server stopped after it noted the start, and before the PC heard of it.
	s.updateWinJob(pcOf(100), id, func(_ *WinPC, r *WinRecord) error {
		r.Status.State, r.Started = "running", time.Now().Add(-time.Minute)
		return nil
	})
	p.status(proto.WinStatus{})
	p.status(proto.WinStatus{})
	var j proto.WinJob
	if p.command(&j); j.ID != id {
		t.Errorf("%+v", j)
	}
}

func TestWindowsInstallBringsAgentAndSoftware(t *testing.T) {
	s := windowsServer(t)
	s.cfg.WinAgent = t.TempDir() + "/orch-agent.exe"
	os.WriteFile(s.cfg.WinAgent, []byte("MZ"), 0o600)
	api := s.localOnly(s.api())
	do(t, api, "PUT", "/api/windows/software", officeList)
	a, list := s.store.Get().Answers[0].ID, s.store.Get().Software.Lists[0].ID
	s.store.Update(func(st *State) error { st.Answers[0].Options.Software = list; return nil })
	if w := do(t, api, "PUT", "/api/windows/software", `{"packages":[]}`); w.Code != 400 {
		t.Error("a package list in use was removed")
	}
	if w := do(t, api, "POST", "/api/clients/100/windows", `{"answer":"`+a+`","disk":"/dev/sda"}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	c := s.store.Get().client(100)
	if c.Deploy.Software != list || !c.Deploy.SignsIn || !tokenRE.MatchString(c.Windows.Token) || s.winView(pcOf(100), c.Windows) != nil {
		t.Fatalf("%+v", c.Deploy)
	}
	s.updateDeploy(100, c.Deploy.ID, func(_ *Client, d *Deploy) error { d.stage(DeployStarting); return nil })
	s.deployReady(100, c.Deploy.ID)
	c = s.store.Get().client(100)
	if c.Deploy.Stage != DeployFinishing || len(c.Windows.Jobs) != 1 || len(c.Windows.Jobs[0].Job.Packages) != 2 {
		t.Errorf("%+v %+v", c.Deploy, c.Windows)
	}
	s.deployReady(100, c.Deploy.ID)
	if len(s.store.Get().client(100).Windows.Jobs) != 1 {
		t.Error("the software is installed twice")
	}
	h := s.webHandler()
	for tok, code := range map[string]int{"": 403, c.Token: 200, c.Windows.Token: 200, s.store.Get().WinKey: 200, strings.Repeat("0", 32): 403} {
		if w := do(t, h, "GET", "/winagent/program", "", "Authorization", "Bearer "+tok); w.Code != code {
			t.Error(tok, w.Code)
		}
	}
	if w := do(t, s.plainHandler(), "GET", "/windows/agent/wrong/orch-agent.exe", ""); w.Code != 404 {
		t.Error("handed out without the key")
	}
	if w := do(t, api, "GET", "/api/windows/agent", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "Get-FileHash") {
		t.Error(w.Body)
	}
}

// fileList has an update, a program with an installer, and a list of both.
const fileList = `{"packages":[{"id":"","name":"KB1","files":[{"storage":"s00000001","path":"win/a.msu"},{"storage":"s00000001","path":"win/b.msu"}]},
	{"id":"f0000000a","name":"Seven","args":"/S","files":[{"storage":"s00000001","path":"win/seven.exe"}]},{"id":"f00000002","name":"KB2","files":[{"storage":"s00000001","path":"kb2.cab"}]}],
	"lists":[{"id":"","name":"All","packages":["f00000002","f0000000b"]}]}`

func TestFilePackages(t *testing.T) {
	s, dir := fileServer(t)
	api := s.localOnly(s.api())
	good := `{"packages":[{"id":"f0000000a","name":"KB1","files":[{"storage":"s00000001","path":"win/a.msu"},{"storage":"s00000001","path":"win/b.cab"}]}]}`
	for _, bad := range [][2]string{{"a.msu", "a.txt"}, {"win/a.msu", "../a.msu"}, {"b.cab", "b.msi"}, {"b.cab", "A.MSU"}, {`"files"`, `"args":"a\nb","files"`}} {
		if w := do(t, api, "PUT", "/api/windows/software", strings.Replace(good, bad[0], bad[1], 1)); w.Code != 400 {
			t.Errorf("%s was accepted: %d", bad[1], w.Code)
		}
	}
	if w := do(t, api, "PUT", "/api/windows/software", good); w.Code != 200 {
		t.Fatal(w.Body)
	}
	id := s.store.Get().Software.Packages[0].ID
	do(t, api, "PUT", filesURL+"?path=win/a.msu", "0123456789")
	do(t, api, "PUT", filesURL+"?path=win/c.msu", "secret")
	if w := do(t, api, "DELETE", filesURL+"?path=win/a.msu", ""); w.Code == 200 {
		t.Error("a file of a package was deleted")
	}

	web := httptest.NewServer(s.webHandler())
	defer web.Close()
	key := s.store.Get().WinKey
	p := connectPC(t, s, web.URL, key, proto.WinHello{EnrollKey: key, MACs: []string{macA}, UUID: uuidA})
	tok := s.store.Get().client(100).Windows.Token
	get := func(path string, hdr ...string) *httptest.ResponseRecorder {
		return do(t, s.webHandler(), "GET", "/winagent/files/s00000001/"+path, "", append([]string{"Authorization", "Bearer " + tok}, hdr...)...)
	}
	if w := get("win/a.msu"); w.Code != 403 {
		t.Error("a file without a job: ", w.Code)
	}
	if w := do(t, api, "POST", "/api/windows/jobs", `{"clients":[100],"kind":"software","packages":["`+id+`"]}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	p.status(proto.WinStatus{})
	var j proto.WinJob
	if p.command(&j); len(j.Packages) != 1 || len(j.Packages[0].Files) != 2 || j.Restart != proto.RestartAuto {
		t.Fatalf("%+v", j)
	}
	until(t, "the job does not run", func() bool { return get("win/a.msu").Code == 200 })
	if w := get("win/a.msu", "Range", "bytes=4-"); w.Code != 206 || w.Body.String() != "456789" {
		t.Error(w.Code, w.Body)
	}
	for path, code := range map[string]int{"win/c.msu": 403, "win/b.cab": 404, "..%2fdata%2fstate.json": 403} {
		if w := get(path); w.Code != code {
			t.Errorf("%s: %d", path, w.Code)
		}
	}
	tok = key
	if w := get("win/a.msu"); w.Code != 403 {
		t.Error("the key for new PCs opens files")
	}
	tok = s.store.Get().client(100).Windows.Token
	os.Remove(dir + "/win/a.msu")
	os.Symlink("/etc/passwd", dir+"/win/a.msu")
	if w := get("win/a.msu"); w.Code == 200 {
		t.Error("a link led out of the storage")
	}
}

func TestInstallOrder(t *testing.T) {
	s := windowsServer(t)
	api := s.localOnly(s.api())
	if w := do(t, api, "PUT", "/api/windows/software", strings.Replace(fileList, "f0000000b", "f0000000a", 1)); w.Code != 200 {
		t.Fatal(w.Body)
	}
	sw := s.store.Get().Software
	kb1 := sw.Packages[0].ID
	if err := s.store.Update(func(st *State) error {
		o := &st.Answers[0].Options
		o.Software, o.UpdateFiles = sw.Lists[0].ID, []string{kb1}
		o.Updates = unattend.Updates{Install: true, Drivers: true}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if w := do(t, api, "PUT", "/api/windows/software", `{"packages":[]}`); w.Code != 400 {
		t.Error("an update that an answer file uses was removed")
	}
	if w := do(t, api, "POST", "/api/clients/100/windows", `{"answer":"`+s.store.Get().Answers[0].ID+`","disk":"/dev/sda"}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	did := s.store.Get().client(100).Deploy.ID
	s.updateDeploy(100, did, func(_ *Client, d *Deploy) error { d.stage(DeployStarting); return nil })
	s.deployReady(100, did)
	jobs := func() []*WinRecord { return s.store.Get().client(100).Windows.Jobs }
	l := jobs()
	if len(l) != 3 || len(l[0].Job.Packages) != 2 || l[0].Job.Packages[0].ID != kb1 || l[1].Job.Updates == nil || !l[1].Job.Updates.Drivers || l[1].Job.Updates.Optional ||
		len(l[2].Job.Packages) != 1 || l[2].Job.Packages[0].Name != "Seven" {
		t.Fatalf("%+v", l)
	}
	// Each round of Windows Update comes before the software. A failure is
	// noted, and the rest still comes.
	end := func(r *WinRecord, st proto.WinJobStatus) {
		st.ID, st.Kind = r.Job.ID, r.Job.Kind
		s.updateWinJob(pcOf(100), r.Job.ID, func(_ *WinPC, r *WinRecord) error { r.Status.State, r.Started = "running", time.Now(); return nil })
		s.trackWinJob(pcOf(100), nil, &st)
	}
	end(l[0], proto.WinJobStatus{State: "failed", Error: "1 package failed", Items: []proto.WinItem{{ID: "x", Name: "KB1", State: "failed", Detail: "does not fit"}}})
	end(l[1], proto.WinJobStatus{State: "passed", Restart: proto.RestartStarted, Items: []proto.WinItem{{ID: "1", State: "passed"}}})
	if l = jobs(); len(l) != 4 || l[2].Job.Updates == nil || !l[2].AfterStart || l[3].Job.Packages == nil {
		t.Fatalf("%+v", l)
	}
	end(l[2], proto.WinJobStatus{State: "passed"})
	d := s.store.Get().client(100).Deploy
	if l = jobs(); len(l) != 4 || d.Stage != DeployFinishing || len(d.Notes) != 1 || !strings.Contains(d.Notes[0], "does not fit") {
		t.Fatalf("%d %+v", len(l), d)
	}
	end(l[3], proto.WinJobStatus{State: "passed"})
	s.settleDeploy(100)
	if d := s.store.Get().client(100).Deploy; d.Stage != DeployReady {
		t.Errorf("%+v", d)
	}
}

func TestBuiltinCommands(t *testing.T) {
	s, ts := testServer(t)
	api := s.localOnly(s.api())
	key := s.store.Get().WinKey
	p := connectPC(t, s, ts.URL, key, proto.WinHello{EnrollKey: key, MACs: []string{macA}, UUID: uuidA})
	if w := do(t, api, "POST", "/api/windows/jobs", `{"clients":[100],"kind":"command","builtin":"nothing"}`); w.Code != 400 {
		t.Error("an unknown command was accepted")
	}
	if w := do(t, api, "POST", "/api/windows/jobs", `{"clients":[100],"kind":"command","builtin":"harden","check":true}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if r := s.store.Get().client(100).Windows.Jobs[0]; r.Name != "Check: Harden Windows" || r.Job.Script != "" {
		t.Errorf("%+v", r)
	}
	p.status(proto.WinStatus{})
	var j proto.WinJob
	if p.command(&j); !j.Settings || !strings.HasPrefix(j.Script, "$Mode = 'check'\n$Set = 'main'\n") {
		t.Errorf("%.200s", j.Script)
	}
	if b := do(t, api, "GET", "/api/windows/builtin/harden", "").Body.String(); !strings.Contains(b, "EnableGuestAccount") {
		t.Errorf("%.200s", b)
	}
}

// The lists are read by a script on the PC, so mistakes would show up late.
func TestHardeningLists(t *testing.T) {
	kinds := map[string]int{"reg": 6, "reg?service": 6, "reg?msaccount": 6, "sec": 4, "right": 4, "deny": 4, "audit": 4, "svc": 3, "skip": 3}
	where := map[string]string{}
	for _, set := range []string{"main", "signin"} {
		b, _ := hardenFiles.ReadFile("data/harden-" + set + ".txt")
		for l := range strings.Lines(string(b)) {
			l = strings.TrimSuffix(l, "\n")
			if strings.HasPrefix(l, "#") {
				continue
			}
			f := strings.Split(l, "|")
			if kinds[f[0]] == 0 || len(f) < kinds[f[0]] && f[len(f)-1] != "M" || f[1] == "" || strings.Contains(l, "'@") {
				t.Errorf("%s: %q", set, l)
				continue
			}
			key := strings.ToLower(f[2])
			if strings.HasPrefix(f[0], "reg") {
				key += "|" + strings.ToLower(f[3])
			}
			if where[key] != "" && f[0] != "skip" {
				t.Errorf("%q is there twice", key)
			}
			where[key] = set
		}
	}
	for _, x := range []string{"minimumpasswordlength", "lockoutbadcount"} {
		if where[x] != "signin" {
			t.Errorf("%s belongs to the sign-in rules", x)
		}
	}
	for x := range where {
		for _, bad := range []string{`microsoft\fve`, `deviceguard`, `appinstaller|enableappinstaller`, `winhttpautoproxysvc`} {
			if strings.Contains(x, bad) {
				t.Errorf("%s must stay out", x)
			}
		}
	}
}
