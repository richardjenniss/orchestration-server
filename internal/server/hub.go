package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Sample is one point of a client's graphs.
type Sample struct {
	T       int64   `json:"t"`
	HostCPU float64 `json:"hostCpu"`
	VMCPU   float64 `json:"vmCpu"`
	HostMem uint64  `json:"hostMem"`
	VMMem   uint64  `json:"vmMem"`
	Rx      float64 `json:"rx"`
	Tx      float64 `json:"tx"`
	Read    float64 `json:"read"`
	Write   float64 `json:"write"`
}

const (
	historyStep = 5 * time.Second
	historyLen  = 720 // one hour
)

type agentConn struct {
	ws             *websocket.Conn
	local          localMachine // in place of ws: this is the server itself
	mode           string
	ip             string
	version        string
	kernel         string
	once, fallback bool
	since          time.Time

	mu       sync.Mutex
	pending  map[string]chan proto.Message
	log      *eventLog // takes the commands that the agent reports
	closed   bool
	flow     string // the NetFlow settings that it was told, as JSON
	flowBusy bool
	ups      string // the UPSs that it reads, as JSON, see followUPS
	upsBusy  bool
	status   *proto.Status

	counted atomic.Bool // the menu on its monitor counts down, and nothing was started yet

	homeMu      sync.Mutex
	home        []byte // the remote terminal that it was told to show, see sendDesktops
	sensors     string // the list that it has, see followSensors
	sensorsBusy bool
	guard       []byte // what it was told to do when this server is gone, see guard.go
}

// gone tells that the client is not connected any more.
func (a *agentConn) gone() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.closed
}

type hub struct {
	mu      sync.Mutex
	conns   map[int]*agentConn
	history map[int][]Sample
	vms     map[vmKey][]Sample // the same for each VM
	tunnels map[string]chan net.Conn
}

func newHub() *hub {
	return &hub{conns: map[int]*agentConn{}, history: map[int][]Sample{}, vms: map[vmKey][]Sample{}, tunnels: map[string]chan net.Conn{}}
}

func (h *hub) get(id int) *agentConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.conns[id]
}

type vmKey struct {
	client int
	vm     string
}

func (h *hub) vmHistory(id int, vm string) []Sample {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]Sample{}, h.vms[vmKey{id, vm}]...)
}

func (h *hub) historyOf(id int) []Sample {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]Sample{}, h.history[id]...)
}

func (h *hub) forget(id int) {
	h.mu.Lock()
	c := h.conns[id]
	delete(h.conns, id)
	delete(h.history, id)
	for k := range h.vms {
		if k.client == id {
			delete(h.vms, k)
		}
	}
	h.mu.Unlock()
	if c != nil && c.local == nil {
		c.ws.CloseNow()
	}
}

func (h *hub) dropAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, c := range h.conns {
		if c.local != nil {
			continue
		}
		c.ws.CloseNow()
		delete(h.conns, id)
	}
}

func (h *hub) record(id int, st *proto.Status) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.history[id]
	now := time.Now()
	if n := len(l); n > 0 && now.UnixMilli()-l[n-1].T < historyStep.Milliseconds()-500 {
		return
	}
	s := Sample{T: now.UnixMilli(), HostCPU: st.Host.CPUPercent, HostMem: st.Host.MemUsed}
	add := func(l []Sample, s Sample) []Sample {
		l = append(l, s)
		if len(l) > historyLen {
			l = append([]Sample{}, l[len(l)-historyLen:]...)
		}
		return l
	}
	seen := map[vmKey]bool{}
	for _, v := range st.Running() {
		x := Sample{T: s.T, HostCPU: s.HostCPU, HostMem: s.HostMem, VMCPU: v.CPUPercent, VMMem: v.MemHost, Rx: v.NetRxPS, Tx: v.NetTxPS}
		if v.GuestInfo {
			x.VMMem = v.GuestTotal - min(v.GuestTotal, v.GuestAvail)
		}
		for _, d := range v.Disks {
			x.Read += d.ReadPS
			x.Write += d.WritePS
		}
		s.VMMem, s.Rx, s.Tx, s.Read, s.Write = s.VMMem+x.VMMem, s.Rx+x.Rx, s.Tx+x.Tx, s.Read+x.Read, s.Write+x.Write
		s.VMCPU = max(s.VMCPU, x.VMCPU) // each is of the VM's own cores
		k := vmKey{id, v.VMID}
		seen[k], h.vms[k] = true, add(h.vms[k], x)
	}
	for k, l := range h.vms { // one that is off now
		if k.client == id && !seen[k] {
			h.vms[k] = add(l, Sample{T: s.T, HostCPU: s.HostCPU, HostMem: s.HostMem})
			if !slices.ContainsFunc(h.vms[k], func(x Sample) bool { return x.VMMem > 0 }) {
				delete(h.vms, k)
			}
		}
	}
	h.history[id] = add(l, s)
}

