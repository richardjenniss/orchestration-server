package server

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// reports sends a status with these VMs running. The first is on the monitor.
func (p *fakePC) reports(s *Server, vms ...string) {
	st := proto.Status{VM: proto.VMStatus{State: proto.VMStopped}}
	for n, id := range vms {
		cfg := s.store.Get().client(100).vm(id).Config
		x := proto.VMStatus{State: proto.VMRunning, VMID: id, Config: &cfg, CPUPercent: float64(10 * (n + 1)), MemHost: 100}
		if n == 0 {
			st.VM = x
		}
		st.VMs = append(st.VMs, x)
	}
	b, _ := json.Marshal(st)
	wsjson.Write(p.t.Context(), p.ws, proto.Message{Type: proto.MsgStatus, Data: b})
	until(p.t, "the status did not arrive", func() bool {
		var l []string
		for _, x := range s.hub.get(100).running() {
			l = append(l, x.VMID)
		}
		return slices.Equal(l, vms)
	})
}

// severalVMs gives client 100 three VMs with 1 GB each.
func severalVMs(t *testing.T, on bool) (*Server, string) {
	s, url, _, _ := schedServer(t)
	s.waits.poll = 5 * time.Millisecond
	vm := func(id, drive string, auto bool) proto.VMConfig {
		return proto.VMConfig{UUID: "uuid-" + id, Cores: 1, MemoryMB: 1024, Firmware: "bios", AutoStart: auto, Disks: []proto.VMDisk{
			{ID: "disk0", Kind: proto.DiskFile, Bus: "sata", Storage: "s00000001", File: id + ".qcow2", Format: "qcow2"},
			{ID: "disk1", Kind: proto.DiskDrive, Bus: "sata", Path: drive}}}
	}
	s.store.Update(func(st *State) error {
		c := st.client(100)
		c.Several = on
		c.Inventory.MemoryBytes = 4096 << 20 // 2560 MB for VMs
		c.Inventory.Disks = []proto.Disk{{Path: "/dev/sda", Name: "sda", Model: "A"}, {Path: "/dev/sdb", Name: "sdb", Model: "B"}, {Path: "/dev/sdc", Name: "sdc", Model: "C"}}
		c.first().Config = vm("main", "/dev/sda", true)
		c.VMs = append([]*ClientVM{c.first()}, []*ClientVM{{ID: "v00000001", Name: "Two", Config: vm("two", "/dev/sdb", true)}, {ID: "v00000002", Name: "Three", Config: vm("three", "/dev/sdb", false)}}...)
		return nil
	})
	return s, url
}

func TestSeveralVMs(t *testing.T) {
	s, url := severalVMs(t, true)
	pc := connectClient(t, s, url, false, false) // as after its start
	var in proto.StartVM
	// Both with auto start come, one after the other.
	if n := pc.command(&in); n != proto.CmdVMStart || in.VMID != "" || !in.Several || in.Console.Monitor != "" {
		t.Fatalf("%s %+v", n, in)
	}
	pc.reports(s, "")
	if n := pc.command(&in); n != proto.CmdVMStart || in.VMID != "v00000001" {
		t.Fatalf("%s %+v", n, in)
	}
	pc.reports(s, "", "v00000001")
	until(t, "still starting", func() bool { return !s.isStarting(100) })
	uses := func() (l []string) {
		for _, u := range s.store.Get().client(100).Uses {
			l = append(l, u.VM)
		}
		return l
	}
	if l := uses(); !slices.Equal(l, []string{"uuid-main", "uuid-two"}) {
		t.Error(l)
	}
	act := func(body string) string {
		return do(t, s.localOnly(s.api()), "POST", "/api/clients/100/action", body).Body.String()
	}
	if b := act(`{"action":"start","vm":"v00000001"}`); !strings.Contains(b, "running already") {
		t.Error(b)
	}
	if b := act(`{"action":"start","vm":"v00000002","force":true}`); !strings.Contains(b, "in use by the VM Two") {
		t.Error(b)
	}
	s.store.Update(func(st *State) error { st.client(100).others()[1].Config.Disks[1].Path = "/dev/sdc"; return nil })
	if b := act(`{"action":"start","vm":"v00000002"}`); !strings.Contains(b, `"force":true`) || !strings.Contains(b, "wants 1 GB, and the VMs that run leave 512 MB") {
		t.Error(b)
	}
	// A command goes to the VM that it names.
	go act(`{"action":"pause","vm":"v00000001"}`)
	var to proto.VMAction
	if n := pc.command(&to); n != proto.CmdVMPause || to.VM != "v00000001" {
		t.Errorf("%s %+v", n, to)
	}
	// The one that ends gives its disks back, the other keeps them.
	pc.reports(s, "v00000001")
	until(t, "disks not released", func() bool { return slices.Equal(uses(), []string{"uuid-two"}) })
	if l := s.vmDiskViews(s.store.Get(), s.store.Get().client(100)); len(l) != 3 || l[0].Path != "vm:v00000001/disk0" || !l[0].Live || l[1].Live {
		t.Errorf("%+v", l)
	}

	// A visit turns all of them off and starts them again.
	pc.reports(s, "", "v00000001")
	var v Visit
	done := make(chan error, 1)
	go func() {
		done <- s.freeDrives(t.Context(), 100, &v, func() {}, visitOptions{note: func(string) {}})
	}()
	for _, want := range []string{"", "v00000001"} {
		to = proto.VMAction{}
		if n := pc.command(&to); n != proto.CmdVMShutdown || to.VM != want {
			t.Fatalf("%s %+v", n, to)
		}
	}
	pc.reports(s)
	if err := <-done; err != nil || len(v.VMs) != 2 {
		t.Fatal(err, v)
	}
	go s.giveBack(t.Context(), 100, &v, func() {})
	for _, want := range []string{"", "v00000001"} {
		in = proto.StartVM{}
		if n := pc.command(&in); n != proto.CmdVMStart || in.VMID != want {
			t.Fatalf("%s %+v", n, in)
		}
		pc.reports(s, []string{"", "v00000001"}[:1+len(want)/9]...)
	}
}

