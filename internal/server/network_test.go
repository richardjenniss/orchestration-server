package server

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/netscan"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func portOf(name string, in, out float64, macs ...string) netscan.PortTraffic {
	return netscan.PortTraffic{Name: name, Index: len(name) + int(name[len(name)-1]), Enabled: true, Up: true, SpeedMb: 1000, InPS: in, OutPS: out, MACs: macs}
}

func findLink(t *testing.T, l []netLink, key string) netLink {
	t.Helper()
	for _, x := range l {
		if x.Key == key {
			return x
		}
	}
	t.Fatalf("no link %s in %+v", key, l)
	return netLink{}
}

func TestNetworkLinks(t *testing.T) {
	s, _ := testServer(t)
	mac := func(i int) string { return fmt.Sprintf("aa:bb:cc:00:00:%02x", i) }
	st := &State{Settings: Settings{Interface: "02:00:00:00:00:01"}, NetDevices: []*NetDevice{{ID: "na", OnMap: true, Uplink: "ether1"}, {ID: "nb", OnMap: true}, {ID: "nc", OnMap: true}}}
	for i := 1; i <= 5; i++ {
		st.Clients = append(st.Clients, &Client{ID: i, BootMAC: strings.ToUpper(mac(i)), MACs: []string{mac(i)}})
	}
	server := []proto.NetRate{{MAC: "02:00:00:00:00:99", Up: true, SpeedMb: 1000}, {MAC: "02:00:00:00:00:01", Up: true, SpeedMb: 1000, TxPS: 118e6}}

	// Without any switch to ask, the machines themselves are enough.
	s.hub.conns[1] = &agentConn{status: &proto.Status{Host: proto.HostStatus{NICs: []proto.NetRate{{MAC: "11:11:11:11:11:11", Up: true, RxPS: 1}, {MAC: mac(1), Up: true, SpeedMb: 1000, RxPS: 95e6}}}}}
	s.win.m = map[sysID]*winConn{pcOf(2): {agentConn: &agentConn{}, status: &proto.WinStatus{NICs: []proto.NetRate{{MAC: "22:22:22:22:22:22", Up: true, SpeedMb: 2500}, {MAC: mac(77), Main: true, Up: true, SpeedMb: 100, TxPS: 1e6}}}}}
	l := s.buildLinks(st, nil, server)
	if x := findLink(t, l, "server"); x.Level != linkRed || x.Percent != 94.4 || x.Source != fromServer || x.FromPS != 118e6 {
		t.Errorf("server: %+v", x)
	}
	if x := findLink(t, l, "c1"); x.Level != linkAmber || x.Source != fromClient || x.Device != "" || x.Slow != "" {
		t.Errorf("client on our Linux: %+v", x)
	}
	if x := findLink(t, l, "c2"); x.Level != linkOK || x.Source != fromAgent || x.FromPS != 1e6 || x.Slow == "" {
		t.Errorf("PC with an agent: %+v", x)
	}
	if x := findLink(t, l, "c3"); x.Level != linkDown {
		t.Errorf("a client that is off: %+v", x)
	}

	// Three switches in a row: a, b, c. The server is on a, client 3 on c.
	own := map[string]string{"na": "0a:00:00:00:00:0a", "nb": "0a:00:00:00:00:0b", "nc": "0a:00:00:00:00:0c"}
	devs := map[string]*polled{
		"na": {own: []string{own["na"]}, ports: []netscan.PortTraffic{portOf("ether1", 5e6, 1e6, "99:99:99:99:99:99"), portOf("ether2", 0, 118e6, "02:00:00:00:00:01"), portOf("ether3", 1, 2, own["nb"], own["nc"], mac(1), mac(3))}},
		"nb": {own: []string{own["nb"]}, ports: []netscan.PortTraffic{portOf("p1", 2, 1, own["na"], "02:00:00:00:00:01", "99:99:99:99:99:99"), portOf("p2", 1, 2, own["nc"], mac(3)), portOf("p3", 0, 1e3, mac(1))}},
		"nc": {own: []string{own["nc"]}, ports: []netscan.PortTraffic{portOf("x1", 2, 1, own["na"], own["nb"], mac(1)), portOf("x2", 120e6, 7, mac(3))}},
	}
	for range 3 {
		l = s.buildLinks(st, devs, server)
	}
	if x := findLink(t, l, "c3"); x.Device != "nc" || x.Port != "x2" || x.Source != fromSwitch || x.Level != linkRed || x.FromPS != 120e6 {
		t.Errorf("a PC without an agent: %+v", x)
	}
	if x := findLink(t, l, "c1"); x.Device != "nb" || x.Port != "p3" || x.Source != fromClient || x.ToPS != 95e6 {
		t.Errorf("the client's own numbers go first: %+v", x)
	}
	if devs["nb"].missed < 3 || devs["na"].missed != 0 {
		t.Errorf("only the counters of b leave something out: %d, %d", devs["nb"].missed, devs["na"].missed)
	}
	if x := findLink(t, l, "i:na"); x.FromPS != 5e6 || x.Kind != linkInternet {
		t.Errorf("internet: %+v", x)
	}
	if x := findLink(t, l, "s:na:nb"); x.Port != "ether3" || x.PeerPort != "p1" {
		t.Errorf("%+v", x)
	}
	findLink(t, l, "s:nb:nc")
	if x := outward([]netLink{{Device: "a", Port: "1", Peer: "b", PeerPort: "2", ToPS: 5}, {Device: "b", Peer: "c", Port: "3"}}, "c"); x[0].Device != "b" || x[0].Port != "2" || x[0].FromPS != 5 || x[1].Device != "c" {
		t.Errorf("turned wrong: %+v", x)
	}
	for _, x := range l {
		if x.Key == "s:na:nc" {
			t.Error("a and c are not connected directly")
		}
	}
	if x := findLink(t, l, "c4"); x.Level != linkDown || x.Device != "" {
		t.Errorf("unknown and off: %+v", x)
	}
}

func TestNetworkAlarm(t *testing.T) {
	s, _ := testServer(t)
	if err := s.store.Update(func(st *State) error {
		st.Clients = append(st.Clients, &Client{ID: 7, Name: "pc", UUID: "u", MACs: []string{"aa:bb:cc:00:00:07"}, BootMAC: "aa:bb:cc:00:00:07"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	nic := &proto.NetRate{MAC: "aa:bb:cc:00:00:07", Up: true, SpeedMb: 1000, RxPS: 120e6}
	set := func(rx float64) {
		r := *nic
		r.RxPS = rx
		s.hub.conns[7] = &agentConn{status: &proto.Status{Host: proto.HostStatus{NICs: []proto.NetRate{r}}}}
	}
	open := func() bool { _, ok := s.store.Get().Alerts["network:c7"]; return ok }
	now := time.Now()
	set(120e6)
	for range 18 {
		s.measureNetwork(now)
		now = now.Add(netEvery)
	}
	if open() {
		t.Error("reported too early")
	}
	s.measureNetwork(now)
	if !open() {
		t.Error("not reported after three minutes")
	}
	set(1e6)
	s.measureNetwork(now.Add(netEvery))
	if !open() {
		t.Error("a short pause ended it")
	}
	s.measureNetwork(now.Add(netCalm + netEvery))
	if open() {
		t.Error("still open after it was over")
	}
	if n := len(s.net.history["c7"]); n != 21 {
		t.Error("history", n)
	}
}
