package server

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestOldVMSettings(t *testing.T) {
	old := `{"version":1,"settings":{},"nextId":102,"clients":[
	{"id":100,"uuid":"` + uuidA + `","bootMac":"` + macA + `","vm":{"uuid":"u","boot":"iso","iso":{"storage":"s1","path":"a.iso"},"disks":[{"path":"/dev/a","bus":"sata"},{"path":"/dev/b","bus":"virtio"}]}},
	{"id":101,"byMac":true,"uuid":"` + uuidA + `","bootMac":"` + macB + `","vm":{"uuid":"u","boot":"disk","iso":null,"disks":[{"path":"/dev/a","bus":"sata"}]}}]}`
	st, err := decodeState([]byte(old))
	if err != nil {
		t.Fatal(err)
	}
	show := func(c *proto.VMConfig) string {
		out := ""
		for _, d := range c.Disks {
			out += fmt.Sprintf("%s:%s%s%s ", d.ID, d.Kind, d.Path, d.File)
		}
		return out
	}
	if got := show(&st.Clients[0].first().Config); got != "cd0:filea.iso disk0:drive/dev/a disk1:drive/dev/b " {
		t.Error(got)
	}
	if got := show(&st.Clients[1].first().Config); got != "disk0:drive/dev/a " {
		t.Error(got)
	}
	if st.Clients[0].StorageKey != uuidA || st.Clients[1].StorageKey != "aa-bb-cc-00-00-09" {
		t.Error(st.Clients[0].StorageKey, st.Clients[1].StorageKey)
	}
	b, _ := json.Marshal(st)
	if strings.Contains(string(b), `"boot":"`) || strings.Contains(string(b), `"iso":`) {
		t.Errorf("old fields are still there: %s", b)
	}
	if again, err := decodeState(b); err != nil || show(&again.Clients[0].first().Config) != show(&st.Clients[0].first().Config) {
		t.Error("changed twice")
	}
}

func TestConnections(t *testing.T) {
	s, _ := testServer(t)
	s.store.Update(func(st *State) error {
		reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), "")
		reg(t, st, hello("", proto.ModeHypervisor, macB), "")
		return nil
	})
	api := s.localOnly(s.api())
	post := func(body string) (int, string) {
		w := do(t, api, "POST", "/api/connections", body)
		return w.Code, w.Body.String()
	}
	for _, bad := range []string{
		`{"name":"a","kind":"iscsi","hosts":"nas","target":"iqn.2005-10.org.x:{host}"}`,
		`{"name":"a","kind":"iscsi","hosts":"nas","target":"iqn.2005-10.org.x:{id"}`,
		`{"name":"a","kind":"iscsi","hosts":"nas","target":"Disk 1"}`,
		`{"name":"a","kind":"iscsi","hosts":"nas,other","target":"iqn.2005-10.org.x:a"}`,
		`{"name":"a","kind":"iscsi","hosts":"nas:99999","target":"iqn.2005-10.org.x:a"}`,
		`{"name":"a","kind":"nvme","hosts":"nas","target":"nqn.2014-08.org.x:a","lun":0}`,
		`{"name":"a","kind":"ceph","hosts":"nas","pool":"p/../x","image":"{id}"}`,
	} {
		if code, _ := post(bad); code != 400 {
			t.Errorf("accepted: %s", bad)
		}
	}
	if code, b := post(`{"name":"nas","kind":"iscsi","hosts":"10.0.0.5","target":"iqn.2005-10.org.x:{id}","user":"u","password":"geheim","exceptions":{"101":{"target":"iqn.2005-10.org.x:special"}}}`); code != 200 {
		t.Fatal(b)
	}
	st := s.store.Get()
	x := st.Connections[0]
	d, err := x.check(st.client(100))
	if err != nil || d.Target != "iqn.2005-10.org.x:"+uuidA || d.Initiator != "iqn.2026-12.lan.orch:"+uuidA || d.Hosts[0] != "10.0.0.5:3260" || d.Password != "geheim" {
		t.Errorf("%+v %v", d, err)
	}
	if p := st.preview(x); p[1].Place != "iqn.2005-10.org.x:special, LUN 0" || !p[1].Exception || len(p[0].Same) != 0 {
		t.Errorf("%+v", p)
	}
	if b := do(t, api, "GET", "/api/state", "").Body.String(); strings.Contains(b, "geheim") {
		t.Error("the password is in the web interface")
	}
	// Saved again without the password, it stays. For another address it must not.
	put := func(host string) string {
		if w := do(t, api, "PUT", "/api/connections/"+x.ID, `{"name":"nas","kind":"iscsi","hosts":"`+host+`","target":"iqn.2005-10.org.x:all","user":"u"}`); w.Code != 200 {
			t.Fatal(w.Body)
		}
		return s.store.Get().Connections[0].Password
	}
	if put("10.0.0.5") != "geheim" || put("10.0.0.6") != "" {
		t.Error("wrong password kept")
	}
	if p := s.store.Get().preview(s.store.Get().Connections[0]); len(p[0].Same) != 1 || p[0].Same[0] != 101 {
		t.Errorf("no warning about the same disk: %+v", p)
	}
}

