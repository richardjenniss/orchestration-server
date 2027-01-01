package server

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeNet struct {
	router, internet bool
	dns              map[string]int // the response code of each server, -1 for silence
	local            bool
}

func (f *fakeNet) probes() reachProbes {
	no := errors.New("no")
	return reachProbes{
		iface: func(string) (string, error) { return "eth0", nil },
		router: func(context.Context, string, netip.Addr, netip.Addr) error {
			return map[bool]error{false: no}[f.router]
		},
		dial: func(_ context.Context, _, addr string) error {
			if f.internet && addr == reachNames[1] { // the well-known addresses are blocked
				return nil
			}
			return no
		},
		dns: func(_ context.Context, server, name string) (dnsAnswer, error) {
			if server == "10.77.0.1" && strings.HasPrefix(name, "server.") {
				if !f.local {
					return dnsAnswer{}, no
				}
				return dnsAnswer{count: 1}, nil
			}
			c := f.dns[server]
			if c < 0 {
				return dnsAnswer{}, no
			}
			return dnsAnswer{code: c, took: 12 * time.Millisecond}, nil
		},
	}
}

func TestReachStates(t *testing.T) {
	c := defaultSettings()
	f := &fakeNet{local: true, dns: map[string]int{}}
	p := f.probes()
	v := p.check(t.Context(), c)
	if v.Internet.State != reachOff || v.DNS.State != reachOK || len(v.Servers) != 0 || !strings.Contains(v.DNS.Text, "names of your clients") {
		t.Errorf("nothing set up: %+v", v)
	}
	c.Router = "10.77.0.254"
	if v = p.check(t.Context(), c); v.Internet.State != reachBad || !strings.Contains(v.Internet.Text, "doesn't answer") {
		t.Errorf("router off: %+v", v)
	}
	f.router = true
	if v = p.check(t.Context(), c); v.Internet.State != reachBad || !strings.Contains(v.Internet.Text, "no internet behind it") {
		t.Errorf("no internet: %+v", v)
	}
	// A DNS server that fails is seen although the other one hides it.
	f.internet = true
	c.UpstreamDNS = []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}
	f.dns = map[string]int{"10.0.0.1": -1, "10.0.0.2": 3, "10.0.0.3": 5, "10.77.0.1": 3}
	v = p.check(t.Context(), c)
	if v.Internet.State != reachOK || v.DNS.State != reachOK || v.Servers[0].State != reachBad || v.Servers[1].State != reachOK || v.Servers[1].MS != 12 || v.Servers[2].State != reachBad {
		t.Errorf("%+v", v)
	}
	f.dns["10.77.0.1"] = 2
	if v = p.check(t.Context(), c); v.DNS.State != reachBad {
		t.Errorf("names don't resolve for clients: %+v", v.DNS)
	}
}

func TestReachFollowsSettings(t *testing.T) {
	s, _ := testServer(t)
	f := &fakeNet{local: true, router: true, internet: true, dns: map[string]int{}}
	s.online.probes = f.probes()
	s.store.Update(func(st *State) error { st.AdminHash = "x"; return nil })
	s.checkReach(t.Context())
	put := func(c Settings) {
		b, _ := json.Marshal(c)
		if w := do(t, s.localOnly(s.api()), "PUT", "/api/settings", string(b)); w.Code != 200 {
			t.Fatal(w.Body)
		}
	}
	c := s.store.Get().Settings
	c.Router = "10.77.0.254"
	put(c)
	if v := s.reachView(c); v.Internet.State != reachWaiting || len(v.Servers) != 1 || v.Servers[0].Address != c.Router {
		t.Errorf("an old result is shown for new settings: %+v", v)
	}
	s.reachApplied()
	<-s.online.kick
	s.checkReach(t.Context())
	if v := s.reachView(c); v.Internet.State != reachOK || v.Busy {
		t.Errorf("%+v", v)
	}
	put(c) // the same once more is checked again too
	if v := s.reachView(c); v.Internet.State != reachWaiting {
		t.Errorf("%+v", v)
	}
}

