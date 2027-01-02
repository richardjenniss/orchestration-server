package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func flowClient() *Client {
	c := &Client{ID: 100, Name: "pca", BootMAC: macA, MACs: []string{macA}, LastIP: "10.77.0.100", Inventory: &proto.Inventory{NICs: []proto.NIC{{Name: "eno1", MAC: macA}, {Name: "eno2", MAC: macB}}}}
	c.first().Config.NICs = []proto.VMNIC{{Adapter: macA, MAC: "52:54:00:aa:00:01"}}
	return c
}

func TestFlowSettings(t *testing.T) {
	c := flowClient()
	vm := proto.FlowSource{Guest: "52:54:00:aa:00:01"}
	for want, f := range map[string]ClientFlow{
		"at least one network adapter": {On: true, Here: true},
		"at least one NetFlow server":  {On: true, Sources: []proto.FlowSource{vm}},
		"no such network adapter":      {On: true, Here: true, Sources: []proto.FlowSource{{MAC: "02:02:02:02:02:02"}}},
		"a chosen VM":                  {On: true, Here: true, Sources: []proto.FlowSource{{Guest: "52:54:00:aa:00:02"}}},
		"connected to this server":     {On: true, Here: true, Sources: []proto.FlowSource{{MAC: macA, Listen: true}}},
		"chosen twice":                 {On: true, Here: true, Sources: []proto.FlowSource{{MAC: macB}, {MAC: macB, Listen: true}}},
		"not an address":               {On: true, Targets: []string{"a b"}, Sources: []proto.FlowSource{vm}},
	} {
		if err := c.checkFlow(&f); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", want, err)
		}
	}
	f := ClientFlow{On: true, Here: true, Targets: []string{" 10.0.0.5 ", ""}, Sources: []proto.FlowSource{vm, {MAC: macB, Listen: true}}}
	if err := c.checkFlow(&f); err != nil || len(f.Targets) != 1 || f.Targets[0] != "10.0.0.5:9995" || f.Version != proto.FlowV9 {
		t.Errorf("%+v %v", f, err)
	}
	c.first().Config.NICs[0].Adapter = macB
	if err := c.checkFlow(&f); err == nil || !strings.Contains(err.Error(), "uses that adapter") {
		t.Error(err)
	}
}

// The NetFlow server with a client that reports to it.
func TestFlowServer(t *testing.T) {
	s, h, _ := serviceServer(t)
	api := s.localOnly(s.api())
	v := newService(svcFlow)
	v.Storage, v.Template = "s00000001", "t00000001"
	if err := s.addService(v, "netflow", "10.77.0.22"); err != nil {
		t.Fatal(err)
	}
	pc := &testerPC{}
	s.store.Update(func(st *State) error { st.Clients = append(st.Clients, flowClient()); return nil })
	s.hub.conns[100] = &agentConn{local: pc, mode: proto.ModeHypervisor, version: Version, ip: "10.77.0.100", pending: map[string]chan proto.Message{}, status: &proto.Status{}}

	body := `{"on":true,"here":true,"targets":["192.0.2.9:2055"],"sources":[{"mac":"` + macB + `","listen":true}],"version":10,"sampling":10}`
	if w := do(t, api, "PUT", "/api/clients/100/netflow", body); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	told := func(want ...string) func() bool {
		return func() bool {
			s.followFlows(s.store.Get())
			pc.mu.Lock()
			defer pc.mu.Unlock()
			return pc.flow != nil && strings.Join(pc.flow.Targets, " ") == strings.Join(want, " ")
		}
	}
	waitFor(t, "the client gets its settings", told("192.0.2.9:2055"))
	// The server is there only now, and then it moves.
	s.store.Update(func(st *State) error { st.service(v.ID).State = svcReady; return nil })
	waitFor(t, "the client learns of the NetFlow server", told("10.77.0.22:9995", "192.0.2.9:2055"))
	s.store.Update(func(st *State) error { st.service(v.ID).Address = "10.77.0.23"; return nil })
	waitFor(t, "the client follows its new address", told("10.77.0.23:9995", "192.0.2.9:2055"))
	n := pc.flows
	s.followFlows(s.store.Get())
	if pc.flows != n {
		t.Error("the same settings were sent again")
	}

	st := s.store.Get()
	in, err := st.flowSetup(st.service(v.ID))
	if err != nil || !strings.Contains(in["NAMES"], "10.77.0.100 pca\n") || in["DAYS"] != "30" || in["LDAP_URL"] != "" {
		t.Errorf("%v %v", in, err)
	}
	if x := st.flowView(st.service(v.ID)); len(x.Senders) != 1 || x.Senders[0].Name != "pca" {
		t.Errorf("%+v", x)
	}
	if err := st.checkServices(); err != nil {
		t.Error(err)
	}
	before := st.wanted(st.service(v.ID))["app"]
	if w := do(t, api, "PUT", "/api/services/"+v.ID, `{"host":"netflow","address":"10.77.0.23","cores":2,"memoryMb":2048,"netflow":{"days":90,"gb":30},"rights":[{"group":"administrators","profile":"Viewer"}]}`); w.Code != 200 {
		t.Error(w.Code, w.Body)
	}
	st = s.store.Get()
	if x := st.service(v.ID); x.Flow.Days != 90 || len(x.Flow.Rights) != 1 || st.wanted(x)["app"] == before {
		t.Errorf("%+v", x.Flow)
	}
	if w := do(t, api, "PUT", "/api/services/"+v.ID, `{"host":"netflow","address":"10.77.0.23","cores":2,"memoryMb":2048,"netflow":{"days":90,"gb":39}}`); w.Code == 200 {
		t.Error("the reports may fill the whole disk")
	}

	// The test says what each server does.
	h.mu.Lock()
	h.on[v.ID] = proto.StartCT{}
	h.seen = "SEEN 1798876123"
	h.mu.Unlock()
	pc.mu.Lock()
	pc.refuse = "192.0.2.9:2055 nothing listens at this port"
	pc.mu.Unlock()
	w := do(t, api, "POST", "/api/clients/100/netflow/test", "")
	var l []struct{ Name, State, Text string }
	json.Unmarshal(w.Body.Bytes(), &l)
	if len(l) != 2 || l[0].State != "ok" || l[1].State != "bad" || l[1].Text != "nothing listens at this port" {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if h.ran("FROM='10-77-0-100'") != 1 {
		t.Error("nobody asked the NetFlow server")
	}
}