func TestDiskUse(t *testing.T) {
	s, ts := testServer(t)
	dir := filepath.Join(s.cfg.StorageDir, "s1")
	os.MkdirAll(dir, 0o755)
	s.store.Update(func(st *State) error {
		reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), "")
		reg(t, st, hello("", proto.ModeHypervisor, macB), "")
		st.Storages = []*Storage{{ID: "s1", Name: "one", Kind: "usb", FSUUID: "1234"}}
		for i, c := range st.Clients {
			c.LastIP = fmt.Sprint("10.77.0.10", i)
			c.first().Config.Disks = []proto.VMDisk{{ID: "disk0", Kind: proto.DiskFile, Bus: "sata", Storage: "s1", File: "vm/a.qcow2", Format: "qcow2"}, {ID: "cd0", CDROM: true}}
		}
		return nil
	})
	s.storage.sync(s.store.Get())
	pc := connectClient(t, s, ts.URL, false, false)
	started := make(chan error, 1)
	go func() { started <- s.startVM(t.Context(), 100) }()
	var in proto.StartVM
	if n := pc.command(&in); n != proto.CmdVMStart {
		t.Fatal(n)
	}
	if x := in.Sources["disk0"]; x == nil || x.Share == nil || x.Share.Kind != "nfs" || x.File != "vm/a.qcow2" || x.ReadOnly || in.Sources["cd0"] != nil {
		t.Errorf("%+v", x)
	}
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	state := func(x string) {
		b, _ := json.Marshal(proto.Status{VM: proto.VMStatus{State: x}})
		wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgStatus, Data: b})
	}
	state(proto.VMRunning)
	until(t, "not running", func() bool { return s.hub.get(100).vmRuns() })
	if w := s.storage.writersOf("s1"); len(w) != 1 || !s.storage.held("s1") {
		t.Errorf("the storage is not open: %v", w)
	}
	if _, err := s.openDisks(101, "", &s.store.Get().client(101).first().Config); err == nil || !strings.Contains(err.Error(), "in use by the VM of client-100") {
		t.Errorf("two VMs got the same disk: %v", err)
	}
	if err := s.deleteFile("s1", "vm/a.qcow2"); err == nil || !strings.Contains(err.Error(), "still uses") {
		t.Error(err)
	}
	state(proto.VMStopped)
	until(t, "disks not released", func() bool { return len(s.store.Get().client(100).Uses) == 0 && !s.storage.held("s1") })
	if _, err := s.openDisks(101, "", &s.store.Get().client(101).first().Config); err != nil {
		t.Error(err)
	}
}

func TestMakeDisk(t *testing.T) {
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip("qemu-img is not installed")
	}
	s, _ := testServer(t)
	dir := filepath.Join(s.cfg.StorageDir, "s1")
	os.MkdirAll(dir, 0o755)
	s.store.Update(func(st *State) error {
		reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), "")
		st.Storages = []*Storage{{ID: "s1", Name: "one", Kind: "usb", FSUUID: "1234"}}
		return nil
	})
	s.storage.sync(s.store.Get())
	for f := range map[string]bool{"qcow2": true, "vhdx": true, "raw": true} {
		if err := s.makeDisk("s1", "vm/x."+f, f, 64<<20); err != nil {
			t.Error(err)
		}
	}
	if err := s.makeDisk("s1", "vm/X.raw", "raw", 64<<20); err == nil {
		t.Error("replaced a disk")
	}
	// A file with a placeholder is made once. If it is lost, that must not go unnoticed.
	cfg := proto.VMConfig{Disks: []proto.VMDisk{{ID: "disk0", Kind: proto.DiskFile, Storage: "s1", File: "vm/{id}.qcow2", Format: "qcow2", Bytes: 1 << 30}}}
	p := filepath.Join(dir, "vm", uuidA+".qcow2")
	open := func() {
		t.Helper()
		if _, err := s.openDisks(100, "", &cfg); err != nil {
			t.Fatal(err)
		}
	}
	open()
	if _, err := os.Stat(p); err != nil {
		t.Fatal(err)
	}
	os.Remove(p)
	open()
	if _, err := os.Stat(p); err == nil {
		t.Error("an empty disk took the place of a lost one")
	}
}
