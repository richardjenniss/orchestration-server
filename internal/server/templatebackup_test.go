package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/image"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestTemplateBackup(t *testing.T) {
	s, _, dir, _ := schedServer(t)
	src := filepath.Join(s.cfg.StorageDir, "s2")
	file := filepath.Join(src, templateFolder, "t00000001.squashfs")
	os.MkdirAll(filepath.Dir(file), 0o755)
	data := []byte(strings.Repeat("template", 1000))
	os.WriteFile(file, data, 0o644)
	s.store.Update(func(st *State) error {
		st.Storages = append(st.Storages, &Storage{ID: "s2", Name: "two", Kind: "usb", FSUUID: "5678"})
		st.Templates = []*Template{{ID: "t00000001", Name: "Debian 13", Storage: "s2", File: templateFolder + "/t00000001.squashfs", Size: int64(len(data))}}
		st.Schedules = append(st.Schedules, &Schedule{ID: "x0000000a", Name: "Images", Kind: SchedImages, Storage: "s00000001", Keep: 1})
		return nil
	})
	s.storage.sync(s.store.Get())
	backup := func() *Run {
		run, err := s.newRun(t.Context(), "x0000000a", true)
		if err != nil {
			t.Fatal(err)
		}
		until(t, "not finished", func() bool { return s.store.Get().run(run).State != proto.JobRunning })
		return s.store.Get().run(run)
	}
	copies := func() []string { l, _ := filepath.Glob(dir + "/container-template-*.squashfs"); return l }

	r := backup()
	if r.State != proto.JobPassed || len(r.Items) != 1 || r.Items[0].Bytes != uint64(len(data)) || len(copies()) != 1 {
		t.Fatalf("%+v %+v", r, r.Items[0])
	}
	first := r.Items[0].File
	if r = backup(); r.Items[0].File != first || len(copies()) != 1 {
		t.Errorf("it was copied twice: %+v", r.Items[0])
	}
	bad := slices.Clone(data)
	bad[500] ^= 1
	os.WriteFile(filepath.Join(dir, first), bad, 0o644)
	time.Sleep(time.Second) // the name has the time in it
	r = backup()
	second := r.Items[0].File
	if r.State != proto.JobPassed || second == first || len(copies()) != 1 {
		t.Errorf("%+v %v", r.Items[0], copies())
	}

	call := caller(t, s)
	in := map[string]string{"storage": "s00000001", "file": second}
	if c := call("POST", "/api/templates/t00000001/put-back", in, nil); c == 200 {
		t.Error("a template that is there was replaced")
	}
	os.Remove(file)
	if r = backup(); r.State != proto.JobFailed || !strings.Contains(r.Items[0].Error, "missing") || len(copies()) != 1 {
		t.Errorf("%+v", r.Items[0])
	}
	if c := call("POST", "/api/templates/t00000001/put-back", map[string]string{"storage": "s00000001", "file": "../x"}, nil); c == 200 {
		t.Error("any file was accepted")
	}
	var l []imageBackup
	if call("GET", "/api/template-backups/t00000001", nil, &l); len(l) != 1 || l[0].File != second {
		t.Errorf("%+v", l)
	}
	if c := call("POST", "/api/templates/t00000001/put-back", in, nil); c != 200 {
		t.Fatal(c)
	}
	until(t, "not back", func() bool { b, _ := os.ReadFile(file); return string(b) == string(data) })
}

