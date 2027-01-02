package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/glpi/glpitest"
	"github.com/richardjenniss/orchestration-server/internal/netscan"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// fakeClient connects like a client's agent and answers every command with f.
func fakeClient(t *testing.T, url string, h *proto.Hello, f func(proto.Message) (any, string)) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ws, _, err := websocket.Dial(ctx, strings.Replace(url, "http", "ws", 1)+"/agent", nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(h)
	var m proto.Message
	if wsjson.Write(ctx, ws, proto.Message{Type: proto.MsgHello, Data: b}) != nil || wsjson.Read(ctx, ws, &m) != nil || m.Err != "" {
		t.Fatalf("not accepted: %+v", m)
	}
	go func() {
		for {
			var m proto.Message
			if wsjson.Read(ctx, ws, &m) != nil {
				return
			}
			v, e := f(m)
			b, _ := json.Marshal(v)
			wsjson.Write(ctx, ws, proto.Message{Type: proto.MsgResult, ID: m.ID, Data: b, Err: e})
		}
	}()
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for range 500 {
		if f() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out: " + what)
}

func (s *Server) finished(n int) func() bool {
	return func() bool {
		l := s.glpiView(s.store.Get()).Tasks
		return len(l) == n && l[n-1].State != proto.JobWaiting && l[n-1].State != proto.JobRunning
	}
}

func TestGLPISettings(t *testing.T) {
	s, _ := testServer(t)
	h := s.localOnly(s.api())
	g := httptest.NewServer(&glpitest.GLPI{})
	defer g.Close()
	body := func(more string) string {
		return `{"address":"` + g.URL + `","user":"orch","allowHttp":true,"entity":-1` + more + `}`
	}
	if w := do(t, h, "PUT", "/api/glpi", body("")); w.Code != 400 {
		t.Error("saved without a password")
	}
	if w := do(t, h, "POST", "/api/glpi/test", strings.Replace(body(`,"password":"secret"`), "true", "false", 1)); !strings.Contains(w.Body.String(), `"problem":"plain"`) {
		t.Errorf("no question about encryption: %s", w.Body)
	}
	if w := do(t, h, "PUT", "/api/glpi", body(`,"password":"secret","appToken":"tok-1"`)); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if v := do(t, h, "GET", "/api/state", "").Body.String(); strings.Contains(v, "secret\"") || strings.Contains(v, "tok-1") || !strings.Contains(v, `"hasPassword":true,"hasAppToken":true`) {
		t.Error("the state shows secrets, or doesn't say that they are saved")
	}
	if w := do(t, h, "POST", "/api/glpi/test", body(`,"appToken":"(unchanged)"`)); !strings.Contains(w.Body.String(), `"Branch"`) {
		t.Errorf("the saved password was not used: %s", w.Body)
	}
	do(t, h, "PUT", "/api/glpi", body(`,"appToken":"(unchanged)"`))
	if x := s.store.Get().GLPI; x.Password != "secret" || x.AppToken != "tok-1" {
		t.Errorf("%+v", x)
	}
	// Another server must never get the saved password.
	if w := do(t, h, "PUT", "/api/glpi", `{"address":"http://evil.lan","user":"orch","appToken":"(unchanged)"}`); w.Code != 400 {
		t.Error("the saved password moved to another address")
	}
	for _, p := range []string{"/api/glpi/test", "/api/glpi/panel", "/api/net-devices"} {
		if w := do(t, s.webHandler(), "POST", p, "{}"); w.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d without signing in", p, w.Code)
		}
	}
}