func TestOutages(t *testing.T) {
	s, _ := testServer(t)
	s.followOutage("internet", "The internet", reachItem{State: reachOK}, time.Now())
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	bad, good := reachItem{State: reachBad, Text: "The router 10.77.0.254 doesn't answer"}, reachItem{State: reachOK}
	step := func(min int, internet, dns reachItem) {
		s.followOutages(reachView{Internet: internet, DNS: dns}, t0.Add(time.Duration(min)*time.Minute))
	}
	open := func() []string { return s.store.Get().openAlerts(AlertInternet) }
	step(0, bad, bad)
	step(1, good, good) // too short to report
	step(2, bad, bad)
	step(4, bad, bad)
	if len(open()) != 0 {
		t.Fatal("reported too early")
	}
	step(5, bad, bad)
	if l := open(); len(l) != 1 || l[0] != "internet" {
		t.Fatalf("one problem should be one report: %v", l)
	}
	if !s.store.Get().Alerts["internet:internet"].Equal(t0.Add(2 * time.Minute)) {
		t.Error("the start of the outage is wrong")
	}
	s.online.outages = nil // the server restarts
	step(60, good, good)
	step(61, bad, good)
	step(62, good, good)
	if len(open()) != 1 {
		t.Error("one good check is not the end")
	}
	step(63, good, good)
	if len(open()) != 0 {
		t.Error("the end was missed")
	}
	// Without internet trouble, DNS counts by itself.
	step(70, good, bad)
	step(73, good, bad)
	if l := open(); len(l) != 1 || l[0] != "dns" {
		t.Errorf("%v", l)
	}
	step(74, good, reachItem{State: reachOff})
	if len(open()) != 0 {
		t.Error("still open after DNS was turned off")
	}
	for d, want := range map[time.Duration]string{20 * time.Second: "1 min", 183 * time.Minute: "3 h 3 min", 50 * time.Hour: "2 days and 2 h"} {
		if got := lasted(d); got != want {
			t.Errorf("%v: %s", d, got)
		}
	}
}

func fakeKea(t *testing.T, s *Server, answer func(command string, args map[string]any) string) {
	t.Helper()
	// The path of a socket is short, so it can't be below t.TempDir().
	d, err := os.MkdirTemp("", "kea")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	s.sys.Root = d
	p := s.sys.path(keaSocket)
	os.MkdirAll(filepath.Dir(p), 0o755)
	l, err := net.Listen("unix", p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			var in struct {
				Command   string
				Arguments map[string]any
			}
			json.NewDecoder(c).Decode(&in)
			c.Write([]byte(answer(in.Command, in.Arguments)))
			c.Close()
		}
	}()
}

