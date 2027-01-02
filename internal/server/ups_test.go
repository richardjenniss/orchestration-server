package server

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/netscan"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// playedUPS makes the reports that internal/ups would make.
type playedUPS struct {
	s    *Server
	id   string
	from int
	r    proto.UPSReport
	at   []time.Time
}

func (p *playedUPS) say(at time.Time, status, volts, charge, runtime string) {
	p.r.Up, p.r.Vars = true, map[string]string{"ups.status": status, "input.voltage": volts, "battery.charge": charge, "battery.runtime": runtime, "ups.load": "21"}
	if n := len(p.r.Changes); n == 0 || p.r.Changes[n-1].Status != status {
		p.r.Changes = append(p.r.Changes, proto.UPSChange{Seq: n + 1, Up: true, Status: status, Volts: volts, Charge: charge})
		p.at = append(p.at, at)
	}
	p.send()
}

func (p *playedUPS) send() {
	for i := range p.r.Changes {
		p.r.Changes[i].AgoMs = time.Since(p.at[i]).Milliseconds()
	}
	p.s.upsReports(p.from, []proto.UPSReport{p.r})
}

func upsServer(t *testing.T, l ...*UPS) *Server {
	s, _ := testServer(t)
	s.waits = bulkWaits{shutdown: 200 * time.Millisecond, poll: 5 * time.Millisecond, wake: 50 * time.Millisecond}
	s.store.Update(func(st *State) error {
		for i, n := range []string{"reception", "office", "lab"} {
			m := fmt.Sprintf("02:00:00:00:00:0%d", i+1)
			st.Clients = append(st.Clients, &Client{ID: 100 + i, Name: n, BootMAC: m, MACs: []string{m}})
		}
		st.UPS = l
		return st.checkUPS()
	})
	return s
}

func (s *Server) play(t *testing.T, ids ...int) map[int]*testerPC {
	out := map[int]*testerPC{}
	for _, id := range ids {
		m := &testerPC{}
		out[id] = m
		s.hub.mu.Lock()
		s.hub.conns[id] = &agentConn{local: m, mode: proto.ModeHypervisor, pending: map[string]chan proto.Message{}, status: &proto.Status{}}
		s.hub.mu.Unlock()
	}
	return out
}

func (s *Server) unplug(id int) { s.hub.mu.Lock(); delete(s.hub.conns, id); s.hub.mu.Unlock() }

func snmpUPS(id, circuit string) *UPS {
	return &UPS{ID: id, Name: "UPS " + circuit, Circuit: circuit, SNMP: &netscan.Access{Address: "10.0.0." + circuit, Version: "1", Community: "secret" + circuit}}
}

func moment(s *Server, key string) *Moment {
	for _, m := range s.timeline.between(time.Now().Add(-48*time.Hour), time.Now()) {
		if m.Key == key {
			return &m
		}
	}
	return nil
}

