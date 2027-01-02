package switches

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A router with the API of RouterOS, as far as we use it. Its answers are like
// those of a real one, see TestLive.
func fakeROS(t *testing.T, tables map[string][]rosRow) Login {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	next := 100
	handle := func(w []string) (out [][]string) {
		i := strings.LastIndex(w[0], "/")
		menu, verb, set, where := w[0][:i], w[0][i+1:], rosRow{}, rosRow{}
		for _, x := range w[1:] {
			if k, v, ok := strings.Cut(x[1:], "="); ok && x[0] == '=' {
				set[k] = v
			} else if ok {
				where[k] = v
			}
		}
		if w[0] == "/login" {
			if set["password"] != "pw" {
				return [][]string{{"!trap", "=message=invalid user name or password (6)"}, {"!done"}}
			}
			return [][]string{{"!done"}}
		}
		at := slices.IndexFunc(tables[menu], func(r rosRow) bool { return r[".id"] == set[".id"] })
		switch verb {
		case "print":
		rows:
			for _, r := range tables[menu] {
				for k, v := range where {
					if r[k] != v {
						continue rows
					}
				}
				re := []string{"!re"}
				for k, v := range r {
					re = append(re, "="+k+"="+v)
				}
				out = append(out, re)
			}
		case "add":
			for _, r := range tables["refuse"] { // parameters that an older version doesn't know
				for k, why := range r {
					if _, ok := set[k]; ok {
						return [][]string{{"!trap", "=message=" + why}, {"!done"}}
					}
				}
			}
			next++
			set[".id"] = fmt.Sprintf("*%X", next)
			tables[menu] = append(tables[menu], set)
		case "set":
			for k, v := range set {
				tables[menu][at][k] = v
			}
		case "remove":
			tables[menu] = slices.Delete(tables[menu], at, at+1)
		default:
			out = append(out, []string{"!trap", "=message=no such command"})
		}
		return append(out, []string{"!done"})
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			r := &rosConn{c: c, r: bufio.NewReader(c)}
			go func() {
				defer c.Close()
				var words []string
				for {
					w, err := r.word()
					if err != nil {
						return
					}
					if w != "" {
						words = append(words, w)
						continue
					}
					var b []byte
					for _, s := range handle(words) {
						for _, x := range s {
							b = writeWord(b, x)
						}
						b = append(b, 0)
					}
					words = nil
					c.Write(b)
				}
			}()
		}
	}()
	return Login{Kind: KindMikroTik, Address: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port, User: "orch", Password: "pw", Plain: true}
}

