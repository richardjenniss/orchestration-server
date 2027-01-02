package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/glpi"
	"github.com/richardjenniss/orchestration-server/internal/glpi/glpitest"
	"github.com/richardjenniss/orchestration-server/internal/netscan"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/zabbix"
)

// fakeZabbix answers as much of the API as this server uses between deployments.
type fakeZabbix struct {
	mu     sync.Mutex
	next   int
	rows   map[string][]m // by kind: host, item, ...
	values []m
	calls  []string
	down   bool
}

func (z *fakeZabbix) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	z.mu.Lock()
	defer z.mu.Unlock()
	var in struct {
		Method string
		Params json.RawMessage
	}
	json.NewDecoder(r.Body).Decode(&in)
	if z.down {
		http.Error(w, "down", 503)
		return
	}
	z.calls = append(z.calls, in.Method)
	var p m
	json.Unmarshal(in.Params, &p)
	kind, what, _ := strings.Cut(in.Method, ".")
	id := map[string]string{"hostgroup": "groupid", "usergroup": "usrgrpid", "problem": "objectid"}[kind]
	if id == "" {
		id = kind + "id"
	}
	var out any
	refuse := ""
	switch {
	case in.Method == "user.login":
		out = "token"
	case in.Method == "history.push":
		var l []m
		json.Unmarshal(in.Params, &l)
		data := []m{}
		for _, v := range l {
			known := slices.ContainsFunc(z.rows["item"], func(i m) bool { return i["key_"] == v["key"] && i["new"] != true })
			for _, i := range z.rows["item"] {
				if i["key_"] == v["key"] {
					delete(i, "new") // the next time it knows the item
				}
			}
			if !known {
				data = append(data, m{"error": "No permissions to referred object or it does not exist."})
				continue
			}
			z.values = append(z.values, v)
			data = append(data, m{})
		}
		out = m{"response": "success", "data": data}
	case in.Method == "history.get":
		l := []m{}
		for _, v := range z.values {
			l = append(l, m{"clock": fmt.Sprintf("%.0f", v["clock"]), "ns": "0", "value": v["value"]})
		}
		out = l
	case what == "get":
		l := []m{}
		filter, _ := p["filter"].(m)
	rows:
		for _, x := range z.rows[kind] {
			for k, want := range filter {
				if names, ok := want.([]any); ok && !slices.Contains(names, x[k]) || !ok && fmt.Sprint(want) != fmt.Sprint(x[k]) {
					continue rows
				}
			}
			if h := p["hostids"]; h != nil && x["hostid"] != h {
				continue
			}
			l = append(l, x)
		}
		out = l
	case what == "create":
		if kind == "host" && slices.ContainsFunc(z.rows["host"], func(x m) bool { return x["name"] == p["name"] }) {
			refuse = fmt.Sprintf(`Host with the same visible name "%s" already exists.`, p["name"])
			break
		}
		z.next++
		p[id] = fmt.Sprint(z.next)
		p["new"], p["status"], p["items"] = true, "0", "0"
		if l, ok := p["templates"].([]any); ok {
			for _, t := range z.rows["template"] {
				if t["templateid"] == l[0].(m)["templateid"] {
					p["parentTemplates"] = []m{t}
				}
			}
		}
		z.rows[kind] = append(z.rows[kind], p)
		out = m{id + "s": []any{p[id]}}
	case what == "update":
		for _, x := range z.rows[kind] {
			if x[id] == p[id] {
				for k, v := range p {
					x[k] = v
				}
				x["status"] = fmt.Sprint(x["status"])
			}
		}
		out = m{}
	case what == "delete":
		var ids []string
		json.Unmarshal(in.Params, &ids)
		z.rows[kind] = slices.DeleteFunc(z.rows[kind], func(x m) bool { return x[id] == ids[0] })
		out = m{}
	}
	if refuse != "" {
		json.NewEncoder(w).Encode(m{"error": m{"code": -32602, "message": "Invalid params.", "data": refuse}})
		return
	}
	json.NewEncoder(w).Encode(m{"result": out})
}

func (z *fakeZabbix) host(name string) m {
	z.mu.Lock()
	defer z.mu.Unlock()
	for _, x := range z.rows["host"] {
		if x["host"] == name {
			return x
		}
	}
	return nil
}

func (z *fakeZabbix) called(what string) (n int) {
	z.mu.Lock()
	defer z.mu.Unlock()
	for _, c := range z.calls {
		if c == what {
			n++
		}
	}
	z.calls = nil
	return n
}