func TestSendClientToGLPI(t *testing.T) {
	s, ts := testServer(t)
	h, g := s.localOnly(s.api()), &glpitest.GLPI{}
	gs := httptest.NewServer(g)
	defer gs.Close()
	hello := hello(uuidA, proto.ModeHypervisor, macA)
	hello.Inventory.Disks[0].Partitions = []proto.Partition{{Name: "sda3", BitLocker: &proto.BitLocker{KeyIDs: []string{testKeyID}}}}
	var asked proto.ReadRecord
	fakeClient(t, ts.URL, hello, func(m proto.Message) (any, string) {
		if m.Name != proto.CmdRecord {
			return nil, ""
		}
		json.Unmarshal(m.Data, &asked)
		return proto.Record{DrivesRead: true, Hardware: proto.Hardware{Serial: "S1", Model: "OptiPlex"}, Windows: []proto.Windows{{Hostname: "PC1", Product: "Windows", Keys: []proto.ProductKey{{Key: "AAA"}}}}}, ""
	})
	eventually(t, "connection", func() bool { return s.hub.get(100) != nil })
	if w := do(t, h, "POST", "/api/clients/100/record", "{}"); w.Code != 409 || !strings.Contains(w.Body.String(), "set up") {
		t.Errorf("without GLPI: %d %s", w.Code, w.Body)
	}
	if err := s.store.Update(func(st *State) error {
		st.BitLocker = []*BitLockerKey{{KeyIDs: []string{testKeyID}, Key: testKey, Client: 100}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	do(t, h, "PUT", "/api/glpi", `{"address":"`+gs.URL+`","user":"orch","password":"secret","allowHttp":true,"entity":-1}`)
	read := func() (id string, old int) {
		t.Helper()
		w := do(t, h, "POST", "/api/clients/100/record", `{"key":"typed"}`)
		var out struct {
			ID    string
			Match *struct{ ID int }
		}
		if json.Unmarshal(w.Body.Bytes(), &out) != nil || out.ID == "" {
			t.Fatal(w.Body)
		}
		if strings.Contains(w.Body.String(), testKey) {
			t.Error("the answer shows the BitLocker key")
		}
		if out.Match != nil {
			old = out.Match.ID
		}
		return out.ID, old
	}
	id, old := read()
	if len(asked.Keys) != 2 || asked.Keys[0] != "typed" || asked.Keys[1] != testKey || old != 0 {
		t.Errorf("%+v, match %d", asked, old)
	}
	if n := len(g.Rows("Computer")); n != 0 {
		t.Error("the preview added something")
	}
	send := func(id, more string) int {
		return do(t, h, "POST", "/api/clients/100/glpi", `{"record":"`+id+`","name":"PC1","windows":0,`+more+`}`).Code
	}
	if send("wrong", `"key":""`) != 409 || send(id, `"key":"BBB"`) != 400 || send(id, `"key":"AAA"`) != 200 {
		t.Error("wrong answers")
	}
	eventually(t, "transfer", s.finished(1))
	if l := g.Rows("Computer"); len(l) != 1 || l[0]["name"] != "PC1" {
		t.Fatalf("%v %+v", l, s.glpiView(s.store.Get()).Tasks)
	}
	if send(id, `"key":"AAA"`) != 409 {
		t.Error("the same preview was sent twice")
	}
	id, old = read()
	if old == 0 {
		t.Fatal("not recognized")
	}
	// Someone chose "add" although GLPI has it by now.
	send(id, `"old":0`)
	eventually(t, "second transfer", s.finished(2))
	if x := s.glpiView(s.store.Get()).Tasks[1]; x.State != proto.JobFailed || len(g.Rows("Computer")) != 1 {
		t.Errorf("%+v", x)
	}
	for _, e := range s.events.list() {
		if strings.Contains(e.What+e.Error, testKey) {
			t.Error("the log shows the BitLocker key")
		}
	}
}

func TestNetworkDevices(t *testing.T) {
	s, _ := testServer(t)
	h, g := s.localOnly(s.api()), &glpitest.GLPI{}
	gs := httptest.NewServer(g)
	defer gs.Close()
	do(t, h, "PUT", "/api/glpi", `{"address":"`+gs.URL+`","user":"orch","password":"secret","allowHttp":true,"entity":-1}`)
	w := do(t, h, "POST", "/api/net-devices", `{"address":"10.0.0.2","version":"2c","community":"hidden"}`)
	var out struct{ ID string }
	if json.Unmarshal(w.Body.Bytes(), &out); w.Code != 200 || !netDevIDRE.MatchString(out.ID) {
		t.Fatal(w.Body)
	}
	if do(t, h, "POST", "/api/net-devices", `{"address":"10.0.0.2","version":"2c","community":"x"}`).Code != 400 {
		t.Error("the same address twice")
	}
	if v := do(t, h, "GET", "/api/state", "").Body.String(); strings.Contains(v, "hidden") || !strings.Contains(v, `"hasCommunity":true`) {
		t.Error("the state shows the community")
	}
	p := "/api/net-devices/" + out.ID
	if do(t, h, "PUT", p, `{"address":"10.0.0.2","version":"1"}`).Code != 200 || s.store.Get().NetDevices[0].Community != "hidden" {
		t.Error("the saved community was lost")
	}
	if do(t, h, "PUT", p, `{"address":"10.9.9.9","version":"1"}`).Code != 400 {
		t.Error("the saved community moved to another address")
	}

	raw := &netscan.Device{Address: "10.0.0.2", Name: "sw1", Serial: "X1", VLANs: map[int]string{}, Ports: []*netscan.Port{{Index: 1, Role: netscan.Ethernet, Name: "gi1", MAC: "aa:00:00:00:00:01"}}}
	s.glpi.scans = map[string]*deviceScan{out.ID: {id: "a", raw: raw, dev: raw}}
	if do(t, h, "POST", p+"/send", `{"scan":"b","kind":"Switch"}`).Code != 409 || do(t, h, "POST", p+"/send", `{"scan":"a","kind":""}`).Code != 400 || do(t, h, "POST", p+"/send", `{"scan":"a","kind":"Switch"}`).Code != 200 {
		t.Error("wrong answers")
	}
	eventually(t, "device", s.finished(1))
	do(t, h, "POST", "/api/glpi/panel", `{"units":1,"ports":2,"kind":"RJ45 keystone"}`)
	eventually(t, "panel", s.finished(2))
	if len(g.Rows("NetworkEquipment")) != 1 || len(g.Rows("PassiveDCEquipment")) != 1 || s.store.Get().NetDevices[0].SentAt.IsZero() {
		t.Errorf("%+v", s.glpiView(s.store.Get()).Tasks)
	}

	// A backup brings it all back, and a damaged one is refused.
	b := do(t, h, "GET", "/api/backup", "").Body.String()
	if w := do(t, h, "POST", "/api/restore", strings.Replace(b, out.ID, "../x", 1)); w.Code != 400 {
		t.Error("a damaged list was restored")
	}
	if w := do(t, h, "POST", "/api/restore", b); w.Code != 200 || s.store.Get().GLPI.Password != "secret" {
		t.Error(w.Body)
	}
	if do(t, h, "DELETE", p, "").Code != 200 || len(s.store.Get().NetDevices) != 0 {
		t.Error("not deleted")
	}
}

// A network port without a cable has no address. The page needs an empty list for it, not null.
func TestRecordWithoutNulls(t *testing.T) {
	s, ts := testServer(t)
	h := s.localOnly(s.api())
	gs := httptest.NewServer(&glpitest.GLPI{})
	defer gs.Close()
	do(t, h, "PUT", "/api/glpi", `{"address":"`+gs.URL+`","url":"`+gs.URL+`","user":"orch","password":"secret","allowHttp":true,"entity":-1}`)
	fakeClient(t, ts.URL, hello(uuidA, proto.ModeHypervisor, macA), func(proto.Message) (any, string) {
		return proto.Record{DrivesRead: true, Hardware: proto.Hardware{Serial: "S1", Ports: []proto.HWPort{{Name: "eno1", IPs: []string{"10.77.0.100"}}, {Name: "enp4s0"}}}, Windows: []proto.Windows{{Hostname: "PC1"}}}, ""
	})
	until(t, "not connected", func() bool { return s.hub.get(100) != nil })
	w := do(t, h, "POST", "/api/clients/100/record", "{}")
	var out struct{ Record map[string]any }
	json.Unmarshal(w.Body.Bytes(), &out)
	if b, _ := json.Marshal(out.Record); w.Code != 200 || out.Record == nil || strings.Contains(string(b), "null") {
		t.Errorf("%d %s", w.Code, b)
	}
	dev := &netscan.Device{Ports: []*netscan.Port{{Name: "1"}}}
	if noNulls(dev); dev.Ports[0].IPs == nil || dev.Notes == nil {
		t.Errorf("%+v", dev)
	}
}
