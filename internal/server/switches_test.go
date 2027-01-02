package server

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/netscan"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/switches"
)

// labSwitches is a controller with two switches. Client 100 is on "b", which
// hangs on port 1 of "a". The router is on port 8 of "a".
type labSwitches struct {
	mu      sync.Mutex
	l       switches.Login
	d       []*switches.Device
	down    bool
	changed func()
}

const labPC, labVM = "aa:bb:cc:00:00:01", "52:54:00:00:00:01"

func newLabSwitches() *labSwitches {
	p := func(n string, macs ...string) switches.Port {
		return switches.Port{ID: n, Name: "Port " + n, Up: true, Enabled: true, Untagged: 1, MACs: macs}
	}
	known := map[int]string{1: ""}
	return &labSwitches{d: []*switches.Device{
		{ID: "a", Name: "Rack", Address: "10.0.0.2", Own: []string{"0a:00:00:00:00:0a"}, VLANs: known, Ports: []switches.Port{p("1", "0a:00:00:00:00:0b", labPC), p("8", "99:99:99:99:99:99")}},
		{ID: "b", Name: "Desk", Address: "10.0.0.3", Own: []string{"0a:00:00:00:00:0b"}, VLANs: known, Ports: []switches.Port{p("1", "0a:00:00:00:00:0a", "99:99:99:99:99:99"), p("2", labPC), p("3")}},
	}}
}

func (f *labSwitches) Read(context.Context) ([]*switches.Device, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return nil, errors.New("no answer")
	}
	var l []*switches.Device
	b, _ := json.Marshal(f.d)
	json.Unmarshal(b, &l)
	return l, nil
}

func (f *labSwitches) Change(_ context.Context, c switches.Change) (done switches.Done, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return done, errors.New("no answer")
	}
	for _, d := range f.d {
		if _, ok := d.VLANs[c.VLAN]; c.On && d.ID == c.Device && !ok {
			d.VLANs[c.VLAN], done.Created = c.Name, true
		}
		for _, id := range c.Ports {
			if p := d.Port(id); d.ID == c.Device && slices.Contains(p.Tagged, c.VLAN) != c.On {
				if p.Tagged = slices.DeleteFunc(p.Tagged, func(v int) bool { return v == c.VLAN }); c.On {
					p.Tagged = append(p.Tagged, c.VLAN)
				}
				done.Ports = append(done.Ports, id)
			}
		}
	}
	if !c.On && c.Undo != nil && c.Undo.Created {
		delete(f.d[0].VLANs, c.VLAN)
	}
	if c.On && f.changed != nil {
		f.changed()
	}
	return done, nil
}

func (f *labSwitches) CanWrite(context.Context) (string, error) { return "", nil }
func (f *labSwitches) Login() switches.Login                    { return f.l }
func (f *labSwitches) Close()                                   {}

func (f *labSwitches) tagged(dev int, port string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := json.Marshal(f.d[dev].Port(port).Tagged)
	return string(b)
}

