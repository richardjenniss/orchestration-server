package server

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/image"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func (p *fakePC) stores(x proto.VMStore) {
	b, _ := json.Marshal(x)
	wsjson.Write(p.t.Context(), p.ws, proto.Message{Type: proto.MsgVMStore, Data: b})
}

func TestVMSecurity(t *testing.T) {
	s, url := severalVMs(t, true)
	s.store.Update(func(st *State) error {
		c := st.client(100)
		c.VM.AutoStart, c.MoreVMs[0].Config.AutoStart = false, false
		c.VM.Firmware, c.VM.TPM, c.VM.SecureBoot = "uefi", proto.TPMVirtual, true
		c.VM.NICs = []proto.VMNIC{{Adapter: c.BootMAC, Model: "virtio", MAC: "52:54:00:00:00:01"}}
		c.NVRAM = []byte("plain firmware")
		return nil
	})
	pc := connectClient(t, s, url, false, false)
	client := func() *Client { return s.store.Get().client(100) }
	pc.stores(proto.VMStore{SecureBoot: true, NVRAM: []byte("secure firmware"), TPM: []byte("endorsement")})
	until(t, "nothing saved", func() bool { return len(client().TPM) > 0 })
	c := client()
	if string(c.NVRAM) != "plain firmware" || string(c.SecureNVRAM) != "secure firmware" || bytes.Contains(c.TPM, []byte("endorsement")) {
		t.Errorf("%q %q %q", c.NVRAM, c.SecureNVRAM, c.TPM)
	}
	// The same once more saves nothing.
	before := s.store.Get()
	s.saveVMStore(100, &proto.VMStore{SecureBoot: true, NVRAM: []byte("secure firmware"), TPM: []byte("endorsement")})
	if s.store.Get() != before {
		t.Error("saved without a change")
	}
	api := s.localOnly(s.api())
	go do(t, api, "POST", "/api/clients/100/action", `{"action":"start","vm":""}`)
	var in proto.StartVM
	if n := pc.command(&in); n != proto.CmdVMStart || string(in.TPM) != "endorsement" || string(in.NVRAM) != "secure firmware" {
		t.Fatalf("%s %+v", n, in)
	}
	pc.reports(s, "")
	until(t, "still starting", func() bool { return !s.isStarting(100) })

	// A new VLAN reaches the VM while it runs, and a wrong one is refused.
	patch := func(change func(*proto.VMConfig)) string {
		v := client().VM
		v.NICs = append([]proto.VMNIC{}, v.NICs...)
		change(&v)
		b, _ := json.Marshal(map[string]any{"vm": v})
		return do(t, api, "PATCH", "/api/clients/100", string(b)).Body.String()
	}
	if b := patch(func(v *proto.VMConfig) { v.NICs[0].VLAN = 20 }); !strings.Contains(b, "ok") {
		t.Fatal(b)
	}
	var net proto.NetChange
	if n := pc.command(&net); n != proto.CmdVMNet || net.ID != "" || net.VLANs["52:54:00:00:00:01"] != 20 || len(net.VLANs) != 1 {
		t.Errorf("%s %+v", n, net)
	}
	for want, f := range map[string]func(*proto.VMConfig){
		"4094":                   func(v *proto.VMConfig) { v.NICs[0].VLAN = 5000 },
		"need a VM with UEFI":    func(v *proto.VMConfig) { v.Firmware = "bios" },
		"unknown kind of TPM":    func(v *proto.VMConfig) { v.TPM = "x" },
		"this client has no TPM": func(v *proto.VMConfig) { v.TPM = proto.TPMHost },
	} {
		if b := patch(f); !strings.Contains(b, want) {
			t.Errorf("%s: %s", want, b)
		}
	}
	// The client's own TPM, with and without the recovery key of its drive.
	s.store.Update(func(st *State) error {
		inv := st.client(100).Inventory
		inv.Devices = append(inv.Devices, proto.Device{Bus: "other", ID: "tpm0"})
		inv.Disks[2].Partitions = []proto.Partition{{Name: "sdc3", BitLocker: &proto.BitLocker{KeyIDs: []string{"k1"}}}}
		return nil
	})
	host := func(v *proto.VMConfig) { v.TPM = proto.TPMHost }
	if b := patch(host); !strings.Contains(b, "recovery key of sdc3") {
		t.Error(b)
	}
	s.store.Update(func(st *State) error { st.BitLocker = []*BitLockerKey{{KeyIDs: []string{"k1"}}}; return nil })
	if b := patch(host); !strings.Contains(b, "ok") {
		t.Error(b)
	}
}

