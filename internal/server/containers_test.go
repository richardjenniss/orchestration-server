package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func systemTar(t *testing.T, prefix string) []byte {
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	w := tar.NewWriter(z)
	for n, text := range map[string]string{"sbin/init": "x", "etc/hostname": "h", "usr/lib/os-release": "ID=debian\nPRETTY_NAME=\"Debian GNU/Linux 13 (trixie)\"\n"} {
		if err := w.WriteHeader(&tar.Header{Name: "./" + prefix + n, Mode: 0o755, Size: int64(len(text))}); err != nil {
			t.Fatal(err)
		}
		io.WriteString(w, text)
	}
	w.Close()
	z.Close()
	return b.Bytes()
}

func ctServer(t *testing.T) (*Server, *httptest.Server) {
	s, ts := testServer(t)
	os.MkdirAll(filepath.Join(s.cfg.StorageDir, "s1"), 0o755)
	s.store.Update(func(st *State) error {
		reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), "")
		reg(t, st, hello("", proto.ModeHypervisor, macB), "")
		st.Storages = []*Storage{{ID: "s1", Name: "one", Kind: "usb", FSUUID: "1234"}}
		for i, c := range st.Clients {
			c.LastIP = fmt.Sprint("10.77.0.10", i)
		}
		st.Templates = []*Template{{ID: "t00000001", Name: "Debian", Apt: true, Storage: "s1", File: templateFolder + "/t00000001.squashfs"}, {ID: "t00000002", Name: "Alpine", Storage: "s1", File: templateFolder + "/t00000002.squashfs"}}
		return nil
	})
	s.storage.sync(s.store.Get())
	return s, ts
}

