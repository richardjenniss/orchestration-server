package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func migrated(t *testing.T, client string) *Client {
	t.Helper()
	st, err := decodeState([]byte(`{"version":1,"clients":[` + client + `]}`))
	if err != nil {
		t.Fatal(err)
	}
	if st.Version != stateVersion {
		t.Error("the version stayed", st.Version)
	}
	return st.Clients[0]
}

// The main VM of a client becomes one of its VMs, with all that it had.
func TestMainVMMovesIntoList(t *testing.T) {
	const disk = `"disks":[{"id":"disk0","kind":"drive","path":"/dev/sda","bus":"sata"}]`
	c := migrated(t, `{"id":100,"vm":{"uuid":"AA-BB","cores":2,"memoryMb":2048,"autoStart":true,`+disk+`},"nvram":"ZmlybQ==","tpmData":"dHBt","vmName":"Desk",
		"moreVms":[{"id":"v00000001","name":"Two","config":{"cores":1,"autoStart":true}}],"orchestration":"qemu-hypervisor","next":{"choice":"qemu-hypervisor","id":"x"},
		"windows":{"token":"t","hostname":"PC","vm":"aa-bb"}}`)
	r := c.vm("")
	if len(c.VMs) != 2 || c.VMs[0] != r || r.Name != "Desk" || string(r.NVRAM) != "firm" || string(r.TPM) != "tpm" || r.Config.Cores != 2 || r.Config.Disks[0].Path != "/dev/sda" {
		t.Fatalf("%+v", r)
	}
	if !r.Local || !r.Config.AutoStart || c.vm("v00000001").Local || c.vm("v00000001").Config.AutoStart {
		t.Error("the VM on the monitor, or the one that starts, changed")
	}
	if c.Next.Choice != "vm:" || c.Windows != nil || r.Windows == nil || r.Windows.Hostname != "PC" {
		t.Errorf("%+v %+v", c.Next, r.Windows)
	}

	// Another VM was the one that the client booted, and a third was on its monitor.
	c = migrated(t, `{"id":100,"vm":{"autoStart":true,`+disk+`},"several":true,"monitorVm":"vm:v00000002","orchestration":"vm:v00000001",
		"moreVms":[{"id":"v00000001","name":"Two","config":{"autoStart":true}},{"id":"v00000002","name":"Three","config":{}}]}`)
	if c.Orchestration != OrchHypervisor || c.localVM() != c.vm("v00000002") || len(c.startsWith()) != 2 || c.vm("").Name != "VM" {
		t.Errorf("%+v", c)
	}

	// Windows of the PC itself stays there. A main VM that nobody used goes.
	c = migrated(t, `{"id":100,"vm":{"cores":2,"disks":[{"id":"cd0","cdrom":true}]},"orchestration":"drive:/dev/sda","windows":{"token":"t","hostname":"PC"}}`)
	if len(c.VMs) != 0 || c.Windows == nil {
		t.Errorf("%+v", c)
	}
	// The one that is used is on the monitor then.
	c = migrated(t, `{"id":100,"vm":{"cores":2},"orchestration":"vm:p00000001","moreVms":[{"id":"p00000001","name":"Class","profile":true,"config":{"autoStart":true}}]}`)
	if len(c.VMs) != 1 || !c.VMs[0].Local || !c.VMs[0].Config.AutoStart || c.Orchestration != OrchHypervisor {
		t.Errorf("%+v", c)
	}
	// Nobody wanted a VM on the monitor.
	c = migrated(t, `{"id":100,"vm":{`+disk+`},"orchestration":"qemu-hypervisor","console":{"noScreen":true}}`)
	if c.localVM() != nil || c.Console.NoScreen {
		t.Errorf("%+v", c)
	}
}

