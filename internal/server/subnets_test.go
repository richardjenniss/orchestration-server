package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

const floor2 = `{"name":"Floor 2","network":"10.80.0.7/24","router":"10.80.0.1","dhcpStart":"10.80.0.100","dhcpEnd":"10.80.0.199","via":"10.77.0.254"}`

type keaNet struct {
	ID           uint32           `json:"id"`
	Subnet       string           `json:"subnet"`
	Relay        map[string]any   `json:"relay"`
	OptionData   []map[string]any `json:"option-data"`
	Reservations []map[string]any `json:"reservations"`
}

func keaNets(t *testing.T, s *State) []keaNet {
	t.Helper()
	b, err := keaConfig(s, "eth0")
	if err != nil {
		t.Fatal(err)
	}
	var v struct{ Dhcp4 struct{ Subnet4 []keaNet } }
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v.Dhcp4.Subnet4
}

func TestOtherNetworks(t *testing.T) {
	s := bootServer(t)
	h := s.api()
	if w := do(t, h, "POST", "/api/network/subnets", floor2); w.Code != 200 {
		t.Fatal(w.Body)
	}
	for name, change := range map[string][2]string{
		"same name":            {`"10.80.0.7/24"`, `"10.81.0.0/24"`},
		"the client network":   {`10.80.0.`, `10.77.0.`},
		"router elsewhere":     {`"router":"10.80.0.1"`, `"router":"10.81.0.1"`},
		"router in the range":  {`"router":"10.80.0.1"`, `"router":"10.80.0.150"`},
		"no way there":         {`"via":"10.77.0.254"`, `"via":""`},
		"way outside":          {`"via":"10.77.0.254"`, `"via":"10.99.0.1"`},
		"way is this server":   {`"via":"10.77.0.254"`, `"via":"10.77.0.1"`},
		"way in the range":     {`"via":"10.77.0.254"`, `"via":"10.77.0.120"`},
		"range upside down":    {`"dhcpStart":"10.80.0.100"`, `"dhcpStart":"10.80.0.200"`},
		"something in between": {`"10.80.0.1"`, `"10.80.0.1\nGateway=1.2.3.4"`},
	} {
		if w := do(t, h, "POST", "/api/network/subnets", strings.ReplaceAll(floor2, change[0], change[1])); w.Code == 200 {
			t.Errorf("%s was accepted", name)
		}
	}
	st := s.store.Get()
	n := st.Settings.Subnets[0]
	if n.Network != "10.80.0.0/24" || len(st.Settings.Subnets) != 1 {
		t.Fatalf("%+v", n)
	}
	k := keaNets(t, st)
	if len(k) != 2 || k[0].ID != 1 || k[1].ID != n.ID || k[1].Subnet != "10.80.0.0/24" || k[1].Relay != nil || k[1].OptionData[2]["data"] != "10.77.0.1" || k[1].OptionData[3]["data"] != "10.80.0.1" {
		t.Errorf("%+v", k)
	}
	if r := st.Settings.routes(); !strings.Contains(r, "Destination=10.80.0.0/24\nGateway=10.77.0.254\n") {
		t.Error(r)
	}
	if o, _, _, _, _ := bindFiles(st); !strings.Contains(o, "allow-query { localhost; 10.77.0.0/24; 10.80.0.0/24; }") {
		t.Error(o)
	}
	// The form for the client network doesn't know them, and they stay.
	b, _ := json.Marshal(defaultSettings())
	if w := do(t, h, "PUT", "/api/settings", string(b)); w.Code != 200 || len(s.store.Get().Settings.Subnets) != 1 {
		t.Error(w.Body, s.store.Get().Settings.Subnets)
	}
	overlap := defaultSettings()
	overlap.Address, overlap.DHCPStart, overlap.DHCPEnd = "10.80.0.2/16", "10.80.9.1", "10.80.9.9"
	b, _ = json.Marshal(overlap)
	if w := do(t, h, "PUT", "/api/settings", string(b)); w.Code == 200 {
		t.Error("the client network moved over another one")
	}
	if w := do(t, h, "PUT", "/api/network/reservations/"+macB, `{"address":"10.80.0.30"}`); w.Code != 200 && w.Code != 503 {
		t.Error(w.Body)
	}
	id := do(t, h, "PUT", "/api/network/subnets/"+jsonText(n.ID), strings.Replace(floor2, `"via"`, `"relay":"192.168.9.1","via"`, 1))
	if id.Code != 200 || keaNets(t, s.store.Get())[1].Relay == nil {
		t.Error(id.Body)
	}
	if w := do(t, h, "DELETE", "/api/network/subnets/"+jsonText(n.ID), ""); w.Code != 200 || len(s.store.Get().Settings.Subnets) != 0 {
		t.Error(w.Body)
	}
}

