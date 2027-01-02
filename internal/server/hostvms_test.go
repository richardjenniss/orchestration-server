package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// fakeMachine runs the server's VMs on paper.
type fakeMachine struct {
	s       *Server
	started []proto.StartVM
	st      proto.Status
}

func (f *fakeMachine) Do(_ context.Context, name string, data json.RawMessage) (json.RawMessage, error) {
	set := func(id, state string) {
		f.st.VMs = slices.DeleteFunc(slices.Clone(f.st.VMs), func(v proto.VMStatus) bool { return v.VMID == id })
		if state != "" {
			f.st.VMs = append(f.st.VMs, proto.VMStatus{VMID: id, State: state})
		}
		if f.st.VM = (proto.VMStatus{State: proto.VMStopped}); len(f.st.VMs) > 0 {
			f.st.VM = f.st.VMs[0]
		}
	}
	switch name {
	case proto.CmdVMStart:
		var in proto.StartVM
		json.Unmarshal(data, &in)
		f.started = append(f.started, in)
		id := in.VMID
		if in.Install != nil {
			id = proto.InstallVM
			f.st.Install = &proto.InstallStatus{ID: in.Install.ID, State: proto.InstallRunning}
		}
		set(id, proto.VMRunning)
		for i := range f.st.VMs {
			if f.st.VMs[i].VMID == id {
				f.st.VMs[i].Config = &in.Config
			}
		}
	case proto.CmdVMShutdown, proto.CmdVMStop:
		var in proto.VMAction
		json.Unmarshal(data, &in)
		set(in.VM, "")
	}
	go f.s.localStatus()
	return nil, nil
}
func (f *fakeMachine) Status() proto.Status         { return f.st }
func (f *fakeMachine) Stores() (l []*proto.VMStore) { return nil }

// hostServer has 16 GB, two adapters and a storage on a drive of its own.
func hostServer(t *testing.T) (*Server, *fakeMachine, func(method, path, body string) (int, string)) {
	s, _ := testServer(t)
	s.cfg.Dev = true // no look at the real machine
	os.MkdirAll(filepath.Join(s.cfg.StorageDir, "s1"), 0o755)
	os.MkdirAll(filepath.Join(s.cfg.Root, localDir), 0o755)
	s.store.Update(func(st *State) error {
		st.Settings.Interface = macA
		st.Storages = []*Storage{{ID: "s1", Name: "one", Kind: "usb", FSUUID: "1234"}, {ID: "s2", Name: "nas", Kind: "nfs", Server: "10.0.0.5", Share: "/x"}}
		return nil
	})
	s.storage.sync(s.store.Get())
	s.updateHost(&proto.Inventory{MemoryBytes: 16 << 30, Threads: 8, KVM: true, Firmware: "uefi", NICs: []proto.NIC{{MAC: macA}, {MAC: macB}}})
	f := &fakeMachine{s: s, st: proto.Status{VM: proto.VMStatus{State: proto.VMStopped}}}
	s.addLocal(f)
	h := s.localOnly(s.api())
	return s, f, func(method, path, body string) (int, string) {
		w := do(t, h, method, path, body)
		return w.Code, w.Body.String()
	}
}