func TestTPMInSettingsBackup(t *testing.T) {
	s, _ := severalVMs(t, true)
	s.store.Update(func(st *State) (err error) {
		c := st.client(100)
		if c.TPM, err = st.sealTPM([]byte("one")); err == nil {
			c.MoreVMs[0].TPM, err = st.sealTPM([]byte("two"))
		}
		return err
	})
	now := s.store.Get()
	open := func(password string) *State {
		b, err := s.settingsBackup(password)
		if err != nil {
			t.Fatal(err)
		}
		if password != "" {
			if b, err = openBackup([]byte(`{"password":"` + password + `","backup":` + string(b) + `}`)); err != nil {
				t.Fatal(err)
			}
		}
		st, err := decodeState(b)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	plain := open("")
	if c := plain.client(100); len(plain.TPMKey)+len(c.TPM)+len(c.MoreVMs[0].TPM) > 0 {
		t.Error("a backup without a password has TPMs")
	}
	if len(now.TPMKey) != 32 || len(now.client(100).MoreVMs[0].TPM) == 0 {
		t.Error("the backup changed the state")
	}
	plain.keepTPMs(now)
	if b, err := plain.openTPM(plain.client(100).MoreVMs[0].TPM); err != nil || string(b) != "two" {
		t.Error(string(b), err)
	}
	full := open("secret")
	if b, err := full.openTPM(full.client(100).TPM); err != nil || string(b) != "one" {
		t.Error(string(b), err)
	}
	// On another server, those of the backup count.
	other := &State{TPMKey: bytes.Repeat([]byte{1}, 32), Clients: []*Client{{ID: 100, TPM: []byte("x"), VM: full.client(100).VM}}}
	full.keepTPMs(other)
	if b, err := full.openTPM(full.client(100).TPM); err != nil || string(b) != "one" {
		t.Error(string(b), err)
	}
}

func TestTPMInDriveBackup(t *testing.T) {
	s, _ := severalVMs(t, true)
	dir := filepath.Join(s.cfg.StorageDir, "s00000001")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "b.img"), []byte("disk"), 0o644)
	var sealed []byte
	s.store.Update(func(st *State) (err error) {
		sealed, err = st.sealTPM([]byte("old"))
		c := st.client(100)
		c.VM.Firmware, c.VM.TPM, c.TPM = "uefi", proto.TPMVirtual, sealed
		return err
	})
	st := s.store.Get()
	c := st.client(100)
	if r := c.tpmVM("vm:disk0"); r == nil || r.ID != "" {
		t.Error(r)
	}
	if r := c.tpmVM("/dev/sda"); r == nil || r.ID != "" {
		t.Error(r)
	}
	if c.tpmVM("vm:v00000001/disk0") != nil || c.tpmVM("/dev/sdb") != nil {
		t.Error("a VM without a TPM")
	}
	j, err := s.planBackup(100, &backupRequest{Drive: "vm:disk0", Target: "storage:s00000001", File: "b.img", Method: image.DD, Command: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if b := j.data(nil).(proto.StartBackup).TPM; !bytes.Equal(b, sealed) {
		t.Errorf("%q", b)
	}
	restore := func() (*driveJob, error) {
		_, name, _ := s.vmDisk(st, c, "vm:disk0")
		return s.planRestore(100, &restoreRequest{From: "storage:s00000001", File: "b.img", Method: image.DD, Drive: "vm:disk0", DriveModel: name, Command: "x", TPM: true})
	}
	if _, err := restore(); err == nil || !strings.Contains(err.Error(), "no TPM in this backup") {
		t.Error(err)
	}
	image.Info{Method: image.DD, TPM: []byte("from another server, or damaged")}.Write(filepath.Join(dir, "b.img.json"))
	if _, err := restore(); err == nil || !strings.Contains(err.Error(), "another server") {
		t.Error(err)
	}
	image.Info{Method: image.DD, TPM: sealed}.Write(filepath.Join(dir, "b.img.json"))
	if j, err = restore(); err != nil {
		t.Fatal(err)
	}
	for state, want := range map[string]string{proto.JobFailed: "new", proto.JobPassed: "old"} {
		c := &Client{TPM: []byte("new"), TPMBack: j.tpm}
		c.restoreTPM(&JobRecord{JobStatus: proto.JobStatus{ID: "other", State: proto.JobPassed}})
		c.restoreTPM(&JobRecord{JobStatus: proto.JobStatus{ID: j.rec.ID, State: state}})
		if want == "old" {
			want = string(sealed)
		}
		if string(c.TPM) != want || c.TPMBack != nil {
			t.Errorf("%s: %q", state, c.TPM)
		}
	}
	// The web interface only learns that there is one.
	b := do(t, s.localOnly(s.api()), "GET", "/api/clients/100/backups?from=storage:s00000001", "").Body.String()
	if !strings.Contains(b, `"hasTpm":true`) || strings.Contains(b, `"tpm"`) {
		t.Error(b)
	}
}

func TestVLANNames(t *testing.T) {
	s, _ := testServer(t)
	api := s.localOnly(s.api())
	put := func(id, name string) string {
		return do(t, api, "PUT", "/api/vlans/"+id, `{"name":"`+name+`"}`).Body.String()
	}
	put("30", "Lab")
	put("20", " Office  net ")
	if l := s.store.Get().VLANs; len(l) != 2 || l[0] != (VLANName{20, "Office net"}) || s.store.Get().checkVLANs() != nil {
		t.Error(l)
	}
	for id, name := range map[string]string{"1": "a", "0": "a", "4095": "a", "40": "lab", "41": ""} {
		if b := put(id, name); !strings.Contains(b, "error") {
			t.Errorf("%s %q: %s", id, name, b)
		}
	}
	do(t, api, "DELETE", "/api/vlans/20", "")
	if l := s.store.Get().VLANs; len(l) != 1 {
		t.Error(l)
	}
}

// The task list says that somebody turned the TPM on, but not what is in it.
func TestTaskListHasNoTPMContents(t *testing.T) {
	before := &State{Clients: []*Client{{ID: 100, MoreVMs: []*ClientVM{{ID: "v1", Name: "Second"}}}}}
	now := &State{TPMKey: []byte("sealing key"), Clients: []*Client{{ID: 100, TPM: []byte("contents"), SecureNVRAM: []byte("variables"), TPMBack: &tpmBack{"j1", "", []byte("backup")},
		MoreVMs: []*ClientVM{{ID: "v1", Name: "Second", TPM: []byte("contents"), SecureNVRAM: []byte("variables")}}}}}
	now.Clients[0].VM.TPM = proto.TPMVirtual
	got := (&changes{st: before}).since(now, 100)
	if len(got) != 1 || got[0].To != proto.TPMVirtual {
		t.Errorf("%+v", got)
	}
	if got := (&changes{st: before}).since(now, 0); len(got) != 0 {
		t.Errorf("%+v", got)
	}
}