// A schedule stops a container for its disk only, and starts it right after.
func TestScheduledContainers(t *testing.T) {
	s, url, dir, id := schedServer(t)
	s.store.Update(func(st *State) error {
		st.Templates = []*Template{{ID: "t00000001", Name: "Debian", Storage: "s00000001", File: "t.squashfs"}}
		c, x := st.client(100), st.schedule(id)
		c.first().Config.AutoStart = false
		for i, d := range []proto.VMDisk{{ID: "disk0", Kind: proto.DiskFile, Bus: "virtio", Storage: "s00000001", File: "web.qcow2", Format: "qcow2"}, {}, {ID: "disk0", Kind: proto.DiskFile, Bus: "virtio", Storage: "s00000001", File: "{id}.qcow2", Format: "qcow2"}} {
			c.Containers = append(c.Containers, &ClientCT{ID: fmt.Sprint("c0000000", i), Name: fmt.Sprint("ct ", i), Config: proto.CTConfig{Template: "t00000001", Disk: d}})
		}
		x.VMDisks, x.Drives, x.Keep, x.Method = true, DrivesNone, 1, image.DD
		return nil
	})
	writeBackup(t, dir, "old.img.zst", image.Info{Format: 1, Method: image.DD, Made: time.Now().Add(-time.Hour), Schedule: id, ClientID: 100, Source: "ct:c00000000"})
	pc := connectClient(t, s, url, false, false)
	report := func(run bool, j *proto.JobStatus) {
		st := proto.Status{VM: proto.VMStatus{State: proto.VMRunning}, Job: j}
		if run {
			st.Containers = []proto.CTStatus{{ID: "c00000000", State: proto.CTRunning}}
		}
		b, _ := json.Marshal(st)
		wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgStatus, Data: b})
	}
	report(true, nil)
	until(t, "not running", func() bool { return s.runsCT(100, "c00000000") })
	if err := s.startDriveJob(t.Context(), 100, driveRequest{Backup: &backupRequest{Drive: "ct:c00000000", Target: "storage:s00000001", File: "a.img.zst", Method: image.DD, Command: "x"}}); err == nil || !strings.Contains(err.Error(), "Stop it first") {
		t.Error(err)
	}
	run, err := s.newRun(t.Context(), id, true)
	if err != nil {
		t.Fatal(err)
	}
	var stop proto.CTAction
	if n := pc.command(&stop); n != proto.CmdCTStop || stop.ID != "c00000000" || stop.Kill {
		t.Fatalf("%s %+v", n, stop)
	}
	if v := s.store.Get().run(run).Visits[100]; len(v.Containers) != 1 {
		t.Errorf("%+v", v)
	}
	report(false, nil)
	var in proto.StartBackup
	if n := pc.command(&in); n != proto.CmdBackup || in.VMDisk == nil || in.VMDisk.Container != "c00000000" || in.VMDisk.Source == nil || in.VMDisk.Source.File != "web.qcow2" || in.Source != proto.VMDiskDevice ||
		!strings.Contains(in.File, "-ct-ct-0-c00000000-") {
		t.Fatalf("%s %+v", n, in)
	}
	until(t, "not started", func() bool { return s.store.Get().client(100).copiesCT("c00000000") })
	report(false, &proto.JobStatus{ID: in.ID, Kind: proto.JobBackup, State: proto.JobRunning})
	until(t, "no status", func() bool { return s.busyWith(100, false) != nil })
	if n := len(s.store.Get().client(100).Uses); n != 1 {
		t.Errorf("%d uses, the disk is not reserved", n)
	}
	if err := s.runContainer(t.Context(), 100, "c00000000"); err == nil {
		t.Error("it was started during its backup")
	}
	if c := caller(t, s)("DELETE", "/api/clients/100/containers/c00000000", nil, nil); c == 200 {
		t.Error("it was deleted during its backup")
	}
	writeBackup(t, dir, in.File, image.Info{Format: 1, Method: in.Method, Made: time.Now(), Schedule: id, ClientID: 100, Source: "ct:c00000000"})
	report(false, &proto.JobStatus{ID: in.ID, Kind: proto.JobBackup, State: proto.JobPassed, Bytes: 5})
	var start proto.StartCT
	if n := pc.command(&start); n != proto.CmdCTStart || start.ID != "c00000000" {
		t.Fatalf("%s %+v", n, start)
	}
	until(t, "not finished", func() bool { return s.store.Get().run(run).State != proto.JobRunning })
	r := s.store.Get().run(run)
	if r.State != proto.JobPassed || len(r.Items) != 1 || len(r.Visits[100].Containers) != 0 {
		t.Errorf("%+v %+v", r, r.Visits[100])
	}
	until(t, "the old one is still there", func() bool { _, err := os.Stat(filepath.Join(dir, "old.img.zst")); return os.IsNotExist(err) })
}