func TestHostVM(t *testing.T) {
	s, f, ask := hostServer(t)
	must := func(method, path, body string) {
		t.Helper()
		if c, b := ask(method, path, body); c != 200 {
			t.Fatalf("%s %s: %d %s", method, path, c, b)
		}
	}
	must("POST", "/api/clients/-1/vms", `{"name":"fileserver","from":"-"}`)
	h := s.store.Get().Host
	v := h.VMs[0]
	if v.Config.MemoryMB != 4096 || v.Config.NICs[0].Adapter != macA || h.Reserve != 2048 || h.Token == "" {
		t.Errorf("%+v, reserve %d", v.Config, h.Reserve)
	}
	patch := func(change func(c *proto.VMConfig)) (int, string) {
		b, _ := json.Marshal(s.store.Get().Host.vm(v.ID).Config)
		var c proto.VMConfig
		json.Unmarshal(b, &c)
		change(&c)
		b, _ = json.Marshal(map[string]any{"vm": c, "vmId": v.ID})
		return ask("PATCH", "/api/clients/-1", string(b))
	}
	disk := proto.VMDisk{ID: "disk0", Kind: proto.DiskFile, Bus: "sata", Storage: "s1", File: "{client}/a.qcow2", Format: "qcow2"}
	for what, change := range map[string]func(c *proto.VMConfig){
		"more memory than the server can spare": func(c *proto.VMConfig) { c.MemoryMB = 14337 },
		"a graphics card":                       func(c *proto.VMConfig) { c.GPU = &proto.GPURef{ID: "0000:01:00.0"} },
		"the server's TPM":                      func(c *proto.VMConfig) { c.TPM = proto.TPMHost },
		"an unknown adapter":                    func(c *proto.VMConfig) { c.NICs[0].Adapter = "02:00:00:00:00:99" },
	} {
		if c, b := patch(change); c == 200 {
			t.Errorf("accepted: %s %s", what, b)
		}
	}
	// A router has the client network and a second adapter, or one with VLANs.
	if c, b := patch(func(c *proto.VMConfig) {
		c.Disks, c.AutoStart = []proto.VMDisk{disk, {ID: "disk1", Kind: proto.DiskFile, Bus: "sata", Storage: "s2", File: "b.raw", Format: "raw"}}, true
		c.NICs = append(c.NICs, proto.VMNIC{Adapter: macB, Model: "virtio"}, proto.VMNIC{Adapter: macA, Model: "virtio", VLAN: 20})
	}); c != 200 {
		t.Fatal(b)
	}
	s.store.Update(func(st *State) error { st.Settings.Uplink = Uplink{Interface: macB, Mode: "dhcp"}; return nil })
	if err := s.startVMByID(t.Context(), hostID, v.ID); err == nil || !strings.Contains(err.Error(), "second network") {
		t.Errorf("the VM got the adapter of the second network: %v", err)
	}
	s.store.Update(func(st *State) error { st.Settings.Uplink = Uplink{}; return nil })
	s.storage.mu.Lock()
	s.storage.live["s2"] = &StorageLive{Online: true}
	s.storage.mu.Unlock()

	must("POST", "/api/clients/-1/action", `{"action":"start","vm":"`+v.ID+`"}`)
	if len(f.started) != 1 {
		t.Fatal("not started")
	}
	in := f.started[0]
	if x := in.Sources["disk0"]; x == nil || x.Share != nil || x.Local != filepath.Join(s.cfg.StorageDir, "s1") || x.File != "server/a.qcow2" || x.ReadOnly {
		t.Errorf("%+v", x)
	}
	if x := in.Sources["disk1"]; x == nil || x.Local != "" || x.Share == nil || x.Share.Server != "10.0.0.5" {
		t.Errorf("%+v", x)
	}
	if !in.Several || !in.Console.NoScreen || !in.Console.NoSound {
		t.Errorf("%+v", in)
	}
	if !s.storage.held("s1") || s.storage.held("s2") {
		t.Error("the wrong storages are open for writing")
	}
	if s.storageUnused(s.store.Get(), "s1") == nil {
		t.Error("the storage of a running VM counts as unused")
	}
	// Memory: 14 GB are for VMs, and a service needs some of it.
	if err := s.roomBeside(11000, 0); err == nil {
		t.Error("a service may take the memory of a running VM")
	}
	s.store.Update(func(st *State) error {
		st.Services = append(st.Services, &Service{ID: "x", MemoryMB: 8192})
		return nil
	})
	if r := s.store.Get().Host.Reserve; r != 2048+8192 {
		t.Errorf("reserve %d", r)
	}
	must("POST", "/api/clients/-1/vms", `{"name":"second","from":"`+v.ID+`"}`)
	second := s.store.Get().Host.VMs[1]
	if c, b := ask("POST", "/api/clients/-1/action", `{"action":"start","force":true,"vm":"`+second.ID+`"}`); c != 409 || !strings.Contains(b, "not enough memory") && !strings.Contains(b, "in use") {
		t.Errorf("%d %s", c, b)
	}
	if c, _ := ask("PUT", "/api/server/reserve", `{"keepMb":100}`); c == 200 {
		t.Error("a reserve of 100 MB")
	}
	must("PUT", "/api/server/reserve", `{"keepMb":1024}`)
	if x := s.hostVMView(s.store.Get()); x.RoomMB != 16384-1024-8192 || x.Problem != "" {
		t.Errorf("%+v", x)
	}
	// Another adapter for the client network takes the VMs with it.
	s.store.Update(func(st *State) error { st.Settings.Interface = "02:00:00:00:00:77"; return nil })
	if n := s.store.Get().Host.VMs[0].Config.NICs; n[0].Adapter != "02:00:00:00:00:77" || n[1].Adapter != macB {
		t.Errorf("%+v", n)
	}
	// The server turns off.
	s.hostVMsDown(t.Context())
	if len(f.st.VMs) != 0 {
		t.Error("the VM still runs")
	}
	until(t, "the storage is open", func() bool { return !s.storage.held("s1") })
	if err := s.startVMByID(t.Context(), hostID, v.ID); err == nil {
		t.Error("a VM starts while the server turns off")
	}
}

func TestHostVMsStartOnce(t *testing.T) {
	s, f, ask := hostServer(t)
	ask("POST", "/api/clients/-1/vms", `{"name":"a","from":"-"}`)
	s.store.Update(func(st *State) error {
		st.Host.VMs[0].Config.AutoStart = true
		st.Host.VMs[0].Config.Disks = []proto.VMDisk{{ID: "disk0", Kind: proto.DiskFile, Bus: "sata", Storage: "s1", File: "a.raw", Format: "raw"}}
		st.Host.Deploy = &Deploy{ID: "d", Stage: DeployInstalling, VM: &DeployVM{ID: st.Host.VMs[0].ID}}
		return nil
	})
	s.startHostVMs()
	s.startHostVMs() // the program restarted, the machine did not
	if len(f.started) != 1 {
		t.Errorf("started %d times", len(f.started))
	}
	if d := s.store.Get().Host.Deploy; d.Stage != DeployFailed {
		t.Errorf("%+v", d)
	}
}

func TestHostVMNeedsInstalledServer(t *testing.T) {
	s, _, ask := hostServer(t)
	ask("POST", "/api/clients/-1/vms", `{"name":"a","from":"-"}`)
	s.cfg.Dev = false
	err := s.hostVMProblem(s.store.Get())
	s.cfg.Dev = true
	if err == nil || !strings.Contains(err.Error(), "Install it on a local drive") {
		t.Error(err)
	}
	b, err := s.settingsBackup("")
	if err != nil || strings.Contains(string(b), `"tpm":"`) {
		t.Error(err)
	}
	in, err := decodeState(b)
	if err != nil || len(in.Host.VMs) != 1 {
		t.Errorf("the backup lacks the server's VMs: %v", err)
	}
}
