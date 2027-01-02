package server

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestNewClientsRunTheHypervisor(t *testing.T) {
	s := newState()
	r := reg(t, s, hello(uuidA, proto.ModeHypervisor, macA), "")
	if c := s.client(r.id); !r.created || r.mustBoot || c.Orchestration != OrchHypervisor || c.Token == "" {
		t.Fatalf("%+v %+v", r, c)
	}
	// The same machine without its key may not work until it has started from its own boot file.
	if r = reg(t, s, hello(uuidA, proto.ModeHypervisor, macA), ""); r.created || !r.mustBoot {
		t.Errorf("no key: %+v", r)
	}
	// A client that was deleted while it waited has to restart to become a hypervisor.
	if r = reg(t, s, hello("11111111-2222-3333-4444-555555555555", proto.ModeInventory, macB), ""); !r.created || !r.mustBoot {
		t.Errorf("waiting client: %+v", r)
	}
}

func TestHardwareDiff(t *testing.T) {
	a := &hello(uuidA, "", macA).Inventory
	b := *a
	b.Disks = append(append([]proto.Disk{}, a.Disks...), proto.Disk{Name: "sdc", Path: "/dev/disk/by-id/usb-Z", Model: "Stick", SizeBytes: 32 << 30})
	b.Devices = []proto.Device{{Bus: "usb", ID: "1-1", Class: "Storage", Name: "Stick"}, {Bus: "usb", ID: "1-2", Class: "Hub", Name: "Hub"}, {Bus: "usb", ID: "1-3", Class: "Keyboard", Name: "Keys"}}
	got := strings.Join(hardwareDiff(a, &b), "; ")
	if got != "Stick, 32.0 GB (sdc); Keys" {
		t.Error(got)
	}
	if l := hardwareDiff(&b, a); len(l) != 0 {
		t.Error(l)
	}
}

func jobServer(t *testing.T) (*Server, int) {
	s, _ := testServer(t)
	var id int
	s.store.Update(func(st *State) error {
		id = reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), "").id
		inv := st.client(id).Inventory
		inv.Disks = append(inv.Disks, proto.Disk{Name: "sdc", Path: "/dev/disk/by-id/usb-Z", SizeBytes: 64 << 30, Partitions: []proto.Partition{
			{Name: "sdc1", Path: "/dev/disk/by-id/usb-Z-part1", FSType: "exfat", Label: "My Backups!", SizeBytes: 63 << 30}, {Name: "sdc2", Path: "/dev/x", FSType: "vfat", SizeBytes: 1 << 20}}})
		st.Storages = []*Storage{{ID: "nas", Name: "my backups", Kind: "cifs", Server: "10.0.0.5", Share: "b"}}
		return nil
	})
	return s, id
}

func TestBackupTargets(t *testing.T) {
	s, id := jobServer(t)
	st := s.store.Get()
	l := s.backupTargets(st, st.client(id))
	if len(l) != 2 || l[0].Dir != "/mnt/my-backups" || l[0].Problem == "" || l[1].Dir != "/mnt/my-backups-2" || l[1].ID != "drive:/dev/disk/by-id/usb-Z-part1" {
		t.Fatalf("%+v", l)
	}
	for want, a := range map[string][4]string{
		"choose a drive":       {"/dev/disk/by-id/usb-Y", l[1].ID, "a.vhdx", "x"}, // the iPXE drive
		"to itself":            {"/dev/disk/by-id/usb-Z", l[1].ID, "a.vhdx", "x"},
		"file name":            {"/dev/disk/by-id/ata-X", l[1].ID, "../a", "x"},
		"enter the backup":     {"/dev/disk/by-id/ata-X", l[1].ID, "a.vhdx", ""},
		"choose where":         {"/dev/disk/by-id/ata-X", "drive:/dev/y", "a.vhdx", "x"},
		errOffline.Error()[:9]: {"/dev/disk/by-id/ata-X", l[1].ID, "a.vhdx", "x"},
	} {
		if err := s.startDriveJob(t.Context(), id, driveRequest{Backup: &backupRequest{Drive: a[0], Target: a[1], File: a[2], Method: "qemu-img", Command: a[3]}}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: got %v, want %q", a, err, want)
		}
	}
}

