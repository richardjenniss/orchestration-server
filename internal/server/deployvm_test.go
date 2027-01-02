package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// twoVMs gives client 100 a second VM with a disk that is a file, and connects it.
func twoVMs(t *testing.T, s *Server) *fakePC {
	s.waits.poll = 5 * time.Millisecond
	s.storage.mu.Lock()
	s.storage.live["s00000001"] = &StorageLive{Online: true, Free: 1 << 40, ISOs: []ISOFile{{Path: linuxISO}}}
	s.storage.mu.Unlock()
	s.store.Update(func(st *State) error {
		c := st.client(100)
		nic := proto.VMNIC{Adapter: c.BootMAC, MAC: "52:54:00:aa:bb:cc", Model: "e1000e"}
		c.first().Config.UUID, c.first().Config.AutoStart = "uuid-main", false
		c.VMs = append([]*ClientVM{c.first()}, []*ClientVM{{ID: "v00000001", Name: "Two", NVRAM: []byte("old"), TPM: []byte("old"), Config: proto.VMConfig{UUID: "uuid-two", Cores: 2, MemoryMB: 2048, Firmware: "uefi", NICs: []proto.VMNIC{nic}, Disks: []proto.VMDisk{
			{ID: "cd1", CDROM: true}, {ID: "disk1", Kind: proto.DiskDrive, Path: "/dev/sda", Bus: "sata"},
			{ID: "disk2", Kind: proto.DiskFile, Storage: "s00000001", Bus: "virtio", File: "two.qcow2", Format: "qcow2", Bytes: 64 << 30},
			{ID: "disk3", Kind: proto.DiskLocal, Path: "/dev/disk/by-partuuid/0a1b2c3d-01", Bus: "virtio", File: "small.qcow2", Format: "qcow2", Bytes: 8 << 30}, {ID: "disk4", Kind: proto.DiskClone, Image: "i00000001"}}}}}...)
		c.Inventory.Disks[0].Partitions = []proto.Partition{{Name: "sda1", Path: "/dev/disk/by-partuuid/0a1b2c3d-01", FSType: "ext4", SizeBytes: 1 << 39}}
		return nil
	})
	ts := httptest.NewServer(s.webHandler())
	t.Cleanup(ts.Close)
	pc := connectClient(t, s, ts.URL, false, false)
	pc.reports(s)
	return pc
}

// dropCopy removes the disk whose root image does not exist, because a VM can't start with it.
func dropCopy(s *Server) {
	s.store.Update(func(st *State) error {
		d := &st.client(100).others()[0].Config.Disks
		*d = (*d)[:4]
		return nil
	})
}

func (p *fakePC) installs(st *proto.InstallStatus) {
	b, _ := json.Marshal(proto.Status{VM: proto.VMStatus{State: proto.VMStopped}, Install: st})
	wsjson.Write(p.t.Context(), p.ws, proto.Message{Type: proto.MsgStatus, Data: b})
}

func (p *fakePC) next(name string, in any) {
	p.t.Helper()
	for {
		n := p.command(in)
		if n == name {
			return
		}
		if n != proto.CmdRefresh && n != proto.CmdMenu {
			p.t.Fatalf("%s instead of %s", n, name)
		}
	}
}

