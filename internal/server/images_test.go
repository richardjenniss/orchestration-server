package server

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// state sends the state of a job, with the VM stopped.
func (p *fakePC) state(vm string, j *proto.JobStatus) {
	b, _ := json.Marshal(proto.Status{VM: proto.VMStatus{State: vm}, Job: j})
	wsjson.Write(p.t.Context(), p.ws, proto.Message{Type: proto.MsgStatus, Data: b})
}

func imageServer(t *testing.T) (*Server, *fakePC, string) {
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip("qemu-img is not installed")
	}
	s, ts := testServer(t)
	dir := filepath.Join(s.cfg.StorageDir, "s1")
	os.MkdirAll(dir, 0o755)
	os.MkdirAll(filepath.Join(s.cfg.StorageDir, "s2"), 0o755)
	s.store.Update(func(st *State) error {
		reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), "")
		reg(t, st, hello("", proto.ModeHypervisor, macB), "")
		st.Storages = []*Storage{{ID: "s1", Name: "one", Kind: "usb", FSUUID: "1234"}, {ID: "s2", Name: "two", Kind: "usb", FSUUID: "1235"}}
		c := st.client(100)
		c.first().Config.Disks = []proto.VMDisk{{ID: "disk0", Kind: proto.DiskDrive, Bus: "virtio", Path: c.Inventory.Disks[0].Path}}
		c.first().Config.Firmware = "uefi"
		return nil
	})
	s.storage.sync(s.store.Get())
	pc := connectClient(t, s, ts.URL, false, false)
	pc.state(proto.VMStopped, nil)
	until(t, "no status", func() bool { return s.hub.get(100).vmState() == proto.VMStopped })
	return s, pc, dir
}

