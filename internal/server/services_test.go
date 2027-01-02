package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/svc"
)

// fakeHost stands in for LXC.
type fakeHost struct {
	mu      sync.Mutex
	on      map[string]proto.StartCT
	scripts []string
	fail    string // a script with this in it fails
	token   string // what Wazuh answers
	seen    string // what the NetFlow server answers
	file    string // what Get gives
	status  []proto.CTStatus
}

func (h *fakeHost) Run(context.Context)      {}
func (h *fakeHost) Recovered() []string      { return nil }
func (h *fakeHost) Status() []proto.CTStatus { return h.status }
func (h *fakeHost) Start(_ context.Context, in proto.StartCT) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.on[in.ID] = in
	return nil
}
func (h *fakeHost) Stop(_ context.Context, id string, _ bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.on, id)
	return nil
}
func (h *fakeHost) Running(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.on[id]
	return ok
}
func (h *fakeHost) Ready(context.Context, string, time.Duration) error { return nil }
func (h *fakeHost) Script(_ context.Context, _ string, script string, line func(string)) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.scripts = append(h.scripts, script)
	if h.fail != "" && strings.Contains(script, h.fail) {
		return errors.New("it did not work")
	}
	if strings.Contains(script, "--create-enrollment-token") {
		line("TOKEN " + h.token)
	}
	if h.seen != "" {
		line(h.seen)
	}
	return nil
}
func (h *fakeHost) Put(context.Context, string, string, io.Reader) error { return nil }
func (h *fakeHost) Get(_ context.Context, _, _ string, w io.Writer) error {
	_, err := w.Write([]byte(cmp.Or(h.file, "PK")))
	return err
}
func (h *fakeHost) Pipe(context.Context, string, io.Reader, io.Writer, string, ...string) error {
	return errors.New("none")
}
func (h *fakeHost) Shell(string) (net.Conn, error) { return nil, errors.New("none") }

// ran tells how many scripts with this text ran, and forgets them.
func (h *fakeHost) ran(text string) (n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range h.scripts {
		if strings.Contains(s, text) {
			n++
		}
	}
	h.scripts = nil
	return n
}

