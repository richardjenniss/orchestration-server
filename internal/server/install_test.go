package server

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBootEnv(t *testing.T) {
	e := bootEnv{"slot": "system-00000001", "old": "system-00000002", "try": ""}
	b, err := e.encode()
	if err != nil || len(b) != envSize || !strings.HasPrefix(string(b), envHead+"slot=system-00000001\nold=system-00000002\n#") {
		t.Fatalf("%q %v", b, err)
	}
	if got := parseEnv(b); got["slot"] != e["slot"] || got["old"] != e["old"] || len(got) != 2 {
		t.Errorf("%v", got)
	}
	for _, v := range []string{"a\nb", `a\b`, strings.Repeat("x", envSize)} {
		if _, err := (bootEnv{"slot": v}).encode(); err == nil {
			t.Errorf("%.9q was accepted", v)
		}
	}
	if v, ok := bootArg("quiet live-media-path=system-00000001 orch.try", "live-media-path"); v != "system-00000001" || !ok {
		t.Error(v)
	}
}

func TestAfterStart(t *testing.T) {
	const a, b, c = "system-0000000a", "system-0000000b", "system-0000000c"
	for _, x := range []struct {
		name    string
		env     bootEnv
		running string
		failed  string
	}{
		{"nothing happened", bootEnv{"slot": a, "old": b}, a, ""},
		{"waits for a restart", bootEnv{"slot": a, "old": b, "try": c}, a, ""},
		{"the new one runs", bootEnv{"slot": a, "old": b, "tried": c}, c, ""},
		{"the new one did not start", bootEnv{"slot": a, "old": b, "tried": c}, a, c},
		{"another one is to be tried", bootEnv{"slot": a, "tried": b, "try": c}, a, ""},
	} {
		next, failed := afterStart(x.env, x.running)
		if failed != x.failed || (next != nil) != (failed != "") || next != nil && (next["slot"] != a || next["old"] != b || next["tried"] != "") {
			t.Errorf("%s: %v %q", x.name, next, failed)
		}
	}
}

func TestSettingsGoBackWithTheVersion(t *testing.T) {
	dir := t.TempDir()
	now, before := filepath.Join(dir, "state.json"), filepath.Join(dir, saveBefore)
	put := func(s string) { os.WriteFile(now, []byte(s), 0o600) }
	want := func(file, s string) {
		t.Helper()
		if b, _ := os.ReadFile(file); string(b) != s {
			t.Errorf("%s has %q, not %q", file, b, s)
		}
	}
	settle := func(trying, back bool) {
		t.Helper()
		if err := settleSettings(dir, trying, back); err != nil {
			t.Error(err)
		}
	}
	settle(true, false) // without settings
	put("old")
	settle(true, false)
	put("new")
	settle(true, false) // the new version started twice
	want(before, "old")
	settle(false, true)
	want(now, "old")
	want(before, "")
	settle(false, true) // it did not get as far as to make a copy
	want(now, "old")
}

const installedDisk = `{"name":"nvme0n1","type":"disk","size":500000000000,"model":"SSD","serial":"N1","pttype":"gpt","mountpoints":[null],"children":[
  {"name":"nvme0n1p1","type":"part","size":1048576,"partn":1,"start":2048,"parttype":"21686148-6449-6e6f-744e-656564454649","mountpoints":[null]},
  {"name":"nvme0n1p2","type":"part","size":536870912,"partn":2,"start":4096,"fstype":"vfat","label":"ORCH-EFI","uuid":"AAAA-0002","mountpoints":[null]},
  {"name":"nvme0n1p3","type":"part","size":12884901888,"partn":3,"start":1052672,"fstype":"ext4","label":"ORCH-LOCAL","uuid":"3333-3333","mountpoints":[@M]},
  {"name":"nvme0n1p4","type":"part","size":4294967296,"partn":4,"start":26218496,"fstype":"ext4","label":"ORCH-SAVE","uuid":"4444-4444","mountpoints":[@S]},
  {"name":"nvme0n1p5","type":"part","size":100000000000,"partn":5,"start":34607104,"fstype":"ext4","label":"Server storage","uuid":"5555-5555","mountpoints":[null]}]}`

