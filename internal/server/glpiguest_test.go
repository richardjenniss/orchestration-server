package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/glpi/glpitest"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestSendGuestsToGLPI(t *testing.T) {
	s, ts := testServer(t)
	h, g := s.localOnly(s.api()), &glpitest.GLPI{}
	gs := httptest.NewServer(g)
	defer gs.Close()
	hi := hello(uuidA, proto.ModeHypervisor, macA)
	hi.Inventory.Serial, hi.Inventory.CPU, hi.Inventory.Threads = "S1", "Some CPU", 8
	var asked proto.ReadVMRecord
	var reserved int
	fakeClient(t, ts.URL, hi, func(m proto.Message) (any, string) {
		switch m.Name {
		case proto.CmdRecord:
			return proto.Record{Hardware: proto.Hardware{Serial: "S1", Model: "OptiPlex"}}, ""
		case proto.CmdVMRecord:
			json.Unmarshal(m.Data, &asked)
			reserved = len(s.store.Get().client(100).Uses)
			return proto.Record{DrivesRead: true, Hardware: proto.Hardware{Disks: []proto.HWDisk{{Slot: "disk0", MiB: 77}}},
				Windows: []proto.Windows{{Hostname: "WIN-VM", Product: "Windows 11 Pro"}}}, ""
		case proto.CmdCTRecord:
			return nil, "no luck"
		}
		return nil, ""
	})
	eventually(t, "connection", func() bool { return s.hub.get(100) != nil })
	if err := s.store.Update(func(st *State) error {
		c := st.client(100)
		c.first().Config.Cores, c.first().Config.MemoryMB = 2, 4096
		c.first().Config.Disks = []proto.VMDisk{{ID: "cd0", CDROM: true}, {ID: "disk0", Kind: proto.DiskDrive, Path: c.Inventory.Disks[0].Path}, {ID: "disk1", Kind: proto.DiskFile, File: "{id}.qcow2", Storage: "x", Bytes: 1 << 30}}
		c.first().Config.NICs = []proto.VMNIC{{Model: "virtio", MAC: "52:54:00:AA:00:01"}}
		c.Containers = []*ClientCT{{ID: "c12345678", Name: "Web", Config: proto.CTConfig{NICs: []proto.CTNIC{{MAC: "52:54:00:aa:00:02"}}}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	do(t, h, "PUT", "/api/glpi", `{"address":"`+gs.URL+`","user":"orch","password":"secret","allowHttp":true,"entity":-1}`)
	type answer struct {
		ID, Name    string
		Record      proto.Record
		Match, Host *struct{ ID int }
	}
	read := func(q string) (a answer) {
		t.Helper()
		w := do(t, h, "POST", "/api/clients/100/record"+q, "{}")
		if json.Unmarshal(w.Body.Bytes(), &a) != nil || a.ID == "" {
			t.Fatal(w.Code, w.Body)
		}
		return a
	}
	send := func(q, id string) {
		t.Helper()
		if w := do(t, h, "POST", "/api/clients/100/glpi"+q, `{"record":"`+id+`","name":"X`+q+`","windows":0}`); w.Code != 200 {
			t.Fatal(w.Code, w.Body)
		}
	}
	for _, q := range []string{"?vm=nope", "?ct=nope"} {
		if w := do(t, h, "POST", "/api/clients/100/record"+q, "{}"); w.Code != 404 {
			t.Error(q, w.Code)
		}
	}

	pc, vm, ct := read(""), read("?vm="), read("?ct=c12345678")
	x := vm.Record.Hardware
	if len(asked.Disks) != 1 || asked.Disks[0].ID != "disk0" { // the other one was never made
		t.Errorf("%+v", asked)
	}
	if len(x.Disks) != 2 || x.Disks[0].MiB != 77 || x.Disks[1].MiB != 1024 || x.Memory[0].MiB != 4096 || x.CPUs[0].Cores != 2 || x.Ports[0].MAC != "52:54:00:aa:00:01" ||
		x.UUID != s.store.Get().client(100).first().Config.UUID || len(vm.Record.Windows) != 1 || len(vm.Record.Notes) != 0 || vm.Host != nil {
		t.Errorf("%+v", vm)
	}
	if reserved != 0 || len(s.store.Get().client(100).Uses) != 0 || s.isStarting(100) {
		t.Error("the disks are still reserved")
	}
	if c := ct.Record; len(c.Notes) != 2 || !strings.Contains(c.Notes[0], "no saved disk") || !strings.Contains(c.Notes[1], "not read") || c.Hardware.CPUs[0].Cores != 8 || len(c.Hardware.Memory) != 0 || ct.Name != "web-"+s.store.Get().client(100).Name {
		t.Errorf("%+v", ct)
	}

	// All at once: the client comes first, so that the others find it.
	send("", pc.ID)
	send("?vm=", vm.ID)
	send("?ct=c12345678", ct.ID)
	eventually(t, "transfers", s.finished(3))
	tasks := s.glpiView(s.store.Get()).Tasks
	for i, want := range []string{"", "vm/", "ct/c12345678"} {
		if x := tasks[i]; x.Guest != want || x.State != proto.JobPassed || len(x.Problems) != 0 {
			t.Errorf("%+v", x)
		}
	}
	l := g.Rows("ItemVirtualMachine")
	if len(g.Rows("Computer")) != 3 || len(l) != 2 || l[0]["items_id"] != l[1]["items_id"] || l[0]["uuid"] != x.UUID || l[1]["uuid"] != ct.Record.Hardware.UUID {
		t.Errorf("%v", l)
	}
	if again := read("?vm="); again.Match == nil || again.Host == nil {
		t.Errorf("not recognized: %+v", again)
	}
}
