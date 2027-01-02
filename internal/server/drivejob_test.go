package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// connectClient is a client that starts as the hypervisor.
func connectClient(t *testing.T, s *Server, url string, once, fallback bool) *fakePC {
	t.Helper()
	ctx := t.Context()
	token := s.store.Get().client(100).Token
	ws, _, err := websocket.Dial(ctx, strings.Replace(url, "http", "ws", 1)+"/agent", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow(); until(t, "still connected", func() bool { return s.hub.get(100) == nil }) })
	h := hello(uuidA, proto.ModeHypervisor, macA)
	h.Inventory = *s.store.Get().client(100).Inventory
	h.FirstBoot, h.Once, h.Fallback = true, once, fallback
	b, _ := json.Marshal(h)
	wsjson.Write(ctx, ws, proto.Message{Type: proto.MsgHello, Data: b})
	var m proto.Message
	if err := wsjson.Read(ctx, ws, &m); err != nil || m.Err != "" {
		t.Fatal(err, m.Err)
	}
	until(t, "not connected", func() bool { return s.hub.get(100) != nil }) // the welcome comes a moment earlier
	return &fakePC{t: t, ws: ws}
}

func (p *fakePC) report(j proto.JobStatus) {
	b, _ := json.Marshal(proto.Status{VM: proto.VMStatus{State: proto.VMStopped}, Job: &j})
	wsjson.Write(p.t.Context(), p.ws, proto.Message{Type: proto.MsgStatus, Data: b})
}

func (p *fakePC) quit(s *Server) {
	p.ws.CloseNow()
	until(p.t, "still connected", func() bool { return s.hub.get(100) == nil && s.win.pc(100) == nil })
}

// restartServer has a client that starts Windows from its own drive, which is running.
func restartServer(t *testing.T) (*Server, string, *fakePC, driveRequest, driveRequest) {
	s, ts := testServer(t)
	s.store.Update(func(st *State) error {
		reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), "")
		c := st.client(100)
		c.Orchestration = choiceDrive + c.Inventory.Disks[0].Path
		c.first().Config.AutoStart = true
		st.Storages = []*Storage{{ID: "nas", Name: "nas", Kind: "cifs", Server: "10.0.0.5", Share: "b"}}
		return nil
	})
	d := s.store.Get().client(100).Inventory.Disks[0]
	b := driveRequest{Backup: &backupRequest{Drive: d.Path, Target: "storage:nas", File: "a.vhdx", Method: "qemu-img", Command: "copy " + d.Path + " /mnt/nas/a.vhdx"}}
	r := driveRequest{Restore: &restoreRequest{From: "storage:nas", File: "a.vhdx", Method: "qemu-img", Drive: d.Path, DriveBytes: d.SizeBytes, DriveModel: d.Model, Command: "x"}}
	return s, ts.URL, startWindows(t, s, ts.URL), b, r
}

func startWindows(t *testing.T, s *Server, url string) *fakePC {
	key := s.store.Get().WinKey
	p := connectPC(t, s, url, key, proto.WinHello{EnrollKey: key, MACs: []string{macA}, UUID: uuidA})
	p.status(proto.WinStatus{UptimeSec: 3600, Users: []string{"Ann"}})
	until(t, "no status", func() bool { w := s.win.pc(100); return w != nil && w.last() != nil })
	return p
}

