package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/image"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestImageBackup(t *testing.T) {
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip("qemu-img is missing")
	}
	s, _ := testServer(t)
	dir, images := filepath.Join(s.cfg.StorageDir, "s00000001"), filepath.Join(s.cfg.StorageDir, "s00000002")
	os.MkdirAll(dir, 0o755)
	os.MkdirAll(images+"/root-images", 0o755)
	raw := filepath.Join(t.TempDir(), "raw")
	os.WriteFile(raw, []byte(strings.Repeat("a root image. ", 1<<18)), 0o644)
	os.Truncate(raw, 32<<20)
	disk := func(name string) string {
		f := filepath.Join(images, "root-images", name)
		if out, err := exec.Command("qemu-img", "convert", "-f", "raw", "-O", "qcow2", raw, f).CombinedOutput(); err != nil {
			t.Fatalf("%s", out)
		}
		return f
	}
	v1 := disk("i00000001-v1.qcow2")
	version := func(n int, f string) *ImageVersion {
		return &ImageVersion{N: n, At: time.Now().Add(-time.Hour), State: imageReady, Place: "s00000002", File: "root-images/" + f, Bytes: 32 << 20}
	}
	s.store.Update(func(st *State) error {
		st.Storages = []*Storage{{ID: "s00000001", Name: "backups", Kind: "usb", FSUUID: "1"}, {ID: "s00000002", Name: "images", Kind: "usb", FSUUID: "2"}}
		st.Images = []*RootImage{{ID: "i00000001", Name: "Windows 11/Office", Versions: []*ImageVersion{version(1, "i00000001-v1.qcow2"), {N: 2, State: imageFailed}}}}
		return nil
	})
	s.storage.mu.Lock()
	for _, x := range []string{"s00000001", "s00000002"} {
		s.storage.live[x] = &StorageLive{Online: true, Free: 1 << 40}
	}
	s.storage.mu.Unlock()
	if w := do(t, s.localOnly(s.api()), "POST", "/api/schedules", `{"name":"Images","kind":"images","when":{"every":"week","days":[6],"at":"02:00"},"keep":1,"storage":"s00000001"}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	id := s.store.Get().Schedules[0].ID
	backup := func() *Run {
		t.Helper()
		run, err := s.newRun(t.Context(), id, true)
		if err != nil {
			t.Fatal(err)
		}
		until(t, "not finished", func() bool { return s.store.Get().run(run).State != proto.JobRunning })
		return s.store.Get().run(run)
	}
	vhdx := func() []string { l, _ := filepath.Glob(dir + "/*.vhdx"); return l }

	r := backup()
	if r.State != proto.JobPassed || len(r.Items) != 1 || !strings.HasPrefix(r.Items[0].File, "root-image-Windows-11-Office-v1-") || r.Items[0].Bytes == 0 {
		t.Fatalf("%+v %+v", r, r.Items[0])
	}
	first := r.Items[0].File
	if l, _ := image.List(dir); len(l) != 1 || l[0].Source != "image:i00000001/1" || l[0].DriveBytes != 32<<20 {
		t.Errorf("%+v", l)
	}
	if r = backup(); r.Items[0].File != first || len(vhdx()) != 1 {
		t.Errorf("it was copied twice: %+v", r.Items[0])
	}

	// A damaged backup is found and replaced.
	out, err := exec.Command("qemu-io", "-f", "vhdx", "-c", "write -P 7 1M 64k", filepath.Join(dir, first)).CombinedOutput()
	if err != nil {
		t.Fatalf("%s", out)
	}
	time.Sleep(time.Second) // the name has the time in it
	r = backup()
	second := r.Items[0].File
	if r.State != proto.JobPassed || second == first || len(vhdx()) != 1 {
		t.Errorf("%+v %v", r.Items[0], vhdx())
	}

	// A lost image comes back, and only then.
	if err := s.startPutBack(t.Context(), "i00000001", 1, "s00000001", second, ""); err == nil || !strings.Contains(err.Error(), "still there") {
		t.Error(err)
	}
	os.Remove(v1)
	if r = backup(); r.State != proto.JobFailed || !strings.Contains(r.Items[0].Error, "missing") || len(vhdx()) != 1 {
		t.Errorf("a missing image was backed up: %+v", r.Items[0])
	}
	if err := s.startPutBack(t.Context(), "i00000001", 1, "s00000001", "../x.vhdx", ""); err == nil {
		t.Error("any file was accepted")
	}
	if err := s.startPutBack(t.Context(), "i00000001", 1, "s00000001", second, ""); err != nil {
		t.Fatal(err)
	}
	until(t, "not back", func() bool { _, busy := s.puttingBack.Load("image:i00000001/1"); return !busy })
	if out, err := exec.Command("qemu-img", "compare", "-f", "raw", "-F", "qcow2", raw, v1).CombinedOutput(); err != nil {
		t.Errorf("%s", out)
	}

	// Its drive is gone for good, so it goes to another one.
	os.RemoveAll(images + "/root-images")
	s.storage.mu.Lock()
	s.storage.live["s00000002"] = &StorageLive{Error: "not plugged in"}
	s.storage.mu.Unlock()
	if err := s.startPutBack(t.Context(), "i00000001", 1, "s00000001", second, ""); err == nil {
		t.Error("it went to a storage that is not there")
	}
	if err := s.startPutBack(t.Context(), "i00000001", 1, "s00000001", second, "s00000001"); err != nil {
		t.Fatal(err)
	}
	until(t, "not moved", func() bool { return s.store.Get().Images[0].Versions[0].Place == "s00000001" })
	if _, err := os.Stat(dir + "/root-images/i00000001-v1.qcow2"); err != nil {
		t.Error(err)
	}
	s.storage.mu.Lock()
	s.storage.live["s00000002"] = &StorageLive{Online: true, Free: 1 << 40}
	s.storage.mu.Unlock()
	os.MkdirAll(images+"/root-images", 0o755)

	// The backup of a deleted version is an old one.
	disk("i00000001-v3.qcow2")
	s.store.Update(func(st *State) error {
		st.Images[0].Versions = []*ImageVersion{version(3, "i00000001-v3.qcow2")}
		return nil
	})
	if r = backup(); r.State != proto.JobPassed || len(vhdx()) != 1 || !strings.Contains(vhdx()[0], "-v3-") {
		t.Errorf("%+v %v", r.Items[0], vhdx())
	}
}