func TestMakeTemplate(t *testing.T) {
	if _, err := exec.LookPath("sqfstar"); err != nil {
		t.Skip("squashfs-tools is not installed")
	}
	s, _ := ctServer(t)
	good := systemTar(t, "")
	sum := sha256.Sum256(good)
	r := newSumReader(bytes.NewReader(good), hex.EncodeToString(sum[:]))
	x, err := s.makeTemplate(context.Background(), r, "s1", "  My  Debian ", "test", int64(len(good)), r.check)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(s.cfg.StorageDir, "s1", x.File)
	if fi, err := os.Stat(file); err != nil || x.Size != fi.Size() || x.Name != "My Debian" || !x.Apt || x.System != "Debian GNU/Linux 13 (trixie)" || s.store.Get().template(x.ID) == nil {
		t.Errorf("%+v %v", x, err)
	}
	// The same as a finished file.
	b, _ := os.ReadFile(file)
	if y, err := s.makeTemplate(context.Background(), bytes.NewReader(b), "s1", "Copy", "test", 0, nil); err != nil || y.System != x.System {
		t.Errorf("%+v %v", y, err)
	}
	bad := newSumReader(bytes.NewReader(good), strings.Repeat("0", 64))
	for what, f := range map[string]func() error{
		"checksum is wrong": func() error {
			_, err := s.makeTemplate(context.Background(), bad, "s1", "a", "test", 0, bad.check)
			return err
		},
		"not a container template": func() error {
			_, err := s.makeTemplate(context.Background(), strings.NewReader("hello"), "s1", "a", "test", 0, nil)
			return err
		},
		"already has that name": func() error {
			_, err := s.makeTemplate(context.Background(), bytes.NewReader(good), "s1", "my debian", "test", 0, nil)
			return err
		},
		"folder named rootfs": func() error {
			_, err := s.makeTemplate(context.Background(), bytes.NewReader(systemTar(t, "rootfs/")), "s1", "a", "test", 0, nil)
			return err
		},
		"archive": func() error {
			_, err := s.makeTemplate(context.Background(), bytes.NewReader(good[:len(good)/2]), "s1", "a", "test", 0, nil)
			return err
		},
	} {
		if err := f(); err == nil || !strings.Contains(err.Error(), what) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if l, _ := os.ReadDir(filepath.Dir(file)); len(l) != 2 {
		t.Errorf("something was left behind: %v", l)
	}
	if err := s.deleteFile("s1", x.File); err == nil {
		t.Error("the file of a template was deleted")
	}
	if c := caller(t, s)("DELETE", "/api/templates/"+x.ID, nil, nil); c != 200 {
		t.Error(c)
	}
	if _, err := os.Stat(file); err == nil {
		t.Error("the file is still there")
	}
}

func TestTemplateCatalogs(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	l, err := readLXCImages(strings.NewReader(`{"products":{
		"debian:trixie:amd64:default":{"arch":"amd64","os":"Debian","release":"trixie","release_title":"Trixie","aliases":"debian/trixie/default,debian/13/default,debian/trixie,debian/13","variant":"default","versions":{
			"20261230_05:24":{"items":{"root.squashfs":{"path":"old","sha256":"` + sum + `","size":1}}},
			"20261231_05:24":{"items":{"root.squashfs":{"path":"images/debian/trixie/amd64/default/20261231_05:24/rootfs.squashfs","sha256":"` + sum + `","size":9},"lxd.tar.xz":{"path":"x","sha256":"` + sum + `"}}}}},
		"debian:trixie:amd64:cloud":{"arch":"amd64","os":"Debian","variant":"cloud","versions":{"1":{"items":{"root.squashfs":{"path":"a","sha256":"` + sum + `"}}}}},
		"debian:trixie:arm64:default":{"arch":"arm64","os":"Debian","variant":"default","versions":{"1":{"items":{"root.squashfs":{"path":"a","sha256":"` + sum + `"}}}}},
		"evil:1:amd64:default":{"arch":"amd64","os":"Evil","variant":"default","versions":{"1":{"items":{"root.squashfs":{"path":"../../x","sha256":"` + sum + `"}}}}}}}`))
	if err != nil || len(l) != 1 || l[0].Name != "Debian 13 (trixie)" || !l[0].Apt || l[0].About != "Made 2026-12-31" || l[0].Size != 9 || !strings.HasSuffix(l[0].url, "/rootfs.squashfs") {
		t.Errorf("%+v %v", l, err)
	}
	l, err = readProxmoxImages(strings.NewReader("Package: debian-12-standard\nVersion: 12.7-1\nType: lxc\nOS: debian-12\nSection: system\nArchitecture: amd64\nLocation: system/debian-12-standard_12.7-1_amd64.tar.zst\nHeadline: Debian 12 Bookworm (standard)\nsha512sum: " + strings.Repeat("cd", 64) +
		"\nDescription: A small\n system: with a colon\n\nPackage: pve\nType: openvz\nSection: system\n\nPackage: alpine-3.20-default\nVersion: 1\nType: lxc\nOS: alpine\nSection: system\nLocation: http://other/x\nsha512sum: " + strings.Repeat("cd", 64) + "\n"))
	if err != nil || len(l) != 1 || !l[0].Apt || l[0].url != "system/debian-12-standard_12.7-1_amd64.tar.zst" || l[0].Name != "debian-12-standard" {
		t.Errorf("%+v %v", l, err)
	}
}

func TestTemplateDownload(t *testing.T) {
	tarball := systemTar(t, "")
	h := sha256.Sum256(tarball)
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/streams/v1/images.json" {
			w.Write(tarball)
			return
		}
		entry := func(os, sum string) string {
			return fmt.Sprintf(`"%s:1:amd64:default":{"arch":"amd64","os":"%s","release":"1","variant":"default","versions":{"20270101_05:24":{"items":{"root.squashfs":{"path":"images/%s","sha256":"%s"}}}}}`, os, os, os, sum)
		}
		fmt.Fprintf(w, `{"products":{%s,%s}}`, entry("Good", hex.EncodeToString(h[:])), entry("Changed", strings.Repeat("ab", 32)))
	}))
	defer site.Close()
	oldURL, oldClient := lxcImages, downloadClient
	lxcImages, downloadClient = site.URL+"/", site.Client()
	defer func() { lxcImages, downloadClient = oldURL, oldClient }()

	s, _ := ctServer(t)
	proxmox := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/aplinfo-pve-10.dat" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, "Package: debian-14-standard\nVersion: 1\nType: lxc\nOS: debian-14\nSection: system\nArchitecture: amd64\nsha512sum: %s\n", strings.Repeat("cd", 64))
	}))
	defer proxmox.Close()
	oldProxmox := proxmoxImages
	proxmoxImages = proxmox.URL + "/"
	downloadClient = proxmox.Client()
	l, err := s.catalog(context.Background(), fromProxmox)
	if err != nil || len(l) != 1 {
		t.Error("the newest list of Proxmox was not found:", l, err)
	}
	proxmoxImages, downloadClient = oldProxmox, site.Client()

	l, err = s.catalog(context.Background(), fromLXC)
	if err != nil || len(l) != 2 {
		t.Fatal(l, err)
	}
	for _, e := range l {
		before := len(s.store.Get().Templates)
		if err := s.downloadTemplate(t.Context(), fromLXC, e, "s1", e.Name); err != nil {
			t.Fatal(err)
		}
		var d linuxDownload
		for range 200 {
			if d = *s.templateGet.view(); d.State != "running" {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		good, added := strings.HasPrefix(e.Name, "Good"), len(s.store.Get().Templates) > before
		if good != added || good != (d.Error == "") {
			t.Errorf("%s: added %v, %+v", e.Name, added, d)
		}
		if files, _ := os.ReadDir(filepath.Join(s.cfg.StorageDir, "s1", templateFolder)); good != (len(files) == 1) {
			t.Error("files left:", files)
		}
	}
}

func TestContainerSettings(t *testing.T) {
	s, _ := ctServer(t)
	call := caller(t, s)
	client := func(id int) *Client { return s.store.Get().client(id) }
	in := ctInput{Name: " Web  server ", Password: "secret words", Config: proto.CTConfig{Template: "t00000001", Cores: 2, MemoryMB: 1024, Packages: "nginx,  curl", Desktop: true,
		Disk: proto.VMDisk{Kind: proto.DiskFile, Storage: "s1", File: "containers/{id}-web.qcow2", Format: "qcow2", Bytes: 8 << 30}, NICs: []proto.CTNIC{{Adapter: macA}}}}
	var made struct{ ID string }
	if c := call("POST", "/api/clients/100/containers", in, &made); c != 200 {
		t.Fatal(c)
	}
	x := client(100).container(made.ID)
	if x == nil || x.Name != "Web server" || x.Config.Packages != "nginx curl" || x.Config.User != "user" || !strings.HasPrefix(x.Config.Password, "$2") || !macRE.MatchString(x.Config.NICs[0].MAC) || x.Config.Disk.ID != "disk0" {
		t.Fatalf("%+v", x)
	}
	if b, _ := json.Marshal(s.view()); bytes.Contains(b, []byte(x.Config.Password)) || !bytes.Contains(b, []byte(`"hasPassword":true`)) {
		t.Error("the web interface gets the password, or doesn't know that there is one")
	}
	if h := ctHost(client(100), x.Name); h != "web-server-client-100" {
		t.Error(h)
	}
	in.Password = ""
	in.Config.NICs[0].MAC = x.Config.NICs[0].MAC
	if c := call("PUT", "/api/clients/100/containers/"+made.ID, in, nil); c != 200 || client(100).container(made.ID).Config.Password != x.Config.Password {
		t.Error("the password was lost")
	}
	for what, f := range map[string]func(*ctInput){
		"no template":             func(i *ctInput) { i.Config.Template = "x" },
		"packages without apt":    func(i *ctInput) { i.Config.Template, i.Config.Desktop = "t00000002", false },
		"an option as package":    func(i *ctInput) { i.Config.Packages = "-o=x" },
		"root as user":            func(i *ctInput) { i.Config.User = "root" },
		"a whole drive":           func(i *ctInput) { i.Config.Disk = proto.VMDisk{Kind: proto.DiskDrive, Path: "/dev/sda"} },
		"another client's card":   func(i *ctInput) { i.Config.NICs = []proto.CTNIC{{Adapter: macB}} },
		"an address twice":        func(i *ctInput) { i.Config.NICs = x.Config.NICs },
		"the same name":           func(i *ctInput) { i.Name = "web SERVER" },
		"a password with newline": func(i *ctInput) { i.Password = "a\nroot:b" },
	} {
		y := ctInput{Name: "other", Config: in.Config}
		y.Config.NICs = nil
		f(&y)
		if c := call("POST", "/api/clients/100/containers", y, nil); c != 400 {
			t.Errorf("%s: %d", what, c)
		}
	}
	if c := call("DELETE", "/api/templates/t00000001", nil, nil); c == 200 {
		t.Error("a template in use was deleted")
	}
	if c := call("DELETE", "/api/storages/s1", nil, nil); c == 200 {
		t.Error("a storage in use was deleted")
	}

	// It can be booted, and the boot choice goes with it.
	choice := choiceCT + made.ID
	if c := call("POST", "/api/clients/100/boot", map[string]any{"choice": choice}, nil); c != 200 {
		t.Fatal(c)
	}
	if c := client(100); bootMode(c.Orchestration) != proto.ModeHypervisor || c.choiceName(choice) != "Linux container Web server" || c.usualVM().ID != "" {
		t.Errorf("%s", c.choiceName(choice))
	}
	if c := call("DELETE", "/api/clients/100/containers/"+made.ID, nil, nil); c != 200 || client(100).Orchestration != OrchHypervisor || len(client(100).Containers) != 0 {
		t.Errorf("%d %+v", c, client(100))
	}
}

func TestContainerProfiles(t *testing.T) {
	s, _ := ctServer(t)
	call := caller(t, s)
	client := func(id int) *Client { return s.store.Get().client(id) }
	in := ctInput{Name: "Kiosk", Password: "x", Config: proto.CTConfig{Template: "t00000002", AutoStart: true, NICs: []proto.CTNIC{{Adapter: nicBoot}},
		Disk: proto.VMDisk{Kind: proto.DiskFile, Storage: "s1", File: "kiosk.qcow2", Format: "qcow2"}}}
	var made struct{ ID string }
	if c := call("POST", "/api/ct-profiles", in, &made); c != 200 {
		t.Fatal(c)
	}
	if v := s.store.Get().ctProfileViews(); !v[0].Shared || !v[0].HasPassword || v[0].Config.Password != "" {
		t.Errorf("%+v", v)
	}
	if c := call("PUT", "/api/ct-profiles/"+made.ID+"/clients", map[string]any{"clients": []int{100, 101}}, nil); c != 200 {
		t.Fatal(c)
	}
	a, b := client(100).container(made.ID), client(101).container(made.ID)
	if a == nil || b == nil || a.Config.NICs[0].Adapter != macA || b.Config.NICs[0].Adapter != macB || a.Config.NICs[0].MAC == b.Config.NICs[0].MAC || a.Config.Password == "" {
		t.Fatalf("%+v %+v", a, b)
	}
	in.Name, in.Password, in.Config.MemoryMB = "Kiosk 2", "", 512
	if c := call("PUT", "/api/ct-profiles/"+made.ID, in, nil); c != 200 {
		t.Fatal(c)
	}
	if x := client(100).container(made.ID); x.Name != "Kiosk 2" || x.Config.MemoryMB != 512 || x.Config.NICs[0].MAC != a.Config.NICs[0].MAC || x.Config.Password != a.Config.Password {
		t.Errorf("%+v", x)
	}
	if c := call("PUT", "/api/clients/100/containers/"+made.ID, in, nil); c != 400 {
		t.Error("a container of a profile was changed on the client")
	}
	if err := checkBackup(s.store.Get()); err != nil && strings.Contains(err.Error(), "container") {
		t.Error(err)
	}
	if c := call("DELETE", "/api/ct-profiles/"+made.ID, nil, nil); c != 200 || len(client(101).Containers) != 0 {
		t.Error(c)
	}
}

func TestContainerRuns(t *testing.T) {
	s, ts := ctServer(t)
	s.store.Update(func(st *State) error {
		for _, c := range st.Clients {
			c.first().Config.Disks = []proto.VMDisk{{ID: "disk0", Kind: proto.DiskFile, Bus: "sata", Storage: "s1", File: "a.qcow2", Format: "qcow2"}}
			for i, f := range []string{"web.qcow2", "a.qcow2"} {
				c.Containers = append(c.Containers, &ClientCT{ID: fmt.Sprint("c0000000", i), Name: fmt.Sprint("ct", i), Config: proto.CTConfig{Template: "t00000001",
					Disk: proto.VMDisk{ID: "disk0", Kind: proto.DiskFile, Bus: "virtio", Storage: "s1", File: f, Format: "qcow2"}}})
			}
		}
		return nil
	})
	pc := connectClient(t, s, ts.URL, false, false)
	started := make(chan error, 1)
	go func() { started <- s.startContainer(t.Context(), 100, "c00000000") }()
	var in proto.StartCT
	if n := pc.command(&in); n != proto.CmdCTStart {
		t.Fatal(n)
	}
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	if in.Template == nil || in.Template.File != templateFolder+"/t00000001.squashfs" || in.Template.Share == nil || !in.Template.ReadOnly || in.Source == nil || in.Source.File != "web.qcow2" || in.Host != "ct0-client-100" {
		t.Errorf("%+v", in)
	}
	state := func(vm string, cts ...string) {
		st := proto.Status{VM: proto.VMStatus{State: vm}}
		for _, id := range cts {
			st.Containers = append(st.Containers, proto.CTStatus{ID: id, State: proto.CTRunning})
		}
		b, _ := json.Marshal(st)
		wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgStatus, Data: b})
	}
	state(proto.VMStopped, "c00000000")
	until(t, "not running", func() bool { return s.hub.get(100).ctRuns("c00000000") })
	if !s.runsCT(100, "c00000000") || len(s.store.Get().client(100).Uses) != 2 || len(s.storage.writersOf("s1")) != 1 {
		t.Errorf("%+v", s.store.Get().client(100).Uses)
	}

	// The VM beside it gets its own disks, and a second container can't have those.
	vm := s.store.Get().client(100).first().Config
	if _, err := s.openDisks(100, "", &vm); err != nil {
		t.Fatal(err)
	}
	if _, err := s.openContainer(100, s.store.Get().client(100).Containers[1]); err == nil || !strings.Contains(err.Error(), "in use by the VM") {
		t.Error(err)
	}
	// Another client can share the template, but not the disk.
	if _, err := s.openContainer(101, s.store.Get().client(101).Containers[0]); err == nil || !strings.Contains(err.Error(), "in use by a container of client-100") {
		t.Error(err)
	}
	s.releaseUses(100, s.store.Get().client(100).first().Config.UUID)
	if n := len(s.store.Get().client(100).Uses); n != 2 {
		t.Errorf("the container lost its disks with the VM: %d", n)
	}
	if c := caller(t, s)("DELETE", "/api/clients/100/containers/c00000000", nil, nil); c == 200 {
		t.Error("a running container was deleted")
	}
	state(proto.VMStopped)
	until(t, "disks not released", func() bool { return len(s.store.Get().client(100).Uses) == 0 && !s.storage.held("s1") })
}