func TestRootImage(t *testing.T) {
	s, pc, dir := imageServer(t)
	call := caller(t, s)
	var made struct{ ID string }
	if c := call("POST", "/api/images", imageRequest{Name: "Windows 11", Client: 100, Disk: "disk0", Place: "s1", Sysprep: true}, &made); c != 200 {
		t.Fatal(c)
	}
	var job proto.CopyDisk
	if n := pc.command(&job); n != proto.CmdDiskCopy || !job.Sysprep || !job.Blank || job.From.Kind != proto.DiskDrive || job.To.Share == nil || job.To.ReadOnly {
		t.Fatalf("%s %+v", n, job)
	}
	base := filepath.Join(dir, job.To.File)
	if _, err := os.Stat(base); err != nil {
		t.Fatal("the new disk is missing: ", err)
	}
	until(t, "no record", func() bool { return s.store.Get().client(100).copying() })
	pc.state(proto.VMStopped, &proto.JobStatus{ID: job.ID, Kind: proto.JobCopy, State: proto.JobRunning})
	until(t, "no status", func() bool { return s.hub.get(100).occupied() != nil })
	if len(s.store.Get().client(100).Uses) != 1 || s.startVM(t.Context(), 100) == nil {
		t.Error("the disks are not reserved while they are copied")
	}
	if s.deleteVersion(made.ID, 1) == nil {
		t.Error("deleted in the middle of the copy")
	}
	pc.state(proto.VMStopped, &proto.JobStatus{ID: job.ID, Kind: proto.JobCopy, State: proto.JobPassed, System: "Windows 11 Pro 25H2"})
	until(t, "not ready", func() bool { return s.store.Get().image(made.ID).newest() != nil })
	v := s.store.Get().image(made.ID).newest()
	if fi, err := os.Stat(base); err != nil || fi.Mode().Perm() != 0o444 || v.System != "Windows 11 Pro 25H2" || v.Firmware != "uefi" || v.Bus != "virtio" || v.Bytes == 0 {
		t.Errorf("%v %+v", err, v)
	}
	if s.deleteFile("s1", v.File) == nil {
		t.Error("the file of an image was deleted")
	}

	// A profile with copies of it, for the client itself.
	bad := Profile{Name: "x", Config: proto.VMConfig{Cores: 1, MemoryMB: 1024, Firmware: "uefi", Disks: []proto.VMDisk{{Kind: proto.DiskClone, Bus: "virtio", Image: made.ID, Computer: "a name that is too long"}}}}
	if c := call("POST", "/api/profiles", bad, nil); c != 400 {
		t.Error("accepted a wrong computer name")
	}
	bad.Config.Disks[0] = proto.VMDisk{Kind: proto.DiskFile, Bus: "virtio", Storage: "s1", File: v.File, Format: "qcow2"}
	if c := call("POST", "/api/profiles", bad, nil); c != 400 {
		t.Error("a VM could write to the image")
	}
	p := Profile{Name: "Class", Config: proto.VMConfig{Cores: 1, MemoryMB: 1024, Firmware: "uefi", Disks: []proto.VMDisk{{Kind: proto.DiskClone, Bus: "virtio", Image: made.ID, Computer: "room1-{client}"}}}}
	var prof struct{ ID string }
	if c := call("POST", "/api/profiles", p, &prof); c != 200 {
		t.Fatal(c)
	}
	if c := call("PUT", "/api/profiles/"+prof.ID+"/clients", map[string]any{"clients": []int{100, 101}}, nil); c != 200 {
		t.Fatal(c)
	}
	start := func() proto.StartVM {
		t.Helper()
		var in proto.StartVM
		done := make(chan error, 1)
		go func() { done <- s.startVMByID(t.Context(), 100, prof.ID) }()
		if n := pc.command(&in); n != proto.CmdVMStart {
			t.Fatal(n)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		return in
	}
	src := start().Sources["disk0"]
	if src == nil || src.Prepare == nil || !strings.Contains(string(src.Prepare.Answer), "<ComputerName>ROOM1-100</ComputerName>") {
		t.Fatalf("%+v", src)
	}
	out, _ := exec.Command("qemu-img", "info", filepath.Join(dir, src.File)).CombinedOutput()
	if !strings.Contains(string(out), "backing file: ../"+v.File+" (actual path:") {
		t.Errorf("%s", out)
	}
	running, _ := json.Marshal(proto.Status{VM: proto.VMStatus{State: proto.VMRunning, VMID: prof.ID}})
	wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgStatus, Data: running})
	until(t, "not running", func() bool { return s.runsVM(100, prof.ID) })
	if _, err := s.freshCopies(func(*DiskCopy) bool { return true }); err == nil || len(s.store.Get().Copies) != 1 {
		t.Error("the disk of a running VM was deleted")
	}
	pc.state(proto.VMStopped, nil)
	until(t, "disks not released", func() bool { return len(s.store.Get().client(100).Uses) == 0 })

	// The second start keeps the disk and doesn't touch Windows again.
	if again := start().Sources["disk0"]; again.File != src.File || again.Prepare != nil {
		t.Errorf("%+v", again)
	}
	pc.state(proto.VMStopped, nil)
	until(t, "disks not released", func() bool { return len(s.store.Get().client(100).Uses) == 0 })
	if err := s.deleteVersion(made.ID, 1); err == nil || !strings.Contains(err.Error(), "builds on it") {
		t.Error("deleted an image that is in use: ", err)
	}
	if n, err := s.freshCopies(func(k *DiskCopy) bool { return k.Client == 100 }); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	if _, err := os.Stat(filepath.Join(dir, src.File)); err == nil {
		t.Error("the old copy is still there")
	}
	if fresh := start().Sources["disk0"]; fresh.File == src.File || fresh.Prepare == nil {
		t.Errorf("%+v", fresh)
	}
}

