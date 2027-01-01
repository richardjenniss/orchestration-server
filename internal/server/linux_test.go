package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

const linuxISO = "linux/debian-13.8.0-amd64-cis-l1-server-backports-kernel.iso"

// linuxServer has client 100 and an ISO whose content is a small directory.
func linuxServer(t *testing.T) *Server {
	s, dir := fileServer(t)
	disc := t.TempDir()
	for f, text := range map[string]string{".disk/info": "Debian 13 CIS", "install.amd/vmlinuz": "kernel", "install.amd/initrd.gz": "initrd", "preseed.cfg": "d-i a/b string c\n", "cis/early.sh": "", "cis/ask.sh": "", "cis/harden.sh": "", "cis/late.sh": "", "pool/a.deb": "a"} {
		os.MkdirAll(filepath.Dir(filepath.Join(disc, f)), 0o755)
		os.WriteFile(filepath.Join(disc, f), []byte(text), 0o644)
	}
	s.mountISO = func(_, to string) error {
		os.Remove(to)
		return os.Symlink(disc, to)
	}
	s.cfg.LinuxAgent, s.cfg.WinAgent = filepath.Join(dir, "l"), filepath.Join(dir, "w")
	os.WriteFile(s.cfg.LinuxAgent, []byte("linux agent"), 0o644)
	os.WriteFile(s.cfg.WinAgent, []byte("windows agent"), 0o644)
	s.storage.live["s00000001"] = &StorageLive{Online: true, ISOs: []ISOFile{{Path: linuxISO}}}
	h := hello(uuidA, proto.ModeHypervisor, macA)
	h.Inventory.MemoryBytes = 8 << 30
	h.Inventory.Disks = []proto.Disk{{Name: "sda", Path: "/dev/sda", SizeBytes: 1 << 40, Serial: "S1"}, {Name: "sdb", Path: "/dev/sdb", SizeBytes: 1 << 40, BootDrive: true},
		{Name: "sdc", Path: "/dev/sdc", SizeBytes: 1 << 40, Transport: "usb"}, {Name: "sdd", Path: "/dev/sdd", SizeBytes: 1 << 30}}
	if err := s.store.Update(func(st *State) error { reg(t, st, h, ""); return nil }); err != nil {
		t.Fatal(err)
	}
	return s
}