// serviceServer has a finished GLPI, and no LDAP server.
func serviceServer(t *testing.T) (*Server, *fakeHost, string) {
	t.Helper()
	s, _ := testServer(t)
	h := &fakeHost{on: map[string]proto.StartCT{}}
	s.svc.host = h
	dir := filepath.Join(s.cfg.StorageDir, "s00000001", templateFolder)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "t00000001.squashfs"), []byte("debian"), 0o644)
	s.storage.live["s00000001"] = &StorageLive{Online: true}
	v := newService(svcGLPI)
	v.Storage, v.Template = "s00000001", "t00000001"
	if err := s.store.Update(func(st *State) error {
		hash, err := bcrypt.GenerateFromPassword([]byte("correct horse"), bcrypt.MinCost)
		st.AdminHash, st.Settings.Domain = string(hash), "orch.internal"
		st.Storages = []*Storage{{ID: "s00000001", Name: "Drive", Kind: "usb", FSUUID: "1234-ABCD"}}
		st.Templates = []*Template{{ID: "t00000001", Name: debian.Template, Storage: "s00000001", File: templateFolder + "/t00000001.squashfs", Size: 6}}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.addService(v, "glpi", "10.77.0.20"); err != nil {
		t.Fatal(err)
	}
	s.store.Update(func(st *State) error { st.Services[0].State = svcReady; return nil })
	return s, h, v.ID
}

// idle waits until nothing is being done with the services.
func (s *Server) idle(t *testing.T) {
	t.Helper()
	for range 500 {
		s.svc.mu.Lock()
		n := len(s.svc.busy)
		s.svc.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("a service stays busy")
}

func TestServiceChecks(t *testing.T) {
	s, _, id := serviceServer(t)
	st := s.store.Get()
	if err := st.checkServices(); err != nil {
		t.Error(err)
	}
	if n := dnsNames(st)["glpi"]; n != "10.77.0.20" {
		t.Errorf("the DNS server answers %q", n)
	}
	for _, a := range []string{"10.77.0.20", "10.77.0.1", "10.77.0.150", "10.78.0.5", "10.77.0.255", "x"} {
		if _, err := st.serviceAddress(&Service{}, a); err == nil {
			t.Errorf("%s was accepted for a second service", a)
		}
	}
	if a := st.freeAddress(); a != "10.77.0.21" {
		t.Errorf("suggested %s", a)
	}
	if st.checkHost(&Service{}, "glpi") == nil || st.checkHost(&Service{}, "server") == nil || st.checkHost(&Service{}, "a b") == nil {
		t.Error("a bad name was accepted")
	}
	call := caller(t, s)
	in := st.Settings
	in.Interface, in.Address, in.DHCPStart, in.DHCPEnd = "52:54:00:00:00:09", "10.99.0.1/24", "10.99.0.100", "10.99.0.200"
	if c := call("PUT", "/api/settings", in, nil); c == 200 {
		t.Error("the network changed although GLPI is not in it")
	}
	if c := call("DELETE", "/api/storages/s00000001", nil, nil); c == 200 {
		t.Error("the storage of GLPI was removed")
	}
	if err := s.removeFile("s00000001", st.service(id).File); err == nil || !strings.Contains(err.Error(), "GLPI") {
		t.Errorf("the disk of GLPI could be deleted: %v", err)
	}
	if c := call("POST", "/api/services", map[string]any{"kind": "glpi", "host": "two", "address": "10.77.0.30", "storage": "s00000001"}, nil); c == 200 {
		t.Error("a second GLPI was accepted")
	}
	if c := call("POST", "/api/services", map[string]any{"kind": "ldap", "host": "ldap", "address": "10.77.0.30", "storage": "s00000001", "first": map[string]string{"user": "rita", "last": "R", "password": "short"}}, nil); c == 200 {
		t.Error("a short password was accepted")
	}
}

func TestServiceSecrets(t *testing.T) {
	s, _, id := serviceServer(t)
	s.store.Update(func(st *State) (err error) { st.Services[0].Notes, err = st.seal("the spare key"); return })
	st := s.store.Get()
	v := st.service(id)
	pw, err := st.unseal(v.Linux.Password)
	if err != nil || svc.CheckPassword(pw) != nil {
		t.Fatalf("%q %v", pw, err)
	}
	raw, _ := json.Marshal(st)
	view, _ := json.Marshal(s.servicesView())
	for _, x := range append(st.serviceSecrets(v), "the spare key") {
		if strings.Contains(string(raw), x) || strings.Contains(string(view), x) {
			t.Error("a secret is readable")
		}
	}
	open, err := s.settingsBackup("")
	if err != nil {
		t.Fatal(err)
	}
	var b State
	if err := json.Unmarshal(open, &b); err != nil {
		t.Fatal(err)
	}
	x := b.service(id)
	if b.ServiceKey != nil || x.Linux.Password != nil || x.App.Password != nil || x.Notes != nil || x.CertKey != nil || x.GLPI.Token != nil || x.Applied != nil {
		t.Errorf("a backup without a password has secrets: %+v", x)
	}
	if st := s.store.Get(); st.ServiceKey == nil || st.service(id).GLPI.Token == nil {
		t.Error("making a backup changed the settings")
	}
	// After a restore the service gets new ones.
	b.forgetServices(&State{})
	if p, err := b.unseal(x.Linux.Password); err != nil || p == "" || p == pw {
		t.Errorf("%q %v", p, err)
	}
	if err := b.certify(x, time.Now()); err != nil || x.Cert == "" {
		t.Error(err)
	}

	h := s.webHandler()
	w := do(t, h, "POST", "/api/login", `{"password":"correct horse"}`)
	c := w.Header().Get("Set-Cookie")
	if w := do(t, h, "POST", "/api/services/"+id+"/notes", `{"password":"wrong"}`, "Cookie", c); w.Code != 403 {
		t.Errorf("notes with a wrong password: %d", w.Code)
	}
	if w := do(t, h, "POST", "/api/services/"+id+"/notes", `{"password":"correct horse"}`, "Cookie", c); w.Code != 200 || !strings.Contains(w.Body.String(), pw) || !strings.Contains(w.Body.String(), "the spare key") {
		t.Errorf("notes: %d %s", w.Code, w.Body)
	}
}

func TestServiceSettles(t *testing.T) {
	s, h, id := serviceServer(t)
	// The GLPI of this test does not answer, so the page of GLPI is not its own.
	look := func() { s.lookAtServices(); s.idle(t) }
	look() // starts it
	in, ok := h.on[id]
	if !ok || in.Config.NICs[0].Adapter != s.store.Get().Settings.Interface || in.Source.Create != 40<<30 || !s.storage.held("s00000001") {
		t.Fatalf("%v %+v", ok, in)
	}
	look()                      // brings everything into it
	if n := h.ran(""); n != 7 { // net and GLPI's name, zone, access, cert, leave, app
		t.Errorf("%d scripts ran", n)
	}
	if look(); h.ran("") != 0 {
		t.Error("it is changed again and again")
	}
	call := caller(t, s)
	before := s.store.Get()
	edit := map[string]any{"host": "help", "address": "10.77.0.22", "cores": 2, "memoryMb": 3072, "rights": []groupRight{{"users", "Self-Service"}}}
	if c := call("PUT", "/api/services/"+id, edit, nil); c != 200 {
		t.Fatal(c)
	}
	b, _ := json.Marshal((&changes{st: before}).since(s.store.Get(), 0))
	if !strings.Contains(string(b), `services › GLPI › address`) || strings.Contains(string(b), id) {
		t.Errorf("the change reads badly in the task list: %s", b)
	}
	look()
	h.mu.Lock()
	all := strings.Join(h.scripts, "\n")
	h.mu.Unlock()
	if !strings.Contains(all, "ADDRESS='10.77.0.22'") || !strings.Contains(all, "NAME='help.orch.internal'") || !strings.Contains(all, "CERT='") || strings.Contains(all, "PORTS='") {
		t.Error("the new name and address are not all that changed")
	}
	h.ran("")

	// A new password is only kept when the container took it.
	saved := func() string { st := s.store.Get(); p, _ := st.unseal(st.service(id).Linux.Password); return p }
	was := saved()
	h.fail = "PASSWORD='"
	if c := call("PUT", "/api/services/"+id+"/password", map[string]string{"which": "linux", "password": "Brand-New-Word-77"}, nil); c != 200 {
		t.Fatal(c)
	}
	if s.idle(t); saved() != was {
		t.Error("the notes have a password that the container refused")
	}
	h.fail = ""
	call("PUT", "/api/services/"+id+"/password", map[string]string{"which": "linux", "password": "Brand-New-Word-77"}, nil)
	if s.idle(t); saved() != "Brand-New-Word-77" || h.ran("PASSWORD='Brand-New-Word-77'") == 0 {
		t.Error("the password was not changed")
	}
	for _, task := range s.events.list() {
		if b, _ := json.Marshal(task); strings.Contains(string(b), "Brand-New") {
			t.Error("the password is in the task list")
		}
	}
	if call("POST", "/api/services/"+id+"/stop", nil, nil) != 200 {
		t.Error("stop")
	}
	if s.idle(t); h.Running(id) || s.storage.held("s00000001") {
		t.Error("it was not stopped")
	}
	if look(); h.Running(id) {
		t.Error("it started again by itself")
	}
}

func TestServiceBackupFiles(t *testing.T) {
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip("qemu-img is missing")
	}
	s, h, id := serviceServer(t)
	dir := filepath.Join(s.cfg.StorageDir, "s00000001")
	v := s.store.Get().service(id)
	disk := filepath.Join(dir, v.File)
	os.MkdirAll(filepath.Dir(disk), 0o755)
	if out, err := exec.Command("qemu-img", "create", "-f", "qcow2", disk, "1M").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	h.on[id] = proto.StartCT{}
	file, err := s.backupService(t.Context(), id, "s00000001", nil)
	if err != nil || !h.Running(id) {
		t.Fatal(err)
	}
	l := s.listServiceBackups()
	if len(l) != 1 || l[0].File != file || l[0].Kind != svcGLPI || l[0].Address != "10.77.0.20" {
		t.Fatalf("%+v", l)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, file+".json")); strings.Contains(strings.ToLower(string(b)), "password") {
		t.Error("the description has passwords")
	}
	if b, err := os.ReadFile(filepath.Join(dir, l[0].copy.Debian)); string(b) != "debian" {
		t.Error("the template is not with the backup", err)
	}
	if err := plainQcow2(t.Context(), filepath.Join(dir, file)); err != nil {
		t.Error(err)
	}
	// A file that borrows from another one could be made to read any file of the server.
	bad := filepath.Join(dir, "bad.qcow2")
	exec.Command("qemu-img", "create", "-f", "qcow2", "-b", disk, "-F", "qcow2", bad).Run()
	ext := filepath.Join(dir, "ext.qcow2")
	exec.Command("qemu-img", "create", "-f", "qcow2", "-o", "data_file="+filepath.Join(dir, "raw")+",data_file_raw=on", ext, "1M").Run()
	for _, f := range []string{bad, ext} {
		if err := plainQcow2(t.Context(), f); err == nil || !strings.Contains(err.Error(), "another file") {
			t.Errorf("%s: %v", filepath.Base(f), err)
		}
	}
	// The template is put back under its old ID when it is gone.
	s.store.Update(func(st *State) error { st.Templates = nil; return nil })
	os.Remove(filepath.Join(dir, templateFolder, "t00000001.squashfs"))
	if err := s.restoreTemplate(t.Context(), dir, "s00000001", l[0].copy); err != nil {
		t.Fatal(err)
	}
	if x := s.store.Get().template("t00000001"); x == nil || x.Storage != "s00000001" {
		t.Errorf("%+v", x)
	}
}