func TestLeases(t *testing.T) {
	s, _ := testServer(t)
	now := time.Now().Unix()
	lease := func(ip, mac, name string, given int64, state int) m {
		return m{"ip-address": ip, "hw-address": mac, "hostname": name, "cltt": given, "valid-lft": 3600, "state": state, "subnet-id": 1}
	}
	all := []m{lease("10.77.0.101", macB, "printer.orch.lan.", now-60, 0), lease("10.77.0.100", macA, "", now-60, 0), lease("10.77.0.102", "", "", now-60, 1),
		lease("10.77.0.103", "00:00:00:00:00:03", "old", now-7200, 0), lease("10.77.0.104", "00:00:00:00:00:04", "done", now, 2)}
	deleted := ""
	fakeKea(t, s, func(c string, a map[string]any) string {
		if c == "lease4-del" {
			deleted, _ = a["ip-address"].(string)
			if deleted != "10.77.0.101" {
				return `{"result":3,"text":"IPv4 lease not found."}`
			}
			return `{"result":0,"text":"IPv4 lease deleted."}`
		}
		b, _ := json.Marshal(m{"result": 0, "arguments": m{"leases": all}})
		return string(b)
	})
	s.store.Update(func(st *State) error {
		reg(t, st, hello(uuidA, "hypervisor", macA), "")
		st.client(100).DNS.Servers = []string{"9.9.9.9"}
		return nil
	})
	s.hub.conns[100] = &agentConn{}
	h := s.localOnly(s.api())
	get := func() (v leasesView) {
		w := do(t, h, "GET", "/api/network/leases", "")
		if w.Code != 200 {
			t.Fatal(w.Body)
		}
		json.Unmarshal(w.Body.Bytes(), &v)
		return v
	}
	v := get()
	if len(v.Leases) != 3 || v.Total != 151 || v.Free != 148 {
		t.Fatalf("%+v", v)
	}
	if x := v.Leases[0]; x.Client != 100 || x.Kind != "client" || !x.InUse || x.Name != "client-100" {
		t.Errorf("client: %+v", x)
	}
	if x := v.Leases[1]; x.Name != "printer" || x.Kind != "" || x.InUse {
		t.Errorf("device: %+v", x)
	}
	if !v.Leases[2].Blocked {
		t.Errorf("declined: %+v", v.Leases[2])
	}
	for path, code := range map[string]int{"10.77.0.100": 409, "10.77.0.101": 200, "10.77.0.120": 409, "x": 400} {
		if w := do(t, h, "DELETE", "/api/network/leases/"+path, ""); w.Code != code {
			t.Errorf("release %s: %d %s", path, w.Code, w.Body)
		}
	}
	for _, x := range []struct {
		mac, ip string
		code    int
	}{{macB, "10.77.0.101", 200}, {macA, "10.77.0.100", 200}, {macA, "10.77.0.101", 409}, {"aa:bb:cc:00:00:77", "10.77.0.1", 400}, {"aa:bb:cc:00:00:77", "10.78.0.5", 400}, {"zz", "10.77.0.140", 400}, {"aa:bb:cc:00:00:77", "10.77.0.140", 200}, {"aa:bb:cc:00:00:78", "10.77.0.140", 400}} {
		if w := do(t, h, "PUT", "/api/network/reservations/"+x.mac, `{"address":"`+x.ip+`"}`); w.Code != x.code {
			t.Errorf("reserve %v: %d %s", x, w.Code, w.Body)
		}
	}
	if v = get(); len(v.Leases) != 4 || v.Free != 147 || !v.Leases[0].Reserved || v.Leases[3].Given != nil {
		t.Errorf("%+v", v)
	}
	// Kea refuses two entries for one machine, so the DNS servers go into the same one.
	b, err := keaConfig(s.store.Get(), "eth0")
	if err != nil {
		t.Fatal(err)
	}
	var conf struct {
		Dhcp4 struct {
			Subnet4 []struct{ Reservations []map[string]any }
		}
	}
	json.Unmarshal(b, &conf)
	n := 0
	for _, r := range conf.Dhcp4.Subnet4[0].Reservations {
		if r["hw-address"] == macA {
			n++
			if r["ip-address"] != "10.77.0.100" || r["option-data"] == nil {
				t.Errorf("%v", r)
			}
		}
	}
	if n != 1 {
		t.Errorf("%d entries for one machine", n)
	}
	// After a move to another network, the old reservations have no effect.
	s.store.Update(func(st *State) error {
		st.Settings.Address, st.Settings.DHCPStart, st.Settings.DHCPEnd = "10.88.0.1/24", "10.88.0.100", "10.88.0.200"
		return nil
	})
	if b, _ = keaConfig(s.store.Get(), "eth0"); strings.Contains(string(b), `"ip-address"`) {
		t.Error("a reservation outside the network went to Kea")
	}
	if v = get(); v.Leases[0].Problem == "" {
		t.Errorf("%+v", v.Leases[0])
	}
	if w := do(t, h, "DELETE", "/api/network/reservations/"+macB, ""); w.Code != 200 {
		t.Error(w.Body)
	}
}

func TestDNSQuestion(t *testing.T) {
	// Only the names are checked here. The question itself needs port 53.
	for _, n := range []string{"", "a..b", strings.Repeat("x", 64) + ".com"} {
		if _, err := dnsAsk(t.Context(), "127.0.0.1", n); err == nil {
			t.Errorf("%q was accepted", n)
		}
	}
	if !(dnsAnswer{code: 3}).found() || (dnsAnswer{code: 2}).found() {
		t.Error("only a working server can say that a name does not exist")
	}
}
