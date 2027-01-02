package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestSyslogServer(t *testing.T) {
	s, h, glpi := serviceServer(t)
	api := s.localOnly(s.api())
	v := newService(svcSyslog)
	v.Storage, v.Template = "s00000001", "t00000001"
	if err := s.addService(v, "syslog", "10.77.0.30"); err != nil {
		t.Fatal(err)
	}
	st := s.store.Get()
	if err := st.checkServices(); err != nil {
		t.Fatal(err)
	}
	if st.wanted(st.service(glpi))["syslog"] != "" {
		t.Error("services send to a syslog server that isn't ready")
	}
	s.store.Update(func(st *State) error { st.service(v.ID).State = svcReady; return nil })
	h.mu.Lock()
	h.on[glpi] = proto.StartCT{}
	h.mu.Unlock()
	has := func(id, key string) bool {
		st := s.store.Get()
		for _, k := range s.unsettled(st, st.service(id)) {
			if k == key {
				return true
			}
		}
		return false
	}
	if has(glpi, "syslog") {
		t.Error("it doesn't wait for the syslog server to run")
	}
	h.mu.Lock()
	h.on[v.ID] = proto.StartCT{}
	h.mu.Unlock()
	if !has(glpi, "syslog") || has(v.ID, "syslog") {
		t.Error("the other services don't send their logs")
	}
	h.ran("")
	if err := s.applyPart(t.Context(), glpi, "syslog"); err != nil {
		t.Fatal(err)
	}
	if h.ran("SERVER='10.77.0.30'") != 1 || has(glpi, "syslog") {
		t.Error("GLPI is not connected")
	}

	// Only the networks of this server may send, and only our containers by RELP.
	st = s.store.Get()
	if p := st.openPorts(st.service(v.ID)); p != "514@10.77.0.0/24 udp/514@10.77.0.0/24 6514@10.77.0.0/24 2514@10.77.0.20" {
		t.Error(p)
	}
	before := st.wanted(st.service(v.ID))
	put := func(body string) int {
		return do(t, api, "PUT", "/api/services/"+v.ID, `{"host":"syslog","address":"10.77.0.30","cores":1,"memoryMb":1024,"syslog":`+body+`}`).Code
	}
	for _, bad := range []string{`{"days":0,"gb":10}`, `{"days":9,"gb":51}`, `{"days":9,"gb":10,"nets":["x"]}`, `{"days":9,"gb":10,"nets":["10.0.0.0/8; drop"]}`, `{"days":9,"gb":10,"silent":-1}`} {
		if put(bad) == 200 {
			t.Error("accepted: ", bad)
		}
	}
	if c := put(`{"days":30,"gb":20,"silent":12,"nets":["10.80.0.9/24"," 192.0.2.7 "]}`); c != 200 {
		t.Fatal(c)
	}
	st = s.store.Get()
	after := st.wanted(st.service(v.ID))
	if before["app"] == after["app"] || before["access"] == after["access"] || !strings.Contains(st.openPorts(st.service(v.ID)), "udp/514@10.80.0.0/24,192.0.2.7/32 ") {
		t.Error("the new settings don't reach the container")
	}
}

func TestSyslogAndWazuh(t *testing.T) {
	s, _, glpi := serviceServer(t)
	l, w := newService(svcSyslog), newService(svcWazuh)
	for v, a := range map[*Service]string{l: "10.77.0.30", w: "10.77.0.31"} {
		v.Storage, v.Template = "s00000001", "t00000001"
		if err := s.addService(v, v.Kind, a); err != nil {
			t.Fatal(err)
		}
		s.store.Update(func(st *State) error { st.service(v.ID).State = svcReady; return nil })
	}
	want := func(id, key string) string { st := s.store.Get(); return st.wanted(st.service(id))[key] }
	local := func() string { st := s.store.Get(); return " " + st.syslogSetup(st.service(l.ID))["LOCAL"] + " " }
	if want(l.ID, "wazuh") == "" || want(w.ID, "cef") == "" || want(glpi, "wazuh") == "" || !strings.Contains(local(), " 10.77.0.20 ") {
		t.Error("the messages don't reach Wazuh, or some twice")
	}
	// Without agents in the other services, Wazuh gets their messages from the syslog server.
	s.store.Update(func(st *State) error {
		x := *st.service(w.ID).Wazuh
		x.Services = false
		st.service(w.ID).Wazuh = &x
		return nil
	})
	if want(l.ID, "wazuh") == "" || want(glpi, "wazuh") != "" || strings.Contains(local(), " 10.77.0.20 ") || !strings.Contains(local(), " 10.77.0.31 ") {
		t.Error("wrong without the agents: ", local())
	}
}