// A second reading, such as after a restart of the server, changes nothing.
func TestMigrationOnce(t *testing.T) {
	st, err := decodeState([]byte(`{"version":1,"clients":[{"id":100,"vm":{"disks":[{"id":"disk0","kind":"drive","path":"/dev/sda","bus":"sata"}]},"orchestration":"qemu-hypervisor"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(st)
	again, err := decodeState(a)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(again); string(a) != string(b) || strings.Contains(string(a), "moreVms") {
		t.Errorf("%s\n%s", a, b)
	}
}

func TestClientWithoutVMs(t *testing.T) {
	s, url, _, _ := schedServer(t)
	api := s.localOnly(s.api())
	s.store.Update(func(st *State) error { st.client(100).VMs = nil; return nil })
	pc := connectClient(t, s, url, false, false)
	if w := do(t, api, "GET", "/api/state", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"vms":[]`) {
		t.Errorf("%d %.300s", w.Code, w.Body)
	}
	for _, x := range [][3]string{{"POST", "action", `{"action":"start","vm":""}`}, {"POST", "action", `{"action":"shutdown","vm":""}`}, {"PUT", "vm-options", `{"vm":"","local":true}`}, {"POST", "boot", `{"choice":"vm:","once":true}`}} {
		if w := do(t, api, x[0], "/api/clients/100/"+x[1], x[2]); w.Code != 400 && w.Code != 409 && w.Code != 404 {
			t.Errorf("%v: %d %s", x, w.Code, w.Body)
		}
	}
	if x := s.store.Get().console(s.store.Get().client(100), nil); !x.NoScreen {
		t.Errorf("%+v", x)
	}
	pc.quit(s)
}

// Every VM can go, the first one too, and only one is displayed locally.
func TestVMOptions(t *testing.T) {
	s, _ := severalVMs(t, false)
	api := s.localOnly(s.api())
	set := func(body string) *Client {
		t.Helper()
		if w := do(t, api, "PUT", "/api/clients/100/vm-options", body); w.Code != 200 {
			t.Fatal(w.Body)
		}
		return s.store.Get().client(100)
	}
	if c := set(`{"vm":"v00000001","local":true}`); c.localVM().ID != "v00000001" || c.vm("").Local || !c.vm("").Config.AutoStart {
		t.Errorf("%+v", c)
	}
	if c := set(`{"vm":"v00000002","autoStart":true}`); len(c.startsWith()) != 1 || c.usualVM().ID != "v00000002" || c.localVM().ID != "v00000001" {
		t.Errorf("%+v", c)
	}
	if c := set(`{"vm":"v00000001","local":false}`); c.localVM() != nil {
		t.Error("still on the monitor")
	}
	s.store.Update(func(st *State) error { st.client(100).Several = true; return nil })
	if c := set(`{"vm":"","autoStart":true}`); len(c.startsWith()) != 2 {
		t.Error("one client runs several VMs, and only one starts")
	}
	set(`{"vm":"","local":true}`)
	if w := do(t, api, "DELETE", "/api/clients/100/vms/", ""); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if c := s.store.Get().client(100); len(c.VMs) != 2 || c.vm("") != nil || c.localVM() != nil {
		t.Errorf("%+v", c)
	}
}

// Each VM has an agent of its own, next to that of the PC.
func TestAgentPerVM(t *testing.T) {
	st := newState()
	reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), "")
	c := st.client(100)
	c.VMs = []*ClientVM{{Name: "One", Config: proto.VMConfig{UUID: "11111111-7d0e-4b52-9f3a-2f6f1f0c9a77"}}, {ID: "v00000001", Name: "Two", Config: proto.VMConfig{UUID: "22222222-7d0e-4b52-9f3a-2f6f1f0c9a77"}}}
	st.WinKey = "key"
	nobody := func(sysID, string) bool { return false }
	join := func(uuid, name, token string, live func(sysID, string) bool) (sysID, string) {
		t.Helper()
		mac := "52:54:00:00:00:09"
		if uuid == uuidA {
			mac = macA
		}
		id, created, err := enroll(st, &proto.WinHello{EnrollKey: "key", UUID: uuid, Hostname: name, MACs: []string{mac}}, token, "10.77.0.9", live)
		if err != nil || created {
			t.Fatal(id, created, err)
		}
		return id, (*st.client(id.Client).system(id.VM)).Token
	}
	pc, tokenPC := join(uuidA, "PC", "", nobody)
	one, token1 := join(c.VMs[0].Config.UUID, "ONE", "", nobody)
	two, token2 := join(c.VMs[1].Config.UUID, "TWO", "", nobody)
	if pc != pcOf(100) || one != (sysID{100, ""}) || two != (sysID{100, "v00000001"}) || tokenPC == token1 || token1 == token2 {
		t.Fatal(pc, one, two)
	}
	if c.Windows.Hostname != "PC" || c.VMs[0].Windows.Hostname != "ONE" || c.VMs[1].Windows.Hostname != "TWO" {
		t.Error("the systems got mixed up")
	}
	// A disk that was copied from VM One to Two brings its key along.
	if id, token := join(c.VMs[1].Config.UUID, "COPY", token1, func(id sysID, uuid string) bool { return id == one }); id != two || token == token1 {
		t.Error(id, "the copy has the key of the other system")
	}
	if c.VMs[0].Windows.Hostname != "ONE" {
		t.Error("the copy took the place of the other system")
	}
	// The system of the PC now starts in a VM from the PC's drive.
	if id, token := join(c.VMs[0].Config.UUID, "PC", tokenPC, nobody); id != one || token != tokenPC || c.VMs[0].Windows.Hostname != "PC" {
		t.Error(id, c.VMs[0].Windows)
	}
	for _, id := range []sysID{pc, one, two} {
		b, _ := json.Marshal(id)
		var back sysID
		if err := json.Unmarshal(b, &back); err != nil || back != id {
			t.Error(string(b), back, err)
		}
	}
}

