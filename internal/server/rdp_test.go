package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestDesktops(t *testing.T) {
	s, _ := testServer(t)
	call := caller(t, s)
	s.store.Update(func(st *State) error {
		reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), "")
		reg(t, st, hello("", proto.ModeHypervisor, macB), "")
		st.Groups = []*Group{{ID: "g00000001", Name: "Office", Clients: []int{100}}}
		return nil
	})
	client := func(id int) *Client { return s.store.Get().client(id) }
	in := func(more map[string]any) map[string]any {
		m := map[string]any{"name": "Office  server", "host": "pc7.example.com", "user": `EX\anna`, "password": "s,ecret", "groups": []string{"g00000001"}, "clients": []int{}}
		for k, v := range more {
			m[k] = v
		}
		return m
	}
	for what, more := range map[string]map[string]any{
		"no address":         {"host": ""},
		"bad address":        {"host": "a b"},
		"bad port":           {"host": "a:99999"},
		"no name":            {"name": " "},
		"line break":         {"user": "a\n/v:x"},
		"password, no user":  {"user": ""},
		"password, any host": {"askHost": true},
		"no password":        {"password": ""},
		"gateway half":       {"gateway": "gw", "gatewayUser": "x"},
		"gateway comma":      {"gateway": "gw", "gatewayUser": "x", "gatewayPassword": "a,b"},
		"layout":             {"layout": "xx"},
		"group":              {"groups": []string{"g00000002"}},
	} {
		if c := call("POST", "/api/desktops", in(more), nil); c != 400 {
			t.Errorf("%s: %d", what, c)
		}
	}
	var made struct{ ID string }
	if c := call("POST", "/api/desktops", in(nil), &made); c != 200 {
		t.Fatal(c)
	}
	if c := call("POST", "/api/desktops", in(nil), nil); c != 400 {
		t.Error("the same name twice")
	}
	choice := choiceRDP + made.ID
	if c := client(100); len(c.Desktops) != 1 || c.choiceName(choice) != "Remote desktop Office server" || bootMode(choice) != proto.ModeHypervisor || client(101).Desktops != nil {
		t.Errorf("%+v", c.Desktops)
	}
	if b := do(t, s.localOnly(s.api()), "GET", "/api/state", "").Body.String(); strings.Contains(b, "s,ecret") || !strings.Contains(b, `"hasPassword":true`) {
		t.Error("the web interface gets the password")
	}

	// A change keeps the password, but never sends it to another address.
	url := "/api/desktops/" + made.ID
	if c := call("PUT", url, in(map[string]any{"password": "", "sound": true}), nil); c != 200 || s.store.Get().desktop(choice).Password != "s,ecret" {
		t.Error(c)
	}
	if c := call("PUT", url, in(map[string]any{"password": "", "host": "evil.example.com"}), nil); c != 400 {
		t.Error("the password goes to another address", c)
	}

	// Choosing it allows it, also in a command for many clients.
	if c := call("POST", "/api/clients/100/boot", map[string]any{"choice": choice}, nil); c != 200 || client(100).Orchestration != choice {
		t.Error(c)
	}
	var plan struct {
		What  string
		Items []bulkItem
	}
	cmd := map[string]any{"clients": []int{101}, "groups": []string{}, "action": "boot", "choice": choice, "every": true}
	if c := call("POST", "/api/bulk/plan", cmd, &plan); c != 200 || plan.Items[0].Error != "" || !strings.Contains(plan.What, "the remote desktop Office server") || client(101).Desktops != nil {
		t.Errorf("%d %+v", c, plan)
	}
	if c := call("POST", "/api/bulk", cmd, nil); c != 200 || client(101).Orchestration != choice || len(s.store.Get().desktop(choice).Clients) != 1 {
		t.Errorf("%d %+v", c, client(101))
	}

	// Certificates: the first one counts.
	pem := "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"
	s.learnCerts(100, made.ID, map[string]string{"pc7.example.com_3389.pem": pem, "../x_1.pem": pem, "b_1.pem": "x"})
	s.learnCerts(100, made.ID, map[string]string{"pc7.example.com_3389.pem": pem + "other"})
	if d := s.store.Get().desktop(choice); len(d.Certs) != 1 || d.Certs["pc7.example.com_3389.pem"] != pem {
		t.Errorf("%v", d.Certs)
	}
	if c := call("PUT", url, in(map[string]any{"password": ""}), nil); c != 200 || len(s.store.Get().desktop(choice).Certs) != 1 {
		t.Error("a change forgets the certificates", c)
	}

	// Backup: passwords only with a password, and restoring keeps the current ones.
	plain, _ := s.settingsBackup("")
	if strings.Contains(string(plain), "s,ecret") || s.store.Get().desktop(choice).Password == "" {
		t.Error("password in a backup that is not encrypted")
	}
	old, err := decodeState(plain)
	if err != nil {
		t.Fatal(err)
	}
	if old.keepDesktopPasswords(s.store.Get()); old.desktop(choice).Password != "s,ecret" || old.checkDesktops() != nil {
		t.Error("restoring loses the password")
	}
	if c := call("DELETE", url+"/certificates", nil, nil); c != 200 || s.store.Get().desktop(choice).Certs != nil {
		t.Error(c)
	}

	// Who leaves the group loses it.
	if c := call("PUT", "/api/groups/g00000001", Group{Name: "Office"}, nil); c != 200 || client(100).Desktops != nil || client(100).Orchestration != OrchHypervisor {
		t.Errorf("%d %+v", c, client(100))
	}
	if c := call("DELETE", url, nil, nil); c != 200 || client(101).Orchestration != OrchHypervisor || client(101).Desktops != nil {
		t.Errorf("%d %+v", c, client(101))
	}
}

