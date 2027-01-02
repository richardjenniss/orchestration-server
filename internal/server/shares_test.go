package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket/wsjson"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func shareClient() (*State, *Client) {
	st := newState()
	c := &Client{ID: 100, Name: "pc", Inventory: &proto.Inventory{Disks: []proto.Disk{
		{Name: "sda", Path: "/d/a", Model: "Disk A", Partitions: []proto.Partition{{Name: "sda1", Path: "/d/a1", FSType: "ntfs"}, {Name: "sda2", Path: "/d/a2", FSType: "exfat"}, {Name: "sda3", Path: "/d/a3", FSType: "BitLocker", BitLocker: &proto.BitLocker{KeyIDs: []string{testKeyID}}}}},
		{Name: "sdb", Path: "/d/b"}, {Name: "sdc", Path: "/d/c", BootDrive: true}}}}
	st.Clients = []*Client{c}
	return st, c
}

func TestSharePlan(t *testing.T) {
	st, c := shareClient()
	files := func(f func(*shareRequest)) *shareRequest {
		r := &shareRequest{Name: "data", Drive: "/d/a", What: proto.ShareFiles, Partition: "/d/a1", SMB: true, Auth: true, User: "Anna", Folder: `\Photos\2026`}
		f(r)
		return r
	}
	x, err := files(func(*shareRequest) {}).plan(st, c)
	if err != nil || x.User != "anna" || len(x.Password) < 12 || x.Folder != "Photos/2026" || x.Write || x.DriveName != "sda (Disk A), sda1" {
		t.Fatalf("%+v %v", x, err)
	}
	c.Shares = []*Share{x}
	if y, err := files(func(r *shareRequest) { r.Name = "more" }).plan(st, c); err != nil || y.Password != x.Password {
		t.Errorf("the same user needs the same password: %+v %v", y, err)
	}
	if y, err := files(func(r *shareRequest) { r.ID, r.Write = x.ID, true }).plan(st, c); err != nil || y.Password != x.Password || y.ID != x.ID {
		t.Errorf("%+v %v", y, err)
	}
	if y, err := files(func(r *shareRequest) { r.Name, r.Folder = "up", "../../etc" }).plan(st, c); err != nil || y.Folder != "etc" {
		t.Errorf("%+v %v", y, err)
	}
	for n, f := range map[string]func(*shareRequest){
		"same name":         func(r *shareRequest) { r.Name = "DATA" },
		"reserved name":     func(r *shareRequest) { r.Name = "homes" },
		"bad name":          func(r *shareRequest) { r.Name = "a]b" },
		"no protocol":       func(r *shareRequest) { r.Name, r.SMB = "n", false },
		"NFS for everybody": func(r *shareRequest) { r.Name, r.NFS = "n", true },
		"NFS options":       func(r *shareRequest) { r.Name, r.NFS, r.Allow = "n", true, []string{"10.0.0.1(rw)"} },
		"exFAT over NFS": func(r *shareRequest) {
			r.Name, r.NFS, r.Allow, r.Partition = "n", true, []string{"10.0.0.1"}, "/d/a2"
		},
		"locked":           func(r *shareRequest) { r.Name, r.Partition = "n", "/d/a3" },
		"other password":   func(r *shareRequest) { r.Name, r.Password = "n", "something-else" },
		"line in password": func(r *shareRequest) { r.Name, r.User, r.Password = "n", "bob", "abcdefgh\nx" },
		"folder with line": func(r *shareRequest) { r.Name, r.Folder = "n", "a\nb" },
		"iPXE drive":       func(r *shareRequest) { r.Name, r.Drive = "n", "/d/c" },
		"whole drive too":  func(r *shareRequest) { r.What, r.Via = proto.ShareDrive, proto.SANiSCSI },
	} {
		if y, err := files(f).plan(st, c); err == nil {
			t.Errorf("%s was accepted: %+v", n, y)
		}
	}
	st.BitLocker = []*BitLockerKey{{KeyIDs: []string{testKeyID}, Key: testKey, Client: 100}}
	y, err := files(func(r *shareRequest) { r.Name, r.Partition = "win", "/d/a3" }).plan(st, c)
	if err != nil {
		t.Fatal(err)
	}
	c.Shares = append(c.Shares, y)
	if l := st.sharesFor(c); len(l[0].Keys) != 0 || len(l[1].Keys) != 1 || l[1].Keys[0] != testKey {
		t.Errorf("%+v", l)
	}

	drive := func(via string, auth bool) *shareRequest {
		return &shareRequest{Drive: "/d/b", What: proto.ShareDrive, Via: via, Auth: auth, Allow: []string{"10.77.0.9/24"}}
	}
	for _, r := range []*shareRequest{drive(proto.SANiSCSI, true), drive(proto.SANNVMe, true), drive(proto.ShareNBD, false)} {
		x, err := r.plan(st, c)
		if err != nil {
			t.Fatal(err)
		}
		switch r.Via {
		case proto.SANiSCSI:
			if len(x.Password) < 12 || len(x.Password) > 16 || !strings.HasPrefix(x.Target, "iqn.2026-12.lan.orch:share-") {
				t.Errorf("%+v", x)
			}
		case proto.SANNVMe:
			if !strings.HasPrefix(x.Password, "DHHC-1:00:") || x.Port != 4430 {
				t.Errorf("%+v", x)
			}
		case proto.ShareNBD:
			if x.Port != 10809 || len(x.Allow) != 1 || x.Allow[0] != "10.77.0.0/24" {
				t.Errorf("%+v", x)
			}
		}
	}
	c.Shares = append(c.Shares, &Share{Share: proto.Share{ID: "h1", Drive: "/d/b", What: proto.ShareDrive, Port: 10809}})
	if _, err := drive(proto.SANiSCSI, true).plan(st, c); err == nil {
		t.Error("a drive was shared twice")
	}
}