// A copy in another place than the image takes a while, and then the VM starts.
func TestFullCopy(t *testing.T) {
	s, pc, dir := imageServer(t)
	s.store.Update(func(st *State) error {
		st.Images = []*RootImage{{ID: "i00000001", Name: "Linux", Versions: []*ImageVersion{{N: 1, State: imageReady, Place: "s1", File: "root-images/a.qcow2", Bytes: 64 << 20}}}}
		c := st.client(100)
		c.first().Config.Disks = []proto.VMDisk{{ID: "disk0", Kind: proto.DiskClone, Image: "i00000001", Place: "s2", Bus: "virtio"}}
		return nil
	})
	os.MkdirAll(filepath.Join(dir, "root-images"), 0o755)
	start := func() proto.CopyDisk {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- s.startVM(t.Context(), 100) }()
		var job proto.CopyDisk
		if n := pc.command(&job); n != proto.CmdDiskCopy {
			t.Fatal(n)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		return job
	}
	job := start()
	if job.Read.File != "root-images/a.qcow2" || !job.Read.ReadOnly || job.To.Share.Share == job.Read.Share.Share {
		t.Errorf("%+v", job)
	}
	if err := s.startVM(t.Context(), 100); err != nil {
		t.Error("the second click failed: ", err)
	}
	pc.state(proto.VMStopped, &proto.JobStatus{ID: job.ID, Kind: proto.JobCopy, State: proto.JobFailed, Error: "broken"})
	until(t, "the failed copy is still there", func() bool { return len(s.store.Get().Copies) == 0 })
	if l, _ := os.ReadDir(filepath.Join(s.cfg.StorageDir, "s2", copyDir)); len(l) != 0 {
		t.Error("the file of the failed copy is still there")
	}
	until(t, "still busy", func() bool { return s.hub.get(100).occupied() == nil && !s.isStarting(100) })
	job = start()
	pc.state(proto.VMStopped, &proto.JobStatus{ID: job.ID, Kind: proto.JobCopy, State: proto.JobPassed})
	var in proto.StartVM
	if n := pc.command(&in); n != proto.CmdVMStart || in.Sources["disk0"] == nil || in.Sources["disk0"].File != job.To.File || in.Sources["disk0"].Prepare != nil {
		t.Errorf("%s %+v", n, in)
	}
}

func TestNewClientsGetProfile(t *testing.T) {
	s, _, _ := imageServer(t)
	s.store.Update(func(st *State) error {
		p := &Profile{Name: "Class", ID: "p00000001", Config: proto.VMConfig{Cores: 1, MemoryMB: 1024, Firmware: "bios", Disks: []proto.VMDisk{}}}
		if err := st.putProfile(p); err != nil {
			t.Fatal(err)
		}
		st.NewClients = p.ID
		reg(t, st, hello("", proto.ModeHypervisor, "aa:bb:cc:00:00:77"), "")
		return nil
	})
	st := s.store.Get()
	c := st.Clients[len(st.Clients)-1]
	if c.Orchestration != OrchHypervisor || c.localVM() != c.usualVM() || !c.usualVM().Config.AutoStart || c.usualVM().Name != "Class" {
		t.Errorf("%+v", c)
	}
	if st.client(101).Orchestration != OrchHypervisor {
		t.Error("an older client was changed")
	}
	s.store.Update(func(st *State) error {
		h := hello("", proto.ModeHypervisor, "aa:bb:cc:00:00:78")
		h.UUID = st.client(100).first().Config.UUID
		reg(t, st, h, "")
		return nil
	})
	st = s.store.Get()
	if c := st.Clients[len(st.Clients)-1]; c.ID == 102 || c.Orchestration != OrchDefault {
		t.Errorf("a VM got a VM: %+v", c)
	}
}

func TestPools(t *testing.T) {
	out := `  WARNING: something
  {"report":[{"lv":[{"vg_name":"orcht00000001","lv_name":"pool","lv_size":"1073741824","data_percent":"91.50","metadata_percent":"10.10","lv_active":"active"}]}]}`
	l := parsePools(out, []*Pool{{ID: "t00000001"}, {ID: "t00000002"}})
	if a, b := l["t00000001"], l["t00000002"]; !a.Online || a.Total != 1<<30 || a.Percent != 91.5 || b.Online || b.Error == "" {
		t.Errorf("%+v", l)
	}
	s, _, _ := imageServer(t)
	s.store.Update(func(st *State) error { st.Pools = []*Pool{{ID: "t00000001", Name: "Fast"}}; return nil })
	s.pools = l
	if err := s.roomIn(s.store.Get(), "t00000001"); err == nil || !strings.Contains(err.Error(), "91% full") {
		t.Error(err)
	}
	st := s.store.Get()
	a, err := s.planVolume(st, st.client(100), "t00000001", "vol", proto.SANNVMe, true)
	b, err2 := s.planVolume(st, st.client(101), "t00000001", "vol", "", false)
	if err != nil || err2 != nil {
		t.Fatal(err, err2)
	}
	if a.source.SAN.Initiator == "" || a.use.Key == b.use.Key || b.source.SAN.Target != "iqn.2026-12.lan.orch.server:vol-read-101" || b.source.SAN.Password == "" || !nqnRE.MatchString(a.source.SAN.Target) {
		t.Errorf("%+v %+v", a.source.SAN, b.source.SAN)
	}
}

