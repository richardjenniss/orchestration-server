package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// guestTasks are those of one VM or container.
func guestTasks(s *Server, guest string) []Task {
	l, _ := s.events.find(taskQuery{Client: 100, Guest: guest, Limit: 50})
	return l
}

// restVMs is severalVMs with VMs that don't start by themselves.
func restVMs(t *testing.T) (*Server, string) {
	s, url := severalVMs(t, true)
	s.store.Update(func(st *State) error {
		c := st.client(100)
		c.first().Config.AutoStart, c.others()[0].Config.AutoStart = false, false
		return nil
	})
	return s, url
}

func TestRestartVM(t *testing.T) {
	s, url := restVMs(t)
	s.waits.shutdown = 3 * time.Second
	pc, h := connectClient(t, s, url, false, false), s.localOnly(s.api())
	act := func(body string) (int, string) {
		w := do(t, h, "POST", "/api/clients/100/action", body)
		return w.Code, w.Body.String()
	}
	if code, b := act(`{"action":"restart","orderly":true,"vm":"v00000001"}`); code != 409 || !strings.Contains(b, "not running") {
		t.Fatal(code, b)
	}
	pc.reports(s, "", "v00000001")
	if code, b := act(`{"action":"restart","orderly":true,"vm":"v00000001"}`); code != 200 || !strings.Contains(b, `"task":"`) {
		t.Fatal(code, b)
	}
	if code, b := act(`{"action":"restart","orderly":true,"vm":"v00000001"}`); code != 409 || !strings.Contains(b, "already under way") {
		t.Fatal(code, b)
	}
	var m struct{ VM string }
	if n := pc.command(&m); n != proto.CmdVMShutdown || m.VM != "v00000001" {
		t.Fatal(n, m)
	}
	pc.reports(s, "") // the other VM goes on
	if n := pc.command(nil); n != proto.CmdVMStart {
		t.Fatal(n)
	}
	pc.reports(s, "", "v00000001")
	until(t, "the task did not end", func() bool { l := guestTasks(s, "vm:v00000001"); return len(l) == 1 && l[0].State == proto.JobPassed })
	if l := guestTasks(s, "vm:v00000001"); l[0].What != "Restart VM (Two)" {
		t.Errorf("%+v", l)
	}
	if l := guestTasks(s, "vm:"); len(l) != 0 {
		t.Errorf("the first VM got tasks of the other one: %+v", l)
	}
}

func TestPowerClient(t *testing.T) {
	s, url := restVMs(t)
	pc, h := connectClient(t, s, url, false, false), s.localOnly(s.api())
	s.waits.shutdown = 150 * time.Millisecond
	pc.reports(s, "", "v00000001")
	post := func(body string) int { return do(t, h, "POST", "/api/clients/100/action", body).Code }
	last := func() Task { l, _ := s.events.find(taskQuery{Client: 100, Text: "client", Limit: 1}); return l[0] }

	// A VM that does not shut down keeps the client on, unless it is forced.
	if post(`{"action":"poweroff","orderly":true}`) != 200 {
		t.Fatal("refused")
	}
	for range 2 {
		if n := pc.command(nil); n != proto.CmdVMShutdown {
			t.Fatal(n)
		}
	}
	until(t, "still waiting", func() bool { return last().State == proto.JobFailed })
	if x := last(); !strings.Contains(x.Error, "did not shut down") || x.What != "Shut down client" {
		t.Fatalf("%+v", x)
	}
	if post(`{"action":"reboot","orderly":true,"force":true}`) != 200 {
		t.Fatal("refused")
	}
	for _, want := range []string{proto.CmdVMShutdown, proto.CmdVMShutdown, proto.CmdVMStop, proto.CmdVMStop} {
		if n := pc.command(nil); n != want {
			t.Fatal(n, want)
		}
	}
	pc.reports(s)
	if n := pc.command(nil); n != proto.CmdReboot {
		t.Fatal(n)
	}
	until(t, "no end", func() bool { return last().State == proto.JobPassed })

	// Not in the middle of a job.
	pc.report(proto.JobStatus{ID: "x", Kind: "test", State: proto.JobRunning})
	until(t, "no job", func() bool { return s.hub.get(100).occupied() != nil })
	if c := post(`{"action":"poweroff","orderly":true,"force":true}`); c != 409 {
		t.Fatal(c)
	}
}

func TestStateListsServices(t *testing.T) {
	s, _ := testServer(t)
	h := s.localOnly(s.api())
	s.svc.host = &fakeHost{on: map[string]proto.StartCT{}}
	s.store.Update(func(st *State) error {
		v := newService(svcGLPI)
		v.ID, v.Host = "s1", "glpi"
		st.Services = []*Service{v}
		return nil
	})
	s.svc.busy["s1"] = &serviceWork{What: "Back up GLPI", Task: "t"}
	var v struct {
		Services []struct {
			ID, Name, URL string
			Busy          *struct{ What string }
		}
	}
	b := do(t, h, "GET", "/api/state", "").Body
	if err := json.Unmarshal(b.Bytes(), &v); err != nil || len(v.Services) != 1 {
		t.Fatal(err, v)
	}
	if x := v.Services[0]; x.Name != "GLPI" || !strings.HasPrefix(x.URL, "https://glpi.") || x.Busy == nil || x.Busy.What != "Back up GLPI" {
		t.Errorf("%+v", x)
	}
}
