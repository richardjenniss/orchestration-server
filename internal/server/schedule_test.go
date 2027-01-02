package server

import (
	"encoding/json"
	"fmt"
	"github.com/coder/websocket/wsjson"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/image"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestWhen(t *testing.T) {
	z, _ := time.LoadLocation("America/New_York")
	for _, x := range []struct {
		w         When
		now, want string
	}{
		{When{Every: "day", At: "02:00"}, "2027-01-01 01:59", "2027-01-01 02:00"},
		{When{Every: "day", At: "02:00"}, "2027-01-01 02:00", "2027-01-02 02:00"},
		{When{Every: "week", Days: []int{0, 5}, At: "22:30"}, "2027-01-01 23:00", "2027-01-03 22:30"}, // a Friday
		{When{Every: "month", Day: 31, At: "00:00"}, "2027-01-31 12:00", "2027-02-28 00:00"},
		{When{Every: "month", Day: 1, At: "08:00"}, "2027-12-02 00:00", "2028-01-01 08:00"},
		// 02:30 doesn't exist on the night when summer time starts. Once is enough.
		{When{Every: "day", At: "02:30"}, "2027-03-14 01:30", "2027-03-15 02:30"},
		{When{Every: "day", At: "02:30"}, "2027-03-13 12:00", "2027-03-14 01:30"},
	} {
		now, _ := time.ParseInLocation("2006-01-02 15:04", x.now, z)
		if got := x.w.next(now, z).Format("2006-01-02 15:04"); got != x.want {
			t.Errorf("%+v after %s: %s, want %s", x.w, x.now, got, x.want)
		}
	}
}

// schedServer backs up the drives of client 100 to a storage that works.
func schedServer(t *testing.T) (s *Server, url, dir string, id string) {
	old := visitPoll
	visitPoll = 10 * time.Millisecond
	t.Cleanup(func() { time.Sleep(50 * time.Millisecond); visitPoll = old })
	s, ts := testServer(t)
	dir = filepath.Join(s.cfg.StorageDir, "s00000001")
	os.MkdirAll(dir, 0o755)
	s.store.Update(func(st *State) error {
		reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), "")
		c := st.client(100)
		c.first().Config.AutoStart, c.first().Config.Disks = true, []proto.VMDisk{{ID: "disk0", Kind: proto.DiskDrive, Path: c.Inventory.Disks[0].Path}}
		for i := range c.Inventory.Disks {
			c.Inventory.Disks[i].Partitions = []proto.Partition{{Name: "p1", FSType: "ntfs", SizeBytes: 1 << 30}}
		}
		st.Storages = []*Storage{{ID: "s00000001", Name: "x", Kind: "cifs", Server: "10.0.0.5", Share: "b"}}
		return nil
	})
	s.storage.mu.Lock()
	s.storage.live["s00000001"] = &StorageLive{Online: true, Free: 1 << 40}
	s.storage.mu.Unlock()
	w := do(t, s.localOnly(s.api()), "POST", "/api/schedules", `{"name":"Weekly","kind":"drives","when":{"every":"week","days":[6],"at":"02:00"},"targets":{"clients":[100]},"drives":"all","signedHours":1,"parallel":2,"keep":2,"storage":"s00000001"}`)
	var in struct{ ID string }
	if json.Unmarshal(w.Body.Bytes(), &in); w.Code != http.StatusOK || in.ID == "" {
		t.Fatal(w.Body)
	}
	return s, ts.URL, dir, in.ID
}

func writeBackup(t *testing.T, dir, name string, i image.Info) {
	b, _ := json.Marshal(i)
	os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, name+".json"), b, 0o644)
}