func withInstalled(t *testing.T, medium, save string, storages ...*Storage) []ServerDrive {
	t.Helper()
	disk := strings.NewReplacer("@M", medium, "@S", save).Replace(installedDisk)
	l, err := parseDrives([]byte(strings.Replace(lsblk, `"blockdevices":[`, `"blockdevices":[`+disk+",", 1)), "/srv/storage", storages)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestInstalledDrive(t *testing.T) {
	st := newState()
	l := withInstalled(t, `"/run/live/medium"`, `"/var/lib/orchestration"`)
	d := l[0]
	if !d.System || d.Blocked != "" || len(d.Parts) != 5 || !d.Parts[3].System || d.Parts[3].Usable || d.Parts[4].System || !d.Parts[4].Usable {
		t.Errorf("%+v", d)
	}
	req := formatRequest{What: formatPart, Device: d.Device, Model: d.Model, Serial: d.Serial, Size: d.Size, FSType: "ext4", Name: "x"}
	for _, p := range d.Parts {
		r := req
		r.Partition, r.FSUUID = p.Device, p.FSUUID
		if _, _, err := planFormat(&r, l, st); (err != nil) != p.System {
			t.Errorf("%s: %v", p.Device, err)
		}
	}
	req.What = formatDrive
	if _, _, err := planFormat(&req, l, st); err == nil {
		t.Error("the system drive could be erased")
	}
	if x := installTargets(l); x[0].Blocked == "" {
		t.Error("the server could be installed on the drive that it runs from")
	}
}

func TestPlanInstall(t *testing.T) {
	on := []*Storage{{ID: "s1", Kind: "usb", FSUUID: "AAAA-0001"}, {ID: "s2", Kind: "usb", FSUUID: "5555-5555"}}
	ssd := installRequest{Device: "nvme0n1", Model: "SSD", Serial: "N1", Size: 500000000000}
	keep, disk, small, boot, other := ssd, installRequest{Device: "sdb", Model: "Disk", Serial: "S1", Size: 1000204886016}, installRequest{Device: "sdc", Model: "Empty", Serial: "S2", Size: 4000000000}, installRequest{Device: "sda", Model: "Boot", Size: 8000000000}, ssd
	keep.Keep, other.Serial = true, "N2"
	repair := disk
	repair.Keep = true
	for _, x := range []struct {
		name     string
		req      installRequest
		storages []*Storage
		want     string // part of the refusal
	}{
		{"a drive with data", disk, nil, ""},
		{"a drive with a storage", disk, on, "a storage is on it"},
		{"an installed server", ssd, nil, ""},
		{"an installed server with a storage", ssd, on, "a storage is on this drive"},
		{"repair, with a storage", keep, on, ""},
		{"repair, but nothing is there", repair, nil, "no installed server"},
		{"too small", small, nil, "too small"},
		{"the boot drive", boot, nil, "runs from it"},
		{"another drive in its place", other, nil, "another one is in its place"},
	} {
		d, err := planInstall(&x.req, withInstalled(t, "null", "null", x.storages...))
		if x.want == "" && (err != nil || d.Device != x.req.Device) || x.want != "" && (err == nil || !strings.Contains(err.Error(), x.want)) {
			t.Errorf("%s: %v", x.name, err)
		}
	}
	lay := strings.Split(strings.TrimSpace(installLayout(20<<30, true)), "\n")
	if len(lay) != 5 || !strings.HasPrefix(lay[4], "size=7333888, ") || len(strings.Split(strings.TrimSpace(installLayout(20<<30, false)), "\n")) != 4 {
		t.Errorf("%q", lay)
	}
}

func TestOldEntries(t *testing.T) {
	got := oldEntries("BootCurrent: 0001\nTimeout: 0 seconds\nBootOrder: 0003,0001\nBoot0001* UEFI QEMU HARDDISK\tPciRoot(0x0)\nBoot0003* Orchestration Server\tHD(2,GPT,0)/\\EFI\\orchestration\\shimx64.efi\nBoot000A  Orchestration Server\tHD(2)\n")
	if strings.Join(got, " ") != "0003 000A" {
		t.Error(got)
	}
}

func TestReleases(t *testing.T) {
	const assets = `"assets":[{"name":"orchestration-server.iso","size":5,"browser_download_url":"u1"},{"name":"SHA256SUMS","browser_download_url":"u2"}]`
	r, err := parseRelease(strings.NewReader(`{"tag_name":"v1.10.0","body":"Notes",`+assets+`}`), "v1.9.3")
	if err != nil || !r.Newer || r.iso != "u1" || r.sums != "u2" || r.Size != 5 {
		t.Errorf("%+v %v", r, err)
	}
	if _, err := parseRelease(strings.NewReader(`{"tag_name":"v1.10.0","assets":[]}`), "v1.9.3"); err == nil {
		t.Error("a release without files was accepted")
	}
	if newer("v1.6.0", "v1.6.0") || newer("v1.6.0", "v1.6.0-3-g1a2b3c4") || newer("nightly", "v1.0.0") || !newer("v1.6.1", "v1.6.0-3-g1a2b3c4") {
		t.Error("versions are compared wrongly")
	}
	sum := strings.Repeat("ab", 32)
	if got := checksum(strings.NewReader("00  other.iso\n"+sum+" *orchestration-server.iso\n"), isoName); got != sum {
		t.Error(got)
	}
	if checksum(strings.NewReader("zz  orchestration-server.iso\n"), isoName) != "" {
		t.Error("a broken checksum was accepted")
	}
}

func TestFindSystem(t *testing.T) {
	dir := t.TempDir()
	if _, err := findSystem(dir); err == nil {
		t.Error("an empty disc was accepted")
	}
	sys := filepath.Join(dir, "live-12345678")
	os.MkdirAll(sys, 0o755)
	for _, f := range systemFiles {
		if got, err := findSystem(dir); err == nil {
			t.Errorf("%s without %s was accepted", got, f)
		}
		os.WriteFile(filepath.Join(sys, f), nil, 0o644)
	}
	if got, err := findSystem(dir); err != nil || got != sys {
		t.Error(got, err)
	}
}

func TestMoveAway(t *testing.T) {
	s, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.moveAway(func(st *State) { st.StartGUI = true })
	if err != nil || !strings.Contains(string(b), `"startGui":true`) || s.Get().StartGUI {
		t.Errorf("%s %v", b, err)
	}
	if s.Update(func(*State) error { return nil }) == nil {
		t.Error("settings were still saved in the old place")
	}
	s.stay()
	if err := s.Update(func(*State) error { return nil }); err != nil {
		t.Error(err)
	}
}

func TestServerScreen(t *testing.T) {
	s, _ := testServer(t)
	h := s.webHandler()
	do(t, s.localOnly(s.api()), "POST", "/api/password", `{"New":"correct horse"}`)
	ck := do(t, h, "POST", "/api/login", `{"password":"correct horse"}`).Result().Cookies()[0]
	req := func(method, path, from string) (int, string) {
		r := httptest.NewRequest(method, "https://srv"+path, strings.NewReader(`{}`))
		r.RemoteAddr = from
		r.AddCookie(ck)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	const far, near = "10.77.0.9:5000", "127.0.0.1:5000"
	if code, _ := req("POST", "/api/server/close-screen", far); code != 404 {
		t.Error("another computer could close the screen: ", code)
	}
	for from, want := range map[string]string{near: `"onServer":true`, far: `"onServer":false`} {
		if _, body := req("GET", "/api/session", from); !strings.Contains(body, want) {
			t.Error(from, body)
		}
	}
	for _, from := range []string{near, far} {
		if code, body := req("POST", "/api/install", from); code != 403 {
			t.Error("an installation could be started without the password: ", code, body)
		}
	}
	if code, body := req("PUT", "/api/server/update", near); code == 200 {
		t.Error(body)
	}

	if code, body := req("POST", "/api/session/view-only", near); code != 200 {
		t.Fatal(body)
	}
	for _, x := range []struct {
		method, path string
		code         int
	}{{"GET", "/api/state", 200}, {"GET", "/api/backup", 401}, {"GET", "/api/server/history", 401}, {"POST", "/api/server/poweroff", 401}, {"POST", "/api/screens/100", 401}, {"POST", "/api/logout", 200}, {"GET", "/api/state", 401}} {
		if code, _ := req(x.method, x.path, near); code != x.code {
			t.Errorf("view only: %s %s: %d", x.method, x.path, code)
		}
	}
}