func TestSaveContainer(t *testing.T) {
	if _, err := exec.LookPath("sqfstar"); err != nil {
		t.Skip("squashfs-tools is not installed")
	}
	s, ts := ctServer(t)
	s.store.Update(func(st *State) error {
		st.client(100).Containers = []*ClientCT{{ID: "c00000000", Name: "web", Config: proto.CTConfig{Template: "t00000001",
			Disk: proto.VMDisk{ID: "disk0", Kind: proto.DiskFile, Bus: "virtio", Storage: "s1", File: "web.qcow2", Format: "qcow2"}}}}
		return nil
	})
	pc := connectClient(t, s, ts.URL, false, false)
	if c := caller(t, s)("POST", "/api/clients/100/containers/c00000000/template", map[string]string{"name": "Web", "storage": "s1"}, nil); c != 200 {
		t.Fatal(c)
	}
	var m proto.Message
	for m.Name != proto.CmdCTExport {
		if err := wsjson.Read(t.Context(), pc.ws, &m); err != nil {
			t.Fatal(err)
		}
	}
	var x proto.CTExport
	json.Unmarshal(m.Data, &x)
	send := func(token string) int {
		req, _ := http.NewRequest("PUT", ts.URL+x.Path, bytes.NewReader(systemTar(t, "")))
		req.Header.Set("Authorization", "Bearer "+token)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r.StatusCode
	}
	if c := send(s.store.Get().client(100).Token); c != 200 {
		t.Error(c)
	}
	wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgResult, ID: m.ID})
	until(t, "not done", func() bool { return s.templateGet.view().State != "running" })
	if d := s.templateGet.view(); d.State != "done" || len(s.store.Get().Templates) != 3 || s.store.Get().Templates[2].Name != "Web" {
		t.Errorf("%+v", d)
	}
	if c := send(s.store.Get().client(100).Token); c != 404 {
		t.Error("the address works twice:", c)
	}
}
