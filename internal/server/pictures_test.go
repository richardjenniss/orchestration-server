package server

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/glpi/glpitest"
	"github.com/richardjenniss/orchestration-server/internal/netscan"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestPictures(t *testing.T) {
	s, ts := testServer(t)
	h, g := s.localOnly(s.api()), &glpitest.GLPI{Version: "12.0.3"}
	gs := httptest.NewServer(g)
	defer gs.Close()
	he := hello(uuidA, proto.ModeHypervisor, macA)
	he.Inventory.Serial = "S1"
	fakeClient(t, ts.URL, he, func(proto.Message) (any, string) { return nil, "" })
	if w := do(t, h, "POST", "/api/pictures/find", `{"client":100}`); w.Code == 200 || !strings.Contains(w.Body.String(), "set up") {
		t.Errorf("without GLPI: %d %s", w.Code, w.Body)
	}
	do(t, h, "PUT", "/api/glpi", `{"address":"`+gs.URL+`","user":"orch","password":"secret","allowHttp":true,"entity":-1}`)
	if w := do(t, h, "POST", "/api/pictures/find", `{"client":100}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"asset":null`) {
		t.Errorf("not in GLPI yet: %d %s", w.Code, w.Body)
	}
	g.Put("Computer", glpitest.Row{"name": "PC1", "serial": "S1", "entities_id": 4})
	g.Put("NetworkEquipment", glpitest.Row{"name": "sw", "serial": "N1", "entities_id": 0})
	s.store.Update(func(st *State) error {
		st.NetDevices = append(st.NetDevices, &NetDevice{ID: "n1", Access: netscan.Access{Address: "10.77.0.9", Port: 161, Version: "2c", Community: "x"}, Name: "sw", Serial: "N1"})
		return nil
	})
	var found struct {
		Asset struct {
			Type string
			ID   int
			URL  string
		}
		Page, Code string
	}
	w := do(t, h, "POST", "/api/pictures/find", `{"client":100}`)
	json.Unmarshal(w.Body.Bytes(), &found)
	if found.Asset.Type != "Computer" || !strings.HasPrefix(found.Asset.URL, gs.URL) || !strings.HasSuffix(found.Page, "/#picture/Computer/1") || found.Code == "" {
		t.Errorf("%s", w.Body)
	}
	if w := do(t, h, "POST", "/api/pictures/find", `{"device":"n1"}`); !strings.Contains(w.Body.String(), `"type":"NetworkEquipment"`) {
		t.Errorf("%s", w.Body)
	}

	var p bytes.Buffer
	png.Encode(&p, image.NewRGBA(image.Rect(0, 0, 30, 20)))
	const add = "/api/pictures?type=Computer&id=1&what=front&note=new+fan&client=100"
	if w := do(t, h, "POST", add, p.String()); w.Code != 200 {
		t.Fatal(w.Body)
	}
	d, l := g.Rows("Document"), g.Rows("Document_Item")
	if len(d) != 1 || !strings.HasPrefix(d[0]["name"].(string), "PC1, front, ") || d[0]["comment"] != "new fan" || d[0]["entities_id"] != 4.0 || !bytes.HasPrefix(g.File, []byte("\xff\xd8")) {
		t.Errorf("%v", d)
	}
	if len(l) != 1 || l[0]["itemtype"] != "Computer" || l[0]["items_id"] != 1.0 {
		t.Errorf("%v", l)
	}
	if w := do(t, h, "GET", "/api/pictures?type=Computer&id=1", ""); !strings.Contains(w.Body.String(), "data:image/jpeg") || !strings.Contains(w.Body.String(), `"more":0`) {
		t.Errorf("%s", w.Body)
	}
	for path, body := range map[string]string{add: "<svg/>", "/api/pictures?type=User&id=1": p.String(), "/api/pictures?type=Computer&id=77": p.String()} {
		if w := do(t, h, "POST", path, body); w.Code < 400 || len(g.Rows("Document")) != 1 {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}

	// The links in GLPI: added once, and changed with the address.
	host := func(name string) string {
		r := httptest.NewRequest("POST", "https://"+name+"/api/pictures/links", nil)
		r.RemoteAddr = "10.77.0.50:4000"
		w := httptest.NewRecorder()
		s.api().ServeHTTP(w, r)
		return w.Body.String()
	}
	for _, x := range [][2]string{{"10.77.0.1", `"changed":6`}, {"10.77.0.1", `"changed":0`}, {"orch.example.com", `"changed":6`}} {
		if got := host(x[0]); !strings.Contains(got, x[1]) {
			t.Errorf("%s: %s", x[0], got)
		}
	}
	if k := g.Rows("Link"); len(k) != 6 || k[0]["data"] != "" || k[0]["link"] != "https://orch.example.com/#picture/Computer/{{ ID }}" || len(g.Rows("Link_Itemtype")) != 6 {
		t.Errorf("%v", k)
	}
	if w := do(t, s.webHandler(), "POST", add, p.String()); w.Code != http.StatusUnauthorized {
		t.Errorf("%d without signing in", w.Code)
	}
}