func TestUPSTimeline(t *testing.T) {
	s := upsServer(t, snmpUPS("0000000a", "1"))
	p := &playedUPS{s: s, id: "0000000a", r: proto.UPSReport{ID: "0000000a", Run: "r1"}}
	now := time.Now()
	p.say(now.Add(-10*time.Minute), "OL", "121", "100", "1800")
	if m := moment(s, "ups:0000000a/battery"); m != nil {
		t.Fatalf("%+v", m)
	}
	p.say(now.Add(-5*time.Minute), "OB DISCHRG", "121", "99", "1700")
	m := moment(s, "ups:0000000a/battery")
	if m == nil || !m.lasts() || m.Level != levelBad || strings.Contains(m.Detail, "earlier") || now.Sub(m.Time).Round(time.Second) != 5*time.Minute {
		t.Fatalf("%+v", m)
	}
	s.checkPower(time.Now())
	if _, open := s.store.Get().Alerts["power:ups:0000000a/battery"]; !open {
		t.Error("nobody was told")
	}
	p.say(now, "OB DISCHRG", "0", "82", "900")
	p.say(now.Add(-time.Minute), "OL CHRG", "120", "80", "900")
	m = moment(s, "ups:0000000a/battery")
	if m.lasts() || m.End.Sub(m.Time).Round(time.Second) != 4*time.Minute || !strings.Contains(m.Detail, "after 4 min 0 s. Lowest supply voltage: 0 V. The battery went down to 82%.") {
		t.Fatalf("%+v", m)
	}
	if len(s.store.Get().Alerts) != 0 {
		t.Error("the alert is still open")
	}
	if x, ok := s.readings.get("ups:0000000a/battery.runtime"); !ok || x.Value != 15 || x.Unit != "min" {
		t.Errorf("%+v", x)
	}

	// A battery test is not a power cut.
	s.power.live("0000000a").tested = time.Now()
	p.say(now, "OB DISCHRG", "120", "98", "900")
	if s.timeline.lasting("ups:0000000a/battery") != nil || s.timeline.lasting("ups:0000000a/test") == nil {
		t.Error("the test was taken for a power cut")
	}
	p.say(now, "OL", "120", "98", "900")
	if s.timeline.lasting("ups:0000000a/test") != nil {
		t.Error("the test goes on")
	}
	// A server that started again hears of the same changes, and adds nothing.
	n := len(s.timeline.between(now.Add(-time.Hour), time.Now()))
	s.power.m = nil
	p.send()
	if got := len(s.timeline.between(now.Add(-time.Hour), time.Now())); got != n {
		t.Errorf("%d instead of %d entries", got, n)
	}
}

func TestPowerCut(t *testing.T) {
	a, b := snmpUPS("0000000a", "1"), snmpUPS("0000000b", "2")
	a.Plan = PowerPlan{On: true, Clients: []int{100, 101}, Minutes: 5, Charge: 30, Wake: true, WakeCharge: 50}
	b.Plan = PowerPlan{On: true, Clients: []int{101}, Minutes: 60}
	s := upsServer(t, a, b)
	pcs := s.play(t, 100, 101, 102)
	pa := &playedUPS{s: s, r: proto.UPSReport{ID: a.ID, Run: "r"}}
	pb := &playedUPS{s: s, r: proto.UPSReport{ID: b.ID, Run: "r"}}
	now := time.Now()
	pa.say(now.Add(-time.Hour), "OL", "120", "100", "1800")
	pb.say(now.Add(-time.Hour), "OL", "120", "100", "1800")
	pa.say(now.Add(-2*time.Minute), "OB", "0", "70", "1000")
	s.checkPower(now)
	if s.store.Get().PowerCut != nil {
		t.Fatal("too early")
	}
	pa.say(now, "OB", "0", "29", "400")
	s.checkPower(now)
	until(t, "the first PC was not turned off", pcs[100].did(proto.CmdPowerOff))
	s.unplug(100)
	until(t, "not done", func() bool { c := s.store.Get().PowerCut; return c != nil && c.Done })
	if pcs[101].did(proto.CmdPowerOff)() || pcs[102].did(proto.CmdPowerOff)() {
		t.Fatal("a PC with power was turned off")
	}
	c := s.store.Get().PowerCut
	if !slices.Equal(c.Clients, []int{100}) || c.Server {
		t.Fatalf("%+v", c)
	}
	// The second UPS reaches its limit too. Now the PC with two supplies has none left.
	until(t, "busy", func() bool { s.cutMu.Lock(); defer s.cutMu.Unlock(); return !s.cutting })
	pb.say(now.Add(-61*time.Minute), "OB", "0", "50", "900")
	s.checkPower(now)
	until(t, "the second PC was not turned off", pcs[101].did(proto.CmdPowerOff))
	s.unplug(101)
	until(t, "not done", func() bool { c := s.store.Get().PowerCut; return c.Done && len(c.UPS) == 2 })
	until(t, "busy", func() bool { s.cutMu.Lock(); defer s.cutMu.Unlock(); return !s.cutting })
	if c := s.store.Get().PowerCut; !slices.Equal(c.Clients, []int{100, 101}) {
		t.Fatalf("%+v", c)
	}

	// The power is back, but the battery is not charged enough yet.
	pa.say(time.Now(), "OL CHRG", "120", "35", "500")
	pb.say(time.Now(), "OL CHRG", "120", "60", "900")
	s.checkPower(time.Now())
	if s.store.Get().PowerCut == nil {
		t.Fatal("it did not wait for the battery")
	}
	pa.say(time.Now(), "OL CHRG", "120", "55", "900")
	s.checkPower(time.Now())
	until(t, "the PCs were not started", func() bool { return s.store.Get().PowerCut == nil })
	woken := 0
	for _, e := range s.events.list() {
		if strings.Contains(e.What, "Wake") || strings.Contains(e.What, "wake") {
			woken++
		}
	}
	if woken == 0 {
		t.Errorf("%+v", s.events.list())
	}
}

