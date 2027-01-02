package server

import (
	"context"
	"encoding/json"
	"errors"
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
	if c := client(100); len(c.Desktops) != 1 || c.choiceName(choice) != "Remote terminal Office server" || bootMode(choice) != proto.ModeHypervisor || client(101).Desktops != nil {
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
	if c := call("POST", "/api/bulk/plan", cmd, &plan); c != 200 || plan.Items[0].Error != "" || !strings.Contains(plan.What, "the remote terminal Office server") || client(101).Desktops != nil {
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
	d := &Desktop{Terminal: proto.Terminal{ID: "r00000001", Name: "Office", Host: "pc7"}, Targets: Targets{Clients: []int{100}}}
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
	var r *proto.Terminal
	next(proto.CmdTerminalHome, &r)
	if r == nil || r.Host != "pc7" || r.Client != "front" || r.Layout != "de" || !r.Asks() {
		t.Fatalf("%+v", r)
	}
	// Every change of it reaches the client, and nothing else does.
	call("PUT", "/api/clients/100/display", proto.Display{Simple: true}, nil)
	if next(proto.CmdTerminalHome, &r); !r.Display.Simple {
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
		} else if msg.Name != proto.CmdTerminalHome || string(msg.Data) != "null" {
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
	if next(proto.CmdTerminalStart, &r); r == nil || r.ID != "r00000001" {
		t.Errorf("%+v", r)
	}

	// Somebody uses it: a restart asks first, a backup goes on.
	st, _ := json.Marshal(proto.Status{VM: proto.VMStatus{State: proto.VMStopped}, Terminal: &proto.TerminalStatus{State: proto.TerminalConnected}})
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
	os.WriteFile(filepath.Join(s.cfg.BootDir, "remote-desktop.squashfs"), []byte("x"), 0o644)
	if a, b := get("wrong"), get(key); a != 403 || b != 200 {
		t.Error(a, b)
	}
	s.cfg.AddDir = t.TempDir() // where they are on a real server
	os.WriteFile(filepath.Join(s.cfg.AddDir, "graphics-amd.squashfs"), []byte("x"), 0o644)
	if l := s.missingAdditions(); len(l) != 2 || l[0] != "web-page.squashfs" || l[1] != "graphics-intel.squashfs" {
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
		st.Desktops = []*Desktop{{Terminal: proto.Terminal{ID: "r00000001", Name: "Office", Host: "pc7", User: "a", Password: "b"}}, {Terminal: proto.Terminal{ID: "r00000002", Name: "Lab", Host: "pc8"}}}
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

func TestTerminalKinds(t *testing.T) {
	good := map[string]proto.Terminal{
		"vnc":     {Kind: "vnc", Host: "mac:1", Password: "x", User: "dropped", Sound: true},
		"vnc ssh": {Kind: "vnc", Host: "mac", Password: "x", SSH: true, GatewayUser: "anna", GatewayPassword: "y"},
		"spice":   {Kind: "spice", Host: "h:5931", Open: true, Password: "dropped"},
		"proxmox": {Kind: "spice", Host: "pve", VM: "101", User: "root@pam", Password: "x", AskHost: true},
		"xdmcp":   {Kind: "x11", Host: "sun", XDMCP: true, Command: "dropped"},
		"x11":     {Kind: "x11", Host: "sun", User: "a", Command: "xterm -fn 9x15"},
		"x2go":    {Kind: "x2go", Host: "pc", AskHost: true, Command: "startxfce4"},
		"ssh":     {Kind: "ssh", Host: "switch", OldSSH: true, Zoom: 150},
		"web":     {Kind: "web", URL: "https://home:8123/wall?kiosk", Host: "dropped"},
		"old":     {Host: "pc7"},
	}
	for what, x := range good {
		d := Desktop{Terminal: x}
		if d.Name = what; d.validate() != nil {
			t.Errorf("%s: %v", what, d.validate())
		}
		if b, _ := json.Marshal(d); strings.Contains(string(b), "dropped") || d.Kind == "" || d.Sound || what == "proxmox" && d.AskHost {
			t.Errorf("%s: %s", what, b)
		}
	}
	for what, x := range map[string]proto.Terminal{
		"kind": {Kind: "ica", Host: "a"}, "vm": {Kind: "spice", Host: "pve", VM: "1/x", User: "a"}, "url": {Kind: "web", URL: "file:///etc/passwd"}, "url with password": {Kind: "web", URL: "https://a:b@c/"},
		"no command": {Kind: "x2go", Host: "a"}, "option": {Kind: "ssh", Host: "a", User: "-oProxyCommand=x"}, "zoom": {Kind: "ssh", Host: "a", Zoom: 9}, "any computer": {Kind: "vnc", AskHost: true, SSH: true, GatewayUser: "a", GatewayPassword: "b"},
	} {
		if d := (Desktop{Terminal: x}); d.validate() == nil || !strings.Contains(what, " ") && d.Name != "" {
			t.Error(what, "was accepted")
		}
	}
	vnc := &Desktop{Terminal: good["vnc ssh"]}
	for host, want := range map[string]string{"mac": "y", "evil": ""} {
		d := Desktop{Terminal: proto.Terminal{Kind: "vnc", Host: host, SSH: true, GatewayUser: "anna"}}
		if d.keepPasswords(vnc); d.GatewayPassword != want {
			t.Errorf("%s gets %q", host, d.GatewayPassword)
		}
	}
	if l := withoutPasswords([]*Desktop{vnc}); l[0].GatewayUser != "anna" || l[0].GatewayPassword+l[0].Password != "" {
		t.Errorf("%+v", l[0])
	}
	for n, text := range map[string]string{"a_22.ssh": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIA", "a_22.pem": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIA", "b_22.ssh": "x\ny ssh-rsa AAAAC3NzaC1lZDI1NTE5AAAAIA"} {
		if goodCert(n, text) != (n == "a_22.ssh") {
			t.Error(n)
		}
	}
	if certHost("a_22.ssh") != "a (SSH key)" || certHost("a_443.pem") != "a:443" {
		t.Error(certHost("a_22.ssh"), certHost("a_443.pem"))
	}
}

// Display locally: a VM, a remote terminal or nothing.
func TestDisplayLocally(t *testing.T) {
	s, _ := testServer(t)
	call := caller(t, s)
	s.store.Update(func(st *State) error {
		reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), "")
		c := st.client(100)
		c.VMs = []*ClientVM{{ID: "v00000001", Name: "One", Local: true}}
		st.Desktops = []*Desktop{{Terminal: proto.Terminal{ID: "r00000001", Name: "Office", Host: "pc7"}}}
		return nil
	})
	a := &agentConn{mode: proto.ModeHypervisor}
	see := func() (string, string, bool) {
		st := s.store.Get()
		c, home := st.client(100), ""
		if d := st.homeDesktop(c, a); d != nil {
			home = d.ID
		}
		x := st.console(c, a)
		return home, x.Monitor, x.NoScreen
	}
	check := func(what, home, vm string, none bool) {
		t.Helper()
		if h, v, n := see(); h != home || v != vm || n != none {
			t.Errorf("%s: terminal %q, VM %q, nothing %v", what, h, v, n)
		}
	}
	show := func(x string) {
		t.Helper()
		if c := call("PUT", "/api/clients/100/local", map[string]any{"show": x}, nil); c != 200 {
			t.Fatal(x, c)
		}
	}
	check("before", "", "v00000001", false)
	show("rdp:r00000001")
	check("terminal", "r00000001", "", true)
	if c := s.store.Get().client(100); c.localVM() != nil || c.Orchestration != OrchHypervisor || len(c.Desktops) != 1 || s.store.Get().menuFor(&Client{Menu: LocalMenu{On: true}, Terminal: "r00000001"}).Default != "rdp:r00000001" {
		t.Errorf("%+v", c)
	}
	call("PUT", "/api/clients/100/vm-options", map[string]any{"vm": "v00000001", "local": true}, nil)
	check("the VM again", "", "v00000001", false)
	show("")
	check("nothing", "", "", true)
	for _, x := range []string{"rdp:r00000009", "vm:nope"} {
		if c := call("PUT", "/api/clients/100/local", map[string]any{"show": x}, nil); c == 200 {
			t.Error(x, "was accepted")
		}
	}

	// A terminal that is the boot choice gives way, for good or for this start.
	call("POST", "/api/clients/100/boot", map[string]any{"choice": "rdp:r00000001"}, nil)
	check("boot choice", "r00000001", "", true)
	show("vm:v00000001")
	check("VM in place of the boot choice", "", "v00000001", false)
	s.store.Update(func(st *State) error {
		st.client(100).LastStart = &LastStart{Choice: "rdp:r00000001", Once: true}
		return nil
	})
	a.once = true
	check("once", "r00000001", "", true)
	s.store.Update(func(st *State) error {
		c := st.client(100)
		c.displayLocally(c.vm("v00000001"), "", a)
		return nil
	})
	check("VM in place of that", "", "v00000001", false)

	// Somebody at the menu sees the VM that they choose.
	show("rdp:r00000001")
	s.store.Update(func(st *State) error { st.client(100).Picked = new("v00000001"); return nil })
	if _, vm, none := see(); vm != "v00000001" || none {
		t.Error(vm, none)
	}
	if c := call("DELETE", "/api/desktops/r00000001", nil, nil); c != 200 || s.store.Get().client(100).Terminal != "" {
		t.Error("a deleted terminal is still displayed", c)
	}
}

func TestTerminalChecks(t *testing.T) {
	s, _ := testServer(t)
	call := caller(t, s)
	s.store.Update(func(st *State) error {
		st.Desktops = []*Desktop{{Terminal: proto.Terminal{ID: "r00000001", Name: "Office", Host: "pc7"}}, {Terminal: proto.Terminal{ID: "r00000002", Name: "Any", AskHost: true}}, {Terminal: proto.Terminal{ID: "r00000003", Name: "Off", Host: "off"}}}
		return nil
	})
	asked := make(chan string, 9)
	s.terminals.do = func(_ context.Context, x *proto.Terminal) error {
		if asked <- x.Host; x.Host == "off" {
			return errors.New("it is off")
		}
		return nil
	}
	var v map[string]terminalCheck
	for range 2 { // the second one is answered from memory
		v = nil
		if c := call("GET", "/api/desktops/checks", nil, &v); c != 200 || len(v) != 2 || !v["r00000001"].Up || v["r00000003"].Up || v["r00000003"].No != "it is off" {
			t.Errorf("%d %+v", c, v)
		}
	}
	s.store.Update(func(st *State) error { st.Desktops[2].Host = "pc8"; return nil })
	if call("GET", "/api/desktops/checks", nil, &v); !v["r00000003"].Up || len(asked) != 3 {
		t.Errorf("%+v, asked %d times", v, len(asked))
	}

	if c := call("POST", "/api/desktops/test", map[string]any{"name": "x", "kind": "ssh", "host": "pc7", "user": "a"}, nil); c != 400 {
		t.Error("a test without a password", c)
	}
	var r struct {
		OK   bool
		Note string
	}
	if c := call("POST", "/api/desktops/test", map[string]any{"name": "x", "kind": "ssh", "host": "127.0.0.1:1", "user": "a", "password": "b"}, &r); c != 200 || r.OK || !strings.Contains(r.Note, "nothing answers") {
		t.Errorf("%d %+v", c, r)
	}
}