func TestSilentDevices(t *testing.T) {
	s, h, _ := serviceServer(t)
	v := newService(svcSyslog)
	v.Storage, v.Template = "s00000001", "t00000001"
	if err := s.addService(v, "syslog", "10.77.0.30"); err != nil {
		t.Fatal(err)
	}
	s.store.Update(func(st *State) error { st.service(v.ID).State = svcReady; return nil })
	h.mu.Lock()
	h.on[v.ID] = proto.StartCT{}
	h.mu.Unlock()
	now := time.Now()
	s.logs.devices = map[string]logSeen{"10.77.0.50": {100, now.Add(-25 * time.Hour)}, "10.77.0.51": {100, now.Add(-time.Hour)}, "10.77.0.20": {5, now.Add(-48 * time.Hour)}}
	s.store.Update(func(st *State) error { st.Services[0].On = false; return nil }) // it is turned off on purpose
	open := func(a string) bool { _, ok := s.store.Get().Alerts[AlertLogs+":"+a]; return ok }
	// Right after the syslog server was off, nobody could have sent anything.
	h.status = []proto.CTStatus{{ID: v.ID, State: proto.CTRunning, UptimeSec: 3600}}
	s.lookForSilence(s.store.Get(), now)
	if open("10.77.0.50") {
		t.Error("an alert although the syslog server was off")
	}
	h.status[0].UptimeSec = 90000
	s.lookForSilence(s.store.Get(), now)
	h.status[0].UptimeSec = 60 // a restart doesn't end an alert
	s.lookForSilence(s.store.Get(), now)
	if !open("10.77.0.50") || open("10.77.0.51") || open("10.77.0.20") {
		t.Errorf("%v", s.store.Get().Alerts)
	}
	api := s.localOnly(s.api())
	if w := do(t, api, "PUT", "/api/services/"+v.ID+"/senders/10.77.0.50", `{"name":" Old  switch ","quiet":true}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	if open("10.77.0.50") {
		t.Error("the alert stays although the device may be silent")
	}
	if w := do(t, api, "PUT", "/api/services/"+v.ID+"/senders/x", `{"name":"a"}`); w.Code == 200 {
		t.Error("x is no address")
	}
	st := s.store.Get()
	x := s.syslogView(st, st.service(v.ID))
	if len(x.Senders) != 3 || x.Senders[1].Name != "Old switch" || x.Senders[1].Silent || x.Senders[0].Service == "" {
		t.Errorf("%+v", x.Senders)
	}
	if in := st.syslogSetup(st.service(v.ID)); !strings.Contains(in["NAMES"], "10.77.0.50 Old-switch\n") {
		t.Error(in["NAMES"])
	}
	// The address of a deleted service falls silent, which is no news.
	s.store.Update(func(st *State) error {
		st.logsMoved("10.77.0.20", "glpi", "")
		st.Services = st.Services[1:]
		return nil
	})
	s.lookForSilence(s.store.Get(), now)
	if open("10.77.0.20") {
		t.Error("a deleted service raised an alert")
	}
}

func TestLogSearch(t *testing.T) {
	s, h, _ := serviceServer(t)
	v := newService(svcSyslog)
	v.Storage, v.Template = "s00000001", "t00000001"
	if err := s.addService(v, "syslog", "10.77.0.30"); err != nil {
		t.Fatal(err)
	}
	s.store.Update(func(st *State) error { st.service(v.ID).State = svcReady; return nil })
	api := s.localOnly(s.api())
	at := "/api/services/" + v.ID + "/logs"
	if w := do(t, api, "GET", at, ""); w.Code == 200 {
		t.Error("it is not running")
	}
	h.mu.Lock()
	h.on[v.ID] = proto.StartCT{}
	h.file = "2027-01-02T10:00:01.000000+00:00 10.77.0.50 err daemon hello  <b>\n2027-01-02T10:00:01.000000+00:00 10.77.0.50 info auth two\n2027-01-02T10:00:00.000000+00:00 10.77.0.51 info auth three\n"
	h.seen = "UNTIL 2027-01-01"
	h.mu.Unlock()
	for _, bad := range []string{"?from=x", "?device=10.0.0.1%27", "?level=9", "?skip=-1", "?text=" + strings.Repeat("a+", 11)} {
		if w := do(t, api, "GET", at+bad, ""); w.Code != 400 {
			t.Error(bad, w.Code)
		}
	}
	h.ran("")
	w := do(t, api, "GET", at+"?text=it%27s+root&level=3&device=10.77.0.50&skip=1", "")
	var r struct {
		Lines []logLine
		More  bool
		Until string
	}
	json.Unmarshal(w.Body.Bytes(), &r)
	if w.Code != 200 || len(r.Lines) != 2 || r.Lines[0].Text != "two" || r.More || r.Until != "2027-01-01" {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	h.mu.Lock()
	sent := strings.Join(h.scripts, "")
	h.mu.Unlock()
	if !strings.Contains(sent, "TEXT='it'\\''s\nroot'") || !strings.Contains(sent, "LEVELS='emerg alert crit err'") || !strings.Contains(sent, "rm -f /root/search-") {
		t.Error("the container was asked wrongly")
	}
	if w := do(t, api, "GET", at+"?file=1", ""); w.Code != 200 || !strings.HasPrefix(w.Body.String(), "2027-01-02T10:00:01.000000+00:00 10.77.0.50 err daemon hello  <b>\n") || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Error(w.Code, w.Body, w.Header())
	}
}