func TestWindowsOnVMDisk(t *testing.T) {
	s := windowsServer(t)
	pc := twoVMs(t, s)
	api := s.localOnly(s.api())
	post := func(vm, disk string) (int, string) {
		w := do(t, api, "POST", "/api/clients/100/windows", `{"answer":"`+s.store.Get().Answers[0].ID+`","vm":{"id":"`+vm+`","disk":"`+disk+`"}}`)
		return w.Code, w.Body.String()
	}
	for _, x := range [][3]string{{"v00000009", "disk2", "does not exist"}, {"v00000001", "", "choose"}, {"v00000001", "cd1", "choose"}, {"v00000001", "disk3", "at least"}, {"v00000001", "disk4", "root image"}} {
		if code, b := post(x[0], x[1]); code == 200 || !strings.Contains(b, x[2]) {
			t.Errorf("%v: %d %s", x, code, b)
		}
	}
	s.store.Update(func(st *State) error { st.client(100).others()[0].Config.NICs[0].VLAN = 5; return nil })
	if code, b := post("v00000001", "disk2"); code == 200 || !strings.Contains(b, "network adapter") {
		t.Error(code, b)
	}
	s.store.Update(func(st *State) error { st.client(100).others()[0].Config.NICs[0].VLAN = 0; return nil })
	dropCopy(s)
	if code, b := post("v00000001", "disk2"); code != 200 {
		t.Fatal(b)
	}
	var in proto.StartVM
	pc.next(proto.CmdVMStart, &in)
	if in.VMID != "" || in.Install == nil || in.Install.Target != "disk2" || len(in.Config.Disks) != 2 || !in.Config.Disks[0].CDROM || in.Config.Disks[1].Bus != "sata" || in.Config.UUID != "uuid-two" || in.Config.Firmware != "uefi" || in.Sources["disk2"] == nil || in.Sources["cd0"] == nil {
		t.Fatalf("%+v %+v", in, in.Install)
	}
	d := s.store.Get().client(100).Deploy
	if d.Disk != "" || !strings.Contains(d.DiskName, "of the VM Two") || !strings.Contains(bootFile(s), "orch.mode=hypervisor") {
		t.Errorf("%+v", d)
	}
	pc.installs(&proto.InstallStatus{ID: d.ID, State: proto.InstallRunning})
	if w := do(t, api, "POST", "/api/clients/100/action", `{"action":"start","vm":"v00000001","force":true}`); w.Code == 200 {
		t.Error("the VM started while its disk gets Windows")
	}
	if len(s.store.Get().client(100).Uses) == 0 {
		t.Error("the disk is free for others")
	}
	pc.installs(&proto.InstallStatus{ID: d.ID, State: proto.InstallDone, ESP: "0a1b2c3d-0000-1111-2222-0123456789ab"})
	in = proto.StartVM{}
	pc.next(proto.CmdVMStart, &in)
	c := s.store.Get().client(100)
	v := c.others()[0]
	if in.VMID != "v00000001" || in.Install != nil || c.Orchestration != OrchHypervisor || v.Local || v.Config.Disks[0].ID != "disk2" || v.Config.Disks[0].Bus != "sata" || len(v.Config.Disks) != 4 || v.NVRAM != nil || v.TPM != nil || !v.Config.AutoStart || c.Deploy.Stage != DeployStarting {
		t.Errorf("%+v %+v %s", in, v, c.Orchestration)
	}
	if _, err := c.mainLocal(); err == nil && c.Inventory.Disks[0].Partitions == nil {
		t.Error("the VM's disk counts as the client's own system")
	}
	pc.reports(s, "v00000001")
	go cancelAt(t, s, DeployStarting)
	var a proto.VMAction
	pc.next(proto.CmdVMStop, &a)
	if a.VM != "v00000001" || s.store.Get().client(100).others()[0].Config.AutoStart {
		t.Errorf("%+v", a)
	}
}