var errOffline = errors.New("the client is not connected")

// call sends a command and waits for the client's answer.
func (c *agentConn) call(ctx context.Context, name string, data any) error {
	_, err := c.ask(ctx, name, data)
	return err
}

// ask is call for a command that is answered with data.
func (c *agentConn) ask(ctx context.Context, name string, data any) (json.RawMessage, error) {
	b, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	if c.local != nil {
		r, err := c.local.Do(ctx, name, b)
		st := c.local.Status()
		c.mu.Lock()
		c.status = &st
		c.mu.Unlock()
		return r, err
	}
	id := randomHex(8)
	ch := make(chan proto.Message, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errOffline
	}
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.pending, id); c.mu.Unlock() }()
	defer c.log.alias(ctx, "cmd:"+id)()
	if err := wsjson.Write(ctx, c.ws, proto.Message{Type: proto.MsgCommand, ID: id, Name: name, Data: b}); err != nil {
		return nil, errOffline
	}
	select {
	case r, ok := <-ch:
		if !ok {
			return nil, errors.New("the client disconnected before it answered")
		}
		if r.Err != "" {
			return nil, errors.New(r.Err)
		}
		return r.Data, nil
	case <-ctx.Done():
		return nil, errors.New("the client did not answer in time")
	}
}

func bearer(r *http.Request) string {
	t, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return t
}

func remoteIP(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return ""
	}
	return h
}

