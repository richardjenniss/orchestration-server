package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func fakeDefinitions(s *Server) {
	os.MkdirAll(s.clamDir(), 0o755)
	for _, n := range []string{"main.cvd", "daily.cvd"} {
		os.WriteFile(filepath.Join(s.clamDir(), n), []byte("ClamAV-VDB:16 Dec 2026 04-23 -0500:27850:2070000:90:aa:bb:cc:1\n"), 0o644)
	}
	s.clam.tried = time.Now()
}

func TestScan(t *testing.T) {
	s, url, _, _ := schedServer(t)
	pc := connectClient(t, s, url, false, false)
	pc.command(&struct{}{}) // starts its VM
	pc.report(proto.JobStatus{})
	h := s.localOnly(s.api())
	s.clam.tried = time.Now()
	run := func(path, body string) *Run {
		t.Helper()
		w := do(t, h, "POST", path, body)
		var in struct{ ID string }
		if json.Unmarshal(w.Body.Bytes(), &in); w.Code != 200 {
			t.Fatal(w.Body)
		}
		return s.store.Get().run(in.ID)
	}
	scan := `{"engine":"clamav","targets":{"clients":[100]},"signedHours":1}`
	// Without definitions there is no scan.
	r := run("/api/scan", scan)
	until(t, "not ended", func() bool { r = s.store.Get().run(r.ID); return r.State != proto.JobRunning })
	if r.State != proto.JobFailed || r.Items[0].Error == "" {
		t.Errorf("%+v", r.Items[0])
	}
	fakeDefinitions(s)
	if w := do(t, h, "PUT", "/api/virus", `{"action":"quarantine"}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	pc.report(proto.JobStatus{})
	bad := proto.Finding{Volume: "/dev/x", VolumeName: "sda2", Path: "Users/a.exe", Virus: "Eicar", SHA256: "aa", State: proto.FoundOpen, Detail: "why"}
	once := func(want int) {
		t.Helper()
		r = run("/api/scan", scan)
		var in proto.StartScan
		if n := pc.command(&in); n != proto.CmdScan || in.Action != proto.ScanQuarantine {
			t.Fatalf("%s %+v", n, in)
		}
		if got := len(in.Allow); got != want {
			t.Errorf("%d allowed files", got)
		}
		until(t, "not started", func() bool { x := s.store.Get().client(100).Scan; return x != nil && x.ID == in.ID })
		pc.report(proto.JobStatus{ID: in.ID, Kind: proto.JobScan, State: proto.JobPassed, Scan: &proto.ScanResult{Files: 5, Findings: []proto.Finding{bad}}})
		until(t, "not ended", func() bool { r = s.store.Get().run(r.ID); return r.State == proto.JobPassed })
	}
	once(0)
	once(0)
	l := s.store.Get().Findings
	if len(l) != 1 || l[0].Client != 100 || len(r.Items[0].Found) != 1 {
		t.Fatalf("%+v", l)
	}
	if x := s.store.Get().scanReport(r); !strings.Contains(x, "Users/a.exe") || !strings.Contains(x, "why") {
		t.Error(x)
	}
	if w := do(t, h, "POST", "/api/findings", `{"ids":["`+l[0].ID+`"],"action":"restore"}`); w.Code == 200 {
		t.Error("restored a file that is not in quarantine")
	}
	r = run("/api/findings", `{"ids":["`+l[0].ID+`"],"action":"quarantine"}`)
	var m proto.Message
	if err := wsjson.Read(t.Context(), pc.ws, &m); err != nil || m.Name != proto.CmdScanAct {
		t.Fatal(err, m.Name)
	}
	var in proto.ScanAct
	json.Unmarshal(m.Data, &in)
	in.Finding.State, in.Finding.Quarantine, in.Finding.Detail = proto.FoundQuarantined, "Q", ""
	b, _ := json.Marshal(in.Finding)
	wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgResult, ID: m.ID, Data: b})
	until(t, "not ended", func() bool { r = s.store.Get().run(r.ID); return r.State == proto.JobPassed })
	if f := s.store.Get().Findings[0]; f.State != proto.FoundQuarantined || f.Quarantine != "Q" {
		t.Errorf("%+v", f)
	}
	// The same file came back: a new finding. Once the administrator trusts it, no more.
	once(0)
	f := s.store.Get().Findings[1]
	if w := do(t, h, "POST", "/api/findings", `{"ids":["`+f.ID+`"],"action":"dismiss"}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	once(1)
	if len(s.store.Get().Findings) != 2 || len(r.Items[0].Found) != 0 {
		t.Error("a trusted file was reported")
	}
}

func TestDefinitions(t *testing.T) {
	s, _ := testServer(t)
	s.store.Update(func(st *State) error { reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), ""); return nil })
	token := "Bearer " + s.store.Get().client(100).Token
	web, h := s.webHandler(), s.localOnly(s.api())
	if w := do(t, web, "GET", "/agent/clamav", "", "Authorization", token); w.Code != http.StatusNotFound {
		t.Error(w.Code)
	}
	if w := do(t, h, "PUT", "/api/clamav/main.cvd", "no"); w.Code == 200 {
		t.Error("accepted anything")
	}
	if w := do(t, h, "PUT", "/api/clamav/other.cvd", "no"); w.Code == 200 {
		t.Error("accepted another name")
	}
	for _, n := range []string{"main", "daily"} {
		if w := do(t, h, "PUT", "/api/clamav/"+n+".cvd", "ClamAV-VDB:16 Dec 2026 04-23 -0500:27850:2070000:90:aa:bb:cc:1\n"); w.Code != 200 {
			t.Fatal(w.Body)
		}
	}
	if w := do(t, web, "GET", "/agent/clamav", "", "Authorization", token); w.Body.String() != "[\"main.cvd\",\"daily.cvd\"]\n" {
		t.Error(w.Body)
	}
	if w := do(t, web, "GET", "/agent/clamav/daily.cvd", ""); w.Code != http.StatusForbidden {
		t.Error("no key was needed")
	}
	if v := s.definitionsView(); v.Missing || v.Date.Format("2006-01-02") != "2026-12-16" {
		t.Errorf("%+v", v)
	}
	if err := freshclamError([]byte("ERROR: Can't query current.cvd.clamav.net"), errors.New("x")); !strings.Contains(err.Error(), "internet") {
		t.Error(err)
	}
}

func TestDefender(t *testing.T) {
	l, note := defenderFindings("[orch-note] older ones\r\nx\r\n" +
		`[orch-threat] {"name":"Virus:DOS/EICAR_Test_File","id":"2147519003","status":3,"resource":"file:_C:\\Users\\Ann\\eicar.com"}` + "\n" +
		`[orch-threat] {"name":"","id":"7","status":102,"resource":"regkey:_HKLM\\x"}` + "\n" + `[orch-threat] {"id":"8","status":5,"resource":"x"}`)
	if note != "older ones" || len(l) != 2 || l[0].Path != "Users/Ann/eicar.com" || l[0].VolumeName != "C:" || l[0].State != proto.FoundQuarantined || l[1].State != proto.FoundOpen || l[1].Virus != "Threat 7" {
		t.Errorf("%s %+v", note, l)
	}
	if !strings.Contains(builtinScript("defender-full", false), "FullScan") {
		t.Error("no script")
	}
}