func TestDesktopOnClient(t *testing.T) {
	s, ts := testServer(t)
	call := caller(t, s)
	d := &Desktop{RDP: proto.RDP{ID: "r00000001", Name: "Office", Host: "pc7"}, Targets: Targets{Clients: []int{100}}}
	s.store.Update(func(st *State) error {
		reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), "")
		c := st.client(100)
		c.Name, c.Orchestration, c.Console.Layout = "front", "rdp:r00000001", "de"
		st.Desktops = []*Desktop{d}
		return nil
	})
	pc := connectClient(t, s, ts.URL, false, false)
	next := func(name string, data any) {
		t.Helper()
		for {
			var m proto.Message
			if err := wsjson.Read(t.Context(), pc.ws, &m); err != nil {
				t.Fatal(err)
			}
			if m.Type != proto.MsgCommand {
				continue
			}
			if m.Name != name {
				t.Fatalf("%s instead of %s", m.Name, name)
			}
			json.Unmarshal(m.Data, data)
			wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgResult, ID: m.ID})
			return
		}
	}
	var r *proto.RDP
	next(proto.CmdRDPHome, &r)
	if r == nil || r.Host != "pc7" || r.Client != "front" || r.Layout != "de" || !r.Asks() {
		t.Fatalf("%+v", r)
	}
	// Every change of it reaches the client, and nothing else does.
	call("PUT", "/api/clients/100/display", proto.Display{Simple: true}, nil)
	if next(proto.CmdRDPHome, &r); !r.Display.Simple {
		t.Errorf("%+v", r)
	}
	// With the menu, the person chooses, and the countdown leads to it.
	call("PUT", "/api/clients/100/menu", LocalMenu{On: true, Seconds: 10}, nil)
	var m proto.Menu
	for range 2 { // in any order
		var msg proto.Message
		for msg.Type != proto.MsgCommand {
			if err := wsjson.Read(t.Context(), pc.ws, &msg); err != nil {
				t.Fatal(err)
			}
		}
		if msg.Name == proto.CmdMenu {
			json.Unmarshal(msg.Data, &m)
		} else if msg.Name != proto.CmdRDPHome || string(msg.Data) != "null" {
			t.Errorf("%+v", msg)
		}
		wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgResult, ID: msg.ID})
	}
	if m.Default != "rdp:r00000001" {
		t.Errorf("%+v", m)
	}
	b, _ := json.Marshal(proto.MenuPick{ID: "rdp:r00000001"})
	wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgMenu, Data: b})
	r = nil
	if next(proto.CmdRDPStart, &r); r == nil || r.ID != "r00000001" {
		t.Errorf("%+v", r)
	}

	// Somebody uses it: a restart asks first, a backup goes on.
	st, _ := json.Marshal(proto.Status{VM: proto.VMStatus{State: proto.VMStopped}, RDP: &proto.RDPStatus{State: proto.RDPConnected}})
	wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgStatus, Data: st})
	for i := 0; s.desktopBusy(100) == nil; i++ {
		if i > 200 {
			t.Fatal("no status")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if s.busy(100) == nil || s.busyWith(100, true) != nil {
		t.Error("busy is wrong")
	}
	if c := call("POST", "/api/clients/100/action", map[string]any{"action": "reboot"}, nil); c != 409 {
		t.Error(c)
	}
}

func TestDesktopProgram(t *testing.T) {
	s, _ := testServer(t)
	s.store.Update(func(st *State) error { reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), ""); return nil })
	get := func(key string) int {
		return do(t, s.webHandler(), "GET", "/agent/remote-desktop", "", "Authorization", "Bearer "+key).Code
	}
	key := s.store.Get().client(100).Token
	if c := get(key); c != 404 {
		t.Error(c)
	}
	os.WriteFile(filepath.Join(s.cfg.BootDir, desktopProgram), []byte("x"), 0o644)
	if a, b := get("wrong"), get(key); a != 403 || b != 200 {
		t.Error(a, b)
	}
	s.cfg.AddDir = t.TempDir() // where they are on a real server
	os.WriteFile(filepath.Join(s.cfg.AddDir, "graphics-amd.squashfs"), []byte("x"), 0o644)
	if l := s.missingAdditions(); len(l) != 1 || l[0] != "graphics-intel.squashfs" {
		t.Error(l)
	}
	for p, want := range map[string]int{"amd": 200, "intel": 404, "nvidia": 404} {
		if c := do(t, s.webHandler(), "GET", "/agent/graphics/"+p, "", "Authorization", "Bearer "+key).Code; c != want {
			t.Error(p, c)
		}
	}
}