func switchLab(t *testing.T) (*Server, *labSwitches, func(method, path, body string) string) {
	s, _ := testServer(t)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	s.ctx = ctx
	f := newLabSwitches()
	s.sw.watch = switchWaits{settle: 200 * time.Millisecond, watch: 100 * time.Millisecond, lost: 60 * time.Millisecond, step: 10 * time.Millisecond, undo: time.Second}
	s.sw.open = func(_ context.Context, l switches.Login) (switches.Switch, error) { f.l = l; return f, nil }
	if err := s.store.Update(func(st *State) error {
		c := &Client{ID: 100, Name: "PC", BootMAC: labPC, MACs: []string{labPC}, Inventory: &proto.Inventory{Threads: 4, NICs: []proto.NIC{{MAC: labPC, Name: "eth0"}}}}
		c.first().Config = proto.VMConfig{NICs: []proto.VMNIC{{Adapter: labPC, Model: "virtio", MAC: labVM}}}
		st.Clients, st.VLANs = []*Client{c}, []VLANName{{20, "Office"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	api := s.api()
	call := func(method, path, body string) string {
		t.Helper()
		w := do(t, api, method, path, body)
		if w.Code != 200 {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return w.Body.String()
	}
	call("POST", "/api/switches", `{"kind":"unifi","address":"10.0.0.9","apiKey":"very-secret"}`)
	s.pollSwitches()
	return s, f, call
}

func (s *Server) setVLAN(v int, sw string) {
	s.store.Update(func(st *State) error {
		n := &st.client(100).first().Config.NICs[0]
		n.VLAN, n.Switch = v, sw
		return nil
	})
	s.followSwitches(s.ctx)
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !f(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("waited in vain: " + what)
		}
	}
}

func (s *Server) useState() string {
	v := s.switchesView(s.store.Get())
	if len(v.Uses) != 1 {
		return ""
	}
	return v.Uses[0].State
}

func TestSwitchFollowsVLAN(t *testing.T) {
	s, f, call := switchLab(t)
	st := s.store.Get()
	if l := st.mapDevices(); len(l) != 2 || l[0].Name != "Rack" || l[1].Address != "10.0.0.3" {
		t.Fatalf("%+v", l)
	}
	if b := call("GET", "/api/state", ""); strings.Contains(b, "very-secret") || !strings.Contains(b, `"text":"Desk, port 2","can":true`) {
		t.Error("the page needs the port, and never the key", b)
	}

	// Before saving, and then with it.
	var p switchPlan
	json.Unmarshal([]byte(call("POST", "/api/switches/preview", `{"client":100,"kind":"vm","nics":[{"adapter":"`+labPC+`","vlan":20,"switch":"port"}]}`)), &p)
	if len(p.Changes) != 1 || p.Changes[0] != "Desk, port 2: add VLAN 20 tagged, keep VLAN 1 untagged" || len(p.Notes) != 1 || len(p.Problems)+len(p.Remove) != 0 {
		t.Errorf("%+v", p)
	}
	if f.tagged(1, "2") != "null" {
		t.Error("a preview changed something")
	}
	s.setVLAN(20, proto.SwitchPort)
	waitFor(t, "ok", func() bool { return s.useState() == markOK })
	if f.tagged(1, "2") != "[20]" || f.tagged(0, "1") != "null" || f.d[0].VLANs[20] != "Office" {
		t.Errorf("%+v", f.d)
	}
	if l := s.store.Get().PortVLANs; len(l) != 1 || !l[0].Created || l[0].Port != "2" || l[0].Client != 100 {
		t.Errorf("%+v", l)
	}

	// The way to the router: both ends of the cable, and the router's port.
	s.setVLAN(20, proto.SwitchRouter)
	if v := s.switchesView(s.store.Get()); len(v.Uses[0].Hand) != 1 || !strings.Contains(v.Uses[0].Hand[0], "port to the internet") {
		t.Errorf("%+v", v.Uses)
	}
	s.store.Update(func(st *State) error { st.Switches[0].Found[0].Uplink = "Port 8"; return nil })
	s.followSwitches(s.ctx)
	waitFor(t, "router", func() bool { return s.useState() == markOK && f.tagged(0, "8") == "[20]" })
	if f.tagged(1, "1") != "[20]" || f.tagged(0, "1") != "[20]" || f.tagged(1, "3") != "null" {
		t.Errorf("%+v", f.d)
	}

	// Somebody takes it off on the switch: it comes back.
	waitFor(t, "the work is over", func() bool { return len(s.store.Get().PortVLANs) == 4 })
	f.mu.Lock()
	f.d[1].Ports[1].Tagged = nil
	f.mu.Unlock()
	s.readSwitch(s.ctx, s.store.Get().Switches[0].ID)
	s.followSwitches(s.ctx)
	waitFor(t, "set again", func() bool { return f.tagged(1, "2") == "[20]" })
	waitFor(t, "ok again", func() bool { return s.useState() == markOK })

	// A client that is off keeps its VLAN, another VLAN leaves the old one over.
	f.mu.Lock()
	macs := [2][]string{f.d[0].Ports[0].MACs, f.d[1].Ports[1].MACs}
	f.d[0].Ports[0].MACs, f.d[1].Ports[1].MACs = macs[0][:1], nil
	f.mu.Unlock()
	look := func() {
		id := s.store.Get().Switches[0].ID
		d, err := s.readSwitch(s.ctx, id)
		s.feedMap(id, d, err)
	}
	look()
	if v := s.switchesView(s.store.Get()); len(v.Unused) != 0 || v.Uses[0].State != "waiting" {
		t.Errorf("%+v", v)
	}
	f.mu.Lock()
	f.d[0].Ports[0].MACs, f.d[1].Ports[1].MACs = macs[0], macs[1]
	f.mu.Unlock()
	look()
	json.Unmarshal([]byte(call("POST", "/api/switches/preview", `{"client":100,"kind":"vm","nics":[]}`)), &p)
	if len(p.Remove) != 4 || len(p.Changes) != 0 {
		t.Errorf("%+v", p)
	}
	s.setVLAN(0, "")
	v := s.switchesView(s.store.Get())
	if len(v.Unused) != 4 {
		t.Fatalf("%+v", v)
	}
	var ids []string
	for _, x := range v.Unused {
		ids = append(ids, x.ID)
	}
	b, _ := json.Marshal(map[string]any{"ids": ids})
	call("POST", "/api/switches/unused", string(b))
	waitFor(t, "taken off", func() bool { return len(s.store.Get().PortVLANs) == 0 })
	if _, known := f.d[0].VLANs[20]; known || f.tagged(1, "2") != "[]" {
		t.Errorf("%+v", f.d)
	}
}

func TestSwitchUndo(t *testing.T) {
	s, f, call := switchLab(t)
	// The client is gone right after the change.
	s.hub.mu.Lock()
	s.hub.conns[100] = &agentConn{}
	s.hub.mu.Unlock()
	f.changed = func() { s.hub.mu.Lock(); delete(s.hub.conns, 100); s.hub.mu.Unlock() }
	s.setVLAN(20, proto.SwitchPort)
	waitFor(t, "undone", func() bool { return s.useState() == markFailed && f.tagged(1, "2") == "[]" })
	waitFor(t, "the VLAN is gone", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.d[0].VLANs) == 1 })
	if v := s.switchesView(s.store.Get()); !strings.Contains(v.Uses[0].Error, "stopped answering") || len(s.store.Get().PortVLANs) != 0 {
		t.Errorf("%+v", v)
	}
	s.followSwitches(s.ctx)
	time.Sleep(30 * time.Millisecond)
	if f.tagged(1, "2") != "[]" {
		t.Error("what failed must wait for somebody")
	}

	// Try again. Now the switch itself is gone for a moment.
	f.mu.Lock()
	f.changed = func() {
		f.down = true
		time.AfterFunc(300*time.Millisecond, func() { f.mu.Lock(); f.down, f.changed = false, nil; f.mu.Unlock() })
	}
	f.mu.Unlock()
	s.sw.work.Lock() // the last work is over
	s.sw.work.Unlock()
	call("POST", "/api/switches/retry", "")
	waitFor(t, "failed again", func() bool { return f.tagged(1, "2") == "[20]" })
	waitFor(t, "undone again", func() bool { return f.tagged(1, "2") == "[]" })
}

func TestSwitchBackup(t *testing.T) {
	s, _, _ := switchLab(t)
	s.store.Update(func(st *State) error {
		st.Switches = append(st.Switches, &SwitchLogin{ID: "w00000001", Login: switches.Login{Kind: switches.KindSNMP, SNMP: &netscan.Access{Address: "10.0.0.4", Version: "2c", Community: "write-it"}}})
		return nil
	})
	b, err := s.settingsBackup("")
	if err != nil || strings.Contains(string(b), "very-secret") || strings.Contains(string(b), "write-it") || !strings.Contains(string(b), "10.0.0.9") {
		t.Error("the backup without a password", err)
	}
	var st State
	if json.Unmarshal(b, &st); st.checkSwitches() != nil {
		t.Error("and it must be readable again")
	}
	if s.store.Get().Switches[0].APIKey != "very-secret" {
		t.Error("the backup changed the settings")
	}
}