func jsonText(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestStaticAddress(t *testing.T) {
	s := bootServer(t)
	h := s.api()
	if w := do(t, h, "POST", "/api/network/subnets", floor2); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if err := s.store.Update(func(st *State) error {
		reg(t, st, hello("1c1c1c1c-2222-3333-4444-5555aaaabbbb", proto.ModeInventory, macB), "")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	put := func(body string) int { return do(t, h, "PUT", "/api/clients/100/network", body).Code }
	for _, bad := range []string{`10.77.0.20`, `10.77.0.0/24`, `10.77.0.255/24`, `10.77.0.1/24`, `10.77.0.20/25`, `10.77.0.20/24 orch.x=1`, `10.80.0.1/24`, `10.90.0.5/24`, `224.0.0.5/24`, s.store.Get().client(101).LastIP + "/24"} {
		if put(`{"static":{"address":"`+bad+`"}}`) == 200 {
			t.Errorf("%s was accepted", bad)
		}
	}
	if put(`{"static":{"address":"10.80.0.20/24","gateway":"10.77.0.254"}}`) == 200 {
		t.Error("a gateway in another network was accepted")
	}
	if put(`{"static":{"address":"10.80.0.20/24","gateway":"10.80.0.1"}}`) != 200 {
		t.Fatal("the address was refused")
	}
	st := s.store.Get()
	if b := st.client(100).bootScript("10.77.0.1", "f"); !strings.Contains(b, " orch.ip=10.80.0.20/24 orch.gw=10.80.0.1 ") {
		t.Error(b)
	}
	// The machine itself starts with DHCP, which gives it the same address.
	k := keaNets(t, st)
	if len(k[0].Reservations) != 0 || len(k[1].Reservations) != 1 || k[1].Reservations[0]["ip-address"] != "10.80.0.20" {
		t.Errorf("%+v", k)
	}
	if w := do(t, h, "PUT", "/api/clients/101/network", `{"static":{"address":"10.80.0.20/24","gateway":"10.80.0.1"}}`); w.Code == 200 {
		t.Error("two clients got the same address")
	}
	if put(`{"static":null}`) != 200 || s.store.Get().client(100).Static != nil {
		t.Error("it did not go back to DHCP")
	}
}

func TestAddressIsTriedFirst(t *testing.T) {
	s := bootServer(t)
	want := &proto.StaticNet{Address: "10.77.0.20/24"}
	try := func() {
		s.trials.set(100, &netTrial{id: "t1", client: 100, want: want, until: time.Now().Add(time.Minute)})
	}
	try()
	if s.netReport(100, &proto.Hello{}) || s.store.Get().client(100).Static != nil || !s.trials.running(100) {
		t.Error("a connection with the old address counted")
	}
	if s.netReport(100, &proto.Hello{NetFailed: "t1"}) || s.trials.running(100) || s.trials.view(100, time.Now()).Failed == "" {
		t.Error("the failure was not noted")
	}
	if s.netReport(100, &proto.Hello{NetTry: "t1"}) {
		t.Error("it was kept after it had failed")
	}
	try()
	if !s.netReport(100, &proto.Hello{NetTry: "t1"}) || s.store.Get().client(100).Static.Address != want.Address || s.trials.view(100, time.Now()) != nil {
		t.Error("the address was not saved")
	}
}