func TestReadOnlyRoutes(t *testing.T) {
	for p, want := range map[string]bool{"/api/state": true, "/api/tasks": true, "/api/tasks/x/file": true, "/api/services": true, "/api/directory": true, "/api/clients/100/history": true,
		"/api/backup": false, "/api/clients/100/console": false, "/api/services/s1/terminal": false, "/api/bitlocker/x": false, "/api/clients/100/windows-key": false, "/api/windows/answers/a": false, "/api/clients/100/containers/c1/shell": false, "/api/clients/100/local-files": false} {
		if got := readOnlyRoute(httptest.NewRequest("GET", p, nil)); got != want {
			t.Errorf("GET %s: %v", p, got)
		}
		if readOnlyRoute(httptest.NewRequest("POST", p, nil)) {
			t.Errorf("POST %s is allowed", p)
		}
	}
	s, _, _ := serviceServer(t)
	h := s.webHandler()
	c := "orch_session=" + s.auth.create(account{User: "gast", ReadOnly: true})
	if w := do(t, h, "GET", "/api/services", "", "Cookie", c); w.Code != 200 {
		t.Error(w.Code)
	}
	for _, x := range [][2]string{{"GET", "/api/backup"}, {"PUT", "/api/settings"}, {"POST", "/api/password"}, {"PUT", "/api/directory/people/gast"}} {
		if w := do(t, h, x[0], x[1], "{}", "Cookie", c); w.Code != 403 {
			t.Errorf("%v: %d", x, w.Code)
		}
	}
	if w := do(t, h, "GET", "/api/session", "", "Cookie", c); !strings.Contains(w.Body.String(), `"user":"gast"`) || !strings.Contains(w.Body.String(), `"readOnly":true`) {
		t.Error(w.Body)
	}
	s.auth.drop("gast")
	if w := do(t, h, "GET", "/api/services", "", "Cookie", c); w.Code != 401 {
		t.Error("the session goes on")
	}
}

