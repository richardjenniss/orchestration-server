package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestProfiles(t *testing.T) {
	s, _ := testServer(t)
	call := caller(t, s)
	s.store.Update(func(st *State) error {
		reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), "")
		reg(t, st, hello("", proto.ModeHypervisor, macB), "")
		st.client(100).StorageKey, st.client(101).StorageKey = "a", "b"
		st.Storages = []*Storage{{ID: "usb", Name: "usb", Kind: "usb", FSUUID: "1234"}}
		return nil
	})
	client := func(id int) *Client { return s.store.Get().client(id) }
	p := Profile{Name: " Class  PC ", Config: proto.VMConfig{Cores: 500, MemoryMB: 1 << 20, Firmware: "uefi",
		Disks: []proto.VMDisk{{Kind: proto.DiskFile, Storage: "usb", File: "pc-{id}.qcow2", Format: "qcow2", Bytes: 20 << 30, Bus: "virtio"}, {CDROM: true}},
		NICs:  []proto.VMNIC{{Adapter: nicBoot, Model: "virtio"}}}}
	var made struct{ ID string }
	if c := call("POST", "/api/profiles", p, &made); c != 200 {
		t.Fatal(c)
	}
	bad := p
	bad.Name, bad.Config.Disks = "x", []proto.VMDisk{{Kind: proto.DiskDrive, Path: "/dev/sda", Bus: "sata"}}
	if c := call("POST", "/api/profiles", bad, nil); c != 400 {
		t.Error("a client's drive in a profile:", c)
	}
	if c := call("PUT", "/api/profiles/"+made.ID+"/clients", map[string]any{"clients": []int{100, 101}}, nil); c != 200 {
		t.Fatal(c)
	}
	a, b := client(100).vm(made.ID), client(101).vm(made.ID)
	if a == nil || b == nil || a.Name != "Class PC" || a.Config.UUID == b.Config.UUID || a.Config.UUID == "" || a.Config.NICs[0].MAC == b.Config.NICs[0].MAC ||
		a.Config.NICs[0].Adapter != macA || b.Config.NICs[0].Adapter != macB || a.Config.Cores > client(100).Inventory.Threads || a.Config.MemoryMB > maxVMMemory(client(100).Inventory) {
		t.Fatalf("%+v %+v", a, b)
	}

	// Chosen in the boot menu for every start, it starts with the client.
	choice := choiceVM + made.ID
	if c := call("POST", "/api/clients/100/boot", map[string]any{"choice": choice}, nil); c != 200 {
		t.Fatal(c)
	}
	c := client(100)
	if c.Orchestration != OrchHypervisor || bootMode(c.Orchestration) != proto.ModeHypervisor || c.first().Config.AutoStart || !c.vm(made.ID).Config.AutoStart || c.choiceName(choice) != "QEMU hypervisor, Class PC" || c.usualVM().ID != made.ID {
		t.Errorf("%+v %s", c, c.choiceName(choice))
	}
	if n := c.choiceName(OrchHypervisor); n != "QEMU hypervisor" {
		t.Error(n)
	}

	// An edit of the profile reaches every client, and keeps what is its own.
	s.store.Update(func(st *State) error {
		st.client(100).vm(made.ID).NVRAM = []byte("x")
		st.client(100).vm(made.ID).Config.Disks[1] = proto.VMDisk{ID: "cd0", CDROM: true, Kind: proto.DiskFile, Storage: "usb", File: "a.iso"}
		st.followProfiles(st.client(100), true)
		return nil
	})
	if d := client(100).vm(made.ID).Config.Disk("cd0"); d == nil || d.File != "a.iso" {
		t.Errorf("the inserted disc is gone: %+v", d)
	}
	p.Config.Cores = 1
	if c := call("PUT", "/api/profiles/"+made.ID, p, nil); c != 200 {
		t.Fatal(c)
	}
	n := client(100).vm(made.ID)
	if n.Config.Cores != 1 || n.Config.UUID != a.Config.UUID || n.Config.NICs[0].MAC != a.Config.NICs[0].MAC || !n.Config.AutoStart || string(n.NVRAM) != "x" || n.Config.Disk("cd0").File != "" {
		t.Errorf("%+v", n.Config)
	}
	if c := call("PATCH", "/api/clients/100", map[string]any{"vm": n.Config, "vmId": made.ID}, nil); c != 400 {
		t.Error("the VM of a profile was changed on one client", c)
	}

	// Further VMs of one client.
	var own struct{ ID string }
	if c := call("POST", "/api/clients/100/vms", map[string]string{"name": "class pc", "from": "-"}, nil); c != 400 {
		t.Error("the same name twice", c)
	}
	if c := call("POST", "/api/clients/100/vms", map[string]string{"name": "Test", "from": ""}, &own); c != 200 {
		t.Fatal(c)
	}
	v := client(100).vm(own.ID)
	if v.Config.UUID == client(100).first().Config.UUID || v.Config.NICs[0].MAC == client(100).first().Config.NICs[0].MAC {
		t.Error("the copy has the identifiers of the first VM")
	}
	cfg := v.Config
	cfg.NICs = append([]proto.VMNIC{}, client(100).first().Config.NICs...)
	if c := call("PATCH", "/api/clients/100", map[string]any{"vm": cfg, "vmId": own.ID}, nil); c != 400 {
		t.Error("two VMs with one MAC address", c)
	}
	cfg = v.Config
	cfg.Cores = 1
	if c := call("PATCH", "/api/clients/100", map[string]any{"vm": cfg, "vmId": own.ID}, nil); c != 200 || client(100).vm(own.ID).Config.Cores != 1 {
		t.Error(c)
	}
	if c := call("PUT", "/api/clients/100/vms/", map[string]string{"name": "Main one"}, nil); c != 200 || client(100).VMs[0].Name != "Main one" {
		t.Error(c)
	}
	if c := call("PUT", "/api/clients/100/vms/"+own.ID, map[string]string{"name": "Other"}, nil); c != 200 || client(100).vm(own.ID).Name != "Other" {
		t.Error(c)
	}
	b2, _ := json.Marshal(s.store.Get())
	var again State
	if json.Unmarshal(b2, &again); again.checkVMs() != nil || again.client(100).vm(made.ID) == nil {
		t.Error("the VMs are lost in the saved settings")
	}

	// Deleting: the disks go only when asked for.
	if c := call("DELETE", "/api/clients/100/vms/"+own.ID, nil, nil); c != 200 || client(100).vm(own.ID) != nil {
		t.Error(c)
	}
	if c := call("DELETE", "/api/profiles/"+made.ID, nil, nil); c != 200 {
		t.Error(c)
	}
	c = client(100)
	if len(s.store.Get().Profiles) != 0 || len(c.others()) != 0 || c.Orchestration != OrchHypervisor {
		t.Errorf("%+v", c)
	}
}

