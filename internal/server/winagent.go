package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/winagent"
	"github.com/richardjenniss/orchestration-server/internal/wintemplate"
)

// WinPC is what the server knows about the Windows on a client that has our
// agent. The client is the machine; Windows is one of the things it can run.
type WinPC struct {
	Token    string       `json:"token"`
	Hostname string       `json:"hostname"`
	OS       string       `json:"os"`
	Version  string       `json:"version"` // of the agent
	IP       string       `json:"ip"`
	LastSeen time.Time    `json:"lastSeen"`
	Linux    bool         `json:"linux,omitempty"`    // it is a Linux that this server installed
	VirtIO   bool         `json:"virtio,omitempty"`   // it can start from a VirtIO drive
	VM       string       `json:"vm,omitempty"`       // UUID of the client's VM that it ran in last
	Features []string     `json:"features,omitempty"` // that a server had last
	Setup    *ServerSetup `json:"setup,omitempty"`    // what a server still gets
	From     *TemplateUse `json:"from,omitempty"`     // the template that a server was set up from
	Reading  *WinReading  `json:"reading,omitempty"`  // the settings of a server, as it told them last
	Wazuh    string       `json:"wazuh,omitempty"`    // version of the Wazuh agent that this server installed
	Jobs     []*WinRecord `json:"jobs"`               // oldest first
}

type winConn struct {
	*agentConn
	pump   sync.Mutex // one job is handed over at a time
	status *proto.WinStatus
	uuid   string    // of the PC or VM that it runs in
	setup  time.Time // when Windows was first seen without its setup running
	old    bool      // the agent is another version and replaces itself now
}

type winHub struct {
	mu sync.Mutex
	m  map[int]*winConn
}

func (h *winHub) get(id int) *winConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.m[id]
}

func (h *winHub) forget(id int) {
	h.mu.Lock()
	c := h.m[id]
	delete(h.m, id)
	h.mu.Unlock()
	if c != nil {
		c.ws.CloseNow()
	}
}

func (h *winHub) dropAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, c := range h.m {
		c.ws.CloseNow()
		delete(h.m, id)
	}
}

func (c *winConn) last() *proto.WinStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

// ---- the program ----

type agentFile struct {
	body []byte
	hash string
}

// winProgram reads the agent for Windows that comes with the server.
func (s *Server) winProgram() (b []byte, hash string, err error) { return s.agentProgram(false) }

func (s *Server) agentProgram(linux bool) (b []byte, hash string, err error) {
	s.winMu.Lock()
	defer s.winMu.Unlock()
	f, ok := s.winFile[linux]
	if !ok {
		p := s.cfg.WinAgent
		if linux {
			p = s.cfg.LinuxAgent
		}
		if f.body, err = os.ReadFile(p); err != nil {
			return nil, "", fmt.Errorf("this server has no agent for %s", systemName(linux))
		}
		f.hash = winagent.Hash(f.body)
		s.winFile[linux] = f
	}
	return f.body, f.hash, nil
}

func systemName(linux bool) string {
	if linux {
		return "Linux"
	}
	return "Windows"
}

// system names what runs on a client with our agent, for messages.
func (p *WinPC) system() string { return systemName(p != nil && p.Linux) }

func (s *Server) winConfig(st *State, token string) proto.WinAgentConfig {
	addr := st.Settings.IP()
	if _, port, _ := strings.Cut(s.cfg.HTTPSAddr, ":"); port != "" && port != "443" {
		addr += ":" + port
	}
	return proto.WinAgentConfig{Server: addr, Fingerprint: s.fingerprint(), EnrollKey: st.WinKey, Token: token, Domain: st.Settings.Domain}
}

// winSetup is the program that sets itself up for this server.
func (s *Server) winSetup() ([]byte, error) {
	b, _, err := s.winProgram()
	if err != nil {
		return nil, err
	}
	return winagent.AppendConfig(b, s.winConfig(s.store.Get(), ""))
}

// handleWinProgram gives the bare program to PCs that update themselves, and
// to a client that installs Windows.
func (s *Server) handleWinProgram(w http.ResponseWriter, r *http.Request) {
	t, st := bearer(r), s.store.Get()
	if !tokenRE.MatchString(t) || t != st.WinKey && !slices.ContainsFunc(st.Clients, func(c *Client) bool {
		return c.Token == t || c.Windows != nil && c.Windows.Token == t
	}) {
		http.Error(w, "unknown key", http.StatusForbidden)
		return
	}
	b, _, err := s.agentProgram(r.URL.Query().Get("system") == "linux")
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Write(b)
}

// handleWinSetup serves the command that the web interface shows. That
// command has the checksum, so this needs no encryption.
func (s *Server) handleWinSetup(w http.ResponseWriter, r *http.Request) {
	if k := s.store.Get().WinKey; k == "" || r.PathValue("key") != k {
		http.NotFound(w, r)
		return
	}
	s.sendWinSetup(w)
}

