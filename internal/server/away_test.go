package server

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

const uuidB = "22222222-2222-4222-8222-222222222222"

// connectAs is connectClient for any client.
func connectAs(t *testing.T, s *Server, url string, id int, uuid, mac string) *fakePC {
	t.Helper()
	c := s.store.Get().client(id)
	ws, _, err := websocket.Dial(t.Context(), strings.Replace(url, "http", "ws", 1)+"/agent", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + c.Token}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow(); until(t, "still connected", func() bool { return s.hub.get(id) == nil }) })
	h := hello(uuid, proto.ModeHypervisor, mac)
	h.Inventory = *c.Inventory
	b, _ := json.Marshal(h)
	wsjson.Write(t.Context(), ws, proto.Message{Type: proto.MsgHello, Data: b})
	var m proto.Message
	if err := wsjson.Read(t.Context(), ws, &m); err != nil || m.Err != "" {
		t.Fatal(err, m.Err)
	}
	until(t, "not connected", func() bool { return s.hub.get(id) != nil })
	p := &fakePC{t: t, ws: ws}
	p.tells(s, id, proto.Status{})
	return p
}

// tells sends a status and waits until the server has it.
func (p *fakePC) tells(s *Server, id int, st proto.Status) {
	p.t.Helper()
	if st.VM.State == "" {
		st.VM.State = proto.VMStopped
	}
	b, _ := json.Marshal(st)
	wsjson.Write(p.t.Context(), p.ws, proto.Message{Type: proto.MsgStatus, Data: b})
	want, _ := json.Marshal(st)
	until(p.t, "the status did not arrive", func() bool {
		a := s.hub.get(id)
		a.mu.Lock()
		defer a.mu.Unlock()
		have, _ := json.Marshal(a.status)
		return string(have) == string(want)
	})
}

// asked is command with an answer, past the settings that every new connection gets.
func (p *fakePC) asked(v, answer any) string {
	p.t.Helper()
	for {
		ctx, cancel := context.WithTimeout(p.t.Context(), 5*time.Second)
		var m proto.Message
		err := wsjson.Read(ctx, p.ws, &m)
		cancel()
		if err != nil {
			p.t.Fatal("no command came: ", err)
		}
		b, _ := json.Marshal(answer)
		wsjson.Write(p.t.Context(), p.ws, proto.Message{Type: proto.MsgResult, ID: m.ID, Data: b})
		if slices.Contains([]string{proto.CmdLend, proto.CmdVMStart, proto.CmdDiskTest, proto.CmdDiskCopy}, m.Name) {
			json.Unmarshal(m.Data, v)
			return m.Name
		}
	}
}

// twoClients has client 100 with a VM on its own drives, and client 101 beside it.
func twoClients(t *testing.T) (*Server, string) {
	s, url, _, _ := schedServer(t)
	s.waits.poll = 5 * time.Millisecond
	s.store.Update(func(st *State) error {
		reg(t, st, hello(uuidB, proto.ModeHypervisor, macB), "")
		c, d := st.client(100), st.client(101)
		c.LastIP, d.LastIP = "10.77.0.100", "10.77.0.101"
		for _, x := range []*Client{c, d} {
			x.Inventory.MemoryBytes = 8192 << 20
			x.Inventory.Disks = []proto.Disk{{Path: "/dev/a", Name: "sda", Model: "A", SizeBytes: 1 << 30, Partitions: []proto.Partition{{Path: "/dev/a1", Name: "sda1", FSType: "ext4"}}}, {Path: "/dev/b", Name: "sdb", Model: "B", SizeBytes: 1 << 30}}
		}
		d.Inventory.MemoryBytes = 4096 << 20
		c.first().Config = proto.VMConfig{UUID: "uuid-main", Cores: 2, MemoryMB: 4096, Firmware: "uefi", TPM: proto.TPMVirtual, AutoStart: true,
			NICs: []proto.VMNIC{{Adapter: c.BootMAC, Model: "e1000e", MAC: "52:54:00:aa:aa:01"}, {Adapter: "02:00:00:00:00:09", Model: "e1000e", MAC: "52:54:00:aa:aa:02"}},
			Disks: []proto.VMDisk{{ID: "disk0", Kind: proto.DiskLocal, Bus: "sata", Path: "/dev/a1", File: "vm-{client}.qcow2", Format: "qcow2"}, {ID: "disk1", Kind: proto.DiskDrive, Bus: "virtio", Path: "/dev/b"},
				{ID: "disk2", Kind: proto.DiskFile, Bus: "sata", Storage: "s00000001", File: "data-{client}.qcow2", Format: "qcow2"}, {ID: "cd0", CDROM: true}}}
		c.MadeDisks = []string{"/dev/a1|vm-100.qcow2", "s00000001|data-100.qcow2"}
		c.first().NVRAM = []byte("firmware")
		c.first().TPM, _ = st.sealTPM([]byte("keys"))
		return nil
	})
	return s, url
}

