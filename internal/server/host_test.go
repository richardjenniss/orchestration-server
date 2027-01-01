package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/glpi/glpitest"
)

func TestSystemDrive(t *testing.T) {
	usb := `{"blockdevices":[{"name":"sdb1","type":"part","size":900,"model":null,"tran":null,"children":[{"name":"sdb","type":"disk","size":8000,"model":"Ultra Fit ","tran":"usb"}]}]}`
	if d := parseSystemDrive([]byte(usb)); d == nil || *d != (SystemDrive{Name: "sdb", Model: "Ultra Fit", Size: 8000, Kind: "usb"}) {
		t.Errorf("%+v", d)
	}
	disc := `{"blockdevices":[{"name":"sr0","type":"rom","size":700,"model":"DVD","tran":"sata"}]}`
	if d := parseSystemDrive([]byte(disc)); d == nil || !d.Disc {
		t.Errorf("%+v", d)
	}
	if parseSystemDrive([]byte(`{"blockdevices":[]}`)) != nil || parseSystemDrive(nil) != nil {
		t.Error("a drive out of nothing")
	}
}

func TestServiceStates(t *testing.T) {
	l := serviceStates("active\nfailed\nactive\ninactive\n")
	if len(l) != 4 || l[1] != (ServiceState{Name: "DNS (BIND)", State: "failed"}) || l[3].State != "inactive" {
		t.Errorf("%+v", l)
	}
	if len(serviceStates("")) != 0 {
		t.Error("states out of nothing")
	}
}

func TestServerPages(t *testing.T) {
	s, _ := testServer(t)
	s.host.inventory()
	s.host.sample()
	h := s.localOnly(s.api())
	var v stateView
	if err := json.Unmarshal(do(t, h, "GET", "/api/state", "").Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.Host.Status.MemTotal == 0 || v.Host.Inventory == nil || v.Host.Inventory.Threads == 0 || v.Host.Notices == nil {
		t.Errorf("%+v", v.Host)
	}
	var l []HostSample
	if json.Unmarshal(do(t, h, "GET", "/api/server/history", "").Body.Bytes(), &l); len(l) != 1 || l[0].Mem == 0 {
		t.Errorf("%+v", l)
	}
	for _, p := range []string{"refresh", "record", "glpi"} {
		if w := do(t, s.webHandler(), "POST", "/api/server/"+p, "{}"); w.Code != 401 {
			t.Errorf("%s: %d without signing in", p, w.Code)
		}
	}
}

func TestSendServerToGLPI(t *testing.T) {
	s, _ := testServer(t)
	h, g := s.localOnly(s.api()), &glpitest.GLPI{}
	gs := httptest.NewServer(g)
	defer gs.Close()
	if w := do(t, h, "POST", "/api/server/record", "{}"); w.Code != 409 || !strings.Contains(w.Body.String(), "set up") {
		t.Errorf("without GLPI: %d %s", w.Code, w.Body)
	}
	do(t, h, "PUT", "/api/glpi", `{"address":"`+gs.URL+`","user":"orch","password":"secret","allowHttp":true,"entity":-1}`)
	var out struct{ ID string }
	if w := do(t, h, "POST", "/api/server/record", "{}"); json.Unmarshal(w.Body.Bytes(), &out) != nil || out.ID == "" {
		t.Fatal(w.Body)
	}
	if w := do(t, h, "POST", "/api/server/glpi", `{"record":"`+out.ID+`","name":"orchestration-server","windows":-1,"key":""}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	eventually(t, "transfer", s.finished(1))
	if l := g.Rows("Computer"); len(l) != 1 || l[0]["name"] != "orchestration-server" {
		t.Errorf("%v %+v", l, s.glpiView(s.store.Get()).Tasks)
	}
}