func zabbixServer(t *testing.T) (*Server, *fakeZabbix, string) {
	s, h, _ := serviceServer(t)
	v := newService(svcZabbix)
	v.Storage, v.Template = "s00000001", "t00000001"
	if err := s.addService(v, "zabbix", "10.77.0.24"); err != nil {
		t.Fatal(err)
	}
	s.store.Update(func(st *State) error { st.service(v.ID).State = svcReady; return nil })
	h.mu.Lock()
	h.on[v.ID] = proto.StartCT{}
	h.mu.Unlock()
	z := &fakeZabbix{next: 100, rows: map[string][]m{"template": {{"templateid": "1", "name": zabbixGeneric}, {"templateid": "2", "name": "Mikrotik by SNMP"}}}}
	srv := httptest.NewServer(z)
	t.Cleanup(srv.Close)
	s.zabbix.openWith = func(*State, *Service) (*zabbix.Client, error) {
		return &zabbix.Client{URL: srv.URL, User: "x", Password: "y", HTTP: srv.Client()}, nil
	}
	return s, z, v.ID
}

func (s *Server) roundNow(t *testing.T) string {
	t.Helper()
	s.zabbixRound(context.Background(), time.Now())
	return s.zabbix.err
}

// Values wait until Zabbix takes them, keep their time, and come back.
func TestZabbixValues(t *testing.T) {
	s, z, _ := zabbixServer(t)
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	s.measured(Reading{Key: "ups:u1/input.voltage", Name: "UPS", Room: "Office", What: "input_voltage", Unit: "V", Value: 119.5, At: at})
	z.down = true
	if e := s.roundNow(t); e == "" {
		t.Error("nobody noticed that Zabbix is down")
	}
	s.saveQueue(true)
	s.zabbix.queue, s.zabbix.last = zabbixQueue{}, nil // a restart of this server
	s.loadQueue()
	s.roundNow(t)
	z.down = false
	for range 3 { // a new item is only known a moment later
		if e := s.roundNow(t); e != "" {
			t.Fatal(e)
		}
	}
	if len(z.values) != 1 || fmt.Sprint(z.values[0]["clock"]) != fmt.Sprint(float64(at.Unix())) || z.values[0]["key"] != `orch["ups:u1/input.voltage"]` {
		t.Fatalf("%v", z.values)
	}
	if i := z.rows["item"][0]; i["name"] != "Input voltage" || i["units"] != "V" {
		t.Errorf("%v", i)
	}
	if h := z.host("orch-ups-u1"); h == nil || h["name"] != "UPS, Office" {
		t.Errorf("%v", h)
	}
	p, err := s.zabbixHistory(context.Background(), "ups:u1/input.voltage", at.Add(-time.Hour), time.Now())
	if err != nil || len(p) != 1 || p[0] != (Point{at.UnixMilli(), 119.5, 119.5, 119.5}) {
		t.Errorf("%v %v", p, err)
	}
	if p, err := s.zabbixHistory(context.Background(), "ups:u9/x", at, time.Now()); err != nil || len(p) != 0 {
		t.Errorf("%v %v", p, err)
	}
	// A deleted service leaves nothing behind, and nothing fails without one.
	s.store.Update(func(st *State) error {
		st.Services = slices.DeleteFunc(st.Services, func(v *Service) bool { return v.Kind == svcZabbix })
		return nil
	})
	s.measured(Reading{Key: "ups:u1/input.voltage", Name: "UPS", Value: 1})
	s.roundNow(t)
	if n := len(s.zabbix.queue.Values); n != 0 {
		t.Errorf("%d values wait for nothing", n)
	}
	if p, err := s.zabbixHistory(context.Background(), "ups:u1/input.voltage", at, time.Now()); p != nil || err != nil {
		t.Errorf("%v %v", p, err)
	}
}