// handleAgent is the control connection of one client.
func (s *Server) handleAgent(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(8 << 20)
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()

	hctx, hcancel := context.WithTimeout(ctx, 20*time.Second)
	defer hcancel()
	var msg proto.Message
	var hello proto.Hello
	if wsjson.Read(hctx, ws, &msg) != nil || msg.Type != proto.MsgHello || json.Unmarshal(msg.Data, &hello) != nil {
		ws.Close(websocket.StatusPolicyViolation, "expected hello")
		return
	}
	token, ip := bearer(r), remoteIP(r)
	var reg registration
	err = s.store.Update(func(st *State) error {
		var err error
		reg, err = register(st, &hello, token, ip, time.Now())
		if err == nil && !reg.created && token != st.client(reg.id).Token {
			// Without the key it may update the inventory, but not push a
			// working hypervisor aside.
			if c := s.hub.get(reg.id); c != nil && c.mode != proto.ModeInventory {
				return errToken
			}
		}
		return err
	})
	if err != nil {
		wsjson.Write(ctx, ws, proto.Message{Type: proto.MsgWelcome, Err: err.Error()})
		ws.Close(websocket.StatusPolicyViolation, "refused")
		return
	}
	s.changed()
	st := s.store.Get()
	cl := st.client(reg.id)
	if cl == nil {
		return
	}
	wel := proto.Welcome{Own: st.ownScreen(cl), ClientID: cl.ID, Name: cl.Name, DNS: cl.DNS, Usual: proto.DNS{Servers: st.Settings.nameServers(), Search: st.Settings.Domain}, Display: cl.Display, Cards: cl.wantedCards()}
	mode := hello.Mode
	if reg.created && token != cl.Token {
		wel.Token = cl.Token
	} else if reg.mustBoot {
		mode = proto.ModeInventory // it has not shown its key, so it gets no work before the restart
	}
	if !reg.created && !reg.mustBoot && token == cl.Token {
		wel.KeepNet = s.netReport(cl.ID, &hello)
	}
	b, _ := json.Marshal(wel)
	if wsjson.Write(ctx, ws, proto.Message{Type: proto.MsgWelcome, Data: b}) != nil {
		return
	}

	conn := &agentConn{ws: ws, mode: mode, ip: ip, version: hello.Version, kernel: hello.Kernel, once: hello.Once, fallback: hello.Fallback, since: time.Now(), pending: map[string]chan proto.Message{}, log: s.events}
	if hello.FirstBoot {
		conn.home = []byte("null")
	}
	s.hub.mu.Lock()
	old := s.hub.conns[cl.ID]
	s.hub.conns[cl.ID] = conn
	s.hub.mu.Unlock()
	if old != nil {
		old.ws.CloseNow()
	}
	defer func() {
		conn.mu.Lock()
		conn.closed = true
		for id, ch := range conn.pending {
			close(ch)
			delete(conn.pending, id)
		}
		last := conn.status
		conn.mu.Unlock()
		if last != nil && last.Job.Running() {
			s.keepJob(cl.ID, last.Job) // the client may have crashed, and this tells in which test
		}
		s.hub.mu.Lock()
		current := s.hub.conns[cl.ID] == conn
		if current {
			delete(s.hub.conns, cl.ID)
		}
		s.hub.mu.Unlock()
		if current && s.ctx.Err() == nil {
			s.events.add(ctx, cl.ID, "Client disconnected", nil)
		}
	}()
	switch {
	case reg.created:
		s.events.add(ctx, cl.ID, "New client found, hardware inventory saved", nil)
	case mode == proto.ModeHypervisor:
		s.events.add(ctx, cl.ID, "Client connected as QEMU hypervisor", nil)
	case mode == proto.ModeStorage:
		s.events.add(ctx, cl.ID, "Client connected as iSCSI storage", nil)
	default:
		s.events.add(ctx, cl.ID, "Client connected and waiting, inventory updated", nil)
	}

	if hello.FirstBoot && cl.Picked != nil {
		s.store.Update(func(st *State) error { st.client(cl.ID).Picked = nil; return nil })
	}
	if hello.FirstBoot { // whatever VM and containers it had ended with the restart
		s.releaseAll(cl.ID)
	}
	if hello.Fallback && hello.FirstBoot {
		s.startFailed(cl.ID)
	}
	go s.keepAlive(ctx, cancel, ws)
	if !reg.mustBoot {
		go s.healthOnConnect(cl, &hello)
	}
	count := false // the menu on its monitor starts the usual VM after a while
	if reg.mustBoot {
		go s.command(ctx, cl.ID, "Restart client to load its own boot file", proto.CmdReboot, nil, 20*time.Second)
	} else if cl.Deploy.active() {
		s.deployOnConnect(cl, hello.Mode, hello.FirstBoot)
	} else if s.driveJobOnConnect(cl, &hello) {
	} else if mode == proto.ModeHypervisor {
		choice := cl.runs(conn)
		fresh := hello.FirstBoot && !hello.Fallback
		count = fresh && !hello.Once && cl.Menu.On && (bootsVM(choice) || showsDesktop(choice))
		if fresh && !count && !showsDesktop(choice) {
			go s.autoStart(ctx, cl, choice)
		}
		conn.counted.Store(count)
		if t := cl.onMonitor(conn); t != "" && fresh && cl.Menu.On && !count {
			go s.startDesktop(ctx, cl.ID, t)
		}
		if fresh {
			if count {
				choice = "" // the menu decides that
			}
			go s.startContainers(ctx, cl, choice)
		}
		if len(cl.Shares) > 0 {
			go s.sendShares(s.ctx, cl.ID, "")
		}
	} else if mode == proto.ModeStorage {
		go s.applySAN(ctx, cl.ID) // changes nothing when it exports them already
	}
	if cl.Menu.On || !hello.FirstBoot { // otherwise it has none that could be out of date
		go s.sendMenu(cl.ID, count, "")
	}

	if !reg.mustBoot {
		go s.sendDesktop(cl.ID, conn)
		if !hello.FirstBoot && mode == proto.ModeHypervisor {
			go s.repeatVLANs(cl.ID, conn)
		}
	}

	for {
		var in proto.Message
		if err := wsjson.Read(ctx, ws, &in); err != nil {
			return
		}
		switch in.Type {
		case proto.MsgStatus:
			var st proto.Status
			if json.Unmarshal(in.Data, &st) == nil {
				s.trackNet(cl.ID, st.NetTest)
				st.NetTest = st.NetTest.Short() // the pages get this every few seconds
				conn.mu.Lock()
				before := conn.status
				conn.status = &st
				conn.mu.Unlock()
				s.unlockReport(cl.ID, before, &st)
				s.vmReport(cl.ID, &st)
				s.hub.record(cl.ID, &st)
				s.installReport(cl.ID, st.Install)
				s.stopCanceled(cl.ID, st.Install)
				s.trackJob(cl.ID, st.Job)
				if before == nil { // the first one
					s.oldShares(cl.ID, st.Shares)
				}
			}
		case proto.MsgSensor:
			var e proto.SensorEvent
			if json.Unmarshal(in.Data, &e) == nil {
				s.usbSensed(cl.ID, &e)
			}
		case proto.MsgInventory:
			var inv proto.Inventory
			if json.Unmarshal(in.Data, &inv) == nil {
				s.updateInventory(cl.ID, &inv)
			}
		case proto.MsgNVRAM:
			var nv []byte
			if json.Unmarshal(in.Data, &nv) == nil && len(nv) <= 1<<20 {
				err := s.store.Update(func(st *State) error {
					if c := st.client(cl.ID); c != nil {
						if r := c.vm(in.Name); r != nil {
							r.NVRAM = nv
						}
					}
					return nil
				})
				if err != nil {
					s.events.add(ctx, cl.ID, "Save UEFI settings", err)
				}
			}
		case proto.MsgVMStore:
			var x proto.VMStore
			if json.Unmarshal(in.Data, &x) == nil {
				s.saveVMStore(cl.ID, &x)
			}
		case proto.MsgVMOff:
			var x proto.VMOff
			if json.Unmarshal(in.Data, &x) == nil {
				go s.turnedOff(cl.ID, x.VM)
			}
		case proto.MsgMenu:
			var m proto.MenuPick
			if json.Unmarshal(in.Data, &m) == nil {
				go s.menuPicked(cl.ID, m.ID)
			}
		case proto.MsgTerminalCerts:
			var l map[string]string
			if json.Unmarshal(in.Data, &l) == nil {
				s.learnCerts(cl.ID, in.Name, l)
			}
		case proto.MsgTrace:
			var t proto.Trace
			if json.Unmarshal(in.Data, &t) == nil {
				if ct, ok := strings.CutPrefix(t.Key, "ct:"); ok {
					t.Key = ctRef(cl.ID, ct)
				}
				s.events.heard("Client", &t)
			}
		case proto.MsgUPS:
			var l []proto.UPSReport
			if json.Unmarshal(in.Data, &l) == nil && !reg.mustBoot {
				s.upsReports(cl.ID, l)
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

func (s *Server) keepAlive(ctx context.Context, cancel func(), ws *websocket.Conn) {
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
		pctx, pc := context.WithTimeout(ctx, 10*time.Second)
		err := ws.Ping(pctx)
		pc()
		if err != nil {
			return
		}
	}
}

// command runs one command on a client and logs the outcome.
func (s *Server) command(ctx context.Context, id int, what, name string, data any, timeout time.Duration) error {
	ctx, t := s.events.begin(ctx, id, what)
	err := s.send(ctx, id, name, data, timeout)
	t.end(err)
	return err
}

// send is command without an entry in the task list. Of ctx it takes only the
// task, because a request can be over long before its command.
func (s *Server) send(ctx context.Context, id int, name string, data any, timeout time.Duration) error {
	c := s.hub.get(id)
	if c == nil {
		return errOffline
	}
	ctx, cancel := context.WithTimeout(values(s.ctx, ctx), timeout)
	defer cancel()
	return c.call(ctx, name, data)
}

// startVM starts the usual VM of a client.
func (s *Server) startVM(ctx context.Context, id int) error {
	c := s.store.Get().client(id)
	if c == nil {
		return errors.New("no such client")
	}
	if c.usualVM() == nil {
		return errNoVM
	}
	return s.startVMByID(ctx, id, c.usualVM().ID)
}

func (s *Server) startVMByID(ctx context.Context, id int, vm string) error {
	return s.startVMAnyway(ctx, id, vm, false)
}

// startVMAnyway starts a VM, with force also when the memory may be too small
// for those that run.
func (s *Server) startVMAnyway(ctx context.Context, id int, vm string, force bool) error {
	st := s.store.Get()
	c := st.client(id)
	if c == nil {
		return errors.New("no such client")
	}
	ctx = about(ctx, aboutVM(vm))
	what, ref := c.vmTask("Start VM", vm), c.vm(vm)
	fail := func(err error) error { s.events.add(ctx, id, what, err); return err }
	if ref == nil {
		return fail(errors.New("that VM does not exist any more"))
	}
	if g, _ := st.guestOf(id, vm); g != nil {
		return fail(fmt.Errorf("this VM is on %s now. Start it there, or return it first", g.Name))
	}
	if g := st.runsElsewhere(id, ref.Config.UUID); g != nil {
		return fail(fmt.Errorf("this VM still runs on %s, or that client was not shut down properly", g.Name))
	}
	if v := c.vm(vm); v != nil && v.Move != nil {
		return fail(errors.New("the disks of this VM are being copied to this client. It can start afterwards"))
	}
	if s.heldFor(id, &ref.Config) {
		return fail(errHeld)
	}
	if c.Deploy.vmDisk() && c.Deploy.vmID() == vm {
		return fail(errors.New("a system is being installed on this VM"))
	}
	a := s.hub.get(id)
	if a != nil && a.mode != proto.ModeHypervisor {
		return fail(errors.New("this client is not running the QEMU hypervisor. Assign it and restart the client"))
	}
	if a != nil && a.version != Version {
		return fail(fmt.Errorf("this client still runs version %s. Restart it, so that it loads the one of this server", a.version))
	}
	req := proto.StartVM{VMID: vm, Config: ref.Config, Console: st.console(c, a), Several: c.Several, Monitor: cmp.Or(c.Own.Size, c.LastMonitor), Unlock: st.unlockKeys(c, &ref.Config)}
	if h, hv := st.origin(c, vm); h != c {
		req.Unlock = st.unlockKeys(h, &h.vm(hv).Config)
	}
	if ref.Config.Firmware == "uefi" {
		req.NVRAM = *ref.vars(ref.Config.SecureBoot)
	}
	switch ref.Config.TPM {
	case proto.TPMVirtual:
		var err error
		if req.TPM, err = st.openTPM(ref.TPM); err != nil {
			return fail(err)
		}
	case proto.TPMHost:
		if err := st.checkHostTPM(c); err != nil {
			return fail(err)
		}
	}
	wait := 2 * time.Minute
	if g := ref.Config.GPU; g != nil {
		x := *g
		req.Config.GPU = &x
		if err := checkGPU(c, &req.Config); err != nil {
			return fail(err)
		}
		wait = 4 * time.Minute // all of its memory is made ready first
	}
	if !slices.ContainsFunc(ref.Config.Disks, func(d proto.VMDisk) bool { return !d.Empty() }) {
		return fail(errors.New("the VM has nothing to start from. Add a drive or insert a disc, under Hardware of the VM"))
	}
	if a := s.hub.get(id); a == nil {
		return fail(errOffline)
	}
	if id == hostID {
		if err := s.readyForVM(ctx, &ref.Config); err != nil {
			return fail(err)
		}
	}
	if err := s.lendable(ctx, id, vm); errors.Is(err, errLenderOff) {
		return s.wakeLender(ctx, id, vm, func(ctx context.Context) error { return s.startVMAnyway(ctx, id, vm, force) })
	} else if err != nil {
		return fail(err)
	}
	if err := s.takeStart(s.ctx, c); err != nil {
		return fail(err)
	}
	defer s.setStarting(id, false)
	l := s.hub.get(id).running()
	switch {
	case slices.ContainsFunc(l, func(x proto.VMStatus) bool { return x.VMID == vm }):
		return fail(errors.New("this VM is running already"))
	case len(l) > 0 && !c.Several:
		return fail(errors.New("a VM is already running on this client"))
	}
	if err := c.drivesFree(append(slices.Clone(l), st.lentVMs(c)...), vm, &ref.Config); err != nil {
		return fail(err)
	}
	if err := c.memoryFor(l, &ref.Config); err != nil && !force {
		return fail(err)
	}
	st = s.store.Get()
	if c = st.client(id); c == nil || c.vm(vm) == nil {
		return fail(errors.New("that VM does not exist any more"))
	}
	if c.copying() {
		if slices.ContainsFunc(st.Copies, func(x *DiskCopy) bool { return x.Job == c.Copy.ID && x.VM == vm && x.Start }) {
			return nil // it starts once its disk is copied
		}
		return fail(errors.New("a disk is being copied on this client"))
	}
	for _, p := range c.drivesIn(&ref.Config) {
		if x := c.shared(p); x != nil {
			return fail(fmt.Errorf("the drive %s of this VM is shared over the network. Stop sharing it first, under Hardware of the %s", x.DriveName, c.kind()))
		}
	}
	if a := s.hub.get(id); a != nil {
		if err := c.jobFree(a, &ref.Config); err != nil {
			return fail(errors.New("the VM can't start now: " + err.Error()))
		}
	}
	later, err := s.prepareCopies(ctx, id, vm)
	if err != nil {
		return fail(err)
	}
	if later {
		s.events.add(ctx, id, what+" waits until its disk is copied", nil)
		go s.menuNote(id, "The disk is being copied. The VM starts when that is done.")
		return nil
	}
	// A drive that was lent until now has to be back.
	if err := s.syncLends(ctx, id); err != nil {
		return fail(err)
	}
	if req.Sources, err = s.openDisks(id, vm, &ref.Config); err != nil {
		return fail(err)
	}
	err = s.command(ctx, id, what, proto.CmdVMStart, req, wait)
	if a := s.hub.get(id); err != nil && a != nil && a.runs(vm) == nil {
		s.releaseUses(id, ref.Config.UUID)
	} else if err == nil || a != nil {
		s.copiesPrepared(id, vm)
	}
	if err == nil && c.Several { // the next start has to know about this one
		s.until(s.ctx, 10*time.Second, func() bool { a := s.hub.get(id); return a == nil || a.runs(vm) != nil })
	}
	return err
}

// ---- console ----

// handleTunnel is dialled by the agent after a vnc.open command.
func (s *Server) handleTunnel(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	s.hub.mu.Lock()
	ch := s.hub.tunnels[id]
	delete(s.hub.tunnels, id)
	s.hub.mu.Unlock()
	if ch == nil {
		http.NotFound(w, r)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(-1)
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	nc := &doneConn{Conn: websocket.NetConn(ctx, ws, websocket.MessageBinary), done: make(chan struct{})}
	ch <- nc
	select {
	case <-nc.done:
	case <-ctx.Done():
	}
}

type doneConn struct {
	net.Conn
	once sync.Once
	done chan struct{}
}

func (d *doneConn) Close() error {
	err := d.Conn.Close()
	d.once.Do(func() { close(d.done) })
	return err
}

func (s *Server) handleConsole(w http.ResponseWriter, r *http.Request) {
	s.browserTunnel(w, r, proto.CmdVNCOpen, func(tunnel string) any {
		if r.URL.Query().Has("own") {
			return proto.VNCOpen{Tunnel: tunnel, Own: true}
		}
		id, _ := strconv.Atoi(r.PathValue("id"))
		return proto.VNCOpen{Tunnel: tunnel, VM: s.pickVM(id, r)}
	})
}

// browserTunnel connects a web browser with what the client opens for this command.
func (s *Server) browserTunnel(w http.ResponseWriter, r *http.Request, cmd string, data func(tunnel string) any) {
	id, ok := s.pathClient(w, r)
	if !ok {
		return
	}
	conn := s.hub.get(id)
	if conn == nil {
		httpError(w, http.StatusConflict, errOffline)
		return
	}
	cctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	agent, _, err := s.openTunnel(cctx, conn, cmd, data)
	if err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	defer agent.Close()
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"binary"}})
	if err != nil {
		return
	}
	ws.SetReadLimit(-1)
	browser := websocket.NetConn(s.ctx, ws, websocket.MessageBinary)
	defer browser.Close()
	proto.Pipe(browser, agent)
}