// request asks for the job while Windows answers the restart command.
func request(t *testing.T, s *Server, p *fakePC, r driveRequest) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- s.startDriveJob(t.Context(), 100, r) }()
	var pw proto.WinPower
	if n := p.command(&pw); n != proto.CmdWinPower || !pw.Restart || pw.Delay == 0 {
		t.Fatalf("%s %+v", n, pw)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestBackupFromWindows(t *testing.T) {
	s, url, win, b, _ := restartServer(t)
	request(t, s, win, b)
	c := s.store.Get().client(100)
	if c.Next == nil || c.Next.Choice != OrchHypervisor || c.Backup.State != proto.JobWaiting || c.Back.Choice != c.Orchestration {
		t.Fatalf("%+v %+v %+v", c.Next, c.Backup, c.Back)
	}
	if err := s.startDriveJob(t.Context(), 100, b); err == nil || !strings.Contains(err.Error(), "already waits") {
		t.Error(err)
	}
	win.status(proto.WinStatus{UptimeSec: 3602}) // still the same Windows, during the warning
	time.Sleep(50 * time.Millisecond)
	if s.store.Get().client(100).Waiting == nil {
		t.Fatal("given up too early")
	}
	win.quit(s)
	do(t, s.plainHandler(), "GET", "/start/"+c.Token+"/"+c.Next.ID, "")

	pc := connectClient(t, s, url, true, false)
	var in proto.StartBackup
	if n := pc.command(&in); n != proto.CmdBackup || in.File != "a.vhdx" || in.Share == nil {
		t.Fatalf("%s %+v", n, in)
	}
	until(t, "not started", func() bool { // the choices are kept just after the start
		c := s.store.Get().client(100)
		return c.Backup.State == proto.JobRunning && c.BackupPlan != nil
	})
	if c = s.store.Get().client(100); c.Waiting != nil || !c.bootView(nil).Returning {
		t.Errorf("%+v", c)
	}
	pc.report(proto.JobStatus{ID: in.ID, Kind: proto.JobBackup, State: proto.JobPassed})
	if n := pc.command(&struct{}{}); n != proto.CmdReboot {
		t.Fatal(n)
	}
	if c = s.store.Get().client(100); c.Back != nil || c.Next != nil || c.Backup.State != proto.JobPassed {
		t.Errorf("%+v", c)
	}
}

func TestRestoreFromWindows(t *testing.T) {
	s, url, win, _, r := restartServer(t)
	// It was started from another choice than the usual one, so it goes back to that.
	usual := s.store.Get().client(100).Orchestration
	s.store.Update(func(st *State) error {
		c := st.client(100)
		c.Orchestration, c.LastStart = OrchHypervisor, &LastStart{Choice: usual, Once: true}
		return nil
	})
	request(t, s, win, r)
	win.quit(s)
	pc := connectClient(t, s, url, true, false)
	var in proto.StartRestore
	if n := pc.command(&in); n != proto.CmdRestore {
		t.Fatal(n)
	}
	running := func() {
		until(t, "not started", func() bool { return s.store.Get().client(100).Restore.State == proto.JobRunning })
	}
	running()
	// Half a restore does not start Windows again.
	pc.report(proto.JobStatus{ID: in.ID, Kind: proto.JobRestore, State: proto.JobFailed, Error: "broken"})
	until(t, "not failed", func() bool { b := s.store.Get().client(100).Back; return b != nil && b.Broken })
	if c := s.store.Get().client(100); !c.bootView(nil).Stays || c.Next == nil || c.Next.Choice != usual {
		t.Errorf("%+v", c.bootView(nil))
	}
	// The next one does, and first learns about the new partitions.
	done := make(chan error, 1)
	go func() { done <- s.startDriveJob(t.Context(), 100, r) }()
	if n := pc.command(&in); n != proto.CmdRestore {
		t.Fatal(n)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	running()
	pc.report(proto.JobStatus{ID: in.ID, Kind: proto.JobRestore, State: proto.JobPassed})
	for _, want := range []string{proto.CmdRefresh, proto.CmdReboot} {
		if n := pc.command(&struct{}{}); n != want {
			t.Errorf("%s, want %s", n, want)
		}
	}
	if c := s.store.Get().client(100); c.Back != nil || c.Next == nil || c.Next.Choice != usual {
		t.Errorf("%+v", c)
	}
}

func TestRestartGoesWrong(t *testing.T) {
	s, url, win, b, r := restartServer(t)
	failed := func(want string) {
		t.Helper()
		until(t, "still waiting", func() bool { return s.store.Get().client(100).Waiting == nil })
		if c := s.store.Get().client(100); c.Next != nil || !strings.Contains(c.Backup.Error, want) {
			t.Errorf("%+v %+v", c.Next, c.Backup)
		}
	}
	// The PC does not start from the network.
	request(t, s, win, b)
	win.quit(s)
	win = startWindows(t, s, url)
	s.store.Update(func(st *State) error { st.client(100).Waiting.At = time.Now().Add(-time.Minute); return nil })
	win.status(proto.WinStatus{UptimeSec: 20})
	failed("started Windows again")
	win.status(proto.WinStatus{UptimeSec: 7200})
	until(t, "no way back", func() bool { return s.store.Get().client(100).Back == nil })

	// Somebody stopped the restart.
	request(t, s, win, b)
	s.store.Update(func(st *State) error {
		st.client(100).Waiting.At = time.Now().Add(-restartLimit - time.Second)
		return nil
	})
	win.status(proto.WinStatus{UptimeSec: 7300})
	failed("did not restart")

	// Canceled while the PC restarts: it must return without the job.
	request(t, s, win, r)
	win.quit(s)
	if w := do(t, s.localOnly(s.api()), "POST", "/api/clients/100/action", `{"action":"cancel"}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if c := s.store.Get().client(100); c.Restore.State != proto.JobCanceled || c.Waiting != nil {
		t.Errorf("%+v", c)
	}
	pc := connectClient(t, s, url, true, false)
	if n := pc.command(&struct{}{}); n != proto.CmdReboot {
		t.Error(n)
	}
	pc.quit(s)

	// The PC crashes during the restore and its drive starts nothing any more.
	s.store.Update(func(st *State) error {
		c := st.client(100)
		c.first().Config.AutoStart = false
		c.Restore = &JobRecord{JobStatus: proto.JobStatus{ID: "j", Kind: proto.JobRestore, State: proto.JobRunning, Untouched: true}, At: time.Now().Add(-time.Minute)}
		c.Back = &WayBack{Choice: c.Orchestration}
		return nil
	})
	pc = connectClient(t, s, url, false, true)
	pc.report(proto.JobStatus{})
	until(t, "not failed", func() bool { b := s.store.Get().client(100).Back; return b != nil && b.Broken })
	pc.quit(s)

	// An old request never comes back with a settings backup.
	s.store.Update(func(st *State) error {
		c := st.client(100)
		c.setNext(OrchHypervisor)
		c.Restore.State = proto.JobWaiting
		c.Waiting = &WaitingJob{driveRequest: r, ID: "j", Next: c.Next.ID, At: time.Now()}
		return nil
	})
	st, _ := json.Marshal(s.store.Get())
	in, err := decodeState(st)
	if err != nil || in.client(100).Waiting.Restore == nil {
		t.Fatal("the request is not saved:", err)
	}
	forgetWaiting(in, "x")
	if c := in.client(100); c.Waiting != nil || c.Next != nil || c.Back != nil || c.Restore.State != proto.JobFailed {
		t.Errorf("%+v", c)
	}
}
