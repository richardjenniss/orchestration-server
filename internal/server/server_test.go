package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

const (
	uuidA = "4c4c4544-0042-3510-8052-b4c04f4d5232"
	macA  = "aa:bb:cc:00:00:01"
	macA2 = "aa:bb:cc:00:00:02"
	macB  = "aa:bb:cc:00:00:09"
)

func hello(uuid, mode string, macs ...string) *proto.Hello {
	h := &proto.Hello{UUID: uuid, MAC: macs[0], Mode: mode, Version: Version, Inventory: proto.Inventory{Threads: 8, MemoryBytes: 16 << 30,
		Disks: []proto.Disk{{Name: "sda", Path: "/dev/disk/by-id/ata-X", SizeBytes: 1 << 40}, {Name: "sdb", Path: "/dev/disk/by-id/usb-Y", BootDrive: true}}}}
	for _, m := range macs {
		h.Inventory.NICs = append(h.Inventory.NICs, proto.NIC{Name: "eth", MAC: m})
	}
	return h
}

func newState() *State {
	return &State{Version: stateVersion, Settings: defaultSettings(), NextID: 100}
}

// reg registers a PC. A new one gets a VM without an ID, which most tests use.
func reg(t *testing.T, s *State, h *proto.Hello, token string) registration {
	t.Helper()
	r, err := register(s, h, token, "10.77.0.100", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if r.created {
		s.client(r.id).first()
	}
	return r
}

func TestRegisterAndBootFiles(t *testing.T) {
	s := newState()
	r := reg(t, s, hello(strings.ToUpper(uuidA), proto.ModeInventory, macA, macA2), "")
	if !r.created || r.id != 100 {
		t.Fatalf("%+v", r)
	}
	if again := reg(t, s, hello(uuidA, proto.ModeInventory, macA2), ""); again.created || again.id != 100 {
		t.Fatalf("same machine registered twice: %+v", again)
	}
	c := s.client(100)
	f := bootFiles(s, "ff")
	body := f["clients/uuid-"+uuidA+".ipxe"]
	if !strings.Contains(f["new-client.ipxe"], "orch.mode=hypervisor") || strings.Contains(f["new-client.ipxe"], "orch.token") {
		t.Errorf("a new client should start the hypervisor without a key:\n%s", f["new-client.ipxe"])
	}
	c.Orchestration = OrchNone
	if b := bootFiles(s, "ff")["clients/uuid-"+uuidA+".ipxe"]; !strings.Contains(b, "orch.mode=inventory") {
		t.Errorf("a client without an orchestration should wait:\n%s", b)
	}
	for _, w := range []string{"orch.mode=hypervisor", "orch.token=" + c.Token, "orch.fp=ff", "http://10.77.0.1/boot/vmlinuz"} {
		if !strings.Contains(body, w) {
			t.Errorf("boot file lacks %q:\n%s", w, body)
		}
	}
	if len(c.first().Config.Disks) != 1 || !c.first().Config.Disks[0].Empty() {
		t.Error("a new VM must not get local drives by itself")
	}
}

func TestOldMachinesUseMAC(t *testing.T) {
	for _, u := range []string{"", "03000200-0400-0500-0006-000700080009"} {
		s := newState()
		reg(t, s, hello(u, proto.ModeInventory, macA), "")
		if r := reg(t, s, hello(u, proto.ModeInventory, macB), ""); !r.created {
			t.Errorf("uuid %q: two machines were taken for one", u)
		}
		f := bootFiles(s, "")
		if f["clients/mac-aa-bb-cc-00-00-01.ipxe"] == "" || f["clients/mac-aa-bb-cc-00-00-09.ipxe"] == "" {
			t.Errorf("uuid %q: no boot files by MAC: %v", u, f)
		}
	}
}

func TestSharedUUIDFallsBackToMAC(t *testing.T) {
	s := newState()
	reg(t, s, hello(uuidA, proto.ModeInventory, macA), "")
	s.client(100).Orchestration = OrchHypervisor
	tok := s.client(100).Token
	// The twin loaded the first machine's boot file, key included.
	r := reg(t, s, hello(uuidA, proto.ModeHypervisor, macB), tok)
	if !r.created || !r.mustBoot {
		t.Fatalf("%+v", r)
	}
	if s.client(101).Token == tok {
		t.Error("the twin kept the first machine's key")
	}
	for n := range bootFiles(s, "") {
		if strings.Contains(n, "uuid-") {
			t.Errorf("shared UUID still names %s", n)
		}
	}
}

func TestHypervisorNeedsToken(t *testing.T) {
	s := newState()
	reg(t, s, hello(uuidA, proto.ModeInventory, macA), "")
	if _, err := register(s, hello(uuidA, proto.ModeHypervisor, macA), "wrong", "", time.Now()); err == nil {
		t.Error("wrong key accepted")
	}
	reg(t, s, hello(uuidA, proto.ModeHypervisor, macA), s.client(100).Token)
}

func TestSyncBootFilesRemovesStale(t *testing.T) {
	d := t.TempDir()
	if err := syncBootFiles(d, map[string]string{"boot.ipxe": "x", "clients/a.ipxe": "1", "clients/b.ipxe": "2"}); err != nil {
		t.Fatal(err)
	}
	if err := syncBootFiles(d, map[string]string{"boot.ipxe": "x", "clients/b.ipxe": "3"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(d + "/clients/a.ipxe"); !os.IsNotExist(err) {
		t.Error("stale boot file left behind")
	}
	if b, _ := os.ReadFile(d + "/clients/b.ipxe"); string(b) != "3" {
		t.Errorf("got %q", b)
	}
}

func TestValidateVM(t *testing.T) {
	s := newState()
	reg(t, s, hello(uuidA, proto.ModeInventory, macA, macA2), "")
	s.Storages = []*Storage{{ID: "s1", Name: "one", Kind: "nfs"}}
	c := s.client(100)
	try := func(f func(*proto.VMConfig)) error {
		b, _ := json.Marshal(c.first().Config)
		var v proto.VMConfig
		json.Unmarshal(b, &v)
		f(&v)
		return validateVM(s, c, &c.first().Config, &v)
	}
	if err := try(func(*proto.VMConfig) {}); err != nil {
		t.Errorf("defaults rejected: %v", err)
	}
	good := map[string]func(*proto.VMConfig){
		"disk": func(v *proto.VMConfig) {
			v.Disks = []proto.VMDisk{{Kind: proto.DiskDrive, Path: "/dev/disk/by-id/ata-X", Bus: "sata"}}
		},
		"second nic": func(v *proto.VMConfig) { v.NICs = append(v.NICs, proto.VMNIC{Adapter: macA2, Model: "virtio"}) },
	}
	bad := map[string]func(*proto.VMConfig){
		"unknown disk": func(v *proto.VMConfig) {
			v.Disks = []proto.VMDisk{{Kind: proto.DiskDrive, Path: "/dev/sdz", Bus: "sata"}}
		},
		"ipxe drive": func(v *proto.VMConfig) {
			v.Disks = []proto.VMDisk{{Kind: proto.DiskDrive, Path: "/dev/disk/by-id/usb-Y", Bus: "sata"}}
		},
		"traversal": func(v *proto.VMConfig) {
			v.Disks = []proto.VMDisk{{CDROM: true, Kind: proto.DiskFile, Storage: "s1", File: "../../etc/shadow"}}
		},
		"memory":        func(v *proto.VMConfig) { v.MemoryMB = 16384 },
		"cores":         func(v *proto.VMConfig) { v.Cores = 9 },
		"foreign nic":   func(v *proto.VMConfig) { v.NICs[0].Adapter = macB },
		"mac injection": func(v *proto.VMConfig) { v.NICs[0].MAC = "52:54:00:00:00:01,x=y" },
	}
	for n, f := range good {
		if err := try(f); err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
	for n, f := range bad {
		if try(f) == nil {
			t.Errorf("%s was accepted", n)
		}
	}
}

func TestValidateSettings(t *testing.T) {
	d := defaultSettings()
	if err := d.validate(); err != nil {
		t.Fatal(err)
	}
	for n, f := range map[string]func(*Settings){
		"range outside":        func(s *Settings) { s.DHCPEnd = "10.78.0.5" },
		"range reversed":       func(s *Settings) { s.DHCPStart, s.DHCPEnd = s.DHCPEnd, s.DHCPStart },
		"own address in range": func(s *Settings) { s.Address = "10.77.0.120/24" },
		"network address":      func(s *Settings) { s.Address = "10.77.0.0/24" },
		"router elsewhere":     func(s *Settings) { s.Router = "192.168.1.1" },
		"router in range":      func(s *Settings) { s.Router = "10.77.0.150" },
		"domain injection":     func(s *Settings) { s.Domain = `x"; include "/etc/shadow` },
		"dns injection":        func(s *Settings) { s.UpstreamDNS = []string{"1.1.1.1; }; //"} },
		"overlapping uplink": func(s *Settings) {
			s.Uplink = Uplink{Interface: macB, Mode: "static", Address: "10.77.0.9/16"}
		},
	} {
		s := defaultSettings()
		f(&s)
		if s.validate() == nil {
			t.Errorf("%s was accepted", n)
		}
	}
}

func TestServiceConfig(t *testing.T) {
	s := newState()
	reg(t, s, hello(uuidA, proto.ModeInventory, macA), "")
	c := s.client(100)
	b, err := keaConfig(s, "eth0")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "routers") {
		t.Error("clients get a gateway although no router is set")
	}
	o, _, fwd, rev, _ := bindFiles(s)
	if !strings.Contains(o, "recursion no") || !strings.Contains(fwd, "client-100 IN A 10.77.0.100") || !strings.Contains(rev, "100 IN PTR client-100.orch.lan.") {
		t.Errorf("%s\n%s\n%s", o, fwd, rev)
	}
	s.Settings.Router = "10.77.0.254"
	c.DNS = proto.DNS{Search: "lab.example", Servers: []string{"9.9.9.9"}}
	b, _ = keaConfig(s, "eth0")
	for _, w := range []string{`"routers"`, "10.77.0.254", "9.9.9.9", c.first().Config.NICs[0].MAC, macA} {
		if !strings.Contains(string(b), w) {
			t.Errorf("DHCP configuration lacks %s", w)
		}
	}
	if o, _, _, _, _ := bindFiles(s); !strings.Contains(o, "forwarders { 10.77.0.254; }") {
		t.Error(o)
	}
}

func TestParseUSBSkipsOwnDrive(t *testing.T) {
	l, err := parseUSB([]byte(`{"blockdevices":[
	 {"name":"sda","type":"disk","size":8,"tran":"usb","children":[{"name":"sda3","type":"part","fstype":"ext4","label":"ORCH-SYS","uuid":"a-1111"},{"name":"sda4","type":"part","fstype":"ext4","label":"ORCH-DATA","uuid":"b-1111"}]},
	 {"name":"sdb","type":"disk","size":9,"model":"Stick ","tran":"usb","children":[{"name":"sdb1","type":"part","size":9,"fstype":"exfat","label":"ISOS","uuid":"1234-ABCD"}]}]}`))
	if err != nil || len(l) != 1 || l[0].FSUUID != "1234-ABCD" || !l[0].USB || l[0].Model != "Stick" {
		t.Errorf("%+v %v", l, err)
	}
}

// ---- HTTP ----

func testServer(t *testing.T) (*Server, *httptest.Server) {
	d := t.TempDir()
	s, err := New(Config{DataDir: d + "/data", TFTPDir: d + "/tftp", StorageDir: d + "/storage", BootDir: d, Root: d + "/root", Dev: true, HTTPSAddr: ":443"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.webHandler())
	t.Cleanup(ts.Close)
	return s, ts
}

func do(t *testing.T, h http.Handler, method, path, body string, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, "https://srv"+path, strings.NewReader(body))
	for i := 0; i < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestLoginAndAccess(t *testing.T) {
	s, _ := testServer(t)
	h, local := s.webHandler(), s.localOnly(s.api())
	for _, p := range []string{"/api/state", "/api/backup", "/api/clients/100/console", "/api/usb-drives"} {
		if w := do(t, h, "GET", p, ""); w.Code != 401 {
			t.Errorf("%s without sign-in: %d", p, w.Code)
		}
	}
	if w := do(t, h, "POST", "/api/login", `{"password":""}`); w.Code != 403 {
		t.Errorf("sign-in before setup: %d", w.Code)
	}
	if w := do(t, local, "POST", "/api/password", `{"New":"short"}`); w.Code != 400 {
		t.Errorf("short password: %d", w.Code)
	}
	if w := do(t, local, "POST", "/api/password", `{"New":"correct horse"}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if w := do(t, h, "POST", "/api/login", `{"password":"wrong"}`); w.Code != 403 {
		t.Errorf("wrong password: %d", w.Code)
	}
	w := do(t, h, "POST", "/api/login", `{"password":"correct horse"}`)
	if w.Code != 200 {
		t.Fatal(w.Body)
	}
	ck := w.Result().Cookies()[0]
	cookie := ck.Name + "=" + ck.Value
	if !ck.HttpOnly || !ck.Secure || ck.SameSite != http.SameSiteStrictMode {
		t.Error("the session cookie is not protected")
	}
	if w := do(t, h, "GET", "/api/state", "", "Cookie", cookie); w.Code != 200 || strings.Contains(w.Body.String(), "adminHash") {
		t.Errorf("state: %d", w.Code)
	}
	if w := do(t, h, "POST", "/api/server/poweroff", "", "Cookie", cookie, "Origin", "https://evil.example"); w.Code != 403 {
		t.Errorf("cross-site write: %d", w.Code)
	}
	for range 5 {
		do(t, h, "POST", "/api/login", `{"password":"wrong"}`)
	}
	if w := do(t, h, "POST", "/api/login", `{"password":"correct horse"}`); w.Code != 429 {
		t.Errorf("guessing is not slowed down: %d", w.Code)
	}
}

func TestStoragePasswordStaysOnServer(t *testing.T) {
	s, _ := testServer(t)
	local := s.localOnly(s.api())
	w := do(t, local, "POST", "/api/storages", `{"name":"NAS","kind":"cifs","server":"nas","share":"\\iso\\linux","user":"u","password":"s3cret-pw"}`)
	if w.Code != 200 {
		t.Fatal(w.Body)
	}
	st := s.store.Get().Storages[0]
	if st.Share != "iso/linux" {
		t.Errorf("share %q", st.Share)
	}
	if v := do(t, local, "GET", "/api/state", ""); strings.Contains(v.Body.String(), "s3cret-pw") {
		t.Error("the state shows a share password")
	}
	do(t, local, "PUT", "/api/storages/"+st.ID, `{"name":"NAS2","kind":"cifs","server":"nas","share":"iso","user":"u"}`)
	if x := s.store.Get().Storages[0]; x.Password != "s3cret-pw" || x.Name != "NAS2" {
		t.Errorf("%+v", x)
	}
	// Pointing the entry at another server must not send it the old password.
	do(t, local, "PUT", "/api/storages/"+st.ID, `{"name":"NAS2","kind":"cifs","server":"other","share":"iso","user":"u"}`)
	if x := s.store.Get().Storages[0]; x.Password != "" {
		t.Error("the password followed to another server")
	}
}

func TestBackupRestore(t *testing.T) {
	a, _ := testServer(t)
	b, _ := testServer(t)
	la, lb := a.localOnly(a.api()), b.localOnly(b.api())
	if err := a.store.Update(func(st *State) error { reg(t, st, hello(uuidA, proto.ModeInventory, macA), ""); return nil }); err != nil {
		t.Fatal(err)
	}
	do(t, la, "POST", "/api/password", `{"New":"password-a"}`)
	do(t, lb, "POST", "/api/password", `{"New":"password-b"}`)
	hash := b.store.Get().AdminHash
	backup := do(t, la, "GET", "/api/backup", "").Body.String()
	if w := do(t, lb, "POST", "/api/restore", backup); w.Code != 200 {
		t.Fatal(w.Body)
	}
	st := b.store.Get()
	if st.client(100) == nil || st.AdminHash != hash || b.fingerprint() != a.fingerprint() {
		t.Error("restore is incomplete, or it replaced the password")
	}
	for _, bad := range []string{"", "{}", `{"version":1}`, `{"version":99}`, strings.Replace(backup, `"client-100"`, `"x\nkernel evil"`, 1)} {
		if w := do(t, lb, "POST", "/api/restore", bad); w.Code != 400 {
			t.Errorf("bad backup accepted: %.40q", bad)
		}
	}
	if b.store.Get().client(100) == nil {
		t.Error("a refused backup changed the state")
	}
}

func TestISORelay(t *testing.T) {
	s, _ := testServer(t)
	dir := filepath.Join(s.cfg.StorageDir, "s1")
	os.MkdirAll(dir+"/sub", 0o755)
	os.WriteFile(dir+"/sub/a b,c#.ISO", []byte("0123456789"), 0o644)
	os.WriteFile(filepath.Join(s.cfg.StorageDir, "secret"), []byte("x"), 0o644)
	os.Symlink("../secret", dir+"/link.iso")
	l, err := listISOs(dir)
	if err != nil || len(l) != 1 || l[0].Path != "sub/a b,c#.ISO" {
		t.Fatalf("%+v %v", l, err)
	}
	s.store.Update(func(st *State) error {
		st.Storages = []*Storage{{ID: "s1", Name: "x", Kind: "nfs", Relay: true}}
		return nil
	})
	s.storage.live["s1"] = &StorageLive{Online: true, ViaServer: true}
	src, err := s.storage.isoSource(s.store.Get(), &proto.ISORef{Storage: "s1", Path: l[0].Path})
	if err != nil {
		t.Fatal(err)
	}
	h := s.plainHandler()
	path := strings.TrimPrefix(src.URL, "http://10.77.0.1")
	w := do(t, h, "GET", path, "", "Range", "bytes=2-4")
	if b, _ := io.ReadAll(w.Body); w.Code != 206 || string(b) != "234" {
		t.Errorf("%d %q", w.Code, b)
	}
	tok := isoToken(s.store.Get().Secret, "s1", "link.iso")
	for _, p := range []string{"/iso/0000/s1/sub/a", "/iso/" + tok + "/s1/link.iso", "/boot/../data/state.json", "/iso/" + tok + "/s1/../secret"} {
		if w := do(t, h, "GET", p, ""); w.Code == 200 || w.Code == 206 {
			t.Errorf("%s was served", p)
		}
	}
}
