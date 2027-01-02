package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func (p *fakePC) vm(state string) {
	b, _ := json.Marshal(proto.Status{VM: proto.VMStatus{State: state}})
	wsjson.Write(p.t.Context(), p.ws, proto.Message{Type: proto.MsgStatus, Data: b})
}

func bulkServer(t *testing.T) (*Server, string) {
	s, ts := testServer(t)
	s.waits = bulkWaits{shutdown: 200 * time.Millisecond, start: 3 * time.Second, off: 3 * time.Second, fallback: 50 * time.Millisecond, vm: 200 * time.Millisecond, poll: 10 * time.Millisecond}
	s.store.Update(func(st *State) error { reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), ""); return nil })
	return s, ts.URL
}

// item waits for the end of the newest command and returns its first result.
func item(t *testing.T, s *Server) bulkItem {
	t.Helper()
	until(t, "still running", func() bool { v := s.bulk.view(); return len(v) > 0 && !v[0].Running })
	return *s.bulk.view()[0].Items[0]
}

func only(r bulkRequest) bulkRequest { r.Clients = []int{100}; return r }

func TestBulkBootLocally(t *testing.T) {
	s, url := bulkServer(t)
	pc := connectClient(t, s, url, false, false)
	pc.vm(proto.VMRunning)
	until(t, "no status", func() bool { return s.hub.get(100).vmState() == proto.VMRunning })
	r := only(bulkRequest{Action: bulkBoot, Choice: choiceLocal, Every: true, Restart: true})
	if _, err := s.startBulk(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	if it := item(t, s); it.State != proto.JobFailed || !strings.Contains(it.Error, "no drive with a system") {
		t.Fatalf("%+v", it)
	}
	s.store.Update(func(st *State) error { st.client(100).Inventory.Disks[0].BIOSBoot = true; return nil })

	// A VM that doesn't shut down stops the command, until it is forced.
	if _, err := s.startBulk(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	if n := pc.command(nil); n != proto.CmdVMShutdown {
		t.Fatal(n)
	}
	if it := item(t, s); it.State != proto.JobFailed || !strings.Contains(it.Error, "did not shut down") {
		t.Fatalf("%+v", it)
	}
	c := s.store.Get().client(100)
	if !strings.HasPrefix(c.Orchestration, choiceDrive) {
		t.Fatal(c.Orchestration)
	}
	r.Force = true
	s.startBulk(t.Context(), r)
	pc.command(nil)
	if n := pc.command(nil); n != proto.CmdVMStop {
		t.Fatal(n)
	}
	pc.vm(proto.VMStopped)
	if n := pc.command(nil); n != proto.CmdReboot {
		t.Fatal(n)
	}
	pc.quit(s)
	do(t, s.plainHandler(), "GET", "/start/"+c.Token+"/"+startEvery, "")
	if it := item(t, s); it.State != proto.JobPassed || !strings.HasPrefix(it.Step, "Started ") {
		t.Fatalf("%+v", it)
	}
}

func TestBulkWindows(t *testing.T) {
	s, url := bulkServer(t)
	win := startWindows(t, s, url)
	s.startBulk(t.Context(), only(bulkRequest{Action: bulkBoot, Choice: OrchHypervisor, Restart: true, StartVM: true}))
	var p proto.WinPower
	if n := win.command(&p); n != proto.CmdWinPower || !p.Restart || p.Delay != 60 {
		t.Fatalf("%s %+v", n, p)
	}
	win.quit(s)
	c := s.store.Get().client(100)
	if c.Next == nil || !c.first().Config.AutoStart {
		t.Fatalf("%+v", c)
	}
	connectClient(t, s, url, true, true) // the fallback
	if it := item(t, s); it.State != proto.JobFailed || !strings.Contains(it.Error, "instead") {
		t.Fatalf("%+v", it)
	}
}

func TestBulkBusyAndRetry(t *testing.T) {
	s, url := bulkServer(t)
	h := s.localOnly(s.api())
	if w := do(t, h, "POST", "/api/bulk/plan", `{"clients":[100],"action":"restart"}`); !strings.Contains(w.Body.String(), "not connected") {
		t.Error(w.Body)
	}
	pc := connectClient(t, s, url, false, false)
	pc.report(proto.JobStatus{ID: "x", Kind: proto.JobTest, State: proto.JobRunning})
	until(t, "no job", func() bool { return s.hub.get(100).occupied() != nil })
	s.startBulk(t.Context(), only(bulkRequest{Action: bulkPowerOff, Force: true}))
	if it := item(t, s); it.State != proto.JobFailed || !strings.Contains(it.Error, "a restore or a copy") {
		t.Fatalf("%+v", it)
	}
	pc.vm(proto.VMStopped)
	until(t, "still a job", func() bool { return s.hub.get(100).occupied() == nil })
	if w := do(t, h, "POST", "/api/bulk/"+s.bulk.view()[0].ID+"/retry", ""); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if n := pc.command(nil); n != proto.CmdPowerOff {
		t.Fatal(n)
	}
	pc.quit(s)
	if it := item(t, s); it.State != proto.JobPassed {
		t.Fatalf("%+v", it)
	}
	if w := do(t, h, "POST", "/api/bulk", `{"clients":[100],"action":"dance"}`); w.Code == 200 {
		t.Error("an unknown command was accepted")
	}
}
