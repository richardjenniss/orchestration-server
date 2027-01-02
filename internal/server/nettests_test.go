package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// testerPC is an end that only pretends to measure.
type testerPC struct {
	mu   sync.Mutex
	got  map[string]proto.StartNetTest
	done []string
	st   proto.Status
	fail string

	flow   *proto.NetFlow
	flows  int
	refuse string
}

func (m *testerPC) Do(_ context.Context, name string, data json.RawMessage) (json.RawMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if name == m.fail {
		return nil, errCanceledTask
	}
	switch name {
	case proto.CmdNetTest, proto.CmdNetAnswer:
		var t proto.StartNetTest
		if err := json.Unmarshal(data, &t); err != nil {
			return nil, err
		}
		if m.got == nil {
			m.got = map[string]proto.StartNetTest{}
		}
		m.got[name] = t
		m.st.NetTest = &proto.NetTestStatus{ID: t.ID, Kind: t.Kind, State: proto.JobRunning, Percent: 50}
	case proto.CmdNetFlow:
		m.flow = &proto.NetFlow{}
		m.flows++
		return nil, json.Unmarshal(data, m.flow)
	case proto.CmdNetFlowTry:
		if m.refuse != "" {
			return nil, errors.New(m.refuse)
		}
	default:
		m.done = append(m.done, name)
	}
	return nil, nil
}

func (m *testerPC) Status() proto.Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.st
}

func (m *testerPC) did(name string) func() bool {
	return func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		for _, x := range m.done {
			if x == name {
				return true
			}
		}
		return false
	}
}