func TestMikroTik(t *testing.T) {
	const vlans = "/interface/bridge/vlan"
	tables := map[string][]rosRow{
		"/system/resource":  {{"board-name": "hEX", "version": "7.25"}},
		"/system/identity":  {{"name": "router"}},
		"/interface/bridge": {{"name": "bridge", "vlan-filtering": "true", "pvid": "1"}},
		"/interface": {{"name": "ether1", "type": "ether", "running": "true", "mac-address": "02:00:00:00:00:01"}, {"name": "ether2", "type": "ether", "running": "true"},
			{"name": "ether3", "type": "ether"}, {"name": "ether4", "type": "ether"}, {"name": "bridge", "type": "bridge"}},
		"/interface/bridge/port": {{".id": "*1", "interface": "ether2", "bridge": "bridge", "pvid": "1", "frame-types": "admit-all"}, {".id": "*2", "interface": "ether3", "bridge": "bridge", "pvid": "1", "frame-types": untaggedOnly},
			{".id": "*3", "interface": "ether4", "bridge": "bridge", "pvid": "1", "frame-types": "admit-all"}},
		vlans:                    {{".id": "*5", "bridge": "bridge", "vlan-ids": "30,40-42", "tagged": "ether2"}, {".id": "*6", "bridge": "bridge", "vlan-ids": "50", "tagged": "ether2", "comment": "mine"}},
		"/interface/bridge/host": {{"mac-address": "AA:BB:CC:00:00:01", "on-interface": "ether2"}},
		"/user":                  {{"name": "orch", "group": "full"}},
		"/user/group":            {{"name": "full", "policy": "read,write,api"}},
	}
	l := fakeROS(t, tables)
	wrong := l
	wrong.Password = "no"
	if _, err := Open(t.Context(), wrong); err == nil {
		t.Error("signed in with a wrong password")
	}
	s, err := Open(t.Context(), l)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.CanWrite(t.Context()); err != nil {
		t.Error(err)
	}
	read := func() *Device {
		t.Helper()
		d, err := s.Read(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return d[0]
	}
	d := read()
	if p := d.Port("ether2"); d.Router != "bridge" || d.Port("ether1").Fixed == "" || !slices.Equal(p.MACs, []string{"aa:bb:cc:00:00:01"}) || !slices.Equal(p.Tagged, []int{30, 40, 41, 42, 50}) || d.Port("ether3").Blocked == "" {
		t.Errorf("%+v", d)
	}
	before, _ := json.Marshal(tables)
	done, err := s.Change(t.Context(), Change{Ports: []string{"ether2", "ether3", "bridge"}, VLAN: 20, On: true})
	if d = read(); err != nil || !done.Created || done.Was["ether3"] != untaggedOnly || !d.Carries(d.Port("ether3"), 20) || !d.Carries(d.Port("bridge"), 20) || d.Carries(d.Port("ether4"), 20) {
		t.Errorf("%+v %v %+v", done, err, d)
	}
	if _, err := s.Change(t.Context(), Change{Ports: done.Ports, VLAN: 20, Undo: &done}); err != nil {
		t.Error(err)
	}
	if after, _ := json.Marshal(tables); string(after) != string(before) {
		t.Errorf("before %s\nafter  %s", before, after)
	}
	if _, err := s.Change(t.Context(), Change{Ports: []string{"ether4"}, VLAN: 41, On: true}); err == nil {
		t.Error("an entry with several VLANs must stay as it is")
	}
	if done, err = s.Change(t.Context(), Change{Ports: []string{"ether4"}, VLAN: 50, On: true}); err != nil || done.Created || tables[vlans][1]["tagged"] != "ether2,ether4" {
		t.Error(done, err, tables[vlans])
	}
	if _, err = s.Change(t.Context(), Change{Ports: []string{"ether4"}, VLAN: 50, Undo: &done}); err != nil || tables[vlans][1]["tagged"] != "ether2" || len(tables[vlans]) != 2 {
		t.Error(err, tables[vlans])
	}
}

// A controller on its own, or one on UniFi OS.
func TestUniFi(t *testing.T) {
	defer func(d time.Duration) { uniSettle = d }(uniSettle)
	uniSettle = time.Millisecond
	for _, onOS := range []bool{false, true} {
		t.Run(fmt.Sprint("os ", onOS), func(t *testing.T) {
			nets := []map[string]any{{"_id": "n1", "name": "Default", "purpose": "corporate"}, {"_id": "n30", "name": "Phones", "purpose": "vlan-only", "vlan_enabled": true, "vlan": 30}}
			sw := map[string]any{"_id": "d1", "mac": "0A:00:00:00:00:0A", "name": "Desk", "model": "USL8LP", "type": "usw", "ip": "10.77.0.6", "state": 1, "adopted": true,
				"port_overrides": []any{map[string]any{"port_idx": 2, "tagged_vlan_mgmt": "block_all", "forward": "native", "poe_mode": "auto"}, map[string]any{"port_idx": 3, "portconf_id": "pc"},
					map[string]any{"port_idx": 4, "tagged_vlan_mgmt": "custom", "forward": "customize", "excluded_networkconf_ids": []any{"n30"}}},
				"port_table": []any{map[string]any{"port_idx": 1, "name": "Port 1", "up": true, "enable": true, "speed": 1000, "rx_bytes": 5}, map[string]any{"port_idx": 2, "name": "PC", "up": true, "enable": true}, map[string]any{"port_idx": 3, "name": "Port 3", "enable": true}, map[string]any{"port_idx": 4, "name": "Port 4", "enable": true}}}
			in := false
			h := http.NewServeMux()
			say := func(w http.ResponseWriter, l any) {
				json.NewEncoder(w).Encode(map[string]any{"meta": map[string]string{"rc": "ok"}, "data": l})
			}
			root, login, api := "/manage", "/api/login", "/api/s/default/"
			if onOS {
				root, login, api = "", "/api/auth/login", "/proxy/network/api/s/default/"
			}
			h.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
				if root != "" {
					http.Redirect(w, r, root, http.StatusFound)
				}
			})
			h.HandleFunc("POST "+login, func(w http.ResponseWriter, r *http.Request) {
				var b map[string]string
				json.NewDecoder(r.Body).Decode(&b)
				if in = b["password"] == "pw"; !in {
					w.WriteHeader(map[bool]int{false: 400, true: 401}[onOS])
				}
			})
			serve := func(what string, f func(w http.ResponseWriter, r *http.Request)) {
				m, p, _ := strings.Cut(what, " ")
				h.HandleFunc(m+" "+api+p, func(w http.ResponseWriter, r *http.Request) {
					if !in && r.Header.Get("X-API-KEY") != "secret" {
						w.WriteHeader(401)
						return
					}
					f(w, r)
				})
			}
			serve("GET rest/networkconf", func(w http.ResponseWriter, _ *http.Request) { say(w, nets) })
			serve("POST rest/networkconf", func(w http.ResponseWriter, r *http.Request) {
				var n map[string]any
				json.NewDecoder(r.Body).Decode(&n)
				n["_id"] = "new"
				nets = append(nets, n)
				say(w, nets)
				o := sw["port_overrides"].([]any)
				list := o[len(o)-1].(map[string]any) // the controller leaves it out of a port with a list
				list["excluded_networkconf_ids"] = append(list["excluded_networkconf_ids"].([]any), "new")
			})
			serve("DELETE rest/networkconf/new", func(w http.ResponseWriter, _ *http.Request) { nets = nets[:2]; say(w, nets) })
			serve("GET stat/device", func(w http.ResponseWriter, _ *http.Request) { say(w, []any{sw}) })
			serve("GET rest/portconf", func(w http.ResponseWriter, _ *http.Request) {
				say(w, []any{map[string]any{"_id": "pc", "name": "Closed", "tagged_vlan_mgmt": "block_all"}})
			})
			serve("GET stat/sta", func(w http.ResponseWriter, _ *http.Request) {
				say(w, []any{map[string]any{"mac": "AA:BB:CC:00:00:01", "sw_mac": "0a:00:00:00:00:0a", "sw_port": 2, "is_wired": true}})
			})
			serve("GET self", func(w http.ResponseWriter, _ *http.Request) { say(w, []any{map[string]any{"site_role": "admin"}}) })
			serve("PUT rest/device/d1", func(w http.ResponseWriter, r *http.Request) {
				var b map[string]any
				json.NewDecoder(r.Body).Decode(&b)
				sw["port_overrides"] = b["port_overrides"]
				say(w, nil)
			})
			ts := httptest.NewTLSServer(h)
			defer ts.Close()
			u, _ := url.Parse(ts.URL)
			port, _ := strconv.Atoi(u.Port())
			l := Login{Kind: KindUniFi, Address: "127.0.0.1", Port: port, Site: "default", User: "orch", Password: "no"}
			if _, err := Open(t.Context(), l); err == nil {
				t.Error("signed in with a wrong password")
			}
			if l.Password = "pw"; onOS {
				l.User, l.Password, l.APIKey = "", "", "secret"
			}
			s, err := Open(t.Context(), l)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if l = s.Login(); len(l.Cert) != 64 {
				t.Error("the certificate was not noted")
			}
			bad := l
			bad.Cert = strings.Repeat("0", 64)
			if _, err := Open(t.Context(), bad); err == nil {
				t.Error("another certificate must be refused")
			}
			if _, err := s.CanWrite(t.Context()); err != nil {
				t.Error(err)
			}
			read := func() *Device {
				t.Helper()
				d, err := s.Read(t.Context())
				if err != nil || len(d) != 1 {
					t.Fatal(d, err)
				}
				return d[0]
			}
			d := read()
			if p := d.Port("2"); p.Alias != "PC" || !slices.Equal(p.MACs, []string{"aa:bb:cc:00:00:01"}) || d.Carries(p, 30) || !d.Carries(d.Port("1"), 30) || d.Refuses(d.Port("3"), 30) == nil || d.Refuses(d.Port("1"), 4019) == nil {
				t.Errorf("%+v", d)
			}
			done, err := s.Change(t.Context(), Change{Device: d.ID, Ports: []string{"1", "2", "4"}, VLAN: 20, Name: "Office", On: true})
			if err != nil || !done.Created || !slices.Equal(done.Ports, []string{"2", "4"}) {
				t.Fatal(done, err)
			}
			d = read()
			o := sw["port_overrides"].([]any)[0].(map[string]any)
			if d.VLANs[20] != "Office" || !d.Carries(d.Port("1"), 20) || !d.Carries(d.Port("2"), 20) || !d.Carries(d.Port("4"), 20) || d.Carries(d.Port("4"), 30) || d.Carries(d.Port("2"), 30) || o["poe_mode"] != "auto" {
				t.Errorf("%+v %v", d, o)
			}
			if _, err := s.Change(t.Context(), Change{Device: d.ID, Ports: done.Ports, VLAN: 20, Undo: &done}); err != nil {
				t.Error(err)
			}
			if d = read(); len(nets) != 2 || d.Carries(d.Port("2"), 30) {
				t.Errorf("%v %+v", nets, d)
			}
		})
	}
}