func TestStartOnAnotherClient(t *testing.T) {
	s, url := twoClients(t)
	h := s.localOnly(s.api())
	post := func(path, body string) (int, string) {
		w := do(t, h, "POST", path, body)
		return w.Code, w.Body.String()
	}
	pc := connectAs(t, s, url, 101, uuidB, macB)

	// What the dialog shows.
	var v awayView
	json.Unmarshal(do(t, h, "GET", "/api/clients/100/vm-targets?vm=", "").Body.Bytes(), &v)
	if v.Problem != "" || len(v.Local) != 2 || v.Online || len(v.Targets) != 1 || v.Targets[0].Problem != "" || !v.Targets[0].Online ||
		!slices.Equal(v.Targets[0].Notes, []string{"It gets 2.5 GB of memory in place of 4 GB", "1 of its 2 network adapters is missing, because this client has fewer"}) {
		t.Fatalf("%+v", v)
	}

	code, b := post("/api/clients/100/vm-away", `{"vm":"","client":101}`)
	var in struct{ ID string }
	if json.Unmarshal([]byte(b), &in); code != 200 || in.ID == "" {
		t.Fatal(b)
	}
	st := s.store.Get()
	g := st.client(101).vm(in.ID)
	if g.Name != "VM of client-100" || g.Config.UUID != "uuid-main" || g.Config.AutoStart || g.Config.MemoryMB != 2560 || len(g.Config.NICs) != 1 || g.Config.NICs[0].Adapter != macB || g.Config.NICs[0].MAC != "52:54:00:aa:aa:01" {
		t.Fatalf("%+v", g)
	}
	if d := g.Config.Disks; d[0].Kind != proto.DiskLent || d[0].Path != "" || d[1].Kind != proto.DiskLent || d[1].Bus != "virtio" || d[2].File != "data-100.qcow2" {
		t.Fatalf("%+v", d)
	}
	// Changes at home go along, and the guest can't be changed.
	s.store.Update(func(st *State) error { st.client(100).first().Config.Cores = 1; return nil })
	if n := s.store.Get().client(101).vm(in.ID).Config.Cores; n != 1 {
		t.Error("not followed: ", n)
	}
	cfg, _ := json.Marshal(g.Config)
	if w := do(t, h, "PATCH", "/api/clients/101", `{"vmId":"`+in.ID+`","vm":`+string(cfg)+`}`); w.Code == 200 || !strings.Contains(w.Body.String(), "belongs to another client") {
		t.Error(w.Body)
	}
	for _, x := range []string{"/api/clients/100", "/api/clients/101"} {
		if w := do(t, h, "DELETE", x, ""); w.Code == 200 || !strings.Contains(w.Body.String(), "first") {
			t.Error(w.Body)
		}
	}

	// At home it can't start, and elsewhere not without the drives.
	home := connectAs(t, s, url, 100, uuidA, macA)
	if err := s.startVMByID(t.Context(), 100, ""); err == nil || !strings.Contains(err.Error(), "is on client-101 now") {
		t.Error(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.startVMByID(t.Context(), 101, in.ID) }()
	var lent []proto.Lend
	if n := home.asked(&lent, nil); n != proto.CmdLend || len(lent) != 2 || lent[0].Source.File != "vm-100.qcow2" || lent[0].Source.Device != "/dev/a1" || lent[1].Disk.Path != "/dev/b" ||
		lent[0].Port == lent[1].Port || lent[0].Key == lent[1].Key || len(lent[0].Key) != 64 {
		t.Fatalf("%s %+v", n, lent)
	}
	home.tells(s, 100, proto.Status{Lends: []string{lent[0].ID, lent[1].ID}})
	var start proto.StartVM
	if n := pc.asked(&start, nil); n != proto.CmdVMStart || start.VMID != in.ID || string(start.TPM) != "keys" || string(start.NVRAM) != "firmware" {
		t.Fatalf("%s %+v", n, start)
	}
	if x := start.Sources["disk1"]; x == nil || x.NBD == nil || x.NBD.Host != s.store.Get().client(100).LastIP || x.NBD.Port != lent[1].Port || x.NBD.Key != lent[1].Key {
		t.Fatalf("%+v", x)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	run := s.store.Get().client(101).vm(in.ID).Config
	on := proto.VMStatus{State: proto.VMRunning, VMID: in.ID, Config: &run}
	pc.tells(s, 101, proto.Status{VM: on, VMs: []proto.VMStatus{on}})

	// The client at home has to stay on, and nothing else gets the drives.
	if err := s.busy(100); err == nil || !strings.Contains(err.Error(), "runs on client-101") {
		t.Error(err)
	}
	if err := s.drivesBusy(100, []string{"/dev/b"}); err == nil || !strings.Contains(err.Error(), "uses this drive") {
		t.Error(err)
	}
	s.store.Update(func(st *State) error {
		c := st.client(100)
		c.VMs = append(c.VMs, &ClientVM{ID: "v00000009", Name: "Other", Config: proto.VMConfig{UUID: "uuid-other", MemoryMB: 512, Disks: []proto.VMDisk{{ID: "disk0", Kind: proto.DiskDrive, Bus: "sata", Path: "/dev/b"}}}})
		return nil
	})
	if err := s.startVMByID(t.Context(), 100, "v00000009"); err == nil || !strings.Contains(err.Error(), "in use by the VM VM") {
		t.Error(err)
	}
	if code, b := post("/api/clients/101/vm-return", `{"vm":"`+in.ID+`"}`); code == 200 || !strings.Contains(b, "running") {
		t.Error(b)
	}
	if b := do(t, h, "GET", "/api/state", "").Body.String(); strings.Contains(b, lent[0].Key) {
		t.Error("the key of a lent disk is in the web interface")
	}
	if b := do(t, h, "GET", "/api/state", "").Body.String(); !strings.Contains(b, "vm-100.qcow2 on A, 1.0 GB of client-100") {
		t.Error("no name for a lent disk")
	}
	// Its own system must not start from a drive that is lent.
	s.store.Update(func(st *State) error { return st.client(100).setNext(choiceDrive + "/dev/a") })
	c := s.store.Get().client(100)
	if b := do(t, s.plainHandler(), "GET", "/start/"+c.Token+"/"+startEvery, "").Body.String(); !strings.Contains(b, "orch.mode=hypervisor") {
		t.Error(b)
	}

	// The firmware and TPM go home with it.
	pc.stores(proto.VMStore{VM: in.ID, TPM: []byte("new keys")})
	until(t, "the TPM was not saved", func() bool {
		st := s.store.Get()
		b, _ := st.openTPM(st.client(101).vm(in.ID).TPM)
		return string(b) == "new keys"
	})
	pc.tells(s, 101, proto.Status{})
	if n := home.asked(&lent, nil); n != proto.CmdLend || len(lent) != 0 {
		t.Fatalf("still lent: %s %+v", n, lent)
	}
	home.tells(s, 100, proto.Status{})
	if code, b := post("/api/clients/101/vm-return", `{"vm":"`+in.ID+`"}`); code != 200 {
		t.Fatal(b)
	}
	st = s.store.Get()
	if b, _ := st.openTPM(st.client(100).first().TPM); string(b) != "new keys" || len(st.client(101).others()) != 0 {
		t.Error("the VM did not come back whole")
	}
	go s.startVMByID(t.Context(), 100, "")
	start = proto.StartVM{}
	if n := home.asked(&start, nil); n != proto.CmdVMStart || start.VMID != "" || start.Sources["disk0"] == nil || start.Sources["disk0"].NBD != nil {
		t.Errorf("%s %+v", n, start)
	}
	until(t, "still starting", func() bool { return !s.isStarting(100) })
}

func TestMoveToAnotherClient(t *testing.T) {
	s, url := twoClients(t)
	h := s.localOnly(s.api())
	home, pc := connectAs(t, s, url, 100, uuidA, macA), connectAs(t, s, url, 101, uuidB, macB)
	s.store.Update(func(st *State) error {
		st.client(100).first().Windows = &WinPC{Hostname: "PC"}
		x := &Connection{ID: "c00000001", Name: "SAN", Kind: proto.SANiSCSI, Hosts: "10.0.0.9", Target: "iqn.2005-10.org.x:{client}", Initiator: "iqn.2005-10.org.x:host-{client}"}
		st.Connections = append(st.Connections, x)
		st.client(100).first().Config.Disks = append(st.client(100).first().Config.Disks, proto.VMDisk{ID: "disk3", Kind: proto.DiskSAN, Bus: "sata", Connection: x.ID})
		return nil
	})
	away := func(place string) (out string) {
		res := make(chan string, 1)
		go func() {
			res <- do(t, h, "POST", "/api/clients/100/vm-away", `{"vm":"","client":101,"move":true,"start":true,"place":`+place+`}`).Body.String()
		}()
		select {
		case out = <-res:
		case <-time.After(300 * time.Millisecond):
			t.Cleanup(func() { <-res })
		}
		return out
	}
	if b := away(`{}`); !strings.Contains(b, "choose where") || len(s.store.Get().client(101).others()) != 0 {
		t.Fatal(b)
	}
	copies := func(ok bool) (job proto.CopyDisk) {
		var lent []proto.Lend
		if n := home.asked(&lent, nil); n != proto.CmdLend || len(lent) != 1 {
			t.Fatalf("%s %+v", n, lent)
		}
		home.tells(s, 100, proto.Status{Lends: []string{lent[0].ID}})
		// No copy runs yet, and the client says so. The disk stays lent all the same.
		for i := range 3 {
			var st proto.Status
			st.Host.Load = float64(i + 1)
			pc.tells(s, 101, st)
		}
		if l := s.store.Get().client(101).Uses; len(l) != 1 {
			t.Fatalf("released before the copy: %+v", l)
		}
		if n := pc.asked(&struct{}{}, proto.DiskInfo{Bytes: 1 << 30}); n != proto.CmdDiskTest {
			t.Fatal(n)
		}
		if n := pc.asked(&job, nil); n != proto.CmdDiskCopy || !job.Plain || !job.Blank || job.Read.NBD == nil || job.Read.NBD.Key != lent[0].Key || job.To.Device != "/dev/a1" || job.To.Create != 1<<30 {
			t.Fatalf("%s %+v", n, job)
		}
		j := proto.JobStatus{ID: job.ID, Kind: proto.JobCopy, State: proto.JobRunning}
		until(t, "no record", func() bool { return s.store.Get().client(101).copying() })
		pc.tells(s, 101, proto.Status{Job: &j})
		if j.State = proto.JobPassed; !ok {
			j.State, j.Error = proto.JobFailed, "the disk is full"
		}
		pc.tells(s, 101, proto.Status{Job: &j})
		if n := home.asked(&lent, nil); n != proto.CmdLend {
			t.Fatal(n)
		}
		return job
	}
	// A copy that fails leaves the VM where it was.
	go away(`{"path":"/dev/a1"}`)
	copies(false)
	until(t, "the VM is still a guest", func() bool { return len(s.store.Get().client(101).others()) == 0 })
	home.tells(s, 100, proto.Status{})

	// Two disks are copied, one after the other. Both lists of lent disks can come in between.
	s.store.Update(func(st *State) error { // one is enough to see the end
		st.client(100).first().Config.Disks = slices.Delete(st.client(100).first().Config.Disks, 1, 2)
		return nil
	})
	go away(`{"path":"/dev/a1"}`)
	job := copies(true)
	var start proto.StartVM
	if n := pc.asked(&start, nil); n != proto.CmdVMStart || start.Sources["disk0"] == nil || start.Sources["disk0"].Device != "/dev/a1" || start.Sources["disk0"].File != job.To.File || start.Sources["disk0"].Create != 0 {
		t.Fatalf("%s %+v", n, start)
	}
	if x := start.Sources["disk3"]; x == nil || x.SAN == nil || x.SAN.Target != "iqn.2005-10.org.x:100" || x.SAN.Initiator != "iqn.2005-10.org.x:host-100" {
		t.Errorf("another disk on the SAN: %+v", x)
	}
	st := s.store.Get()
	a, b := st.client(100), st.client(101)
	if a.first().Config.UUID == "uuid-main" || len(a.first().NVRAM)+len(a.first().TPM) != 0 || a.first().Windows != nil || b.others()[0].Windows == nil || len(b.others()) != 1 || b.others()[0].Home != nil || b.others()[0].Config.UUID != "uuid-main" || string(b.others()[0].NVRAM) != "firmware" {
		t.Errorf("%+v\n%+v", a.first().Config, b.others()[0])
	}
	until(t, "still starting", func() bool { return !s.isStarting(101) })
}

func TestGuestInBackup(t *testing.T) {
	s, _ := twoClients(t)
	st := s.store.Get()
	st.client(101).VMs = []*ClientVM{{ID: "v00000001", Home: &VMHome{Client: 100}}}
	if err := st.checkVMs(); err != nil {
		t.Error(err)
	}
	st.client(101).others()[0].Home.Client = 105
	if st.checkVMs() == nil {
		t.Error("a guest without a home was accepted")
	}
	st.client(101).others()[0].Home.Client = 101
	if st.checkVMs() == nil {
		t.Error("a guest at home was accepted")
	}
}