func TestNetTests(t *testing.T) {
	s, _ := testServer(t)
	api := s.localOnly(s.api())
	a, b := &testerPC{}, &testerPC{}
	s.store.Update(func(st *State) error {
		for i, m := range []string{macA, macB} {
			st.Clients = append(st.Clients, &Client{ID: 100 + i, Name: "pc" + string(rune('a'+i)), BootMAC: m, MACs: []string{m}, Inventory: &proto.Inventory{NICs: []proto.NIC{{Name: "eno1", MAC: m}}}})
		}
		return nil
	})
	for i, m := range []*testerPC{a, b} {
		s.hub.conns[100+i] = &agentConn{local: m, mode: proto.ModeHypervisor, ip: "10.77.0.10" + string(rune('0'+i)), pending: map[string]chan proto.Message{}, status: &proto.Status{}}
	}
	for body, want := range map[string]string{
		`{"kind":"quick","peer_id":100}`:                                                "another machine",
		`{"kind":"quick","peer_id":7}`:                                                  "no such client",
		`{"kind":"quick","peer_id":101,"peer_nic":"02:02:02:02:02:02"}`:                 "no such network adapter",
		`{"kind":"rfc2544","peer_id":101,"sizes":[20]}`:                                 "frame size",
		`{"kind":"y1564","peer_id":101,"services":[{"cir":10,"size":512,"vlan":9999}]}`: "VLAN",
		`{"kind":"flood"}`: "no network test",
	} {
		if w := do(t, api, "POST", "/api/clients/100/nettest", body); w.Code < 400 || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	// Something runs beside it: that needs a yes.
	s.hub.conns[101].status = &proto.Status{VM: proto.VMStatus{State: proto.VMRunning}}
	body := `{"kind":"bert","peer_id":101,"limit_mb":500,"note":"new cable","nic":"","seconds":30,"key":"AAAA","peer_mac":"02:02:02:02:02:02"}`
	if w := do(t, api, "POST", "/api/clients/100/nettest", body); w.Code != 409 || !strings.Contains(w.Body.String(), `"force":true`) || !strings.Contains(w.Body.String(), "a VM runs on 101 (pcb)") {
		t.Fatal(w.Code, w.Body)
	}
	w := do(t, api, "POST", "/api/clients/100/nettest", strings.Replace(body, "{", `{"force":true,`, 1))
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	var id struct{ ID string }
	json.Unmarshal(w.Body.Bytes(), &id)
	near, far := a.got[proto.CmdNetTest], b.got[proto.CmdNetAnswer]
	if near.PeerMAC != macB || far.NIC != macB || near.NIC != macA || len(near.Key) != 32 || string(near.Key) != string(far.Key) || far.LimitMb != 500 || near.Pattern != 31 {
		t.Errorf("%+v\n%+v", near, far)
	}
	get := func() (x NetTest) {
		json.Unmarshal(do(t, api, "GET", "/api/nettests/"+id.ID, "").Body.Bytes(), &x)
		return x
	}
	if b := do(t, api, "GET", "/api/nettests/"+id.ID, "").Body.String(); strings.Contains(b, `"key"`) || !strings.Contains(b, "new cable") {
		t.Error("the key is in the answer, or the note isn't", b)
	}
	if w := do(t, api, "DELETE", "/api/nettests/"+id.ID, ""); w.Code != 409 {
		t.Error("a running test was deleted")
	}
	s.trackNet(100, a.Status().NetTest)
	if x := get(); x.Percent != 50 || x.State != proto.JobRunning || x.Beside == "" {
		t.Errorf("%+v", x)
	}
	// The end, with a server that started again in between.
	a.mu.Lock()
	a.st.NetTest.State, a.st.NetTest.Seconds = proto.JobPassed, 30
	a.st.NetTest.Result = &proto.NetResult{Kind: proto.NetBERT, State: proto.JobFailed, Text: "There were errors.", Facts: [][2]string{{"Link", "1 Gbit/s"}}, Tables: []proto.NetTable{{Title: "Result", Head: []string{"Direction", "Lost"}, Keys: 1, Rows: []proto.NetRow{{Cells: []string{"A to B", "3"}, State: proto.JobFailed}}}}}
	a.mu.Unlock()
	s.nettests.load(s.nettests.dir)
	s.trackNet(100, a.Status().NetTest)
	until(t, "the far end was not told", b.did(proto.CmdNetStop))
	s.trackNet(100, a.Status().NetTest)
	until(t, "the near end may not forget it", a.did(proto.CmdNetDone))
	if x := get(); x.State != proto.JobPassed || x.Result == nil || x.Result.State != proto.JobFailed {
		t.Errorf("%+v", x)
	}
	if b := do(t, api, "GET", "/api/nettests?client=101", "").Body.String(); !strings.Contains(b, `"outcome":"failed"`) || strings.Contains(b, "tables") {
		t.Error(b)
	}
	d, err := s.report(ReportNetTest+id.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := d.html(s.store.Get(), "A4"); err != nil || !strings.Contains(string(b), "FAIL") || !strings.Contains(string(b), "certified") || !strings.Contains(string(b), "new cable") {
		t.Error(err, string(b))
	}
	if w := do(t, api, "DELETE", "/api/nettests/"+id.ID, ""); w.Code != 200 || get().ID != "" {
		t.Error("not deleted")
	}

	// An end that can't start takes the other one with it.
	a.st, b.st, b.done, a.fail = proto.Status{}, proto.Status{}, nil, proto.CmdNetTest
	s.hub.conns[101].status = &proto.Status{}
	if w := do(t, api, "POST", "/api/clients/100/nettest", body); w.Code != 409 {
		t.Error(w.Code, w.Body)
	}
	until(t, "the far end waits", b.did(proto.CmdNetStop))

	// One that restarts has lost its test.
	s.nettests.put(&NetTest{ID: "x", Client: 100, At: time.Now().Add(-time.Minute), State: proto.JobRunning, Spec: &proto.StartNetTest{Kind: proto.NetLoop}}, true)
	s.trackNet(100, nil)
	if x := s.nettests.get("x"); x.State != proto.JobFailed {
		t.Errorf("%+v", x)
	}
	for i := range maxNetTests + 5 {
		s.nettests.put(&NetTest{ID: randomHex(4), At: time.Now().Add(time.Duration(i) * time.Second), State: proto.JobPassed, Spec: &proto.StartNetTest{}}, false)
	}
	if n := len(s.nettests.list(0)); n > maxNetTests {
		s.nettests.put(&NetTest{ID: "y", At: time.Now(), State: proto.JobPassed, Spec: &proto.StartNetTest{}}, true)
		if n = len(s.nettests.list(0)); n != maxNetTests {
			t.Error(n, "tests are kept")
		}
	}
}