func TestReportFlows(t *testing.T) {
	const target = "/ip/traffic-flow/target"
	tables := map[string][]rosRow{
		"/ip/traffic-flow": {{"enabled": "false"}},
		target:             {{".id": "*1", "dst-address": "10.0.0.9", "port": "2055", "version": "5"}, {".id": "*2", "dst-address": "10.77.0.22", "port": "2055", "version": "5"}},
	}
	s, err := Open(t.Context(), fakeROS(t, tables))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := s.(FlowReporter)
	for range 2 {
		if err := r.ReportFlows(t.Context(), "10.77.0.22", "9995", true); err != nil {
			t.Fatal(err)
		}
		if l := tables[target]; len(l) != 2 || l[0]["dst-address"] != "10.0.0.9" || l[1]["port"] != "9995" || l[1]["version"] != "9" || tables["/ip/traffic-flow"][0]["enabled"] != "yes" {
			t.Errorf("%v", tables)
		}
	}
	if err := r.ReportFlows(t.Context(), "10.77.0.22", "9995", false); err != nil || len(tables[target]) != 1 || tables["/ip/traffic-flow"][0]["enabled"] != "yes" {
		t.Error("another server lost its reports: ", err, tables)
	}
	tables[target] = nil
	if err := r.ReportFlows(t.Context(), "10.77.0.22", "9995", false); err != nil || tables["/ip/traffic-flow"][0]["enabled"] != "no" {
		t.Error(err, tables)
	}
}