// An installation as a VM takes a VM profile that the client does not have yet.
func TestDeployWithProfile(t *testing.T) {
	s := windowsServer(t)
	twoVMs(t, s)
	dropCopy(s)
	s.store.Update(func(st *State) error {
		st.client(100).showLocally(nil)
		st.Profiles = []*Profile{{ID: "p00000001", Name: "Class PC", Config: proto.VMConfig{Cores: 2, MemoryMB: 4096, Firmware: "uefi", NICs: []proto.VMNIC{{Adapter: nicBoot, Model: "virtio"}},
			Disks: []proto.VMDisk{{ID: "disk0", Kind: proto.DiskFile, Storage: "s00000001", File: "class-{client}.qcow2", Format: "qcow2", Bytes: 64 << 30, Bus: "sata"}}}}}
		return nil
	})
	post := func(vm string) (int, string) {
		w := do(t, s.localOnly(s.api()), "POST", "/api/clients/100/windows", `{"answer":"`+s.store.Get().Answers[0].ID+`","vm":`+vm+`}`)
		return w.Code, w.Body.String()
	}
	if code, _ := post(`{"id":"p00000001","disk":"disk9"}`); code == 200 || len(s.store.Get().client(100).VMs) != 2 {
		t.Error("a deployment that was refused added the VM", code)
	}
	if code, b := post(`{"id":"p00000001","disk":"disk0","local":true}`); code != 200 {
		t.Fatal(b)
	}
	c := s.store.Get().client(100)
	r := c.vm("p00000001")
	if r == nil || c.Deploy == nil || c.Deploy.VM == nil || c.Deploy.VM.ID != "p00000001" || r.Windows == nil || r.Windows.Token == "" || c.Windows != nil {
		t.Fatalf("%+v %+v", c.Deploy, r)
	}
	s.updateDeploy(100, c.Deploy.ID, func(c *Client, d *Deploy) error { d.stage(DeployInstalling); return nil })
	s.installReport(100, &proto.InstallStatus{ID: c.Deploy.ID, State: proto.InstallDone})
	c = s.store.Get().client(100)
	if c.localVM() == nil || c.localVM().ID != "p00000001" || c.usualVM().ID != "p00000001" || c.Orchestration != OrchHypervisor {
		t.Errorf("%+v", c)
	}
}

// While an installer runs, its temporary VM stands for the VM that gets the
// system, and the monitor shows it even where no VM is displayed locally.
func TestInstallerStandsForVM(t *testing.T) {
	s, _ := severalVMs(t, false)
	shows := func(stage string) (*Client, proto.Console) {
		s.store.Update(func(st *State) error {
			c := st.client(100)
			c.showLocally(nil)
			c.Deploy = &Deploy{Stage: stage, VM: &DeployVM{ID: "v00000001", Disk: "disk0"}}
			return nil
		})
		st := s.store.Get()
		return st.client(100), st.console(st.client(100), nil)
	}
	if c, x := shows(DeployInstalling); c.runsAs("v00000001") != proto.InstallVM || c.runsAs("") != "" || x.NoScreen {
		t.Errorf("%q %+v", c.runsAs("v00000001"), x)
	}
	if c, x := shows(DeployWaiting); c.runsAs("v00000001") != "v00000001" || !x.NoScreen {
		t.Errorf("%q %+v", c.runsAs("v00000001"), x)
	}
}

// A template from before belongs to the system that its client had then. A
// client can have several servers, and each is compared with its own template.
func TestServerTemplatesPerVM(t *testing.T) {
	st, err := decodeState([]byte(`{"version":1,"serverTemplates":[{"id":"t1","client":100},{"id":"t2","client":101},{"id":"t3"}],"clients":[
		{"id":100,"vm":{"uuid":"uuid-main","disks":[{"id":"disk0","kind":"drive","path":"/dev/sda","bus":"sata"}]},"orchestration":"qemu-hypervisor","windows":{"token":"x","os":"Windows Server 2025","vm":"uuid-main","jobs":[]}},
		{"id":101,"vm":{"disks":[]},"orchestration":"","windows":{"token":"y","os":"Windows Server 2025","jobs":[]}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if a, b := st.ServerTemplates[0].system(), st.ServerTemplates[1].system(); a != (sysID{100, ""}) || b != pcOf(101) || st.ServerTemplates[2].Client != 0 {
		t.Error(a, b)
	}
	c := st.client(100)
	c.VMs = append(c.VMs, &ClientVM{ID: "v00000002", Name: "Two", Windows: &WinPC{OS: "Windows Server 2025", From: &TemplateUse{ID: "t2"}}})
	got := map[string]string{}
	for _, i := range st.compareItems() {
		got[sysID{i.Client, i.VM}.String()] += i.Drive
	}
	if len(got) != 3 || got["100:"] != "t1" || got["101"] != "t2" || got["100:v00000002"] != "t2" {
		t.Error(got)
	}
}