// The boot menu lists all connections. Choosing one allows it for the client.
func TestChooseAnyDesktop(t *testing.T) {
	s, _ := testServer(t)
	call := caller(t, s)
	s.store.Update(func(st *State) error {
		reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), "")
		st.Desktops = []*Desktop{{RDP: proto.RDP{ID: "r00000001", Name: "Office", Host: "pc7", User: "a", Password: "b"}}, {RDP: proto.RDP{ID: "r00000002", Name: "Lab", Host: "pc8"}}}
		return nil
	})
	if c := call("POST", "/api/clients/100/boot", map[string]any{"choice": "rdp:r00000009"}, nil); c == 200 {
		t.Error("a connection that does not exist was accepted")
	}
	if c := call("POST", "/api/clients/100/boot", map[string]any{"choice": "rdp:r00000001"}, nil); c != 200 {
		t.Fatal(c)
	}
	if c := call("POST", "/api/clients/100/boot", map[string]any{"choice": "rdp:r00000002", "once": true}, nil); c != 200 {
		t.Fatal(c)
	}
	st := s.store.Get()
	c := st.client(100)
	if c.Orchestration != "rdp:r00000001" || c.Next == nil || c.Next.Choice != "rdp:r00000002" || len(c.Desktops) != 2 || !c.Desktops[0].Saved || c.Desktops[1].Saved {
		t.Errorf("%+v %+v", c.Desktops, c.Next)
	}
	if d := st.Desktops[0]; len(d.Clients) != 1 || d.Clients[0] != 100 {
		t.Errorf("%+v", d.Targets)
	}
	if call("POST", "/api/clients/100/action", map[string]any{"action": "rdp-retry"}, nil) == 200 {
		t.Error("a client that is off can't connect")
	}
}