// After a restart during a power cut, old entries must not shut anything down.
func TestPowerCutRestart(t *testing.T) {
	a := snmpUPS("0000000a", "1")
	a.Plan = PowerPlan{On: true, Clients: []int{100}, Server: true, Minutes: 5, Wake: true}
	s := upsServer(t, a)
	began := time.Now().Add(-time.Hour)
	s.timeline.add(Moment{Key: "ups:0000000a/battery", Time: began, Kind: MomentPower, Text: "x", Source: "ups:0000000a"})
	s.store.Update(func(st *State) error {
		st.PowerCut = &PowerCut{UPS: []string{"0000000a"}, Began: began, Clients: []int{100}, Server: true, Done: true}
		return nil
	})
	s.checkPower(time.Now())
	if c := s.store.Get().PowerCut; c == nil || s.cutting {
		t.Fatal("it began before the UPS was read")
	}
	p := &playedUPS{s: s, r: proto.UPSReport{ID: a.ID, Run: "new"}}
	p.r.Up, p.r.Vars = true, map[string]string{"ups.status": "OL", "battery.charge": "90"}
	p.send() // the values come a moment before the change
	s.checkPower(time.Now())
	if s.cutting {
		t.Fatal("shut down because of an old entry")
	}
	p.say(time.Now(), "OL", "120", "90", "900")
	if m := moment(s, "ups:0000000a/battery"); m.lasts() || !strings.Contains(m.Detail, "at this time or earlier") {
		t.Fatalf("%+v", m)
	}
	s.checkPower(time.Now())
	until(t, "the PC was not started", func() bool { return s.store.Get().PowerCut == nil })
}

func TestUPSSettings(t *testing.T) {
	s := upsServer(t)
	h := s.localOnly(s.api())
	s.store.Update(func(st *State) error {
		st.Mail = &MailSettings{Server: "m", Port: 25, Security: MailPlain, From: "a@b.c", To: []string{"a@b.c"}, Events: []string{AlertDrive}}
		return nil
	})
	w := do(t, h, "POST", "/api/ups", `{"name":"Rack","room":"Server room","circuit":"7","snmp":{"address":"10.0.0.5","version":"2c","community":"hush"},"plan":{}}`)
	if w.Code != 200 {
		t.Fatal(w.Body)
	}
	id := s.store.Get().UPS[0].ID
	if b := do(t, h, "GET", "/api/state", "").Body.String(); strings.Contains(b, "hush") || !strings.Contains(b, `"hasCommunity":true`) {
		t.Error("the community is shown")
	}
	if !s.store.Get().wantsMail(AlertPower) {
		t.Error("nobody would hear of a power cut")
	}
	if w := do(t, h, "PUT", "/api/ups/"+id, `{"name":"Rack 2","snmp":{"address":"10.0.0.5","version":"2c"},"plan":{"on":true,"clients":[100],"minutes":10}}`); w.Code != 200 || s.store.Get().UPS[0].SNMP.Community != "hush" {
		t.Error(w.Body)
	}
	// The saved community must not go to another address.
	if w := do(t, h, "PUT", "/api/ups/"+id, `{"name":"Rack 2","snmp":{"address":"10.0.0.6","version":"2c"},"plan":{}}`); w.Code == 200 {
		t.Error("the community was sent to another device")
	}
	for body, want := range map[string]string{
		`{"name":"x","plan":{}}`: "how the UPS is connected",
		`{"name":"x","usb":{"from":0,"kind":"0403:6001","port":"1-1","name":"x"},"plan":{}}`:                                                 "not a UPS",
		`{"name":"x","usb":{"from":100,"kind":"0764:0501","port":"1-1","name":"x"},"plan":{"on":true,"minutes":5,"clients":[100]}}`:          "nobody sees anymore",
		`{"name":"x","usb":{"from":0,"kind":"0764:0501","port":"1-1","name":"x"},"plan":{"on":true,"server":true}}`:                          "say when",
		`{"name":"x","usb":{"from":0,"kind":"0764:0501","port":"1-1","name":"x"},"plan":{"on":true,"minutes":5,"clients":[100],"cut":true}}`: "when this server shuts down too",
	} {
		if w := do(t, h, "POST", "/api/ups", body); w.Code == 200 || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: %s", body, w.Body)
		}
	}
	b, _ := s.settingsBackup("")
	if strings.Contains(string(b), "hush") {
		t.Error("a backup without a password has the community")
	}
	c := (&UPS{ID: "0000000a", USB: &proto.USBRef{Kind: "0764:0501", Serial: "000000000000"}}).config()
	if c.Driver != "usbhid-ups" || c.Options["serial"] != "" || c.Options["vendorid"] != "0764" || c.Check() != nil {
		t.Errorf("%+v", c)
	}
	if w := do(t, h, "DELETE", "/api/ups/"+id, ""); w.Code != 200 || len(s.store.Get().UPS) != 0 {
		t.Error(w.Body)
	}
}