func TestRoles(t *testing.T) {
	for _, x := range []struct {
		groups   []string
		in, only bool
	}{{[]string{svc.Administrators, svc.ReadOnly}, true, false}, {[]string{svc.ReadOnly}, true, true}, {[]string{svc.Users}, false, false}, {nil, false, false}} {
		a, err := roleOf(&svc.Person{User: "u", Groups: x.groups}, nil)
		if (err == nil) != x.in || a.ReadOnly != x.only {
			t.Errorf("%v: %+v %v", x.groups, a, err)
		}
	}
	// With an LDAP server that does not answer, only the box lets somebody in.
	s, _, _ := serviceServer(t)
	s.store.Update(func(st *State) error { st.LDAPSignIn = true; return nil })
	h := s.webHandler()
	if w := do(t, h, "POST", "/api/login", `{"user":"rita","password":"correct horse"}`); w.Code == 200 {
		t.Error("signed in without LDAP")
	}
	if w := do(t, h, "POST", "/api/login", `{"password":"correct horse","local":true}`); w.Code != 200 {
		t.Error("the local login does not work")
	}
	if w := do(t, h, "GET", "/api/session", ""); !strings.Contains(w.Body.String(), `"ldapDown":true`) {
		t.Error(w.Body)
	}
}

func TestBridge(t *testing.T) {
	root := t.TempDir()
	y := &System{Root: root, Dev: true}
	c := defaultSettings()
	c.Interface = "52:54:00:aa:00:01"
	read := func(n string) string {
		b, _ := os.ReadFile(filepath.Join(root, "etc/systemd/network", n))
		return string(b)
	}
	if err := y.applyNetwork(c); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read("10-orch-clients.network"), "MACAddress="+c.Interface) || read("10-orch-bridge.netdev") != "" {
		t.Error("without services the network must stay as it was")
	}
	c.Bridge = true
	if err := y.applyNetwork(c); err != nil {
		t.Fatal(err)
	}
	if lan := read("10-orch-clients.network"); !strings.Contains(lan, "Name=br0") || strings.Contains(lan, "MACAddress") || !strings.Contains(lan, "Address=10.77.0.1/24") {
		t.Error(lan)
	}
	if p := read("05-orch-bridge-port.network"); !strings.Contains(p, "Kind=!*") || !strings.Contains(p, "Bridge=br0") || strings.Contains(p, "Address=10") {
		t.Error(p)
	}
	if d := read("10-orch-bridge.netdev"); !strings.Contains(d, "MACAddress="+c.Interface) {
		t.Error(d)
	}
}