func TestZabbixDevices(t *testing.T) {
	s, z, _ := zabbixServer(t)
	api := s.localOnly(s.api())
	a := netscan.Access{Address: "10.77.0.5", Port: 161, Version: "2c", Community: "private"}
	b := netscan.Access{Address: "ap.orch.internal", Port: 161, Version: "3", User: "u", AuthProto: "SHA", AuthKey: "k1", PrivProto: "AES-256", PrivKey: "k2"}
	s.store.Update(func(st *State) error {
		st.NetDevices = []*NetDevice{{ID: "n1", Name: "Same", Access: a}, {ID: "n2", Name: "Same", Access: b}, {ID: "n3", Name: "Silent", Access: a}}
		return nil
	})
	s.zabbix.asked = map[string]deviceAnswer{"n1": {with: a, at: time.Now(), best: "Mikrotik by SNMP"}, "n2": {with: b, at: time.Now(), best: zabbixGeneric}, "n3": {with: a, at: time.Now(), err: "it doesn't answer"}}
	if e := s.roundNow(t); e != "" {
		t.Fatal(e)
	}
	x, y := z.host("orch-net-n1"), z.host("orch-net-n2")
	if x == nil || y == nil || z.host("orch-net-n3") != nil {
		t.Fatalf("%v", z.rows["host"])
	}
	if y["name"] != "Same [net:n2]" {
		t.Errorf("two devices have the name %v", y["name"])
	}
	one, _ := json.Marshal(x)
	two, _ := json.Marshal(y)
	for _, l := range []struct{ in, want string }{{string(one), `"community":"{$SNMP_COMMUNITY}"`}, {string(one), `{"macro":"{$SNMP_COMMUNITY}","type":1,"value":"private"}`}, {string(one), `"ip":"10.77.0.5"`},
		{string(two), `"dns":"ap.orch.internal"`}, {string(two), `"privprotocol":5`}, {string(two), `"securitylevel":2`}, {string(two), `{"macro":"{$SNMP_PRIV}","type":1,"value":"k2"}`}} {
		if !strings.Contains(l.in, l.want) {
			t.Errorf("%s is missing in %s", l.want, l.in)
		}
	}
	z.called("")
	s.roundNow(t)
	if n := z.called("host.update"); n != 0 {
		t.Error("nothing changed, and Zabbix was written to")
	}
	st := s.store.Get()
	view := s.zabbixView(st, st.zabbix())
	if len(view.Devices) != 3 || view.Devices[0].Template != "Mikrotik by SNMP" || view.Devices[2].State != "silent" {
		t.Errorf("%+v", view.Devices)
	}
	if w := do(t, api, "PUT", "/api/zabbix-devices/n1", `{"template":"Nonsense"}`); w.Code != 400 {
		t.Error(w.Code)
	}
	if w := do(t, api, "DELETE", "/api/zabbix/net:n1", ""); w.Code == 200 {
		t.Error("the values of a device that is still there were deleted")
	}
	// Gone here: Zabbix stops asking, but keeps what it has.
	s.store.Update(func(st *State) error { st.NetDevices = st.NetDevices[1:]; return nil })
	s.roundNow(t)
	if h := z.host("orch-net-n1"); h["status"] != "1" {
		t.Errorf("%v", h)
	}
	if w := do(t, api, "DELETE", "/api/zabbix/net:n1", ""); w.Code != 200 || z.host("orch-net-n1") != nil {
		t.Error(w.Code, w.Body)
	}
}

func TestZabbixTemplates(t *testing.T) {
	have := []string{"Cisco IOS by SNMP", "Mikrotik by SNMP", "MikroTik CRS106-1C-5S by SNMP", "APC UPS by SNMP", "Linux by SNMP", "OPNsense by SNMP", zabbixGeneric}
	for _, x := range [][3]string{
		{"Cisco IOS Software, C2960", ".1.3.6.1.4.1.9.1.716", "Cisco IOS by SNMP"},
		{"Cisco NX-OS(tm) n9000", ".1.3.6.1.4.1.9.12.3", "Cisco IOS by SNMP"}, // its own one isn't there
		{"RouterOS CRS106-1C-5S", ".1.3.6.1.4.1.14988.1", "MikroTik CRS106-1C-5S by SNMP"},
		{"RouterOS RB750Gr3", ".1.3.6.1.4.1.14988.1", "Mikrotik by SNMP"},
		{"RouterOS", ".1.3.6.1.4.1.14988.1", "Mikrotik by SNMP"},
		{"Linux fw", ".1.3.6.1.4.1.8072.3.2.10", "Linux by SNMP"},
		{"OPNsense FreeBSD", ".1.3.6.1.4.1.8072.3.2.8", "OPNsense by SNMP"},
		{"Something", ".1.3.6.1.4.1.99999.1", zabbixGeneric},
		{"", "", zabbixGeneric},
	} {
		if g := templateFor(x[0], x[1], have); g != x[2] {
			t.Errorf("%s: %s", x[0], g)
		}
	}
}