func (s *Server) sendWinSetup(w http.ResponseWriter) {
	b, err := s.winSetup()
	if err != nil {
		httpError(w, http.StatusNotFound, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", `attachment; filename="`+proto.WinAgentFile+`"`)
	w.Write(b)
}

// ---- the connection ----

// enroll finds or creates the client that an agent belongs to.
func enroll(st *State, h *proto.WinHello, token, ip string) (*Client, bool, error) {
	var c *Client
	if tokenRE.MatchString(token) {
		for _, x := range st.Clients {
			if x.Windows != nil && x.Windows.Token == token {
				c = x
			}
		}
	}
	created := false
	if c == nil {
		if st.WinKey == "" || h.EnrollKey != st.WinKey {
			return nil, false, errors.New("this agent is not known here. Set it up again with a new download from this server")
		}
		macs := helloMACs(&proto.Hello{MAC: strings.Join(h.MACs[:min(1, len(h.MACs))], ""), Inventory: proto.Inventory{NICs: macNICs(h.MACs)}})
		if len(macs) == 0 {
			return nil, false, errors.New("the PC reported no network adapter")
		}
		h.UUID = strings.ToLower(h.UUID)
		var shared bool
		if c = vmClient(st, h.UUID); c == nil {
			c, shared = findClient(st, h.UUID, macs)
		}
		if c == nil {
			c = newClient(st, h.UUID, macs, shared, time.Now())
			c.VM.Disks, c.VM.NICs, c.VM.Firmware = []proto.VMDisk{}, []proto.VMNIC{}, "bios"
			created = true
		}
		if c.Windows == nil {
			c.Windows = &WinPC{}
		}
		if c.Windows.Token == "" {
			c.Windows.Token = randomHex(16)
		}
	}
	p := c.Windows
	p.Linux = h.Linux
	if r := c.vmByUUID(h.UUID); r != nil && r.Config.UUID != p.VM {
		p.VM, p.VirtIO = r.Config.UUID, false // it tells in a moment whether it has the drivers
	}
	p.Hostname, p.OS, p.Version, p.IP, p.LastSeen = clip(h.Hostname, 64), clip(h.OS, 200), clip(h.Version, 64), ip, time.Now()
	return c, created, nil
}

func (c *Client) vmByUUID(uuid string) *vmRef {
	for _, r := range c.vms() {
		if r.Config.UUID != "" && strings.EqualFold(r.Config.UUID, uuid) {
			return &r
		}
	}
	return nil
}

// otherAgent refuses the agent of a second VM of the same client, because a
// client has one Windows or Linux with an agent. That in the main VM goes first.
func (s *Server) otherAgent(st *State, h *proto.WinHello) error {
	c := vmClient(st, h.UUID)
	if c == nil {
		return nil
	}
	have := s.win.get(c.ID)
	if have == nil || strings.EqualFold(have.uuid, h.UUID) || strings.EqualFold(c.usualVM().Config.UUID, h.UUID) {
		return nil
	}
	if r := c.vmByUUID(have.uuid); r != nil && s.hub.get(c.ID).runs(r.ID) != nil {
		return fmt.Errorf("the agent in the VM %s of %s is connected already", r.Name, c.Name)
	}
	return nil
}

// vmClient finds the client one of whose VMs has this UUID: somebody installed that
// system inside the VM, and set up the agent there.
func vmClient(st *State, uuid string) *Client {
	if usableUUID(uuid) {
		for _, c := range st.Clients {
			if r := c.vmByUUID(uuid); r != nil && r.Home == nil { // the agent of a guest stays with its own client
				return c
			}
		}
	}
	return nil
}

func macNICs(l []string) []proto.NIC {
	var out []proto.NIC
	for _, m := range l {
		out = append(out, proto.NIC{MAC: m})
	}
	return out
}

func clip(s string, n int) string {
	s = strings.ToValidUTF8(s, "")
	if len(s) > n {
		s = strings.ToValidUTF8(s[:n], "")
	}
	return s
}

func (s *Server) handleWinAgent(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(4 << 20)
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	hctx, hcancel := context.WithTimeout(ctx, 20*time.Second)
	defer hcancel()
	var msg proto.Message
	var hello proto.WinHello
	if wsjson.Read(hctx, ws, &msg) != nil || msg.Type != proto.MsgHello || json.Unmarshal(msg.Data, &hello) != nil {
		ws.Close(websocket.StatusPolicyViolation, "expected hello")
		return
	}
	token, ip := bearer(r), remoteIP(r)
	var wel proto.WinWelcome
	created := false
	err = s.store.Update(func(st *State) error {
		if err := s.otherAgent(st, &hello); err != nil {
			return err
		}
		c, isNew, err := enroll(st, &hello, token, ip)
		if err != nil {
			return err
		}
		created = isNew
		if s.hub.get(c.ID) == nil && !st.isAway(c.ID, hello.UUID) {
			c.LastIP = ip // its DNS name follows
		}
		wel = proto.WinWelcome{ClientID: c.ID, Name: c.Name, Domain: st.Settings.Domain}
		if c.Windows.Token != token {
			wel.Token = c.Windows.Token
		}
		return nil
	})
	if err != nil {
		wsjson.Write(ctx, ws, proto.Message{Type: proto.MsgWelcome, Err: err.Error()})
		ws.Close(websocket.StatusPolicyViolation, "refused")
		return
	}
	if !hello.Linux {
		wel.Screen = s.vmScreen(wel.ClientID, hello.UUID)
	}
	s.changed()
	_, wel.SHA256, _ = s.agentProgram(hello.Linux)
	b, _ := json.Marshal(wel)
	if wsjson.Write(ctx, ws, proto.Message{Type: proto.MsgWelcome, Data: b}) != nil {
		return
	}
	id := wel.ClientID
	conn := &winConn{uuid: strings.ToLower(hello.UUID), old: hello.SHA256 != "" && wel.SHA256 != "" && hello.SHA256 != wel.SHA256, agentConn: &agentConn{ws: ws, mode: "windows", ip: ip, version: hello.Version, since: time.Now(), pending: map[string]chan proto.Message{}, log: s.events}}
	s.win.mu.Lock()
	old := s.win.m[id]
	s.win.m[id] = conn
	s.win.mu.Unlock()
	if old != nil {
		old.ws.CloseNow()
	}
	defer func() {
		conn.mu.Lock()
		conn.closed = true
		for k, ch := range conn.pending {
			close(ch)
			delete(conn.pending, k)
		}
		conn.mu.Unlock()
		if s.win.get(id) == conn && s.ctx.Err() == nil {
			s.store.Update(func(st *State) error {
				if c := st.client(id); c != nil && c.Windows != nil {
					c.Windows.LastSeen = time.Now()
				}
				return nil
			})
			s.events.add(ctx, id, systemName(hello.Linux)+" disconnected", nil)
		}
		s.win.mu.Lock()
		if s.win.m[id] == conn {
			delete(s.win.m, id)
		}
		s.win.mu.Unlock()
	}()
	what := systemName(hello.Linux) + " connected"
	if created {
		what = "New client found, a PC that runs " + systemName(hello.Linux)
	}
	s.events.add(ctx, id, what, nil)
	go s.keepAlive(ctx, cancel, ws)
	for {
		var in proto.Message
		if err := wsjson.Read(ctx, ws, &in); err != nil {
			return
		}
		switch in.Type {
		case proto.MsgStatus:
			var st proto.WinStatus
			if json.Unmarshal(in.Data, &st) != nil {
				continue
			}
			conn.mu.Lock()
			conn.status = &st
			if st.Setup {
				conn.setup = time.Time{}
			} else if conn.setup.IsZero() {
				conn.setup = time.Now()
			}
			conn.mu.Unlock()
			if s.hub.get(id) == nil && s.windowsOnline(id) { // otherwise Windows runs in the client's own VM
				s.hub.record(id, &proto.Status{Host: proto.HostStatus{CPUPercent: st.CPUPercent, MemUsed: st.MemUsed}, VM: proto.VMStatus{State: proto.VMStopped}})
			}
			if c := s.store.Get().client(id); c != nil && c.Windows != nil && c.Windows.VirtIO != st.VirtIO {
				s.store.Update(func(x *State) error {
					if c := x.client(id); c != nil && c.Windows != nil {
						c.Windows.VirtIO = st.VirtIO
					}
					return nil
				})
			}
			s.windowsSeen(id, time.Duration(st.UptimeSec)*time.Second)
			s.winDeployed(id, conn)
			s.trackWinJob(id, conn, st.Job)
			s.settleDeploy(id)
			go s.pumpWindows(id)
		case proto.MsgTrace:
			var t proto.Trace
			if json.Unmarshal(in.Data, &t) == nil {
				s.windowsTrace(id, &t)
			}
		case proto.MsgResult:
			conn.mu.Lock()
			if ch := conn.pending[in.ID]; ch != nil {
				ch <- in
				delete(conn.pending, in.ID)
			}
			conn.mu.Unlock()
		}
	}
}

// winCommand sends a command to the Windows on a client.
func (s *Server) winCommand(ctx context.Context, id int, name string, data any) error {
	c := s.win.get(id)
	if c == nil {
		return errors.New(s.runs(id) + " on this client is not connected")
	}
	ctx, cancel := context.WithTimeout(values(s.ctx, ctx), 30*time.Second)
	defer cancel()
	return c.call(ctx, name, data)
}

// windowsTrace puts the commands of a job where they belong.
func (s *Server) windowsTrace(id int, t *proto.Trace) {
	c := s.store.Get().client(id)
	if job, ok := strings.CutPrefix(t.Key, "job:"); ok {
		r := c.winJob(job)
		if r == nil {
			return
		}
		t.Key = r.task()
	}
	where := s.runs(id)
	if s.hub.get(id) != nil {
		where += " in the VM"
	}
	s.events.heard(where, t)
}

func (c *Client) winJob(job string) *WinRecord {
	if c == nil {
		return nil
	}
	return c.Windows.job(job)
}

// task is what the task of a job follows. A job of an installation is a step there.
func (r *WinRecord) task() string {
	if r.Deploy != "" {
		return "deploy:" + r.Deploy
	}
	return "win:" + r.Job.ID
}

// beginWinJob makes the task of a job that waits for its PC.
func (s *Server) beginWinJob(ctx context.Context, id int, r *WinRecord) {
	if _, _, ok := s.events.of(ctx, r.task()); ok || r.Deploy != "" {
		return
	}
	_, t := s.events.begin(apart(ctx), id, r.Name)
	t.progress(0, "Waits for "+s.runs(id))
	t.follow(r.task())
}

// winJobSteps shows how far a job is. In an installation it is one step.
func (s *Server) winJobSteps(r *WinRecord, j *proto.WinJobStatus) {
	_, t, ok := s.events.of(s.ctx, r.task())
	if !ok || r.Deploy != "" || len(j.Items) == 0 {
		return
	}
	l := make([]TaskStep, len(j.Items))
	for i, x := range j.Items {
		l[i] = TaskStep{Name: cmp.Or(x.Name, x.ID), State: x.State, Note: x.Detail}
		if x.State == proto.JobFailed {
			l[i].Error, l[i].Note = x.Detail, ""
		}
	}
	t.setSteps(l)
}

// runs names the system on a client that has our agent.
func (s *Server) runs(id int) string {
	if c := s.store.Get().client(id); c != nil {
		return c.Windows.system()
	}
	return "Windows"
}

// windowsOnline says whether the client runs a Windows that listens to us.
func (s *Server) windowsOnline(id int) bool {
	w := s.win.get(id)
	return w != nil && !s.store.Get().isAway(id, w.uuid) // that one runs in a VM on another client
}

// windowsPower restarts Windows or turns the PC off. People who are signed in
// get a minute to save their work. Without force it refuses while a job runs.
func (s *Server) windowsPower(ctx context.Context, id int, restart, force bool) error {
	what := "Shut down " + s.runs(id)
	if restart {
		what = "Restart " + s.runs(id)
	}
	ctx, t := s.events.begin(ctx, id, what)
	err := func() error {
		if c := s.store.Get().client(id); c != nil && c.Windows.running() != nil && !force {
			return errors.New("a job is still running on this PC")
		}
		p := proto.WinPower{Restart: restart, Delay: 3}
		if c := s.win.get(id); c != nil {
			if st := c.last(); st != nil && len(st.Users) > 0 {
				p.Delay = 60
			}
		}
		return s.winCommand(ctx, id, proto.CmdWinPower, p)
	}()
	t.end(err)
	return err
}

// winDeployed finishes an installation once Windows has set itself up. With an
// automatic sign-in that is when the first sign-in has done its work, which
// Windows reports itself. The time limit is for the case that it could not.
func (s *Server) winDeployed(id int, conn *winConn) {
	c := s.store.Get().client(id)
	if c == nil || c.Deploy == nil || c.Deploy.Stage != DeployStarting {
		return
	}
	conn.mu.Lock()
	since := conn.setup
	conn.mu.Unlock()
	if since.IsZero() || c.Deploy.SignsIn && time.Since(since) < 15*time.Minute {
		return
	}
	s.deployReady(id, c.Deploy.ID)
}

// deployReady notes that Windows has set itself up, and puts the updates and
// the software in line.
func (s *Server) deployReady(id int, deploy string) {
	var problem error
	err := s.updateDeploy(id, deploy, func(c *Client, d *Deploy) error {
		if d.Stage != DeployStarting {
			return errors.New("not starting")
		}
		d.stage(DeployReady)
		return nil
	})
	if err != nil {
		return
	}
	ctx := s.ofDeploy(id)
	if ctx == s.ctx { // of a version without the task list
		s.events.add(ctx, id, s.store.Get().client(id).Deploy.system()+" is ready", nil)
	} else {
		s.events.add(ctx, id, stepFirst, nil)
	}
	st := s.store.Get()
	err = s.updateDeploy(id, deploy, func(c *Client, d *Deploy) error {
		var jobs []*WinRecord
		jobs, problem = d.jobs(st.Software)
		jobs, err := st.splitWazuh(jobs, d.linux())
		if problem = errors.Join(problem, err); len(jobs) == 0 {
			return nil
		}
		if c.Windows == nil {
			problem = errors.New("the agent is missing")
			return nil
		}
		c.Windows.Setup, d.Server = d.Server, nil
		for _, j := range jobs {
			j.Deploy, j.Linux = d.ID, d.linux()
			c.Windows.add(j)
		}
		d.stage(DeployFinishing)
		return nil
	})
	if err = errors.Join(err, problem); err != nil {
		s.events.add(ctx, id, "Install updates and software", err)
	}
	s.endDeploy(id) // when nothing is left to do
	go s.pumpWindows(id)
}

// jobs are what a new Windows gets, in this order: updates from files, so that
// Windows Update doesn't load them again, then Windows Update, then software.
func (d *Deploy) jobs(sw *Software) ([]*WinRecord, error) {
	var out []*WinRecord
	var err error
	var last []*WinRecord
	if d.linux() {
		return d.Linux.jobs(), nil
	}
	if d.Server != nil { // updates come after the roles, because they also change those
		out, last = d.Server.jobs()
	}
	files := sw.updateFiles(d.UpdateFiles)
	var rest []proto.WinPackage
	name := ""
	if d.Software != "" {
		if l := sw.list(d.Software); l == nil {
			err = errors.New("the package list was removed")
		} else {
			name = "Package list " + l.Name
			for _, p := range sw.packages(l.Packages) {
				if !p.IsUpdate() {
					rest = append(rest, p)
				} else if !slices.ContainsFunc(files, func(x proto.WinPackage) bool { return x.ID == p.ID }) {
					files = append(files, p)
				}
			}
		}
	}
	if len(files) > 0 {
		out = append(out, &WinRecord{Name: "Update files", Job: proto.WinJob{Kind: proto.WinSoftware, Packages: files, Restart: proto.RestartAlways}})
	}
	if d.Updates != nil {
		out = append(out, &WinRecord{Name: "Windows updates", Job: proto.WinJob{Kind: proto.WinUpdates, Updates: d.Updates}})
	}
	out = append(out, last...)
	if len(rest) > 0 {
		out = append(out, &WinRecord{Name: name, Job: proto.WinJob{Kind: proto.WinSoftware, Packages: rest, Restart: proto.RestartAuto}})
	}
	return out, err
}

// settleDeploy ends an installation when its updates and software are done.
func (s *Server) settleDeploy(id int) {
	done := func(c *Client) bool {
		return c != nil && c.Deploy != nil && c.Deploy.Stage == DeployFinishing && (c.Windows == nil ||
			!slices.ContainsFunc(c.Windows.Jobs, func(r *WinRecord) bool { return r.Deploy == c.Deploy.ID && r.open() }))
	}
	c := s.store.Get().client(id)
	if !done(c) {
		return
	}
	if s.updateDeploy(id, c.Deploy.ID, func(c *Client, d *Deploy) error {
		if !done(c) {
			return errors.New("not done")
		}
		d.stage(DeployReady)
		return nil
	}) == nil {
		s.endDeploy(id)
	}
}

// handleWinFile hands out a file that belongs to the PC's running job.
func (s *Server) handleWinFile(w http.ResponseWriter, r *http.Request) {
	t, st := bearer(r), s.store.Get()
	f := proto.WinFile{Storage: r.PathValue("storage"), Path: r.PathValue("path")}
	i := slices.IndexFunc(st.Clients, func(c *Client) bool {
		if c.Windows == nil || !tokenRE.MatchString(t) || c.Windows.Token != t {
			return false
		}
		j := c.Windows.running()
		return j != nil && slices.ContainsFunc(j.Job.Packages, func(p proto.WinPackage) bool { return slices.Contains(p.Files, f) })
	})
	if i < 0 {
		http.Error(w, "this PC has no job that needs the file", http.StatusForbidden)
		return
	}
	x := st.storage(f.Storage)
	if x == nil {
		http.Error(w, "the storage was removed from the server", http.StatusNotFound)
		return
	}
	if l := s.storage.Live(x.ID); !l.Online {
		http.Error(w, fmt.Sprintf("storage %q is not available: %s", x.Name, l.Error), http.StatusServiceUnavailable)
		return
	}
	root, err := os.OpenRoot(filepath.Join(s.cfg.StorageDir, x.ID))
	if err != nil {
		http.Error(w, "the storage can't be read", http.StatusServiceUnavailable)
		return
	}
	defer root.Close()
	file, err := root.Open(f.Path)
	if errors.Is(err, os.ErrNotExist) {
		http.Error(w, fmt.Sprintf("it is not on storage %q any more", x.Name), http.StatusNotFound)
		return
	}
	var fi os.FileInfo
	if err == nil {
		defer file.Close()
		fi, err = file.Stat()
	}
	if err != nil || !fi.Mode().IsRegular() {
		http.Error(w, "the file can't be read", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", fi.ModTime(), file)
}

// ---- jobs ----

// WinRecord is a job for one PC and what became of it.
type WinRecord struct {
	Job      proto.WinJob       `json:"job"`
	Name     string             `json:"name"`
	Status   proto.WinJobStatus `json:"status"` // its state is "waiting" until the PC has the job
	Created  time.Time          `json:"created"`
	Started  time.Time          `json:"started"`
	Finished time.Time          `json:"finished"`
	Deploy   string             `json:"deploy,omitempty"` // part of this installation
	// AfterStart lets the job wait for a start of Windows after Created.
	AfterStart bool     `json:"afterStart,omitempty"`
	Linux      bool     `json:"linux,omitempty"` // for a client with two systems: the one it was made for
	Round      int      `json:"round,omitempty"`
	Read       *ReadFor `json:"read,omitempty"` // what the settings of a server are read for
	Last       bool     `json:"last,omitempty"` // nothing follows it: its installation was canceled
}

const (
	keepWinJobs   = 20
	maxWinWaiting = 10
	maxRounds     = 4 // searches for updates after a restart
	setupRounds   = 8 // the same in a new Windows
)

func (p *WinPC) running() *WinRecord {
	if p == nil {
		return nil
	}
	for _, r := range p.Jobs {
		if r.Status.State == proto.JobRunning {
			return r
		}
	}
	return nil
}

func (p *WinPC) job(id string) *WinRecord {
	if p == nil {
		return nil
	}
	for _, r := range p.Jobs {
		if r.Job.ID == id {
			return r
		}
	}
	return nil
}

func (r *WinRecord) open() bool {
	return r.Status.State == proto.JobRunning || r.Status.State == proto.JobWaiting
}

// add puts a job in line, and drops the oldest finished ones.
func (p *WinPC) add(r *WinRecord) {
	r.Job.ID = randomHex(8)
	r.Created = time.Now()
	r.Status = proto.WinJobStatus{ID: r.Job.ID, Kind: r.Job.Kind, State: proto.JobWaiting}
	for _, x := range r.Job.Packages {
		r.Status.Items = append(r.Status.Items, proto.WinItem{ID: x.ID, Name: x.Name, State: proto.JobWaiting})
	}
	p.Jobs = append(p.Jobs, r)
	for i := 0; len(p.Jobs) > keepWinJobs && i < len(p.Jobs); {
		if p.Jobs[i].open() {
			i++
			continue
		}
		p.Jobs = slices.Delete(p.Jobs, i, i+1)
	}
}

// moveAfter takes r out of line and puts it right behind another one.
func (p *WinPC) moveAfter(r, other *WinRecord) {
	p.Jobs = slices.DeleteFunc(p.Jobs, func(x *WinRecord) bool { return x == r })
	p.Jobs = slices.Insert(p.Jobs, slices.Index(p.Jobs, other)+1, r)
}

// updateWinJob changes one record.
func (s *Server) updateWinJob(id int, job string, fn func(*WinPC, *WinRecord) error) error {
	return s.store.Update(func(st *State) error {
		c := st.client(id)
		if c == nil {
			return errors.New("no such client")
		}
		r := c.Windows.job(job)
		if r == nil {
			return errors.New("no such job")
		}
		return fn(c.Windows, r)
	})
}

// pumpWindows hands the next job to the PC when it is free.
func (s *Server) pumpWindows(id int) {
	conn := s.win.get(id)
	if conn == nil || !conn.pump.TryLock() {
		return
	}
	defer conn.pump.Unlock()
	st, c := conn.last(), s.store.Get().client(id)
	if st == nil || st.Setup || st.Job.Running() || c == nil || c.Windows.running() != nil || c.Windows == nil {
		return
	}
	if d := c.Deploy; d != nil && d.Stage == DeployStarting {
		return // the first sign-in still sets things up
	}
	if c.Waiting != nil {
		return // the PC is about to restart
	}
	if conn.old && time.Since(conn.since) < 10*time.Minute {
		return // the newer agent takes the job, as this one may not know all of it
	}
	started := time.Now().Add(-time.Duration(st.UptimeSec) * time.Second)
	if slices.ContainsFunc(c.Windows.Jobs, func(r *WinRecord) bool {
		return r.Status.Restart == proto.RestartStarted && r.Finished.After(started) && time.Since(r.Finished) < 10*time.Minute
	}) {
		return // it restarts any moment
	}
	now := s.store.Get()
	i := slices.IndexFunc(c.Windows.Jobs, func(r *WinRecord) bool {
		return r.Status.State == proto.JobWaiting && r.Linux == c.Windows.Linux && !(r.AfterStart && started.Before(r.Created)) && !s.wazuhWaits(now, r)
	})
	if i < 0 {
		return
	}
	r := c.Windows.Jobs[i]
	if s.updateWinJob(id, r.Job.ID, func(_ *WinPC, r *WinRecord) error {
		if r.Status.State != proto.JobWaiting {
			return errors.New("canceled")
		}
		r.Status.State, r.Started = proto.JobRunning, time.Now()
		return nil
	}) != nil {
		return
	}
	job := r.Job
	var err error
	s.beginWinJob(s.ctx, id, r)
	ctx, task, _ := s.events.of(s.ctx, r.task())
	if r.Deploy != "" {
		ctx, _ = s.events.begin(ctx, id, r.Name) // trackWinJob ends it
	} else {
		task.progress(0, "Running")
	}
	if strings.HasPrefix(job.Builtin, serverJob) {
		err = s.serverScript(id, &job)
	} else if strings.HasPrefix(job.Builtin, wazuhJob) {
		err = s.wazuhScript(ctx, c, &job, task)
	} else if job.Builtin == readBuiltin {
		job.Script = wintemplate.ReadScript(s.store.Get().Settings.IP())
	} else if job.Builtin != "" {
		if job.Script = builtinScript(job.Builtin, job.CheckOnly); job.Script == "" {
			err = errors.New("this server does not have this command any more")
		}
		if job.Builtin == virtioJob {
			err = s.testDrive(ctx, id, true)
		}
	}
	if err == nil {
		err = s.winCommand(ctx, id, proto.CmdWinJob, job)
	}
	if err == nil {
		return
	}
	// The agent takes the same job only once, so it can be sent again.
	s.updateWinJob(id, r.Job.ID, func(_ *WinPC, r *WinRecord) error {
		if s.win.get(id) == conn && s.ctx.Err() == nil {
			r.Status.State, r.Status.Error, r.Finished = proto.JobFailed, err.Error(), time.Now()
			s.endWinJob(id, r)
		} else {
			r.Status.State = proto.JobWaiting
		}
		return nil
	})
}

// endWinJob notes in the task list how a job ended.
func (s *Server) endWinJob(id int, r *WinRecord) {
	err := jobError(r.Status.State, r.Status.Error)
	if r.Deploy == "" && s.events.done(r.task(), err) {
		return
	}
	ctx, _, _ := s.events.of(s.ctx, r.task())
	s.events.add(ctx, id, r.Name, err)
}

// trackWinJob saves the outcome of a job once the PC reports it.
func (s *Server) trackWinJob(id int, conn *winConn, j *proto.WinJobStatus) {
	c := s.store.Get().client(id)
	if c == nil {
		return
	}
	r := c.Windows.running()
	if r != nil && j.Running() && j.ID == r.Job.ID {
		s.winJobSteps(r, j)
		return
	}
	if r == nil {
		return
	}
	if j == nil || j.ID != r.Job.ID {
		// The PC does not know it. While it is being handed over that is normal.
		if conn.pump.TryLock() {
			if cur := conn.last(); cur != nil && (cur.Job == nil || cur.Job.ID != r.Job.ID) && time.Since(r.Started) > 10*time.Second {
				s.updateWinJob(id, r.Job.ID, func(_ *WinPC, r *WinRecord) error { r.Status.State = proto.JobWaiting; return nil })
			}
			conn.pump.Unlock()
		}
		return
	}
	again, version := false, ""
	if v := s.store.Get().wazuh(); v != nil {
		version = v.Version
	}
	var ended, next *WinRecord
	err := s.updateWinJob(id, r.Job.ID, func(p *WinPC, r *WinRecord) error {
		if r.Status.State != proto.JobRunning {
			return errors.New("already finished")
		}
		r.Status, r.Finished = *j, time.Now()
		if strings.HasPrefix(r.Job.Builtin, wazuhJob) && j.State == proto.JobFailed {
			r.Status.Error = cmp.Or(failedLine(j.Output), r.Status.Error)
		}
		ended = r
		wazuhDone(p, r, version)
		done := slices.ContainsFunc(j.Items, func(x proto.WinItem) bool { return x.State == proto.JobPassed })
		// Some updates only show up after others were installed.
		restarts := j.Restart == proto.RestartStarted
		if u := r.Job.Updates; u != nil && !r.Last && !r.Linux && j.State != proto.JobCanceled {
			next = &WinRecord{Job: proto.WinJob{Kind: r.Job.Kind, Updates: u}, Name: "Windows updates, next round", AfterStart: restarts, Round: r.Round + 1, Deploy: r.Deploy}
			if restarts {
				next.Name = "Windows updates after the restart"
			}
			if r.Deploy == "" {
				again = restarts && done && next.Round < maxRounds
			} else {
				again = (restarts || done) && next.Round < setupRounds
			}
			if again {
				p.add(next)
				p.moveAfter(next, r)
			}
		}
		return nil
	})
	if err != nil {
		return
	}
	if strings.HasPrefix(r.Job.Builtin, serverJob) {
		s.store.Update(func(st *State) error {
			if c := st.client(id); c != nil && c.Windows != nil {
				serverStepDone(st, c, r, j)
			}
			return nil
		})
		s.changed()
	}
	if r.Job.Builtin == readBuiltin && j.State == proto.JobPassed {
		s.serverRead(id, r)
	}
	if r.Job.Builtin == virtioJob {
		go s.virtioPrepared(id, j.State == proto.JobPassed)
	}
	s.winJobSteps(ended, j)
	ctx, _, _ := s.events.of(s.ctx, r.task()) // who asked for it
	s.endWinJob(id, ended)
	if again {
		s.beginWinJob(ctx, id, next)
	}
	if r.Deploy != "" && j.State == proto.JobFailed {
		s.updateDeploy(id, r.Deploy, func(_ *Client, d *Deploy) error {
			n := len(d.Notes)
			for _, x := range j.Items {
				if x.State == proto.JobFailed && x.Detail != "" {
					d.Notes = append(d.Notes, x.Name+": "+x.Detail)
				}
			}
			if len(d.Notes) == n {
				d.Notes = append(d.Notes, r.Name+": "+j.Error)
			}
			return nil
		})
	}
}

// queueWindows puts the same job in line on several clients.
func (s *Server) queueWindows(ctx context.Context, clients []int, name string, job proto.WinJob) error {
	return s.queueJobs(ctx, clients, name, job, false)
}

// queueJobs is for one of the two systems: neither understands the other's commands.
func (s *Server) queueJobs(ctx context.Context, clients []int, name string, job proto.WinJob, linux bool) error {
	if len(clients) == 0 {
		return errors.New("choose at least one client")
	}
	slices.Sort(clients)
	clients = slices.Compact(clients)
	added := map[int]*WinRecord{}
	err := s.store.Update(func(st *State) error {
		clear(added)
		for _, id := range clients {
			c := st.client(id)
			if c == nil {
				return errors.New("no such client")
			}
			if c.Windows == nil || c.Windows.Token == "" {
				return fmt.Errorf("%s has no %s agent", c.Name, systemName(linux))
			}
			if c.Windows.Linux != linux {
				return fmt.Errorf("%s runs %s, so it can't do this", c.Name, c.Windows.system())
			}
			if builtin(job.Builtin) != nil && c.Windows.isServer() {
				return fmt.Errorf("%s runs Windows Server. The hardening commands are made for Windows 10 and 11", c.Name)
			}
			n := 0
			for _, r := range c.Windows.Jobs {
				if r.Status.State == proto.JobWaiting {
					n++
				}
			}
			if n >= maxWinWaiting {
				return fmt.Errorf("%s already has %d jobs waiting", c.Name, n)
			}
			added[id] = &WinRecord{Job: job, Name: name, Linux: linux}
			c.Windows.add(added[id])
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, id := range clients {
		s.beginWinJob(ctx, id, added[id])
		go s.pumpWindows(id)
	}
	return nil
}

func (s *Server) cancelWinJob(ctx context.Context, id int, job string) error {
	r := s.store.Get().client(id).Windows.job(job)
	if r == nil || !r.open() {
		return errors.New("this job is not running any more")
	}
	if r.Status.State == proto.JobRunning {
		return s.winCommand(ctx, id, proto.CmdWinCancel, proto.WinCancel{ID: job})
	}
	defer s.settleDeploy(id)
	err := s.updateWinJob(id, job, func(p *WinPC, r *WinRecord) error {
		if r.Status.State != proto.JobWaiting {
			return errors.New("this job has just started. Cancel it again")
		}
		r.Status.State, r.Finished = proto.JobCanceled, time.Now()
		p.forgetSetup()
		return nil
	})
	if err == nil {
		s.endWinJob(id, s.store.Get().client(id).winJob(job))
	}
	return err
}

// ---- views ----

type winJobView struct {
	ID       string         `json:"id"`
	Kind     string         `json:"kind"`
	Name     string         `json:"name"`
	State    string         `json:"state"`
	Step     string         `json:"step"`
	Error    string         `json:"error"`
	Restart  string         `json:"restart"`
	Created  time.Time      `json:"created"`
	Seconds  int64          `json:"seconds"`
	Counts   map[string]int `json:"counts"` // items by state
	AfterRun bool           `json:"afterStart"`
	Deploy   string         `json:"deploy"`
	VirtIO   bool           `json:"virtio"` // it prepares Windows for a VirtIO drive
}

type winView struct {
	Linux    bool             `json:"linux"`
	Online   bool             `json:"online"`
	Hostname string           `json:"hostname"`
	OS       string           `json:"os"`
	Version  string           `json:"version"`
	IP       string           `json:"ip"`
	LastSeen time.Time        `json:"lastSeen"`
	VirtIO   bool             `json:"virtio"`
	VMID     string           `json:"vmId"`     // the VM that it belongs to
	Server   bool             `json:"server"`   // it is a Windows Server
	Setup    bool             `json:"setup"`    // and still gets its roles
	Features []string         `json:"features"` // that it had last
	Status   *proto.WinStatus `json:"status"`   // without the job
	From     *TemplateUse     `json:"from"`     // the template that it was set up from
	ReadAt   time.Time        `json:"readAt"`   // when its settings were read
	Wazuh    string           `json:"wazuh"`    // version of its Wazuh agent
	Jobs     []winJobView     `json:"jobs"`     // newest first
}

// live is the record with the PC's current numbers.
func (r *WinRecord) live(c *winConn) *WinRecord {
	if c == nil || r.Status.State != proto.JobRunning {
		return r
	}
	st := c.last()
	if st == nil || st.Job == nil || st.Job.ID != r.Job.ID || !st.Job.Running() {
		return r
	}
	x := *r
	x.Status = *st.Job
	return &x
}

func (s *Server) winView(c *Client) *winView {
	p := c.Windows
	if p == nil || p.LastSeen.IsZero() {
		return nil // prepared for an installation, but never connected
	}
	conn := s.win.get(c.ID)
	v := &winView{Linux: p.Linux, Online: conn != nil, Hostname: p.Hostname, OS: p.OS, Version: p.Version, IP: p.IP, LastSeen: p.LastSeen, VirtIO: p.VirtIO, VMID: c.windowsVM().ID, Server: p.isServer(), Setup: p.Setup != nil, Features: p.Features, From: p.From, Wazuh: p.Wazuh, Jobs: []winJobView{}}
	if p.Reading != nil {
		v.ReadAt = p.Reading.At
	}
	if conn != nil {
		if st := conn.last(); st != nil {
			x := *st
			x.Job = nil
			v.Status = &x
		}
	}
	for _, r := range slices.Backward(p.Jobs) {
		r = r.live(conn)
		j := winJobView{ID: r.Job.ID, Kind: r.Job.Kind, Name: r.Name, State: r.Status.State, Step: r.Status.Step, Error: r.Status.Error, Restart: r.Status.Restart,
			Created: r.Created, Seconds: r.Status.Seconds, Counts: map[string]int{}, AfterRun: r.AfterStart, Deploy: r.Deploy, VirtIO: r.Job.VirtIO}
		for _, i := range r.Status.Items {
			j.Counts[i.State]++
		}
		v.Jobs = append(v.Jobs, j)
	}
	return v
}