func TestDefaultRights(t *testing.T) {
	if err := errors.Join(checkRights(svcGLPI, glpiRights), checkRights(svcWiki, wikiRights), checkRights(svcWazuh, wazuhRights)); err != nil {
		t.Error(err)
	}
	if checkRights(svcGLPI, []groupRight{{"users", "Self-Service"}, {"users", "Admin"}}) == nil || checkRights(svcGLPI, []groupRight{{"users", "Nobody"}}) == nil {
		t.Error("bad rights were accepted")
	}
	if !slices.IsSortedFunc([]string{"12.0.3", "12.0.10", "12.1.0"}, func(a, b string) int {
		if newerVersion(a, b) {
			return 1
		}
		return -1
	}) {
		t.Error("versions are compared as text")
	}
}

// wikiServer has a finished wiki beside GLPI.
func wikiServer(t *testing.T) (*Server, *fakeHost, string) {
	t.Helper()
	s, h, _ := serviceServer(t)
	v := newService(svcWiki)
	v.Storage, v.Template = "s00000001", "t00000001"
	if err := s.addService(v, "wiki", "10.77.0.21"); err != nil {
		t.Fatal(err)
	}
	s.store.Update(func(st *State) error { st.service(v.ID).State = svcReady; return nil })
	return s, h, v.ID
}