func linuxBody(change map[string]any) string {
	m := map[string]any{"system": "debian-cis", "iso": proto.ISORef{Storage: "s00000001", Path: linuxISO}, "disk": "/dev/sda", "bytes": uint64(1 << 40), "hostname": "deb", "user": "sysadm",
		"password": "Correct-Horse-77", "grubPassword": "Boot-Loader-77x", "agent": true}
	for k, v := range change {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func TestLinuxInstall(t *testing.T) {
	s := linuxServer(t)
	api, plain, web := s.localOnly(s.api()), s.plainHandler(), s.webHandler()
	const url = "/api/clients/100/linux"
	for _, bad := range []map[string]any{{"system": "x"}, {"disk": ""}, {"disk": "/dev/sdb"}, {"disk": "/dev/sdc"}, {"disk": "/dev/sdd", "bytes": 1 << 30}, {"bytes": 5}, {"user": "admin"}, {"password": "short"},
		{"grubPassword": "short"}, {"hostname": "a b"}, {"iso": proto.ISORef{Storage: "s00000001", Path: "../x.iso"}}} {
		if w := do(t, api, "POST", url, linuxBody(bad)); w.Code != 409 {
			t.Errorf("%v: %d %s", bad, w.Code, w.Body)
		}
	}
	if w := do(t, web, "POST", url, linuxBody(nil)); w.Code != 401 {
		t.Error("possible without sign-in")
	}
	if w := do(t, api, "POST", url, linuxBody(nil)); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if w := do(t, api, "POST", url, linuxBody(nil)); w.Code == 200 {
		t.Error("a second installation was accepted")
	}
	c := s.store.Get().client(100)
	d, token := c.Deploy, c.Deploy.Token
	if !strings.HasPrefix(d.Linux.PasswordHash, "$6$") || !c.Windows.Linux {
		t.Errorf("%+v %+v", d.Linux, c.Windows)
	}
	if b := do(t, api, "GET", "/api/state", "").Body.String(); strings.Contains(b, "$6$") || strings.Contains(b, "Boot-Loader") || strings.Contains(b, token) {
		t.Error("the state shows secrets")
	}
	if f := bootFile(s); !strings.Contains(f, "/linux/"+token+"/boot ||") || !strings.Contains(f, "/boot/vmlinuz") {
		t.Error(f)
	}
	get := func(f string) *httptest.ResponseRecorder { return do(t, plain, "GET", "/linux/"+token+"/"+f, "") }
	if get("answers.cpio").Code != 404 {
		t.Error("the answers can be read before the installer starts")
	}
	if w := get("boot"); w.Code != 200 || !strings.Contains(w.Body.String(), token+"/answers.cpio") {
		t.Fatal(w.Code, w.Body)
	}
	for f, want := range map[string]string{"vmlinuz": "kernel", "initrd.gz": "initrd", "disc.cpio": "cdrom/pool/a.deb", "answers.cpio": "linux agent"} {
		if w := get(f); w.Code != 200 || !strings.Contains(w.Body.String(), want) {
			t.Error(f, w.Code)
		}
	}
	if get("nothing").Code != 404 || do(t, plain, "GET", "/linux/"+strings.Repeat("0", 32)+"/answers.cpio", "").Code != 404 {
		t.Error("unknown files are served")
	}
	report := func(r proto.LinuxReport, key string) int {
		b, _ := json.Marshal(r)
		return do(t, web, "POST", "/linux/report", string(b), "Authorization", "Bearer "+key).Code
	}
	if report(proto.LinuxReport{State: proto.InstallDone}, "x") != 403 {
		t.Error("a report with a wrong key was accepted")
	}
	report(proto.LinuxReport{State: proto.InstallRunning, Step: "Installing packages", Percent: 50}, token)
	if b := do(t, api, "GET", "/api/state", "").Body.String(); !strings.Contains(b, `"step":"Installing packages","percent":50`) {
		t.Error("no progress")
	}
	report(proto.LinuxReport{State: proto.InstallDone, Disk: &proto.Disk{Table: "gpt", TableID: "ABCDEF12-0000-0000-0000-000000000001", BIOSBoot: true}}, token)
	c = s.store.Get().client(100)
	if c.Deploy.Stage != DeployStarting || c.Orchestration != "drive:/dev/sda" || c.Deploy.Linux.PasswordHash != "" || c.Deploy.Linux.GrubPassword != "" || c.disk("/dev/sda").TableID != "abcdef12-0000-0000-0000-000000000001" {
		t.Errorf("%+v %+v", c.Deploy, c.Deploy.Linux)
	}
	if get("answers.cpio").Code != 404 {
		t.Error("the answers can still be read")
	}
}

func TestLinuxInstallerFails(t *testing.T) {
	s := linuxServer(t)
	api, plain := s.localOnly(s.api()), s.plainHandler()
	start := func() string {
		t.Helper()
		if w := do(t, api, "POST", "/api/clients/100/linux", linuxBody(nil)); w.Code != 200 {
			t.Fatal(w.Body)
		}
		return s.store.Get().client(100).Deploy.Token
	}
	stage := func() string { return s.store.Get().client(100).Deploy.Stage }
	// Canceled while it waits, and only then.
	start()
	if w := do(t, api, "DELETE", "/api/clients/100/linux", ""); w.Code != 200 || stage() != DeployFailed {
		t.Error(w.Body, stage())
	}
	// The client starts again in the middle: nothing may be erased by itself.
	token := start()
	do(t, plain, "GET", "/linux/"+token+"/boot", "")
	if w := do(t, api, "DELETE", "/api/clients/100/linux", ""); w.Code == 200 {
		t.Error("a running installation was canceled")
	}
	if w := do(t, plain, "GET", "/linux/"+token+"/boot", ""); w.Code != 409 || stage() != DeployFailed {
		t.Error("the installer started twice")
	}
	if l := s.store.Get().client(100).Deploy.Linux; l.PasswordHash != "" {
		t.Error("the password was kept")
	}
	// The ISO went away after the request.
	token = start()
	s.mountISO = func(string, string) error { return errors.New("gone") }
	if w := do(t, plain, "GET", "/linux/"+token+"/boot", ""); w.Code != 409 || stage() != DeployFailed {
		t.Error(w.Code, stage())
	}
	if f := bootFile(s); strings.Contains(f, "/linux/") {
		t.Error("the client still gets the installer")
	}
}

func TestLinuxAgentKeepsToItsJobs(t *testing.T) {
	s, hs := linuxServer(t), (*httptest.Server)(nil)
	hs = httptest.NewServer(s.webHandler())
	defer hs.Close()
	api := s.localOnly(s.api())
	do(t, api, "POST", "/api/clients/100/linux", linuxBody(nil))
	c := s.store.Get().client(100)
	do(t, s.plainHandler(), "GET", "/linux/"+c.Deploy.Token+"/boot", "")
	if err := s.linuxDone(100, c.Deploy, nil); err != nil {
		t.Fatal(err)
	}
	pc := connectPC(t, s, hs.URL, c.Windows.Token, proto.WinHello{Hostname: "deb", OS: "Debian", UUID: uuidA, MACs: []string{macA}, Linux: true})
	pc.status(proto.WinStatus{})
	until(t, "not ready", func() bool { return s.store.Get().client(100).Deploy.Stage == DeployReady })
	job := func(extra string) int {
		return do(t, api, "POST", "/api/windows/jobs", `{"clients":[100],"kind":"command","script":"id"`+extra+`}`).Code
	}
	if job("") != 409 && job("") != 400 {
		t.Error("PowerShell was sent to Linux")
	}
	if job(`,"linux":true`) != 200 {
		t.Error("no command for Linux")
	}
	if w := do(t, s.webHandler(), "GET", "/winagent/program?system=linux", "", "Authorization", "Bearer "+c.Windows.Token); w.Body.String() != "linux agent" {
		t.Error("wrong program:", w.Body)
	}
	var j proto.WinJob
	pc.command(&j)
	if j.Script != "id" {
		t.Errorf("%+v", j)
	}
}

func TestLinuxDownload(t *testing.T) {
	s, dir := fileServer(t)
	iso, sum := strings.Repeat("iso", 100000), ""
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(linuxISO)
		switch {
		case strings.HasSuffix(r.URL.Path, "/releases/latest"):
			json.NewEncoder(w).Encode(map[string]any{"tag_name": "v1", "assets": []githubAsset{{"debian-13.8.0-amd64-cis-l2-server-backports-kernel.iso", 1, "x"},
				{name, int64(len(iso)), "http://" + r.Host + "/iso"}, {name + ".sha256", 90, "http://" + r.Host + "/sum"}}})
		case r.URL.Path == "/iso":
			w.Write([]byte(iso))
		case r.URL.Path == "/sum":
			w.Write([]byte(sum + "  " + name + "\n"))
		}
	}))
	defer gh.Close()
	defer func(a string) { githubAPI = a }(githubAPI)
	githubAPI = gh.URL
	api := s.localOnly(s.api())
	run := func() *linuxDownload {
		t.Helper()
		if w := do(t, api, "POST", "/api/linux/debian-cis/download", `{"storage":"s00000001"}`); w.Code != 200 {
			t.Fatal(w.Body)
		}
		until(t, "still running", func() bool { return s.linuxGet.view().State != "running" })
		return s.linuxGet.view()
	}
	file := filepath.Join(dir, linuxISO)
	sum = strings.Repeat("0", 64)
	if d := run(); d.State != "failed" || !strings.Contains(d.Error, "checksum") {
		t.Errorf("%+v", d)
	}
	if _, err := os.Stat(file); err == nil {
		t.Error("a damaged ISO was kept")
	}
	h := sha256.Sum256([]byte(iso))
	sum = hex.EncodeToString(h[:])
	for range 2 { // the second replaces the first
		if d := run(); d.State != "done" || d.Done != int64(len(iso)) {
			t.Errorf("%+v", d)
		}
	}
	if b, _ := os.ReadFile(file); string(b) != iso {
		t.Error("the ISO is wrong")
	}
	if w := do(t, api, "POST", "/api/linux/debian-cis/download", `{"storage":"s00000009"}`); w.Code == 200 {
		t.Error("an unknown storage was accepted")
	}
}