func TestShareOnClient(t *testing.T) {
	s, ts := testServer(t)
	s.store.Update(func(st *State) error {
		reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), "")
		st.client(100).Inventory.Disks[0].Partitions = []proto.Partition{{Name: "sda1", Path: "/p/1", FSType: "ext4"}}
		return nil
	})
	h := s.localOnly(s.api())
	body := `{"name":"data","drive":"/dev/disk/by-id/ata-X","what":"files","partition":"/p/1","smb":true,"auth":true,"user":"anna","write":true}`
	if w := do(t, h, "POST", "/api/clients/100/shares", body); w.Code != 409 {
		t.Errorf("offline: %d", w.Code)
	}
	pc := connectClient(t, s, ts.URL, false, false)
	pc.report(proto.JobStatus{})
	until(t, "no status", func() bool { a := s.hub.get(100); a.mu.Lock(); defer a.mu.Unlock(); return a.status != nil })
	ask := func(method, path, body, fail string) (int, []proto.Share) {
		t.Helper()
		code := make(chan int, 1)
		go func() { code <- do(t, h, method, "/api/clients/100/shares"+path, body).Code }()
		var m proto.Message
		if err := wsjson.Read(t.Context(), pc.ws, &m); err != nil || m.Name != proto.CmdShares {
			t.Fatal(m.Name, err)
		}
		var l []proto.Share
		json.Unmarshal(m.Data, &l)
		wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgResult, ID: m.ID, Err: fail})
		if fail != "" {
			pc.command(&struct{}{}) // what was there before comes back
		}
		return <-code, l
	}
	if code, l := ask("POST", "", body, "smbd did not start"); code != 409 || len(l) != 1 || len(s.store.Get().client(100).Shares) != 0 {
		t.Errorf("a failed share: %d %+v", code, l)
	}
	if code, l := ask("POST", "", body, ""); code != 200 || len(l) != 1 || !l[0].Write {
		t.Fatalf("%d %+v", code, l)
	}
	id := s.store.Get().client(100).Shares[0].ID
	if w := do(t, h, "POST", "/api/clients/100/shares/"+id+"/storage", `{"use":"backups"}`); w.Code != 200 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if l := s.store.Get().Storages; len(l) != 1 || l[0].Kind != "cifs" || l[0].Share != "data" || l[0].User != "anna" {
		t.Errorf("%+v", l)
	}
	if code, l := ask("DELETE", "/"+id, "", ""); code != 200 || len(l) != 0 {
		t.Errorf("%d %+v", code, l)
	}
}

// fakeLocal stands for the server's own drives.
type fakeLocal struct {
	asked []string
	data  json.RawMessage
	st    proto.Status
}

func (f *fakeLocal) Do(_ context.Context, name string, data json.RawMessage) (json.RawMessage, error) {
	f.asked, f.data = append(f.asked, name), data
	return nil, nil
}
func (f *fakeLocal) Status() proto.Status { return f.st }

