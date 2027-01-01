package server

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/unattend"
)

func put(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for n, b := range files {
		p := filepath.Join(dir, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(b), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func infFile(class, name, arch, hw string) string {
	return "[Version]\nClass=" + class + "\nProvider=\"Maker\"\n[Manufacturer]\n\"M\" = D," + arch + "\n[D." + arch + "]\n\"" + name + "\" = i," + hw + "\n"
}

func names(t *testing.T, b []byte) string {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	var l []string
	for _, f := range z.File {
		r, _ := f.Open()
		x, _ := io.ReadAll(r)
		l = append(l, f.Name+"="+string(x[:min(3, len(x))]))
	}
	slices.Sort(l)
	return strings.Join(l, " ")
}

// driverServer has a VirtIO ISO and one from a PC maker.
func driverServer(t *testing.T) *Server {
	s := windowsServer(t)
	s.store.Update(func(st *State) error { st.Answers[0].Options.VirtIO = true; return nil })
	virtio, maker := t.TempDir(), t.TempDir()
	x := "NTamd64"
	put(t, virtio, map[string]string{"viostor/w11/amd64/viostor.inf": "w11", "viostor/w11/amd64/viostor.pdb": "big", "viostor/w10/amd64/viostor.inf": "w10",
		"viostor/2k22/amd64/viostor.inf": "s22", "NetKVM/w10/amd64/netkvm.inf": "n10", "sriov/w11/amd64/x.inf": "no"})
	put(t, maker, map[string]string{
		"Storage/VMD/iaStorVD.inf": infFile("SCSIAdapter", "RST VMD", x, `PCI\VEN_8086&DEV_A77F&CC_0104`), "Storage/VMD/sub/f.sys": "sys",
		"Storage/VMD/sub/extra.inf": infFile("System", "Extra", x, "ROOT\\X"), "LAN/net.inf": infFile("Net", "LAN card", x, "PCI\\VEN_1"),
		"Old/x86.inf": infFile("Net", "Old", "NTx86", "PCI\\VEN_2"), "setup.exe": "MZ"})
	s.mountISO = func(iso, dir string) error {
		src := maker
		if strings.Contains(iso, "virtio") {
			src = virtio
		}
		return os.CopyFS(dir, os.DirFS(src))
	}
	s.storage.mu.Lock()
	s.storage.live["s00000001"] = &StorageLive{Online: true, ISOs: []ISOFile{{Path: "win.iso"}, {Path: "maker.iso"}, {Path: "drivers/virtio-win-0.1.99.iso"}, {Path: "virtio-win-0.1.302-1.iso"}}}
	s.storage.mu.Unlock()
	return s
}

func TestVirtIOFolders(t *testing.T) {
	for _, c := range []struct {
		build  int
		server bool
		want   string
	}{{26200, false, "w11"}, {19045, false, "w10"}, {26100, true, "2k25"}, {20348, true, "2k22"}, {17763, true, "2k19"}, {0, false, "w10"}} {
		if l := virtioSystems(c.build, c.server); l[0] != c.want {
			t.Error(c, l)
		}
	}
	if !newerVersion("0.1.302-1", "0.1.99") || newerVersion("0.1.285", "0.1.285-1") || !newerVersion("0.1", "") {
		t.Error("versions")
	}
}

func TestDriversForAnInstallation(t *testing.T) {
	s := driverServer(t)
	if ref, v := s.virtio(); ref == nil || v != "0.1.302-1" {
		t.Fatal(ref, v)
	}
	api := s.localOnly(s.api())
	w := do(t, api, "GET", "/api/windows/drivers?storage=s00000001&path=maker.iso", "")
	var l []DriverInfo
	if json.Unmarshal(w.Body.Bytes(), &l); w.Code != 200 || len(l) != 3 || l[0].Name != "LAN card" || !slices.ContainsFunc(l, func(d DriverInfo) bool { return d.Storage && d.Folder == "Storage/VMD" }) {
		t.Fatal(w.Code, w.Body)
	}
	if w := do(t, api, "GET", "/api/windows/drivers?storage=s00000001&path=../x.iso", ""); w.Code == 200 {
		t.Error("an ISO outside the storage was opened")
	}

	a := s.store.Get().Answers[0]
	s.store.Update(func(st *State) error {
		o := &st.Answers[0].Options
		o.Image.Build, o.Pause = "26200", true
		return nil
	})
	if w := do(t, api, "POST", "/api/clients/100/windows", `{"answer":"`+a.ID+`","disk":"/dev/sda"}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	d := s.store.Get().client(100).Deploy
	if !d.VirtIO || !d.Paused {
		t.Fatalf("%+v", d)
	}
	req, err := s.installRequest(100)
	if err != nil || !req.Install.Drivers || !req.Install.Pause || !bytes.Contains(req.Install.Answer, []byte("Add-Driver")) {
		t.Fatal(err, req)
	}
	s.updateDeploy(100, d.ID, func(_ *Client, d *Deploy) error { d.stage(DeployInstalling); return nil })
	key := s.store.Get().client(100).Token
	get := func(q, key string) (int, []byte) {
		w := do(t, s.webHandler(), "GET", "/agent/drivers?"+q, "", "Authorization", "Bearer "+key)
		return w.Code, w.Body.Bytes()
	}
	if c, b := get("id="+d.ID, key); c != 200 || names(t, b) != "0/viostor.inf=w11 1/netkvm.inf=n10" {
		t.Error(c, string(b))
	}
	if c, _ := get("id="+d.ID, strings.Repeat("0", 32)); c != 403 {
		t.Error("handed out without a key")
	}
	if c, _ := get("id=other", key); c != 409 {
		t.Error("handed out for another installation")
	}
	pick := []unattend.DriverSet{{ISO: &proto.ISORef{Storage: "s00000001", Path: "maker.iso"}, Folders: []string{"Storage/VMD/sub", "Storage/VMD"}}}
	if ids, err := s.checkDrivers(picksOf(pick)); err != nil || len(ids) != 1 || ids[0] != "a77f" {
		t.Error(ids, err)
	}
	s.updateDeploy(100, d.ID, func(_ *Client, d *Deploy) error { d.MoreDrivers = pick; return nil })
	if c, b := get("more=1&id="+d.ID, key); c != 200 || names(t, b) != "0/iaStorVD.inf=[Ve 0/sub/extra.inf=[Ve 0/sub/f.sys=sys" {
		t.Error(c, string(b))
	}
	if w := do(t, api, "POST", "/api/clients/100/windows/continue", `{"drivers":[{"iso":{"storage":"s00000001","path":"maker.iso"},"folders":["gone"]}]}`); w.Code != 400 {
		t.Error("a folder that is not there was accepted", w.Body)
	}

	// A driver that Windows refused is reported, and VirtIO is then not promised.
	s.installReport(100, &proto.InstallStatus{ID: d.ID, State: proto.InstallDone, DriversAdded: 1, DriversFailed: []string{"viostor.inf"}})
	if d := s.store.Get().client(100).Deploy; d.VirtIO || d.Paused || len(d.Notes) != 1 || d.Drivers != 1 {
		t.Errorf("%+v", d)
	}
}

func TestInstallationNeedsItsDrivers(t *testing.T) {
	s := driverServer(t)
	s.storage.mu.Lock()
	s.storage.live["s00000001"].ISOs = []ISOFile{{Path: "win.iso"}}
	s.storage.mu.Unlock()
	w := do(t, s.localOnly(s.api()), "POST", "/api/clients/100/windows", `{"answer":"`+s.store.Get().Answers[0].ID+`","disk":"/dev/sda"}`)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "VirtIO") || s.store.Get().client(100).Deploy != nil {
		t.Error(w.Code, w.Body)
	}
}

// A site that redirects to plain HTTP must not make a download readable or changeable on the way.
func TestDownloadsStaySecure(t *testing.T) {
	var ts *httptest.Server
	ts = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/a" {
			http.Redirect(w, r, "http://"+r.Host+"/b", http.StatusMovedPermanently)
			return
		}
		io.WriteString(w, "file")
	}))
	defer ts.Close()
	c := ts.Client()
	c.CheckRedirect = downloadClient.CheckRedirect
	r, err := c.Get(ts.URL + "/a")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if b, _ := io.ReadAll(r.Body); r.Request.URL.Scheme != "https" || string(b) != "file" {
		t.Error(r.Request.URL, string(b))
	}
}