func TestJobRecords(t *testing.T) {
	s, id := jobServer(t)
	set := func() {
		s.store.Update(func(st *State) error {
			st.client(id).Test = &JobRecord{JobStatus: proto.JobStatus{ID: "j1", Kind: proto.JobTest, State: proto.JobRunning}, At: time.Now().Add(-time.Minute)}
			return nil
		})
	}
	run := &proto.JobStatus{ID: "j1", Kind: proto.JobTest, State: proto.JobRunning, Tests: []proto.TestResult{{ID: "cpu", State: proto.JobPassed}, {ID: "memory", State: proto.JobRunning}, {ID: "log", State: proto.JobWaiting}}}
	set()
	s.trackJob(id, run)
	if r := s.store.Get().client(id).Test; r.State != proto.JobRunning {
		t.Errorf("%+v", r)
	}
	done := *run
	done.State = proto.JobPassed
	s.trackJob(id, &done)
	if r := s.store.Get().client(id).Test; r.State != proto.JobPassed || len(r.Tests) != 3 {
		t.Errorf("%+v", r)
	}
	// The client crashes during the memory test and comes back without the job.
	set()
	s.keepJob(id, run)
	s.trackJob(id, nil)
	r := s.store.Get().client(id).Test
	if r.State != proto.JobFailed || r.Tests[0].State != proto.JobPassed || r.Tests[1].State != proto.JobFailed || r.Tests[2].State != proto.JobCanceled {
		t.Errorf("%+v", r)
	}
}

func TestDeleteClient(t *testing.T) {
	s, id := jobServer(t)
	if w := do(t, s.localOnly(s.api()), "DELETE", "/api/clients/100", ""); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if s.store.Get().client(id) != nil {
		t.Error("the client is still there")
	}
}

func TestSambaConfig(t *testing.T) {
	c := defaultSettings()
	conf := smbConfig(c, "/srv/storage", []string{"s1", "s2"}, []string{"s2"})
	for _, w := range []string{"interfaces = 10.77.0.1/24", "bind interfaces only = yes", "map to guest = never", "[s1]\n\tpath = /srv/storage/s1\n\tread only = yes", "[s2]\n\tpath = /srv/storage/s2\n\tread only = no", "valid users = orchbackup"} {
		if !strings.Contains(conf, w) {
			t.Errorf("missing %q in\n%s", w, conf)
		}
	}
	if smbPassword([]byte("a")) == smbPassword([]byte("b")) {
		t.Error("the password does not depend on the server's secret")
	}
}

func TestStartRestore(t *testing.T) {
	s, id := jobServer(t)
	st := s.store.Get()
	usb := s.backupTargets(st, st.client(id))[1].ID
	disk := st.client(id).Inventory.Disks[0]
	good := restoreRequest{From: usb, File: "a b/c.vhdx", Method: "qemu-img", Drive: disk.Path, DriveBytes: disk.SizeBytes, DriveModel: disk.Model, Command: "x"}
	for want, change := range map[string]func(*restoreRequest){
		"choose the drive":      func(r *restoreRequest) { r.Drive = "/dev/disk/by-id/usb-Y" }, // the iPXE drive
		"another drive":         func(r *restoreRequest) { r.DriveBytes++ },
		"on that drive itself":  func(r *restoreRequest) { r.Drive, r.DriveBytes, r.DriveModel = "/dev/disk/by-id/usb-Z", 64<<30, "" },
		"choose a backup":       func(r *restoreRequest) { r.File = "../c.vhdx" },
		"choose where":          func(r *restoreRequest) { r.From = "storage:x" },
		"enter the restore":     func(r *restoreRequest) { r.Command = " " },
		"the kind of backup":    func(r *restoreRequest) { r.Method = "tar" },
		errOffline.Error()[:10]: func(r *restoreRequest) {},
	} {
		r := good
		change(&r)
		if err := s.startDriveJob(t.Context(), id, driveRequest{Restore: &r}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want %q", err, want)
		}
	}
}

func TestShareUses(t *testing.T) {
	l := shareUses{{"b", true}, {"a", false}, {"b", false}}
	if got := l.ids(); !slices.Equal(got, []string{"a", "b"}) {
		t.Error(got)
	}
	if got := l.writable(); !slices.Equal(got, []string{"b"}) {
		t.Error(got)
	}
}
