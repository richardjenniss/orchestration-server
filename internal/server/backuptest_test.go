package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/image"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// question answers the next command with data.
func (p *fakePC) question(in, answer any) string {
	p.t.Helper()
	var m proto.Message
	for m.Type != proto.MsgCommand {
		m = proto.Message{}
		if err := wsjson.Read(p.t.Context(), p.ws, &m); err != nil {
			p.t.Fatal(err)
		}
	}
	json.Unmarshal(m.Data, in)
	b, _ := json.Marshal(answer)
	wsjson.Write(p.t.Context(), p.ws, proto.Message{Type: proto.MsgResult, ID: m.ID, Data: b})
	return m.Name
}

func TestBackupTests(t *testing.T) {
	s, url, dir, _ := schedServer(t)
	h := s.localOnly(s.api())
	s.store.Update(func(st *State) error {
		st.Storages[0].Use = UseBackups
		st.client(100).first().Config.AutoStart = false
		st.Schedules = append(st.Schedules, &Schedule{ID: "t00000002", Name: "S", Kind: SchedSettings, Keep: 1, Storage: "s00000001", Password: "long password", When: When{Every: "day", At: "02:00"}})
		st.BitLocker = []*BitLockerKey{{KeyIDs: []string{"aaaaaaaa-0000-0000-0000-000000000001"}, Key: "000011-000022-000033-000044-000055-000066-000077-000088", Client: 100}, {KeyIDs: []string{"aaaaaaaa-0000-0000-0000-000000000002"}, Key: "000121-000132-000143-000154-000165-000176-000187-000198", Client: 555}}
		return nil
	})
	put := func(name, source, boot string, age time.Duration) {
		writeBackup(t, dir, name, image.Info{Format: 1, Method: image.DD, Client: "pc it's", Drive: "sda", Source: source, ClientID: 100, Made: time.Now().Add(-age), DriveBytes: 32 << 30, Layout: image.Layout{Table: "gpt", Boot: boot}})
	}
	put("old.img.zst", "/dev/a", "uefi", 5*time.Hour)
	put("new one's.img.zst", "/dev/a", "uefi", time.Hour)
	put("ct.img.zst", "ct:c1", "uefi", 2*time.Hour)
	b, err := s.settingsBackup("long password")
	if err != nil {
		t.Fatal(err)
	}
	s.store.Update(func(st *State) error { st.GLPI = &GLPISettings{}; return nil }) // failures make tickets
	os.WriteFile(filepath.Join(dir, "orchestration-settings-00000002-20270101-000000.json"), b, 0o644)
	os.WriteFile(filepath.Join(dir, "orchestration-settings-00000009-20270101-000000.json"), []byte("{}"), 0o644)

	for body, ok := range map[string]bool{
		`{"name":"T","kind":"test","when":{"every":"month","day":1,"at":"03:00"},"storage":"s00000001","tester":777}`:                     false,
		`{"name":"T","kind":"test","when":{"every":"month","day":1,"at":"03:00"},"storage":"s00000001","tester":100,"work":"drive:/etc"}`: false,
		`{"name":"T","kind":"test","when":{"every":"month","day":1,"at":"03:00"},"storage":"nothing","tester":100}`:                       false,
		`{"name":"T","kind":"test","when":{"every":"month","day":1,"at":"03:00"},"storage":"s00000001","tester":100}`:                     true,
	} {
		if w := do(t, h, "POST", "/api/schedules", body); (w.Code == http.StatusOK) != ok {
			t.Fatal(body, w.Body)
		}
	}
	id := s.store.Get().Schedules[2].ID
	pc := connectClient(t, s, url, false, false)
	pc.report(proto.JobStatus{})
	run, err := s.newRun(t.Context(), id, true)
	if err != nil {
		t.Fatal(err)
	}
	// The newest backup of the drive comes first. The VM is started from it.
	var in proto.StartBackupTest
	if n := pc.command(&in); n != proto.CmdBackupTest {
		t.Fatal(n)
	}
	if in.File != "new one's.img.zst" || in.Boot != "uefi" || in.Bytes != 32<<30 || in.Device != "" || len(in.Keys) != 1 || in.Keys[0] != "000011-000022-000033-000044-000055-000066-000077-000088" || in.Folder != ".orchestration-test-100" ||
		!strings.Contains(in.Command, `/new one'\''s.img.zst' | dd of=/dev/nbd0`) {
		t.Fatalf("%+v", in)
	}
	until(t, "not started", func() bool { b := s.store.Get().client(100).BackupTest; return b != nil && b.State == proto.JobRunning })
	steps := []proto.TestResult{{ID: proto.CheckRestore, Name: "Restore", State: proto.JobPassed, Seconds: 90}, {ID: proto.CheckStart, Name: "Start", State: proto.JobPassed, Detail: "It was quiet"}}
	pc.report(proto.JobStatus{ID: in.ID, Kind: proto.JobBackupTest, State: proto.JobPassed, Tests: steps})
	var job string
	if n := pc.question(&job, proto.ScreenPicture{JPEG: []byte("jpeg")}); n != proto.CmdTestPicture || job != in.ID {
		t.Fatal(n, job)
	}
	// The disk of a container is only read.
	var ct proto.StartBackupTest
	if n := pc.command(&ct); n != proto.CmdBackupTest || ct.Boot != "" || ct.File != "ct.img.zst" {
		t.Fatalf("%s %+v", n, ct)
	}
	until(t, "not started", func() bool {
		b := s.store.Get().client(100).BackupTest
		return b.ID == ct.ID && b.State == proto.JobRunning
	})
	bad := []proto.TestResult{{ID: proto.CheckRestore, Name: "Restore", State: proto.JobFailed, Detail: "the file is damaged"}}
	pc.report(proto.JobStatus{ID: ct.ID, Kind: proto.JobBackupTest, State: proto.JobFailed, Error: "the file is damaged", Tests: bad})
	pc.question(&job, proto.ScreenPicture{})
	until(t, "not finished", func() bool { return s.store.Get().run(run).State == proto.JobFailed })

	st := s.store.Get()
	r := st.run(run)
	states := map[string]string{}
	for _, i := range r.Items {
		states[i.File] = i.State
	}
	if len(r.Items) != 4 || states["new one's.img.zst"] != proto.JobPassed || states["ct.img.zst"] != proto.JobFailed || states["orchestration-settings-00000002-20270101-000000.json"] != proto.JobPassed || states["orchestration-settings-00000009-20270101-000000.json"] != proto.JobFailed {
		for _, i := range r.Items {
			t.Log(i.File, i.Error)
		}
		t.Fatalf("%v", states)
	}
	good := st.backupTest(backupTestID("s00000001", "pc it's|/dev/a"))
	if good == nil || good.State != proto.JobPassed || !good.Picture || len(good.Times) != 1 || good.Times[0].Seconds != 90 || good.LastGood.IsZero() || good.Made.IsZero() {
		t.Fatalf("%+v", good)
	}
	if w := do(t, h, "GET", "/api/backup-tests/"+good.ID+"/picture", ""); w.Code != http.StatusOK || w.Body.String() != "jpeg" {
		t.Error(w.Code, w.Body)
	}
	// Each new failure makes one ticket.
	if len(st.LogTodo) != 2 || !strings.Contains(st.LogTodo[0].Title+st.LogTodo[1].Title, "pc it's") {
		t.Errorf("%+v", st.LogTodo)
	}
	if l := s.momentsOf("backuptest:"); len(l) != 4 {
		t.Errorf("%+v", l)
	}
	if err := st.checkSchedules(); err != nil {
		t.Error(err)
	}

	// The next run begins with what was not tested for the longest time. A failure
	// that is known already makes no second ticket.
	s.store.Update(func(st *State) error {
		st.schedule(id).Count = 1
		for _, x := range st.BackupTests {
			if x.ID == backupTestID("s00000001", "settings:00000009") {
				x.At = time.Now().Add(-time.Hour)
			}
		}
		return nil
	})
	until(t, "client is held", func() bool { return !s.held(100) })
	if run, err = s.newRun(t.Context(), id, true); err != nil {
		t.Fatal(err)
	}
	until(t, "not finished", func() bool { return s.store.Get().run(run).State != proto.JobRunning })
	if r := s.store.Get().run(run); len(r.Items) != 1 || r.Items[0].Client != 0 || r.State != proto.JobFailed || len(s.store.Get().LogTodo) != 2 {
		t.Errorf("%+v", r.Items[0])
	}
}

func TestStandardRestore(t *testing.T) {
	for _, x := range [][3]string{
		{image.QemuImg, "a.vhdx", "qemu-img convert -n -f vhdx -O raw -p {source} /dev/nbd0"},
		{image.Partclone, "a", "drive-image restore {source} /dev/nbd0"},
		{image.DD, "a.IMG.GZ", "gzip -d -c {source} | dd of=/dev/nbd0 bs=4M iflag=fullblock conv=fsync status=progress"},
		{image.DD, "a.img", "dd if={source} of=/dev/nbd0 bs=4M iflag=fullblock conv=fsync status=progress"},
	} {
		if got := standardRestore(x[0], x[1]); got != x[2] {
			t.Error(got)
		}
	}
}