func TestThinDrive(t *testing.T) {
	d, err := parseDrives([]byte(`{"blockdevices":[{"name":"sdb","type":"disk","size":64424509440,"pttype":"gpt","children":[
		{"name":"sdb1","type":"part","size":32212254720,"partn":1,"start":2048,"fstype":"LVM2_member","children":[{"name":"orcht00000001-pool_tmeta","type":"lvm","children":[{"name":"orcht00000001-pool","type":"lvm"}]}]}]}]}`), "/s", nil)
	if err != nil || len(d) != 1 || d[0].Blocked != "" || d[0].Parts[0].PoolID != "t00000001" || len(d[0].Free) != 1 {
		t.Fatalf("%+v %v", d, err)
	}
	st := &State{Pools: []*Pool{{ID: "t00000001", Name: "Fast"}}}
	if _, _, err := planFormat(&formatRequest{What: formatDrive, Device: "sdb", Size: 64424509440, FSType: "ext4"}, d, st); err == nil || !strings.Contains(err.Error(), "Fast is on it") {
		t.Error(err)
	}
	if _, script, err := planFormat(&formatRequest{What: formatFree, Device: "sdb", Size: 64424509440, FSType: thinFS, Start: d[0].Free[0].Start}, d, st); err != nil || !strings.Contains(script, "type=E6D6D379") {
		t.Error(script, err)
	}
}

// A backup of a copy that never ran leaves its first start to come.
func TestBackupOfCopy(t *testing.T) {
	s, pc, dir := imageServer(t)
	os.MkdirAll(filepath.Join(dir, copyDir), 0o755)
	s.store.Update(func(st *State) error {
		st.Images = []*RootImage{{ID: "i00000001", Name: "Windows", Versions: []*ImageVersion{{N: 1, State: imageReady, Place: "s1", File: "root-images/a.qcow2", Bytes: 64 << 20, Sysprep: true}}}}
		st.Copies = []*DiskCopy{{ID: "k1", Name: "x", Client: 100, Disk: "disk0", Image: "i00000001", Version: 1, State: imageReady, Place: "s1", File: copyDir + "/a.qcow2"}}
		st.client(100).first().Config.Disks = []proto.VMDisk{{ID: "disk0", Kind: proto.DiskClone, Image: "i00000001", Bus: "virtio"}}
		return nil
	})
	run := func(r driveRequest, got any) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- s.startDriveJob(t.Context(), 100, r) }()
		pc.command(got)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	prepared := func() bool { return s.store.Get().Copies[0].Prepared }
	var b proto.StartBackup
	run(driveRequest{Backup: &backupRequest{Drive: "vm:disk0", Target: "storage:s2", File: "a.img.zst", Method: "dd", Command: "x"}}, &b)
	if b.VMDisk == nil || b.VMDisk.Source == nil || b.VMDisk.Source.Prepare != nil || prepared() {
		t.Fatalf("%+v", b.VMDisk)
	}
	if _, err := s.freshCopies(func(*DiskCopy) bool { return true }); err == nil {
		t.Error("deleted the copy during its backup")
	}
	pc.state(proto.VMStopped, &proto.JobStatus{ID: b.ID, Kind: proto.JobBackup, State: proto.JobPassed})
	until(t, "not finished", func() bool { return s.store.Get().client(100).Backup.State == proto.JobPassed })
	pc.state(proto.VMStopped, &proto.JobStatus{ID: b.ID, Kind: proto.JobBackup, State: proto.JobPassed})
	until(t, "still busy", func() bool { return s.busy(100) == nil && len(s.store.Get().client(100).Uses) == 0 })
	var r proto.StartRestore
	label := s.vmDiskViews(s.store.Get(), s.store.Get().client(100))[0].Label
	run(driveRequest{Restore: &restoreRequest{From: "storage:s2", File: "a.img.zst", Method: "dd", Drive: "vm:disk0", DriveModel: label, Command: "x"}}, &r)
	if r.VMDisk.Source.Prepare != nil || !prepared() {
		t.Error("the restored Windows would be set up again")
	}
}
