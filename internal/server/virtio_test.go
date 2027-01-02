package server

import (
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestPrepareVirtIO(t *testing.T) {
	s := driverServer(t)
	s.store.Update(func(st *State) error {
		st.Clients[0].first().Config.Disks = []proto.VMDisk{{ID: "disk0", Kind: proto.DiskDrive, Path: "/dev/sda", Bus: "sata"}}
		return nil
	})
	_, ts := testServer(t)
	ts.Config.Handler = s.webHandler()
	api := s.localOnly(s.api())
	post := func() int { return do(t, api, "POST", "/api/clients/100/windows/virtio?vm=", "").Code }
	bus := func() string { return s.store.Get().client(100).first().Config.Disks[0].Bus }
	if post() != 400 {
		t.Error("prepared without an agent")
	}
	key := s.store.Get().WinKey
	pc := connectPC(t, s, ts.URL, key, proto.WinHello{EnrollKey: key, Hostname: "PC1", UUID: s.store.Get().client(100).first().Config.UUID, MACs: []string{macA}, OS: "Windows 11"})
	pc.status(proto.WinStatus{UptimeSec: 100})
	if post() != 400 {
		t.Error("prepared outside of the VM")
	}
	hv := connectClient(t, s, ts.URL, false, false)
	for _, ok := range []bool{false, true} {
		until(t, "not connected, or still busy", func() bool {
			return s.hub.get(100) != nil && s.win.get(sysID{100, ""}) != nil && s.store.Get().client(100).first().Windows.running() == nil
		})
		if c := post(); c != 200 {
			t.Fatal(c)
		}
		var d proto.VMTestDrive
		var j proto.WinJob
		if n := hv.command(&d); n != proto.CmdVMTestDrive || !d.On {
			t.Fatal(n, d)
		}
		if pc.command(&j); !j.VirtIO || !strings.Contains(j.Script, "ORCH_DRIVERS") {
			t.Fatalf("%+v", j)
		}
		st := proto.WinJobStatus{ID: j.ID, Kind: j.Kind, State: proto.JobFailed, Error: "no"}
		if ok {
			st.State, st.Error = proto.JobPassed, ""
		}
		pc.status(proto.WinStatus{UptimeSec: 100, VirtIO: ok, Job: &st})
		if n := hv.command(&d); n != proto.CmdVMTestDrive || d.On {
			t.Fatal(n, d)
		}
		if !ok && bus() != "sata" {
			t.Error("the VM was changed although the test failed")
		}
	}
	until(t, "the VM was not changed", func() bool { return bus() == "virtio" })
	until(t, "not remembered", func() bool { return s.store.Get().client(100).first().Windows.VirtIO })
	if post() != 400 {
		t.Error("prepared twice")
	}
}

// A client can have several VMs, and its Windows can be in any of them.
func TestWindowsInAnotherVM(t *testing.T) {
	const uuid = "5f0c1a52-7d0e-4b52-9f3a-2f6f1f0c9a77"
	s := driverServer(t)
	s.store.Update(func(st *State) error {
		c := st.Clients[0]
		sata := func() []proto.VMDisk {
			return []proto.VMDisk{{ID: "disk0", Kind: proto.DiskFile, File: "a.qcow2", Bus: "sata"}}
		}
		c.first().Config.Disks = sata()
		c.VMs = append([]*ClientVM{c.first()}, []*ClientVM{{ID: "v1", Name: "Second", Config: proto.VMConfig{UUID: uuid, Disks: sata()}}}...)
		return nil
	})
	s.store.Update(func(st *State) error {
		h := &proto.WinHello{EnrollKey: st.WinKey, UUID: strings.ToUpper(uuid), MACs: []string{"52:54:00:00:00:09"}}
		id, created, err := enroll(st, h, "", "10.77.0.9", func(sysID, string) bool { return false })
		if err != nil || created || id != (sysID{100, "v1"}) {
			t.Fatal(id, created, err)
		}
		return nil
	})
	if err := s.useVirtIO(sysID{100, "v1"}); err != nil {
		t.Fatal(err)
	}
	c := s.store.Get().client(100)
	if c.first().Config.Disks[0].Bus != "sata" || c.vm("v1").Config.Disks[0].Bus != "virtio" {
		t.Error("changed the wrong VM")
	}
	s.store.Update(func(st *State) error { st.client(100).others()[0].Profile = true; return nil })
	if s.useVirtIO(sysID{100, "v1"}) == nil {
		t.Error("changed a VM that follows a profile")
	}
}