func TestWiki(t *testing.T) {
	s, h, id := wikiServer(t)
	st := s.store.Get()
	v := st.service(id)
	if err := st.checkServices(); err != nil {
		t.Error(err)
	}
	if u := st.wikiURL(); u != "https://wiki.orch.internal" {
		t.Errorf("the address is %q", u)
	}
	before := st.wanted(v)["app"]
	change := func(what string, f func(st *State, v *Service)) {
		t.Helper()
		s.store.Update(func(st *State) error { f(st, st.service(id)); return nil })
		st := s.store.Get()
		if now := st.wanted(st.service(id))["app"]; now == before {
			t.Errorf("%s does not reach the wiki", what)
		} else {
			before = now
		}
	}
	change("the title", func(_ *State, v *Service) { v.Wiki.Title = "Handbook" })
	change("reading without a sign-in", func(_ *State, v *Service) { v.Wiki.Open = true })
	change("the address of GLPI", func(st *State, _ *Service) { st.GLPI = &GLPISettings{URL: "https://glpi.example.org"} })
	s.store.Update(func(st *State) error { st.service(id).Wiki.Copied = time.Now(); return nil })
	if st := s.store.Get(); st.wanted(st.service(id))["app"] != before {
		t.Error("a readable copy counts as a change of the settings")
	}

	st = s.store.Get()
	in, err := st.wikiSetup(st.service(id))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(in["INPUT"], "https://glpi.example.org") || strings.Contains(in["CONFIG"], `"ldap"`) || !strings.Contains(in["CONFIG"], `"title":"Handbook"`) {
		t.Errorf("the wiki gets %v", in)
	}
	pw, _ := st.unseal(st.service(id).App.Password)
	if strings.Contains(in["CONFIG"], pw) {
		t.Error("the password of the local administrator is in the settings file of the wiki")
	}
	x := st.service(id)
	c := serviceCopy{Format: serviceFormat, Service: id, Kind: svcWiki, Host: "wiki", Address: x.Address, Cores: 2, MemoryMB: 2048, DiskGB: 40, Rights: x.Wiki.Rights, Wiki: x.Wiki, Template: *st.Templates[0], Debian: "services/debian.squashfs", Made: time.Now()}
	if err := c.check(); err != nil {
		t.Errorf("a backup of the wiki: %v", err)
	}
	if c.Wiki = nil; c.check() == nil {
		t.Error("a backup without the settings of the wiki was accepted")
	}
	h.ran("")
	if err := s.installProgram(t.Context(), st, st.service(id), nil); err != nil || h.ran("class SignIn extends") != 1 {
		t.Errorf("the extension is not installed: %v", err)
	}
}

func TestWikiRequests(t *testing.T) {
	s, h, id := wikiServer(t)
	call := caller(t, s)
	body := func(title string, rights []groupRight) map[string]any {
		return map[string]any{"host": "wiki", "address": "10.77.0.21", "cores": 2, "memoryMb": 2048, "rights": rights, "wiki": map[string]any{"title": title, "open": true}}
	}
	if c := call("PUT", "/api/services/"+id, body("Handbook", wikiRights), nil); c != 200 {
		t.Fatalf("saving the settings: %d", c)
	}
	if w := s.store.Get().service(id).Wiki; w.Title != "Handbook" || !w.Open {
		t.Errorf("saved %+v", w)
	}
	for _, b := range []map[string]any{body("", wikiRights), body("<b>", wikiRights), body("Handbook", []groupRight{{"users", "Super-Admin"}})} {
		if c := call("PUT", "/api/services/"+id, b, nil); c == 200 {
			t.Errorf("%v was accepted", b)
		}
	}
	if c := call("GET", "/api/services/"+id+"/copy", nil, nil); c == 200 {
		t.Error("there is a readable copy before one was made")
	}
	h.Start(t.Context(), proto.StartCT{ID: id})
	if c := call("POST", "/api/services/"+id+"/copy", nil, nil); c != 200 {
		t.Errorf("making a copy: %d", c)
	}
	s.idle(t)
	if c := call("GET", "/api/services/"+id+"/copy", nil, nil); c != 200 {
		t.Errorf("loading the copy: %d", c)
	}
	if c := call("POST", "/api/services/"+s.store.Get().serviceOf(svcGLPI).ID+"/copy", nil, nil); c == 200 {
		t.Error("GLPI made a readable copy")
	}
	r := httptest.NewRequest("GET", "/api/services/"+id+"/copy", nil)
	if readOnlyRoute(r) {
		t.Error("Read only may load all pages of the wiki")
	}
}