// A problem in Zabbix is an alarm here and a ticket in GLPI, and both end with it.
func TestZabbixAlarms(t *testing.T) {
	s, z, id := zabbixServer(t)
	g := &glpitest.GLPI{}
	srv := httptest.NewServer(g)
	defer srv.Close()
	s.store.Update(func(st *State) error {
		st.GLPI = &GLPISettings{Login: glpi.Login{Address: srv.URL, User: "orch", Password: "secret", AllowHTTP: true, Entity: -1}}
		return nil
	})
	s.editZabbix(func(z *zabbixService) error { z.Tickets = true; return nil })
	clock := fmt.Sprint(time.Now().Add(-time.Minute).Unix())
	z.rows["problem"] = []m{{"objectid": "7", "name": "Power <lost>", "clock": clock, "severity": "4"}, {"objectid": "8", "name": "Small", "clock": clock, "severity": "2"}, {"objectid": "9", "name": "Hidden", "clock": clock, "severity": "5"}}
	z.rows["trigger"] = []m{{"triggerid": "7", "hosts": []m{{"host": "orch-client-100", "name": "Client 100 (pca)"}}}, {"triggerid": "8", "hosts": []m{}}}
	if e := s.roundNow(t); e != "" {
		t.Fatal(e)
	}
	st := s.store.Get()
	if _, ok := st.Alerts["zabbix:7"]; !ok || len(st.Alerts) != 1 {
		t.Errorf("%v", st.Alerts)
	}
	l := g.Rows("Ticket")
	if len(l) != 1 || l[0]["name"] != "Client 100 (pca): Power <lost>" || !strings.Contains(fmt.Sprint(l[0]["content"]), "Power &lt;lost&gt;") {
		t.Fatalf("%v", l)
	}
	s.roundNow(t)
	if len(g.Rows("Ticket")) != 1 || st.zabbix().Zabbix.Open["7"] == 0 {
		t.Error("the same problem has two tickets")
	}
	z.rows["problem"] = nil
	s.roundNow(t)
	if st = s.store.Get(); len(st.Alerts) != 0 || len(st.zabbix().Zabbix.Open) != 0 || len(g.Rows("ITILFollowup")) != 1 {
		t.Errorf("%v %v %v", st.Alerts, st.zabbix().Zabbix.Open, g.Rows("ITILFollowup"))
	}
	// Zabbix itself is away for long.
	z.down = true
	s.roundNow(t)
	if len(s.store.Get().Alerts) != 0 {
		t.Error("an alarm after one failure")
	}
	s.zabbixRound(context.Background(), time.Now().Add(zabbixAgo+time.Minute))
	if _, ok := s.store.Get().Alerts["zabbix:self"]; !ok {
		t.Error("nobody hears that Zabbix is away")
	}
	z.down = false
	s.roundNow(t)
	if len(s.store.Get().Alerts) != 0 {
		t.Error("it is back, and the alarm stays")
	}

	// The settings through the API, without losing what belongs to this server.
	api := s.localOnly(s.api())
	body := `{"host":"zabbix","address":"10.77.0.24","cores":2,"memoryMb":4096,"rights":[{"group":"administrators","profile":"Administrator"}],"zabbix":{"days":%d,"years":3,"machines":false,"severity":4}}`
	if w := do(t, api, "PUT", "/api/services/"+id, fmt.Sprintf(body, 1)); w.Code == 200 {
		t.Error("one day is too short")
	}
	before, old := st.wanted(st.service(id))["app"], st.zabbix().Zabbix.Password
	if w := do(t, api, "PUT", "/api/services/"+id, fmt.Sprintf(body, 60)); w.Code != 200 {
		t.Error(w.Code, w.Body)
	}
	st = s.store.Get()
	if x := st.zabbix().Zabbix; x.Days != 60 || x.Severity != 4 || x.Machines || string(x.Password) != string(old) || st.wanted(st.service(id))["app"] == before {
		t.Errorf("%+v", x)
	}
	if w := do(t, api, "GET", "/api/services", ""); strings.Contains(w.Body.String(), "apiPassword") || !strings.Contains(w.Body.String(), `"years":3`) {
		t.Error("the list shows too much or too little")
	}
	var st2 State
	c, _ := json.Marshal(st)
	json.Unmarshal(c, &st2)
	st2.withoutServiceSecrets()
	if x := st2.zabbix().Zabbix; x.Password != nil || x.Hosts != nil || x.Days != 60 {
		t.Errorf("%+v", x)
	}
	if err := st.checkServices(); err != nil {
		t.Error(err)
	}
}
