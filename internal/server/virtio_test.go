package server

import (
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestPrepareVirtIO(t *testing.T) {
	s := driverServer(t)
	s.store.Update(func(st *State) error {
		st.Clients[0].VM.Disks = []proto.VMDisk{{ID: "disk0", Kind: proto.DiskDrive, Path: "/dev/sda", Bus: "sata"}}
		return nil
	})
	_, ts := testServer(t)
	ts.Config.Handler = s.webHandler()
	api := s.localOnly(s.api())
	post := func() int { return do(t, api, "POST", "/api/clients/100/windows/virtio", "").Code }
	bus := func() string { return s.store.Get().client(100).VM.Disks[0].Bus }
	if post() != 400 {
		t.Error("prepared without an agent")
	}
	key := s.store.Get().WinKey
	pc := connectPC(t, s, ts.URL, key, proto.WinHello{EnrollKey: key, Hostname: "PC1", UUID: uuidA, MACs: []string{macA}, OS: "Windows 11"})
	pc.status(proto.WinStatus{UptimeSec: 100})
	if post() != 400 {
		t.Error("prepared outside of the VM")
	}
	hv := connectClient(t, s, ts.URL, false, false)
	for _, ok := range []bool{false, true} {
		until(t, "not connected, or still busy", func() bool {
			return s.hub.get(100) != nil && s.win.get(100) != nil && s.store.Get().client(100).Windows.running() == nil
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
	until(t, "not remembered", func() bool { return s.store.Get().client(100).Windows.VirtIO })
	if post() != 400 {
		t.Error("prepared twice")
	}
}