func TestReportLogs(t *testing.T) {
	const actions, rules = "/system/logging/action", "/system/logging"
	tables := map[string][]rosRow{
		actions: {{".id": "*0", "name": "memory", "target": "memory"}, {".id": "*1", "name": "other", "target": "remote", "remote": "10.0.0.9"}},
		rules:   {{".id": "*1", "action": "memory", "topics": "info"}, {".id": "*2", "action": "other", "topics": "error"}},
	}
	s, err := Open(t.Context(), fakeROS(t, tables))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := s.(LogReporter)
	for range 2 {
		if err := r.ReportLogs(t.Context(), "10.77.0.30", "514", true); err != nil {
			t.Fatal(err)
		}
		a := tables[actions]
		if len(a) != 3 || a[2]["remote"] != "10.77.0.30" || a[2]["remote-log-format"] != "cef" || a[2]["remote-protocol"] != "tcp" || len(tables[rules]) != 6 || tables[rules][5]["action"] != a[2]["name"] {
			t.Errorf("%v", tables)
		}
	}
	if err := r.ReportLogs(t.Context(), "10.77.0.30", "514", false); err != nil || len(tables[actions]) != 2 || len(tables[rules]) != 2 {
		t.Error(err, tables)
	}
	// A router that doesn't know the format.
	tables["refuse"] = []rosRow{{"remote-log-format": "unknown parameter remote-log-format"}}
	if err := r.ReportLogs(t.Context(), "10.77.0.30", "514", true); err != nil || len(tables[actions]) != 3 || tables[actions][2]["bsd-syslog"] != "yes" {
		t.Error(err, tables)
	}
}
