package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func (p *fakePC) runs(vm string) {
	b, _ := json.Marshal(proto.Status{VM: proto.VMStatus{State: proto.VMRunning, VMID: vm}})
	wsjson.Write(p.t.Context(), p.ws, proto.Message{Type: proto.MsgStatus, Data: b})
}

func classProfile(s *Server) {
	s.store.Update(func(st *State) error {
		d := []proto.VMDisk{{ID: "disk0", Kind: proto.DiskDrive, Path: st.client(100).Inventory.Disks[0].Path, Bus: "sata"}}
		st.Profiles = []*Profile{{ID: "p00000001", Name: "Class PC", Config: proto.VMConfig{Cores: 1, MemoryMB: 1024, Firmware: "bios", Disks: d}}}
		return nil
	})
}

func TestBulkProfile(t *testing.T) {
	s, url := bulkServer(t)
	classProfile(s)
	for _, every := range []bool{false, true} {
		pc := connectClient(t, s, url, false, false)
		pc.vm(proto.VMStopped)
		until(t, "no status", func() bool { return s.hub.get(100).vmState() == proto.VMStopped })
		if _, err := s.startBulk(t.Context(), only(bulkRequest{Action: bulkBoot, Choice: "vm:p00000001", Every: every, StartVM: true, Restart: true})); err != nil {
			t.Fatal(err)
		}
		if n := pc.command(nil); n != proto.CmdReboot {
			t.Fatal(n)
		}
		pc.quit(s)
		c, start := s.store.Get().client(100), startEvery
		if !every {
			start = c.Next.ID
		}
		do(t, s.plainHandler(), "GET", "/start/"+c.Token+"/"+start, "")
		pc = connectClient(t, s, url, !every, false)
		var v proto.StartVM
		if n := pc.command(&v); n != proto.CmdVMStart || v.VMID != "p00000001" {
			t.Fatalf("every %v: %s %q", every, n, v.VMID)
		}
		if every { // and the next time it does not start
			if it := item(t, s); it.State != proto.JobFailed || !strings.Contains(it.Error, "Class PC did not start") {
				t.Errorf("%+v", it)
			}
		} else {
			pc.runs("p00000001")
			if it := item(t, s); it.State != proto.JobPassed || it.Step != "Runs the VM Class PC" {
				t.Errorf("%+v", it)
			}
		}
		pc.quit(s)
	}
}

// Without a restart: the running VM makes room for that of the profile.
func TestBulkStartProfile(t *testing.T) {
	s, url := bulkServer(t)
	h := s.localOnly(s.api())
	if w := do(t, h, "POST", "/api/bulk/plan", `{"clients":[100],"action":"vm-start","choice":"vm:p00000001"}`); w.Code == 200 {
		t.Error("an unknown profile was accepted")
	}
	classProfile(s)
	pc := connectClient(t, s, url, false, false)
	pc.vm(proto.VMRunning)
	until(t, "no status", func() bool { return s.hub.get(100).vmState() == proto.VMRunning })
	if w := do(t, h, "POST", "/api/bulk/plan", `{"clients":[100],"action":"vm-start","choice":"vm:p00000001"}`); !strings.Contains(w.Body.String(), "Starts Class PC, the VM that runs now shuts down first") || len(s.store.Get().client(100).others()) != 0 {
		t.Error(w.Body)
	}
	before := s.store.Get().client(100).Orchestration
	s.startBulk(t.Context(), only(bulkRequest{Action: bulkVMStart, Choice: "vm:p00000001"}))
	if n := pc.command(nil); n != proto.CmdVMShutdown {
		t.Fatal(n)
	}
	pc.vm(proto.VMStopped)
	var v proto.StartVM
	if n := pc.command(&v); n != proto.CmdVMStart || v.VMID != "p00000001" {
		t.Fatalf("%s %q", n, v.VMID)
	}
	if it := item(t, s); it.State != proto.JobPassed {
		t.Errorf("%+v", it)
	}
	if c := s.store.Get().client(100); c.Orchestration != before || c.Next != nil || c.vm("p00000001") == nil {
		t.Errorf("%+v", c)
	}
	pc.runs("p00000001")
	until(t, "no status", func() bool { _, r := s.hub.get(100).vmID(); return r })
	s.startBulk(t.Context(), only(bulkRequest{Action: bulkVMStart, Choice: "vm:p00000001"}))
	if it := item(t, s); it.Step != "It was running already" {
		t.Errorf("%+v", it)
	}
}

// The boot menu of a VM starts one that only this client has, such as its first one, which has no ID.
func TestBulkStartOwn(t *testing.T) {
	s, url := bulkServer(t)
	s.store.Update(func(st *State) error {
		c := st.client(100)
		c.first().Config.Disks = []proto.VMDisk{{ID: "disk1", Kind: proto.DiskDrive, Path: c.Inventory.Disks[0].Path, Bus: "sata"}}
		c.VMs = append(c.VMs, &ClientVM{ID: "a0000001", Name: "Second", Config: proto.VMConfig{Cores: 1, MemoryMB: 512, Firmware: "bios"}})
		return nil
	})
	pc := connectClient(t, s, url, false, false)
	pc.runs("a0000001")
	until(t, "no status", func() bool { return s.hub.get(100).vmState() == proto.VMRunning })
	h := s.localOnly(s.api())
	if w := do(t, h, "POST", "/api/bulk/plan", `{"clients":[100],"action":"vm-start","choice":"vm:a0000009"}`); w.Code == 200 {
		t.Error("an unknown VM was accepted")
	}
	if _, err := s.startBulk(t.Context(), only(bulkRequest{Action: bulkVMStart, Choice: "vm:"})); err != nil {
		t.Fatal(err)
	}
	if n := pc.command(nil); n != proto.CmdVMShutdown {
		t.Fatal(n)
	}
	pc.vm(proto.VMStopped)
	var v proto.StartVM
	if n := pc.command(&v); n != proto.CmdVMStart || v.VMID != "" {
		t.Fatal(n, v.VMID)
	}
}