func TestOneVMAtATime(t *testing.T) {
	s, url := severalVMs(t, false)
	pc := connectClient(t, s, url, false, false)
	var in proto.StartVM
	if n := pc.command(&in); n != proto.CmdVMStart || in.Several {
		t.Fatalf("%s %+v", n, in)
	}
	pc.reports(s, "")
	if err := s.startVMByID(t.Context(), 100, "v00000001"); err == nil || !strings.Contains(err.Error(), "a VM is already running") {
		t.Error(err)
	}
	h := s.localOnly(s.api())
	if w := do(t, h, "PUT", "/api/clients/100/several", `{"on":true}`); w.Code != 200 || !s.store.Get().client(100).Several {
		t.Error(w.Body)
	}
	if w := do(t, h, "PUT", "/api/clients/100/vm-options", `{"vm":"v0000000f","local":true}`); w.Code == 200 {
		t.Error("an unknown VM for the monitor")
	}
	go do(t, h, "PUT", "/api/clients/100/vm-options", `{"vm":"v00000002","local":true}`)
	var c proto.Console
	if n := pc.command(&c); n != proto.CmdConsole || c.Monitor != "v00000002" {
		t.Errorf("%s %+v", n, c)
	}
}

func TestVMHistory(t *testing.T) {
	h := newHub()
	st := proto.Status{VMs: []proto.VMStatus{{State: proto.VMRunning, CPUPercent: 10, MemHost: 5}, {VMID: "b", State: proto.VMRunning, CPUPercent: 30, MemHost: 7, NetRxPS: 2}}}
	h.record(1, &st)
	if l := h.historyOf(1); len(l) != 1 || l[0].VMMem != 12 || l[0].VMCPU != 30 || l[0].Rx != 2 {
		t.Errorf("%+v", l)
	}
	if l := h.vmHistory(1, "b"); len(l) != 1 || l[0].VMMem != 7 {
		t.Errorf("%+v", l)
	}
	h.forget(1)
	if len(h.vms) != 0 {
		t.Error("the VMs of a deleted client are left")
	}
}

// A profile's screen size, and that of one client.
func TestOwnScreenSize(t *testing.T) {
	s, _ := severalVMs(t, false)
	h := s.localOnly(s.api())
	var made struct{ ID string }
	json.Unmarshal(do(t, h, "POST", "/api/profiles", `{"name":"Class","config":{"cores":1,"memoryMb":512,"firmware":"bios"}}`).Body.Bytes(), &made)
	if p := s.store.Get().profile(made.ID); p == nil || p.Config.Screen != proto.ScreenAuto {
		t.Fatalf("a new profile: %+v", p)
	}
	do(t, h, "PUT", "/api/profiles/"+made.ID+"/clients", `{"clients":[100]}`)
	size := func() string { return s.store.Get().client(100).vm(made.ID).Config.Screen }
	if size() != proto.ScreenAuto {
		t.Error(size())
	}
	if w := do(t, h, "PUT", "/api/clients/100/vms/"+made.ID+"/screen", `{"screen":"full"}`); w.Code != 200 || size() != proto.ScreenFull {
		t.Error(w.Body, size())
	}
	do(t, h, "PUT", "/api/profiles/"+made.ID, `{"name":"Class","config":{"cores":1,"memoryMb":512,"firmware":"bios","screen":"1024x768"}}`)
	if size() != proto.ScreenFull {
		t.Error("the profile changed the client's own size")
	}
	if do(t, h, "PUT", "/api/clients/100/vms/"+made.ID+"/screen", `{"screen":""}`); size() != "1024x768" {
		t.Error(size())
	}
	if w := do(t, h, "PUT", "/api/clients/100/vms/v00000001/screen", `{"screen":"full"}`); w.Code == 200 {
		t.Error("a VM without a profile")
	}
}