func TestLocalMenu(t *testing.T) {
	s, ts := testServer(t)
	call := caller(t, s)
	s.store.Update(func(st *State) error {
		reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), "")
		c := st.client(100)
		c.first().Config.AutoStart = true
		c.first().Config.Disks = []proto.VMDisk{{ID: "disk0", Kind: proto.DiskDrive, Path: c.Inventory.Disks[0].Path, Bus: "sata"}}
		c.Menu = LocalMenu{On: true, Seconds: 15}
		st.Profiles = []*Profile{{ID: "p00000001", Name: "Class PC", Config: proto.VMConfig{Cores: 1, MemoryMB: 1024, Firmware: "bios", Disks: c.first().Config.Disks}}}
		_, err := st.addProfile(c, "p00000001")
		return err
	})
	pc := connectClient(t, s, ts.URL, false, false)
	// next waits for a command and answers it.
	next := func(name string, data any, fail string) {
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
			wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgResult, ID: m.ID, Err: fail})
			return
		}
	}
	pick := func(id string) {
		b, _ := json.Marshal(proto.MenuPick{ID: id})
		wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgMenu, Data: b})
	}
	var m proto.Menu
	next(proto.CmdMenu, &m, "") // instead of starting the VM at once
	if m.Seconds != 15 || m.Default != "vm:" || len(m.Entries) < 4 || m.Entries[1].ID != "vm:p00000001" || m.Entries[1].Name != "Class PC" {
		t.Errorf("%+v", m)
	}
	pick("vm:p00000001")
	var v proto.StartVM
	next(proto.CmdVMStart, &v, "no disk")
	if v.VMID != "p00000001" || v.Config.UUID != s.store.Get().client(100).vm("p00000001").Config.UUID {
		t.Errorf("%+v", v)
	}
	m = proto.Menu{}
	if next(proto.CmdMenu, &m, ""); !strings.Contains(m.Note, "no disk") || m.Seconds != 0 {
		t.Errorf("%+v", m)
	}
	pick("drive:/dev/other")
	m = proto.Menu{}
	if next(proto.CmdMenu, &m, ""); m.Note == "" {
		t.Error("an unknown entry was accepted")
	}
	pick(menuRestart)
	next(proto.CmdReboot, nil, "")
	if c := call("PUT", "/api/clients/100/menu", LocalMenu{On: true}, nil); c != http.StatusBadRequest {
		t.Error(c)
	}
	if c := call("PUT", "/api/clients/100/menu", LocalMenu{Seconds: 10}, nil); c != 200 {
		t.Error(c)
	}
	m = proto.Menu{}
	if next(proto.CmdMenu, &m, ""); len(m.Entries) != 0 {
		t.Errorf("%+v", m)
	}
}

// caller asks the web interface's API without a sign-in.
func caller(t *testing.T, s *Server) func(method, path string, body, out any) int {
	return func(method, path string, body, out any) int {
		t.Helper()
		b, _ := json.Marshal(body)
		w := do(t, s.localOnly(s.api()), method, path, string(b))
		if out != nil {
			json.Unmarshal(w.Body.Bytes(), out)
		}
		if w.Code != 200 {
			t.Log(path, w.Body.String())
		}
		return w.Code
	}
}
