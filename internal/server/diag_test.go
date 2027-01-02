package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/diag"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// diagnosed answers the next command, as an agent does.
func (p *fakePC) diagnosed(l []diag.Section, fail string) {
	ctx, cancel := context.WithTimeout(p.t.Context(), 5*time.Second)
	defer cancel()
	var m proto.Message
	for m.Name != proto.CmdDiagnose {
		if err := wsjson.Read(ctx, p.ws, &m); err != nil {
			p.t.Error("nobody asked: ", err)
			return
		}
	}
	b, _ := json.Marshal(l)
	wsjson.Write(ctx, p.ws, proto.Message{Type: proto.MsgResult, ID: m.ID, Data: b, Err: fail})
}

func TestDiagnostics(t *testing.T) {
	s, ts := testServer(t)
	s.store.Update(func(st *State) error {
		reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), "")
		c := st.client(100)
		c.Name = "Reception"
		c.Inventory.Serial = "PF3ABC12"
		c.Inventory.Disks[0].Serial = "S4X 9NF0"
		c.Windows = &WinPC{Hostname: "DESK-77", OS: "Windows 11 Pro", Version: "1", Jobs: []*WinRecord{{Name: "Windows updates",
			Status: proto.WinJobStatus{State: proto.JobFailed, Items: []proto.WinItem{{Name: "KB5001", State: proto.JobFailed, Detail: "0x80070643"}}}}}}
		st.Storages = []*Storage{{ID: "nas", Name: "Cellar", Kind: "cifs", Server: "10.0.0.5", Share: "b", User: "mkowalski", Password: "hunter22"}}
		return nil
	})
	s.events.add(t.Context(), 100, "Start the VM", errors.New("no such drive"))
	pc := connectClient(t, s, ts.URL, false, false)
	go pc.diagnosed([]diag.Section{{Name: "Errors", Keep: diag.KeepLast, Lines: 1,
		Text: "mount.cifs pass=hunter22 user mkowalski on 10.0.0.5\nusb 1-1: SerialNumber: AA12345\nata-Disk_S4X_9NF0 at 52:54:00:12:34:56, PF3ABC12, fe80::1:2, 127.0.0.1, driver 31.0.1.5, Reception's"}}, "")

	w := do(t, s.api(), "POST", "/api/diagnostics", `{"parts":[{"kind":"server"},{"kind":"client","id":100},{"kind":"system","id":100}]}`)
	var out struct {
		Parts []diagPart
		Texts diagTexts
	}
	json.Unmarshal(w.Body.Bytes(), &out)
	x := out.Texts
	if w.Code != 200 || len(out.Parts) != 3 || out.Parts[1].Error != "" || !strings.Contains(out.Parts[2].Error, "not connected") {
		t.Fatal(w.Code, out.Parts, w.Body.String()[:min(500, w.Body.Len())])
	}
	for _, want := range []string{"######## Orchestration server ########", "######## Client 100, Reception ########", "Settings saved:", "== Memory by program ==", "no such drive", "KB5001: 0x80070643", "driver 31.0.1.5", "10.0.0.5"} {
		if !strings.Contains(x.Full, want) {
			t.Errorf("the text has no %q", want)
		}
	}
	for n, text := range map[string]string{"full": x.Full, "short": x.Short, "plain": x.FullPlain, "short plain": x.ShortPlain} {
		for _, secret := range []string{"hunter22", "AA12345", "PF3ABC12", "S4X_9NF0", "S4X 9NF0", uuidA} {
			if strings.Contains(strings.ToLower(text), strings.ToLower(secret)) {
				t.Errorf("the %s text has %s", n, secret)
			}
		}
	}
	for _, name := range []string{"Reception", "DESK-77", "Cellar", "mkowalski", "10.0.0.5", "52:54:00:12:34:56", "fe80::1:2", macA} {
		if strings.Contains(x.FullPlain, name) {
			t.Errorf("without names there is still %s", name)
		}
	}
	for _, keep := range []string{"127.0.0.1", "driver 31.0.1.5", "Windows 11 Pro", "Settings saved:"} {
		if !strings.Contains(x.FullPlain, keep) {
			t.Errorf("without names, %s is gone", keep)
		}
	}
	if len(x.Short) >= len(x.Full) || strings.Contains(x.Short, "SerialNumber") {
		t.Error("the short text is not short")
	}

	// An agent of an older version.
	go pc.diagnosed(nil, "this client does not know the command")
	w = do(t, s.api(), "POST", "/api/diagnostics", `{"parts":[{"kind":"client","id":100}]}`)
	if !strings.Contains(w.Body.String(), "could not be asked") || !strings.Contains(w.Body.String(), "== Virtual machines ==") {
		t.Error("what the server knows is missing: ", w.Body)
	}
	for _, in := range []string{`{"parts":[]}`, `{"parts":[{"kind":"client","id":7}]}`, `{"parts":[{"kind":"other","id":100}]}`} {
		if w := do(t, s.api(), "POST", "/api/diagnostics", in); w.Code < 400 {
			t.Errorf("%s was accepted", in)
		}
	}
	if readOnlyRoute(httptest.NewRequest("POST", "/api/diagnostics", nil)) {
		t.Error("an account that may only look gets the diagnostics")
	}
}

// The commands for machines without our agent, as somebody would paste them.
func TestDiagCommands(t *testing.T) {
	s, _ := testServer(t)
	damaged := false
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.plainHandler().ServeHTTP(w, r)
		if damaged {
			w.Write([]byte("echo more"))
		}
	}))
	defer web.Close()
	if w := do(t, s.api(), "GET", "/api/diagnostics/commands", ""); !strings.Contains(w.Body.String(), "/diagnostics/windows.ps1") {
		t.Error(w.Body)
	}
	d := t.TempDir()
	os.WriteFile(filepath.Join(d, "sudo"), []byte("#!/bin/sh\nexec \"$@\"\n"), 0o755)
	run := func() string {
		cmd := exec.Command("bash", "-c", diagLinuxCommand(web.URL+"/diagnostics/linux.sh"))
		cmd.Dir, cmd.Env = d, append(os.Environ(), "PATH="+d+":"+os.Getenv("PATH"), "no_proxy=127.0.0.1")
		b, _ := cmd.CombinedOutput()
		return string(b)
	}
	if out := run(); !strings.Contains(out, "== Memory by program ==") || strings.Contains(out, "@@") {
		t.Error(out)
	}
	if b, err := os.ReadFile(filepath.Join(d, "diagnostics.txt")); err != nil || len(b) < 1000 {
		t.Error("no file: ", err)
	}
	damaged = true
	if out := run(); !strings.Contains(out, "could not be loaded") || strings.Contains(out, "==") {
		t.Error("a damaged script ran: ", out)
	}
}
