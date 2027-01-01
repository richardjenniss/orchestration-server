package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/winagent"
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
	Linux    bool         `json:"linux,omitempty"` // it is a Linux that this server installed
	Jobs     []*WinRecord `json:"jobs"`            // oldest first
}

type winConn struct {
	*agentConn
	pump   sync.Mutex // one job is handed over at a time
	status *proto.WinStatus
	setup  time.Time // when Windows was first seen without its setup running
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
		if c, shared = findClient(st, h.UUID, macs); c == nil {
			c = newClient(st, h.UUID, macs, shared, time.Now())
			c.VM.Disks, c.VM.NICs, c.VM.Boot, c.VM.Firmware = []proto.VMDisk{}, []proto.VMNIC{}, "iso", "bios"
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
	p.Hostname, p.OS, p.Version, p.IP, p.LastSeen = clip(h.Hostname, 64), clip(h.OS, 200), clip(h.Version, 64), ip, time.Now()
	return c, created, nil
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
		c, isNew, err := enroll(st, &hello, token, ip)
		if err != nil {
			return err
		}
		created = isNew
		if s.hub.get(c.ID) == nil {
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
	s.changed()
	_, wel.SHA256, _ = s.agentProgram(hello.Linux)
	b, _ := json.Marshal(wel)
	if wsjson.Write(ctx, ws, proto.Message{Type: proto.MsgWelcome, Data: b}) != nil {
		return
	}
	id := wel.ClientID
	conn := &winConn{agentConn: &agentConn{ws: ws, mode: "windows", ip: ip, version: hello.Version, since: time.Now(), pending: map[string]chan proto.Message{}}}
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
			s.events.add(id, systemName(hello.Linux)+" disconnected", nil)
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
	s.events.add(id, what, nil)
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
			if s.hub.get(id) == nil { // otherwise Windows runs in the client's own VM
				s.hub.record(id, &proto.Status{Host: proto.HostStatus{CPUPercent: st.CPUPercent, MemUsed: st.MemUsed}, VM: proto.VMStatus{State: proto.VMStopped}})
			}
			s.windowsSeen(id, time.Duration(st.UptimeSec)*time.Second)
			s.winDeployed(id, conn)
			s.trackWinJob(id, conn, st.Job)
			go s.pumpWindows(id)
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
func (s *Server) winCommand(id int, name string, data any) error {
	c := s.win.get(id)
	if c == nil {
		return errors.New(s.runs(id) + " on this client is not connected")
	}
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	return c.call(ctx, name, data)
}

// runs names the system on a client that has our agent.
func (s *Server) runs(id int) string {
	if c := s.store.Get().client(id); c != nil {
		return c.Windows.system()
	}
	return "Windows"
}

// windowsOnline says whether the client runs a Windows that listens to us.
func (s *Server) windowsOnline(id int) bool { return s.win.get(id) != nil }

// windowsPower restarts Windows or turns the PC off. People who are signed in
// get a minute to save their work. Without force it refuses while a job runs.
func (s *Server) windowsPower(id int, restart, force bool) error {
	what := "Shut down " + s.runs(id)
	if restart {
		what = "Restart " + s.runs(id)
	}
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
		return s.winCommand(id, proto.CmdWinPower, p)
	}()
	s.events.add(id, what, err)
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

// deployReady marks the installation as finished and starts with the software.
func (s *Server) deployReady(id int, deploy string) {
	var missing error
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
	s.events.add(id, s.store.Get().client(id).Deploy.system()+" is ready", nil)
	err = s.store.Update(func(st *State) error {
		c := st.client(id)
		if c == nil || c.Deploy == nil || c.Deploy.Software == "" {
			return nil
		}
		l := st.Software.list(c.Deploy.Software)
		if l == nil || c.Windows == nil {
			missing = errors.New("the package list was removed, or the agent is missing")
			return nil
		}
		j := &WinRecord{Job: proto.WinJob{Kind: proto.WinSoftware, Packages: st.Software.packages(l.Packages)}, Name: "Package list " + l.Name}
		if len(j.Job.Packages) == 0 {
			return nil
		}
		c.Windows.add(j)
		return nil
	})
	if err = errors.Join(err, missing); err != nil {
		s.events.add(id, "Install the package list", err)
		return
	}
	go s.pumpWindows(id)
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
	// AfterStart lets the job wait for a start of Windows after Created.
	AfterStart bool `json:"afterStart,omitempty"`
	Linux      bool `json:"linux,omitempty"` // for a client with two systems: the one it was made for
	Round      int  `json:"round,omitempty"`
}

const (
	keepWinJobs   = 20
	maxWinWaiting = 10
	maxRounds     = 4 // searches for updates after a restart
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
	started := time.Now().Add(-time.Duration(st.UptimeSec) * time.Second)
	i := slices.IndexFunc(c.Windows.Jobs, func(r *WinRecord) bool {
		return r.Status.State == proto.JobWaiting && r.Linux == c.Windows.Linux && !(r.AfterStart && started.Before(r.Created))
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
	err := s.winCommand(id, proto.CmdWinJob, r.Job)
	s.events.add(id, "Start: "+r.Name, err)
	if err == nil {
		return
	}
	// The agent takes the same job only once, so it can be sent again.
	s.updateWinJob(id, r.Job.ID, func(_ *WinPC, r *WinRecord) error {
		if s.win.get(id) == conn && s.ctx.Err() == nil {
			r.Status.State, r.Status.Error, r.Finished = proto.JobFailed, err.Error(), time.Now()
		} else {
			r.Status.State = proto.JobWaiting
		}
		return nil
	})
}

// trackWinJob saves the outcome of a job once the PC reports it.
func (s *Server) trackWinJob(id int, conn *winConn, j *proto.WinJobStatus) {
	c := s.store.Get().client(id)
	if c == nil {
		return
	}
	r := c.Windows.running()
	if r == nil || j.Running() && j.ID == r.Job.ID {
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
	again := false
	err := s.updateWinJob(id, r.Job.ID, func(p *WinPC, r *WinRecord) error {
		if r.Status.State != proto.JobRunning {
			return errors.New("already finished")
		}
		r.Status, r.Finished = *j, time.Now()
		done := slices.ContainsFunc(j.Items, func(x proto.WinItem) bool { return x.State == proto.JobPassed })
		if u := r.Job.Updates; u != nil && j.Restart == proto.RestartStarted && done && r.Round < maxRounds-1 {
			// Some updates only show up after others were installed.
			again = true
			p.add(&WinRecord{Job: proto.WinJob{Kind: r.Job.Kind, Updates: u}, Name: "Windows updates after the restart", AfterStart: true, Round: r.Round + 1})
		}
		return nil
	})
	if err != nil {
		return
	}
	switch j.State {
	case proto.JobPassed:
		s.events.add(id, r.Name+" finished", nil)
	case proto.JobCanceled:
		s.events.add(id, r.Name+" canceled", nil)
	default:
		s.events.add(id, r.Name, errors.New(j.Error))
	}
	if again {
		s.events.add(id, "Windows restarts, and then looks for more updates", nil)
	}
}

// queueWindows puts the same job in line on several clients.
func (s *Server) queueWindows(clients []int, name string, job proto.WinJob) error {
	return s.queueJobs(clients, name, job, false)
}

// queueJobs is for one of the two systems: neither understands the other's commands.
func (s *Server) queueJobs(clients []int, name string, job proto.WinJob, linux bool) error {
	if len(clients) == 0 {
		return errors.New("choose at least one client")
	}
	slices.Sort(clients)
	clients = slices.Compact(clients)
	err := s.store.Update(func(st *State) error {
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
			n := 0
			for _, r := range c.Windows.Jobs {
				if r.Status.State == proto.JobWaiting {
					n++
				}
			}
			if n >= maxWinWaiting {
				return fmt.Errorf("%s already has %d jobs waiting", c.Name, n)
			}
			c.Windows.add(&WinRecord{Job: job, Name: name, Linux: linux})
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, id := range clients {
		s.events.add(id, "Requested: "+name, nil)
		go s.pumpWindows(id)
	}
	return nil
}

func (s *Server) cancelWinJob(id int, job string) error {
	r := s.store.Get().client(id).Windows.job(job)
	if r == nil || !r.open() {
		return errors.New("this job is not running any more")
	}
	if r.Status.State == proto.JobRunning {
		return s.winCommand(id, proto.CmdWinCancel, proto.WinCancel{ID: job})
	}
	return s.updateWinJob(id, job, func(_ *WinPC, r *WinRecord) error {
		if r.Status.State != proto.JobWaiting {
			return errors.New("this job has just started. Cancel it again")
		}
		r.Status.State, r.Finished = proto.JobCanceled, time.Now()
		return nil
	})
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
}

type winView struct {
	Linux    bool             `json:"linux"`
	Online   bool             `json:"online"`
	Hostname string           `json:"hostname"`
	OS       string           `json:"os"`
	Version  string           `json:"version"`
	IP       string           `json:"ip"`
	LastSeen time.Time        `json:"lastSeen"`
	Status   *proto.WinStatus `json:"status"` // without the job
	Jobs     []winJobView     `json:"jobs"`   // newest first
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
	v := &winView{Linux: p.Linux, Online: conn != nil, Hostname: p.Hostname, OS: p.OS, Version: p.Version, IP: p.IP, LastSeen: p.LastSeen, Jobs: []winJobView{}}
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
			Created: r.Created, Seconds: r.Status.Seconds, Counts: map[string]int{}, AfterRun: r.AfterStart}
		for _, i := range r.Status.Items {
			j.Counts[i.State]++
		}
		v.Jobs = append(v.Jobs, j)
	}
	return v
}