func TestLinuxOnVMDisk(t *testing.T) {
	s := linuxServer(t)
	pc := twoVMs(t, s)
	dropCopy(s)
	api, plain, web := s.localOnly(s.api()), s.plainHandler(), s.webHandler()
	begin := func() *Deploy {
		t.Helper()
		if w := do(t, api, "POST", "/api/clients/100/linux", linuxBody(map[string]any{"disk": "", "bytes": 0, "vm": DeployVM{ID: "v00000001", Disk: "disk2"}})); w.Code != 200 {
			t.Fatal(w.Body)
		}
		return s.store.Get().client(100).Deploy
	}
	d := begin()
	var in proto.StartVM
	pc.next(proto.CmdVMStart, &in)
	l := in.Install.Linux
	if l == nil || len(in.Config.Disks) != 1 || in.Config.Disks[0].Bus != "virtio" || len(in.Config.NICs) != 1 || in.Config.SecureBoot || in.Config.MemoryMB < linuxVMMemory || !strings.Contains(l.Command, "BOOTIF=01-52-54-00-aa-bb-cc ") || len(l.Initrd) != 3 {
		t.Fatalf("%+v %+v", in, l)
	}
	if strings.Contains(bootFile(s), "/linux/") || do(t, plain, "GET", "/linux/"+d.Token+"/boot", "").Code != 404 {
		t.Error("the client itself would start the installer")
	}
	if w := do(t, plain, "GET", "/linux/"+d.Token+"/answers.cpio", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"only":true`) || !strings.Contains(w.Body.String(), "force-efi-extra-removable boolean true") {
		t.Error("wrong answers", w.Code)
	}
	report := func(r proto.LinuxReport) int {
		b, _ := json.Marshal(r)
		return do(t, web, "POST", "/linux/report", string(b), "Authorization", "Bearer "+d.Token).Code
	}
	report(proto.LinuxReport{State: proto.InstallRunning, Step: "Partitioning", Percent: 10})
	if code := report(proto.LinuxReport{State: proto.InstallDone}); code != 204 {
		t.Error(code)
	}
	if x := s.store.Get().client(100).Deploy; x.Stage != DeployInstalling || x.Linux.GrubPassword != "" {
		t.Errorf("%+v", x)
	}
	pc.installs(&proto.InstallStatus{ID: d.ID, State: proto.InstallDone})
	in = proto.StartVM{}
	pc.next(proto.CmdVMStart, &in)
	c := s.store.Get().client(100)
	if in.VMID != "v00000001" || c.Orchestration != OrchHypervisor || c.others()[0].Config.Disks[0].ID != "disk2" || c.others()[0].Config.Disks[0].Bus != "virtio" || c.Deploy.Stage != DeployStarting {
		t.Errorf("%+v %s %+v", in, c.Orchestration, c.Deploy)
	}

	// An installer that only ends has not installed anything.
	s.updateDeploy(100, d.ID, func(_ *Client, d *Deploy) error { d.stage(DeployReady); return nil })
	pc.reports(s)
	until(t, "still starting", func() bool { return !s.isStarting(100) })
	d = begin()
	pc.next(proto.CmdVMStart, &in)
	pc.installs(&proto.InstallStatus{ID: d.ID, State: proto.InstallDone})
	until(t, "not failed", func() bool { return s.store.Get().client(100).Deploy.Stage == DeployFailed })
	until(t, "disk not released", func() bool { pc.installs(nil); return len(s.store.Get().client(100).Uses) == 0 })

	d = begin()
	pc.next(proto.CmdVMStart, &in)
	pc.installs(&proto.InstallStatus{ID: d.ID, State: proto.InstallRunning})
	go cancelAt(t, s, DeployInstalling)
	var a proto.VMAction
	pc.next(proto.CmdVMStop, &a)
	if code := report(proto.LinuxReport{State: proto.InstallRunning}); a.VM != proto.InstallVM || code != 410 {
		t.Errorf("%+v %d", a, code)
	}
}

func TestRestartContainer(t *testing.T) {
	s, ts := ctServer(t)
	s.store.Update(func(st *State) error {
		c := st.client(100)
		c.Containers = []*ClientCT{{ID: "c00000000", Name: "web", Config: proto.CTConfig{Template: "t00000001"}}}
		return nil
	})
	pc := connectClient(t, s, ts.URL, false, false)
	state := func(x string) {
		b, _ := json.Marshal(proto.Status{VM: proto.VMStatus{State: proto.VMStopped}, Containers: []proto.CTStatus{{ID: "c00000000", State: x}}})
		wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgStatus, Data: b})
	}
	state(proto.CTRunning)
	until(t, "not running", func() bool { return s.hub.get(100).ctRuns("c00000000") })
	code := make(chan int, 1)
	go func() {
		code <- do(t, s.localOnly(s.api()), "POST", "/api/clients/100/containers/c00000000/action", `{"action":"restart"}`).Code
	}()
	var a proto.CTAction
	if n := pc.command(&a); n != proto.CmdCTStop || a.Kill {
		t.Fatal(n, a)
	}
	state(proto.CTStopped)
	var in proto.StartCT
	if n := pc.command(&in); n != proto.CmdCTStart || in.ID != "c00000000" {
		t.Fatal(n, in)
	}
	if c := <-code; c != 200 {
		t.Error(c)
	}
}