func TestScheduledBackup(t *testing.T) {
	s, url, dir, id := schedServer(t)
	drive := s.store.Get().client(100).drivesOf(DrivesAll)[0].Path
	info := func(age time.Duration, sched string) image.Info {
		return image.Info{Format: 1, Method: image.DD, Made: time.Now().Add(-age), Schedule: sched, ClientID: 100, Source: drive}
	}
	writeBackup(t, dir, "old1.img.zst", info(3*time.Hour, id))
	writeBackup(t, dir, "old2.img.zst", info(2*time.Hour, id))
	writeBackup(t, dir, "future.img.zst", info(-time.Hour, id)) // from when the clock was wrong
	writeBackup(t, dir, "byhand.img.zst", info(9*time.Hour, ""))

	s.store.Update(func(st *State) error {
		c := st.client(100)
		c.Orchestration = choiceDrive + drive
		return nil
	})
	win := startWindows(t, s, url) // Ann is signed in
	run, err := s.newRun(t.Context(), id, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.newRun(t.Context(), id, true); err == nil {
		t.Error("it runs twice")
	}
	item := func() *RunItem { return s.store.Get().run(run).Items[0] }
	until(t, "does not wait for Ann", func() bool { return strings.Contains(item().Note, "Ann") })
	if err := s.startDriveJob(t.Context(), 100, driveRequest{}); err != errHeld {
		t.Error(err)
	}
	s.cancelRun(run)
	until(t, "not canceled", func() bool { return s.store.Get().run(run).State == proto.JobCanceled })
	s.store.Update(func(st *State) error { st.schedule(id).SignedHours = 0; st.schedule(id).Method = image.DD; return nil })
	run, _ = s.newRun(t.Context(), id, true)
	until(t, "no failure", func() bool { return s.store.Get().run(run).State == proto.JobFailed })
	s.store.Update(func(st *State) error { st.schedule(id).SignedHours = 1; return nil })
	if s.held(100) || s.store.Get().client(100).Next != nil || len(s.store.Get().failedBackups()) != 1 {
		t.Error("the client is not free again")
	}

	win.status(proto.WinStatus{UptimeSec: 3610})
	until(t, "Ann is still there", func() bool { return len(s.signedIn(100)) == 0 })
	if run, err = s.newRun(t.Context(), id, false); err != nil {
		t.Fatal(err)
	}
	var pw proto.WinPower
	if n := win.command(&pw); n != proto.CmdWinPower || !pw.Restart {
		t.Fatal(n)
	}
	win.quit(s)
	c := s.store.Get().client(100)
	do(t, s.plainHandler(), "GET", "/start/"+c.Token+"/"+c.Next.ID, "")
	pc := connectClient(t, s, url, true, false)
	pc.report(proto.JobStatus{})
	var in proto.StartBackup
	if n := pc.command(&in); n != proto.CmdBackup || !in.Check || in.Schedule != id || in.ClientID != 100 || in.Method != image.DD || !strings.HasSuffix(in.Command, in.File) {
		t.Fatalf("%s %+v", n, in)
	}
	writeBackup(t, dir, in.File, info(0, id))
	until(t, "not started", func() bool { b := s.store.Get().client(100).Backup; return b != nil && b.State == proto.JobRunning })
	if s.store.Get().client(100).BackupPlan != nil {
		t.Error("the plan of the backups by hand changed")
	}
	pc.report(proto.JobStatus{ID: in.ID, Kind: proto.JobBackup, State: proto.JobPassed, Bytes: 5})
	if n := pc.command(&struct{}{}); n != proto.CmdReboot {
		t.Fatal(n)
	}
	until(t, "not finished", func() bool { return s.store.Get().run(run).State == proto.JobPassed })
	if i := item(); i.Bytes != 5 || i.File != in.File || s.held(100) || len(s.store.Get().failedBackups()) != 0 {
		t.Errorf("%+v", i)
	}
	for f, want := range map[string]bool{"old1.img.zst": false, "old2.img.zst": false, "old2.img.zst.json": false, "future.img.zst": true, "byhand.img.zst": true, in.File: true} {
		if _, err := os.Stat(filepath.Join(dir, f)); (err == nil) != want {
			t.Errorf("%s: %v", f, err)
		}
	}
}

// The server restarts in the middle of a backup. The client's VM doesn't start
// by itself, the run goes on, and the VM runs again in the end.
func TestScheduleResumes(t *testing.T) {
	s, url, dir, id := schedServer(t)
	drive := s.store.Get().client(100).drivesOf(DrivesAll)[0].Path
	s.store.Update(func(st *State) error {
		st.client(100).Backup = &JobRecord{JobStatus: proto.JobStatus{ID: "j1", Kind: proto.JobBackup, State: proto.JobRunning}, At: time.Now()}
		st.Runs = []*Run{{ID: "r1", Schedule: id, Kind: SchedDrives, State: proto.JobRunning, Visits: map[int]*Visit{100: {StoppedVM: true}},
			Items: []*RunItem{{Client: 100, Drive: drive, State: proto.JobRunning, Job: "j1", File: "a.img.zst"}}}}
		return nil
	})
	writeBackup(t, dir, "a.img.zst", image.Info{Format: 1, Method: image.DD, Made: time.Now(), Schedule: id, ClientID: 100, Source: drive})
	s.holdClients()
	pc := connectClient(t, s, url, false, false)
	pc.report(proto.JobStatus{ID: "j1", Kind: proto.JobBackup, State: proto.JobRunning})
	go s.runSchedules()
	time.Sleep(50 * time.Millisecond)
	pc.report(proto.JobStatus{ID: "j1", Kind: proto.JobBackup, State: proto.JobPassed})
	if n := pc.command(&struct{}{}); n != proto.CmdVMStart {
		t.Fatal(n)
	}
	until(t, "not finished", func() bool { return s.store.Get().run("r1").State == proto.JobPassed })
}

func TestMissedAndCanceled(t *testing.T) {
	s, url, _, id := schedServer(t)
	s.store.Update(func(st *State) error { st.schedule(id).Due = time.Now().Add(-time.Hour); return nil })
	s.startDue(time.Now())
	st := s.store.Get()
	if len(st.Runs) != 1 || !strings.Contains(st.Runs[0].Error, "the server was off") || !st.schedule(id).Due.After(time.Now()) {
		t.Fatalf("%+v", st.Runs)
	}
	s.store.Update(func(st *State) error { st.schedule(id).Due = time.Now().Add(-time.Second); return nil })
	pc := connectClient(t, s, url, false, false)
	pc.command(&struct{}{}) // starts its VM
	pc.report(proto.JobStatus{})
	s.startDue(time.Now())
	var in proto.StartBackup
	if n := pc.command(&in); n != proto.CmdBackup || in.Method != image.QemuImg { // Windows is on it
		t.Fatal(n)
	}
	r := s.store.Get().Runs[1]
	until(t, "not saved", func() bool { return s.store.Get().run(r.ID).Items[0].Job != "" })
	if w := do(t, s.localOnly(s.api()), "DELETE", "/api/schedules/"+id, ""); w.Code == 200 {
		t.Error("a running schedule was deleted")
	}
	if err := s.cancelRun(r.ID); err != nil {
		t.Fatal(err)
	}
	if n := pc.command(&struct{}{}); n != proto.CmdJobCancel {
		t.Fatal(n)
	}
	pc.report(proto.JobStatus{ID: in.ID, Kind: proto.JobBackup, State: proto.JobCanceled})
	until(t, "not canceled", func() bool { return s.store.Get().run(r.ID).State == proto.JobCanceled })
}

func TestSettingsSchedule(t *testing.T) {
	s, _, dir, _ := schedServer(t)
	s.store.Update(func(st *State) error {
		st.Storages[0].Use = UseBackups
		st.Schedules = append(st.Schedules, &Schedule{ID: "t00000002", Name: "S", Kind: SchedSettings, Keep: 1, Storage: "s00000001", Password: "long password", When: When{Every: "day", At: "02:00"}})
		return nil
	})
	old := "orchestration-settings-00000002-20200101-000000.json"
	os.WriteFile(filepath.Join(dir, old), nil, 0o644)
	run, err := s.newRun(t.Context(), "t00000002", true)
	if err != nil {
		t.Fatal(err)
	}
	until(t, "not finished", func() bool { return s.store.Get().run(run).State != proto.JobRunning })
	r := s.store.Get().run(run)
	l, _ := os.ReadDir(dir)
	if r.State != proto.JobPassed || len(l) != 1 || l[0].Name() != r.Items[0].File {
		t.Fatalf("%+v %v", r.Items[0], l)
	}
	if b, _ := json.Marshal(s.store.Get().schedulesView()); strings.Contains(string(b), "long password") {
		t.Error("the password is shown")
	}
}

// The disk of a VM that is a file is copied while the VM runs, and the drives
// after the VM was shut down.
func TestScheduledVMDisks(t *testing.T) {
	s, url, dir, id := schedServer(t)
	h := s.localOnly(s.api())
	body := `{"name":"VMs","kind":"drives","when":{"every":"day","at":"02:00"},"targets":{"clients":[100]},"drives":"none","vmDisks":%v,"parallel":1,"keep":1,"storage":"s00000001"}`
	if w := do(t, h, "PUT", "/api/schedules/"+id, fmt.Sprintf(body, false)); w.Code == 200 {
		t.Error("a schedule without drives was accepted")
	}
	disk := proto.VMDisk{ID: "disk1", Kind: proto.DiskLocal, Bus: "sata", Path: "/dev/sdx1", File: "a.qcow2", Format: "qcow2"}
	s.store.Update(func(st *State) error {
		c := st.client(100)
		c.first().Config.AutoStart = false
		c.first().Config.Disks = append(c.first().Config.Disks, disk, proto.VMDisk{ID: "cd0", CDROM: true, Kind: proto.DiskLocal, File: "x.iso"})
		st.schedule(id).VMDisks, st.schedule(id).Method = true, image.DD
		return nil
	})
	writeBackup(t, dir, "old.img.zst", image.Info{Format: 1, Method: image.DD, Made: time.Now().Add(-time.Hour), Schedule: id, ClientID: 100, Source: "vm:disk1"})
	s.store.Update(func(st *State) error { st.schedule(id).Keep = 1; return nil })

	c := s.store.Get().client(100)
	if l := c.drivesOf(DrivesNone); len(l) != 0 || len(c.drivesOf(DrivesAll)) == 0 {
		t.Errorf("drives of a schedule for VM disks only: %v", l)
	}
	pc := connectClient(t, s, url, false, false)
	cfg := s.store.Get().client(100).first().Config
	report := func(state string, j *proto.JobStatus) {
		b, _ := json.Marshal(proto.Status{VM: proto.VMStatus{State: state, Config: &cfg}, Job: j})
		wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgStatus, Data: b})
	}
	report(proto.VMRunning, &proto.JobStatus{})
	until(t, "not running", func() bool { return s.hub.get(100).vmRuns() })
	run, err := s.newRun(t.Context(), id, true)
	if err != nil {
		t.Fatal(err)
	}
	var in proto.StartBackup
	if n := pc.command(&in); n != proto.CmdBackup || in.VMDisk == nil || in.VMDisk.Disk.ID != "disk1" || in.VMDisk.Source != nil || in.Source != proto.VMDiskDevice ||
		in.Method != image.DD || !strings.Contains(in.Command, proto.VMDiskDevice) || !strings.Contains(in.File, "-vm-disk1-") {
		t.Fatalf("%s %+v", n, in)
	}
	until(t, "not started", func() bool { b := s.store.Get().client(100).Backup; return b != nil && b.State == proto.JobRunning })
	writeBackup(t, dir, in.File, image.Info{Format: 1, Method: image.DD, Made: time.Now(), Schedule: id, ClientID: 100, Source: "vm:disk1"})
	report(proto.VMRunning, &proto.JobStatus{ID: in.ID, Kind: proto.JobBackup, State: proto.JobPassed, Bytes: 5})
	if n := pc.command(&struct{}{}); n != proto.CmdVMShutdown {
		t.Fatal(n)
	}
	report(proto.VMStopped, &proto.JobStatus{ID: in.ID, Kind: proto.JobBackup, State: proto.JobPassed, Bytes: 5})
	var in2 proto.StartBackup
	if n := pc.command(&in2); n != proto.CmdBackup || in2.VMDisk != nil || in2.Source == proto.VMDiskDevice {
		t.Fatalf("%s %+v", n, in2)
	}
	until(t, "not started", func() bool { return s.store.Get().client(100).Backup.ID == in2.ID })
	writeBackup(t, dir, in2.File, image.Info{Format: 1, Method: in2.Method, Made: time.Now(), Schedule: id, ClientID: 100, Source: in2.Source})
	s.store.Update(func(st *State) error {
		c := st.client(100)
		c.first().Config.Disks = c.first().Config.Disks[:1]
		return nil
	}) // the made-up one can't start
	report(proto.VMStopped, &proto.JobStatus{ID: in2.ID, Kind: proto.JobBackup, State: proto.JobPassed, Bytes: 5})
	if n := pc.command(&struct{}{}); n != proto.CmdVMStart {
		t.Fatal(n)
	}
	until(t, "not finished", func() bool { return s.store.Get().run(run).State == proto.JobPassed })
	until(t, "the old one is still there", func() bool { _, err := os.Stat(filepath.Join(dir, "old.img.zst")); return os.IsNotExist(err) })
}