func TestLimits(t *testing.T) {
	s := upsServer(t)
	h := s.localOnly(s.api())
	now := time.Now().Add(-20 * time.Minute)
	at := func(m int) time.Time { return now.Add(time.Duration(m) * time.Minute) }
	temp := func(m int, v float64) { s.sensorReading("t1", "Rack", "Server room", "temperature", v, "°C", at(m)) }
	temp(0, 22)
	if w := do(t, h, "PUT", "/api/measure/limit", `{"key":"sensor:t1/temperature","limit":{"high":30,"minutes":3}}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	temp(1, 31)
	temp(2, 33)
	if len(s.store.Get().Alerts) != 0 {
		t.Error("told too early")
	}
	temp(4, 34)
	m := s.timeline.lasting("limit:sensor:t1/temperature")
	if m == nil || m.Text != "Temperature of Rack is above 30 °C" || !m.Time.Equal(at(1).UTC().Truncate(time.Millisecond)) || len(s.store.Get().Alerts) != 1 {
		t.Fatalf("%+v", m)
	}
	temp(5, 29.8) // not far enough below
	if s.timeline.lasting(m.Key) == nil {
		t.Error("over too early")
	}
	temp(6, 29)
	if s.timeline.lasting(m.Key) != nil || len(s.store.Get().Alerts) != 0 {
		t.Error("not over")
	}
	// Smoke needs no limit.
	s.sensorReading("s1", "Hall detector", "Hall", "smoke", 1, "", at(7))
	if m := s.timeline.lasting("limit:sensor:s1/smoke"); m == nil || m.Kind != MomentSmoke || m.Level != levelBad {
		t.Errorf("%+v", m)
	}
	w := do(t, h, "GET", "/api/measure/history?key=sensor:t1/temperature", "")
	var got map[string][]Point
	if json.Unmarshal(w.Body.Bytes(), &got); len(got["sensor:t1/temperature"]) != 6 {
		t.Error(w.Body)
	}
}

// TestPowerFlicker has a small battery whose time left is below the limit from the start.
func TestPowerFlicker(t *testing.T) {
	a := snmpUPS("0000000a", "1")
	a.Plan = PowerPlan{On: true, Clients: []int{100}, Left: 8}
	s := upsServer(t, a)
	p := &playedUPS{s: s, r: proto.UPSReport{ID: a.ID, Run: "r"}}
	now := time.Now()
	p.say(now.Add(-time.Hour), "OL", "120", "100", "280")
	p.say(now.Add(-10*time.Second), "OB", "0", "99", "270")
	if why := s.planReached(a, now); why != "" {
		t.Error("too early: ", why)
	}
	if why := s.planReached(a, now.Add(25*time.Second)); why == "" {
		t.Error("not reached")
	}
	p.say(now, "OB LB", "0", "20", "60")
	if s.planReached(a, now) == "" {
		t.Error("an empty battery has to wait")
	}
}