func TestHostDrives(t *testing.T) {
	s, _ := testServer(t)
	l := &fakeLocal{}
	s.addLocal(l)
	s.store.Update(func(st *State) error {
		st.Storages = []*Storage{{ID: "s00000001", Name: "isos", Kind: "usb", FSUUID: "AAAA-0001"}}
		return nil
	})
	s.cfg.StorageDir = "/srv/storage"
	s.host.drives = []byte(lsblk)
	s.updateHost(&proto.Inventory{Disks: []proto.Disk{
		{Name: "sda", Path: "/d/a", Partitions: []proto.Partition{{Name: "sda1", Path: "/d/a1", FSType: "ext4"}}},
		{Name: "sdb", Path: "/d/b", Partitions: []proto.Partition{{Name: "sdb1", Path: "/d/b1", FSType: "vfat"}, {Name: "sdb2", Path: "/d/b2", FSType: "ntfs"}}},
		{Name: "sdc", Path: "/d/c"}}})
	st := s.store.Get()
	if d := st.Host.Inventory.Disks; !d[0].BootDrive || d[1].BootDrive || d[2].BootDrive {
		t.Errorf("%+v", d)
	}
	for _, c := range []struct {
		drive, what string
		ok          bool
	}{{"/d/a", driveRead, false}, {"/d/b", driveRead, true}, {"/d/b", driveWrite, false}, {"/d/b", driveShare, false}, {"/d/c", driveWrite, true}, {"/d/x", driveRead, false}} {
		if err := s.hostDriveFree(c.drive, c.what); (err == nil) != c.ok {
			t.Errorf("%s %s: %v", c.drive, c.what, err)
		}
	}
	h := s.localOnly(s.api())
	for _, c := range []struct {
		path, body string
		code       int
	}{
		{"/api/clients/-1/test", `{"tests":["disk:/d/c"]}`, 200},
		{"/api/clients/-1/test", `{"tests":["cpu"]}`, 400},
		{"/api/clients/-1/action", `{"action":"poweroff"}`, 404},
		{"/api/clients/-1/shares", `{"name":"isos","drive":"/d/b","what":"files","partition":"/d/b1","smb":true}`, 200},
		{"/api/clients/-1/shares", `{"name":"sys","drive":"/d/a","what":"files","partition":"/d/a1","smb":true}`, 409},
		{"/api/clients/-1/shares", `{"drive":"/d/b","what":"drive","via":"iscsi"}`, 409},
	} {
		s.hub.get(hostID).status.Job = nil
		if w := do(t, h, "POST", c.path, c.body); w.Code != c.code {
			t.Errorf("%s %s: %d %s", c.path, c.body, w.Code, w.Body)
		}
	}
	if strings.Join(l.asked, " ") != proto.CmdTest+" "+proto.CmdShares {
		t.Errorf("%v", l.asked)
	}
	for _, p := range []string{"DELETE /api/clients/-1", "POST /api/clients/-1/wake", "POST /api/clients/-1/boot", "PUT /api/clients/-1/menu", "GET /api/clients/-1/windows-key"} {
		m, u, _ := strings.Cut(p, " ")
		if w := do(t, h, m, u, "{}"); w.Code != 404 {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
	if n := s.sharedFrom(s.store.Get(), "s00000001"); n != "isos" {
		t.Errorf("%q", n)
	}
	if err := s.hostDriveIdle("sdb"); err == nil {
		t.Error("a shared drive can be formatted")
	}
	// The files of a storage don't go to itself.
	for _, x := range s.backupTargets(s.store.Get(), s.store.Get().Host) {
		if x.ID == "storage:s00000001" && x.Drive != "/d/b" || x.ID == "drive:/d/b1" {
			t.Errorf("%+v", x)
		}
	}
	if v := do(t, h, "GET", "/api/state", "").Body.String(); !strings.Contains(v, `"own":{"id":-1`) {
		t.Error("the state does not have the server's drives")
	}
}

func TestVMBesideDriveJob(t *testing.T) {
	_, c := shareClient()
	a := &agentConn{status: &proto.Status{Job: &proto.JobStatus{State: proto.JobRunning, Kind: proto.JobScan, Drives: []string{"/d/a"}}}}
	on := func(p string) *proto.VMConfig { return &proto.VMConfig{Disks: []proto.VMDisk{{Path: p}}} }
	if err := c.jobFree(a, on("/d/b")); err != nil {
		t.Error(err)
	}
	if c.jobFree(a, on("/d/a")) == nil || c.jobFree(a, on("/d/a1")) == nil {
		t.Error("the VM may start with a drive that is being scanned")
	}
	a.status.Job.Drives = nil
	if c.jobFree(a, on("/d/b")) == nil {
		t.Error("the VM may start during a job that needs all of the client")
	}
}

func TestShowKeyNeedsPassword(t *testing.T) {
	s, _ := testServer(t)
	s.store.Update(func(st *State) error { withKey(st); return nil })
	if code, err := s.checkAdmin(httptest.NewRequest("POST", "https://srv/", nil), "wrong"); code != 403 || err == nil || errors.Is(err, errOffline) {
		t.Errorf("%d %v", code, err)
	}
}