// While the VM is off, its disk is reserved until the backup ends.
func TestVMDiskReserved(t *testing.T) {
	s, url, _, _ := schedServer(t)
	s.store.Update(func(st *State) error {
		st.client(100).first().Config.AutoStart = false
		st.client(100).first().Config.Disks = []proto.VMDisk{{ID: "disk0", Kind: proto.DiskFile, Bus: "sata", Storage: "s00000001", File: "a.qcow2", Format: "qcow2"}}
		return nil
	})
	pc := connectClient(t, s, url, false, false)
	pc.report(proto.JobStatus{})
	until(t, "no status", func() bool { a := s.hub.get(100); a.mu.Lock(); defer a.mu.Unlock(); return a.status != nil })
	views := s.vmDiskViews(s.store.Get(), s.store.Get().client(100))
	if len(views) != 1 || views[0].Path != "vm:disk0" {
		t.Fatalf("%+v", views)
	}
	r := driveRequest{Restore: &restoreRequest{From: "storage:s00000001", File: "a.vhdx", Method: image.QemuImg, Drive: "vm:disk0", DriveModel: "another", Command: "x"}}
	if err := s.startDriveJob(t.Context(), 100, r); err == nil {
		t.Error("restored to another disk")
	}
	r.Restore.DriveModel = views[0].Label
	done := make(chan error, 1)
	go func() { done <- s.startDriveJob(t.Context(), 100, r) }()
	var in proto.StartRestore
	if n := pc.command(&in); n != proto.CmdRestore || in.VMDisk == nil || in.VMDisk.Source == nil || in.Target != proto.VMDiskDevice {
		t.Fatalf("%s %+v", n, in)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	pc.report(proto.JobStatus{ID: in.ID, Kind: proto.JobRestore, State: proto.JobRunning})
	time.Sleep(50 * time.Millisecond)
	if len(s.store.Get().client(100).Uses) != 1 {
		t.Error("the disk is free during the restore")
	}
	pc.report(proto.JobStatus{ID: in.ID, Kind: proto.JobRestore, State: proto.JobPassed})
	until(t, "not finished", func() bool { return s.store.Get().client(100).Restore.State == proto.JobPassed })
	pc.report(proto.JobStatus{ID: in.ID, Kind: proto.JobRestore, State: proto.JobPassed})
	until(t, "the disk stays reserved", func() bool { return len(s.store.Get().client(100).Uses) == 0 })
}

// The disks of the VMs of one client have the same IDs.
func TestBackupOfOtherVM(t *testing.T) {
	s, url, _, _ := schedServer(t)
	disk := func(f string) []proto.VMDisk {
		return []proto.VMDisk{{ID: "disk0", Kind: proto.DiskFile, Bus: "sata", Storage: "s00000001", File: f, Format: "qcow2"}}
	}
	s.store.Update(func(st *State) error {
		c := st.client(100)
		c.first().Config.AutoStart, c.first().Config.Disks = false, disk("a.qcow2")
		c.VMs = append([]*ClientVM{c.first()}, []*ClientVM{{ID: "p00000001", Name: "Class", Config: proto.VMConfig{UUID: "x", Disks: disk("b.qcow2")}}}...)
		return nil
	})
	pc := connectClient(t, s, url, false, false)
	cfg := s.store.Get().client(100).others()[0].Config
	report := func(state string) {
		b, _ := json.Marshal(proto.Status{VM: proto.VMStatus{State: state, VMID: "p00000001", Config: &cfg}, Job: &proto.JobStatus{}})
		wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgStatus, Data: b})
	}
	report(proto.VMRunning)
	until(t, "not running", func() bool { return s.hub.get(100).vmRuns() })
	views := s.vmDiskViews(s.store.Get(), s.store.Get().client(100))
	if len(views) != 2 || !views[0].Live || views[1].Live || views[1].Path != "vm:disk0" || views[0].Path != "vm:p00000001/disk0" || views[0].ID != "p00000001-disk0" || !strings.Contains(views[0].Label, "b.qcow2") {
		t.Fatalf("%+v", views)
	}
	in := backupRequest{Drive: views[0].Path, Target: "storage:s00000001", File: "a.img.zst", Method: image.DD, Command: "x"}
	go s.startDriveJob(t.Context(), 100, driveRequest{Backup: &in})
	var got proto.StartBackup
	if n := pc.command(&got); n != proto.CmdBackup || got.VMDisk.Drive != in.Drive || got.VMDisk.VM != "p00000001" || got.VMDisk.Source != nil || got.VMDisk.Disk.File != "b.qcow2" {
		t.Fatalf("%s %+v", n, got)
	}

	// A visit starts the VM again that it shut down, and nobody else does before.
	s.visits.take(100, "run")
	if err := s.startVMByID(t.Context(), 100, "p00000001"); err != errHeld {
		t.Error(err)
	}
	var v Visit
	s.store.Update(func(st *State) error { st.client(100).Backup = nil; return nil })
	done := make(chan error, 1)
	go func() { done <- s.freeDrives(t.Context(), 100, &v, func() {}, visitOptions{note: func(string) {}}) }()
	if n := pc.command(&struct{}{}); n != proto.CmdVMShutdown {
		t.Fatal(n)
	}
	report(proto.VMStopped)
	if err := <-done; err != nil || !slices.Equal(v.VMs, []string{"p00000001"}) {
		t.Fatalf("%v %+v", err, v)
	}
	go s.giveBack(t.Context(), 100, &v, func() {})
	var start proto.StartVM
	if n := pc.command(&start); n != proto.CmdVMStart || start.VMID != "p00000001" {
		t.Errorf("%s %q", n, start.VMID)
	}
}

// A schedule copies the disk of the VM that runs first. It goes on during the
// backup of the others. A VM that was never started has nothing to copy.
func TestScheduleOfManyVMs(t *testing.T) {
	s, url, dir, id := schedServer(t)
	vm := func(id, file string) *ClientVM {
		return &ClientVM{ID: id, Name: id, Config: proto.VMConfig{UUID: id, Disks: []proto.VMDisk{{ID: "disk0", Kind: proto.DiskFile, Bus: "sata", Storage: "s00000001", File: file, Format: "qcow2"}}}}
	}
	s.store.Update(func(st *State) error {
		c := st.client(100)
		c.first().Config.AutoStart, c.first().Config.Disks = false, vm("", "a.qcow2").Config.Disks
		c.VMs = append([]*ClientVM{c.first()}, []*ClientVM{vm("p00000001", "b.qcow2"), vm("p00000002", "new-{client}.qcow2")}...)
		x := st.schedule(id)
		x.Drives, x.VMDisks, x.Method = DrivesNone, true, image.DD
		return nil
	})
	pc := connectClient(t, s, url, false, false)
	cfg := s.store.Get().client(100).others()[0].Config
	report := func(state string, j *proto.JobStatus) {
		b, _ := json.Marshal(proto.Status{VM: proto.VMStatus{State: state, VMID: "p00000001", Config: &cfg}, Job: j})
		wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgStatus, Data: b})
	}
	report(proto.VMRunning, &proto.JobStatus{})
	until(t, "not running", func() bool { return s.hub.get(100).vmRuns() })
	run, err := s.newRun(t.Context(), id, true)
	if err != nil {
		t.Fatal(err)
	}
	backup := func(drive, state string, off bool) {
		var in proto.StartBackup
		if n := pc.command(&in); n != proto.CmdBackup || in.VMDisk == nil || in.VMDisk.Drive != drive || (in.VMDisk.Source != nil) != off {
			t.Fatalf("%s %+v", n, in)
		}
		until(t, "not started", func() bool { b := s.store.Get().client(100).Backup; return b != nil && b.ID == in.ID })
		writeBackup(t, dir, in.File, image.Info{Format: 1, Method: image.DD, Made: time.Now(), Schedule: id, ClientID: 100, Source: drive})
		report(state, &proto.JobStatus{ID: in.ID, Kind: proto.JobBackup, State: proto.JobPassed, Bytes: 5})
	}
	backup("vm:p00000001/disk0", proto.VMRunning, false)
	report(proto.VMRunning, &proto.JobStatus{})
	backup("vm:disk0", proto.VMRunning, true)
	until(t, "not finished", func() bool { return s.store.Get().run(run).State == proto.JobPassed })
	if l := s.store.Get().run(run).Items; len(l) != 2 {
		t.Errorf("%d backups", len(l))
	}
}
