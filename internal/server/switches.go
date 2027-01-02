package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/netscan"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/switches"
)

// The ports of network switches follow the VLANs of VMs and containers. Each
// adapter with VMNIC.Switch wants its VLAN with a tag on the port of its client.
// The network map knows that port from the addresses that the switches see.
// followSwitches compares what is wanted with what is set, whenever settings
// change, a client moves to another port, or a switch comes back.

const (
	switchEvery  = 10 * time.Second // reading a switch that is on the map only through its login
	switchLook   = 5 * time.Minute  // reading the others, whose traffic comes over SNMP
	switchCache  = 90 * time.Second // older answers are not used to look for a port
	maxSwitches  = 100
	maxPortVLANs = 20000
)

// SwitchLogin is how this server changes a switch, or all of a UniFi controller.
type SwitchLogin struct {
	ID string `json:"id"`
	switches.Login
	// Device is the network device that it belongs to. Empty when the switches
	// are only known from the login itself. Those are in Found.
	Device string       `json:"device,omitempty"`
	Found  []*NetDevice `json:"found,omitempty"`
}

// PortVLAN is a VLAN that this server has added to a port of a switch.
type PortVLAN struct {
	ID       string            `json:"id"`
	Login    string            `json:"login"`
	Switch   string            `json:"switch,omitempty"` // within the login
	Port     string            `json:"port"`             // its ID there
	VLAN     int               `json:"vlan"`
	Client   int               `json:"client"`
	Path     bool              `json:"path,omitempty"` // it is on the way to the router
	PortName string            `json:"portName"`
	Name     string            `json:"name"` // of the switch
	Was      map[string]string `json:"was,omitempty"`
	// Created says that the VLAN was new to the switch. With Auto, the port
	// carries every VLAN by itself, so there is nothing to take off the port.
	Created bool `json:"created,omitempty"`
	Auto    bool `json:"auto,omitempty"`
}

func (v *PortVLAN) key() portKey { return portKey{v.Login, v.Switch, v.Port, v.VLAN} }

type portKey struct {
	login, sw, port string
	vlan            int
}

// How far a port is.
const (
	markWorking = "working"
	markOK      = "ok"
	markFailed  = "failed"
)

type portMark struct {
	state, err string
}

// switchConn is the connection of a login. use allows one caller at a time.
type switchConn struct {
	use  sync.Mutex
	sw   switches.Switch
	with string // the login that it was opened with, as JSON

	// These belong to switchMap.mu.
	last []*switches.Device
	at   time.Time
	err  string
	next time.Time
	busy bool
}

type switchMap struct {
	mu    sync.Mutex
	conns map[string]*switchConn
	marks map[portKey]portMark
	work  sync.Mutex // one change at a time, except for the minute after it
	watch switchWaits
	open  func(context.Context, switches.Login) (switches.Switch, error) // switches.Open, but for tests
}

// switchWaits are the times of a change. Tests use shorter ones.
type switchWaits struct{ settle, watch, lost, step, undo time.Duration }

var defaultSwitchWaits = switchWaits{settle: 45 * time.Second, watch: time.Minute, lost: 25 * time.Second, step: 5 * time.Second, undo: 3 * time.Minute}

// ---- the settings ----

func (s *State) switchLogin(id string) *SwitchLogin {
	for _, l := range s.Switches {
		if l.ID == id {
			return l
		}
	}
	return nil
}

var switchIDRE = regexp.MustCompile(`^w[0-9a-f]{8}$`)

func (s *State) checkSwitches() error {
	seen := map[string]bool{}
	for _, l := range s.Switches {
		// Passwords are missing in a backup without one of its own, so only the rest counts.
		if l == nil || !switchIDRE.MatchString(l.ID) || seen[l.ID] || l.Kind == switches.KindSNMP && l.SNMP == nil {
			return errors.New("its list of switches is damaged")
		}
		seen[l.ID] = true
		for _, d := range l.Found {
			if d == nil || !netDevIDRE.MatchString(d.ID) || seen[d.ID] {
				return errors.New("its list of switches is damaged")
			}
			seen[d.ID] = true
		}
	}
	for _, v := range s.PortVLANs {
		if v == nil {
			return errors.New("its list of switch ports is damaged")
		}
	}
	return nil
}

// dropSwitches forgets logins. What was set on their ports stays there.
func (s *State) dropSwitches(gone func(*SwitchLogin) bool) {
	s.Switches = slices.DeleteFunc(s.Switches, gone)
	s.PortVLANs = slices.DeleteFunc(s.PortVLANs, func(v *PortVLAN) bool { return s.switchLogin(v.Login) == nil })
}

// withoutSwitchSecrets is for a backup without a password.
func withoutSwitchSecrets(l []*SwitchLogin) []*SwitchLogin {
	out := make([]*SwitchLogin, 0, len(l))
	for _, x := range l {
		y := *x
		y.Password, y.APIKey = "", ""
		if x.SNMP != nil {
			a := *x.SNMP
			a.Community, a.AuthKey, a.PrivKey = "", "", ""
			y.SNMP = &a
		}
		out = append(out, &y)
	}
	return out
}

// mapDevices are the switches and routers on the network map: those that answer
// SNMP, and those that a login found. One that is both is listed once.
func (s *State) mapDevices() []*NetDevice {
	var out []*NetDevice
	for _, d := range s.NetDevices {
		if d.OnMap {
			out = append(out, d)
		}
	}
	for _, l := range s.Switches {
		for _, d := range l.Found {
			if d.OnMap && !slices.ContainsFunc(out, func(x *NetDevice) bool { return x.Address != "" && x.Address == d.Address }) {
				out = append(out, d)
			}
		}
	}
	return out
}

func (s *State) mapDevice(id string) *NetDevice {
	if d := s.netDevice(id); d != nil {
		return d
	}
	for _, l := range s.Switches {
		for _, d := range l.Found {
			if d.ID == id {
				return d
			}
		}
	}
	return nil
}

// loginOf is the login that may change a device, and the ID of the device there.
func (s *State) loginOf(d *NetDevice) (*SwitchLogin, string) {
	for _, l := range s.Switches {
		if l.Device == d.ID {
			return l, ""
		}
	}
	for _, l := range s.Switches {
		for _, x := range l.Found {
			if x.ID == d.ID || d.Address != "" && x.Address == d.Address {
				return l, x.Switch
			}
		}
	}
	return nil, ""
}

// fedBy is the login whose answers the network map shows for a device, in place
// of SNMP. A device that is set up for SNMP too keeps that only for a MikroTik,
// because it counts more there.
func (s *State) fedBy(d *NetDevice) *SwitchLogin {
	l, _ := s.loginOf(d)
	if l == nil || l.Kind == switches.KindSNMP || l.Kind == switches.KindMikroTik && s.netDevice(d.ID) != nil {
		return nil
	}
	return l
}

// ---- reading ----

func (s *Server) switchConn(id string) *switchConn {
	m := &s.sw
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.conns == nil {
		m.conns, m.marks = map[string]*switchConn{}, map[portKey]portMark{}
	}
	if m.watch == (switchWaits{}) {
		m.watch = defaultSwitchWaits
	}
	c := m.conns[id]
	if c == nil {
		c = &switchConn{}
		m.conns[id] = c
	}
	return c
}

func (s *Server) openSwitch(ctx context.Context, l switches.Login) (switches.Switch, error) {
	if s.sw.open != nil {
		return s.sw.open(ctx, l)
	}
	return switches.Open(ctx, l)
}

// withSwitch calls f with the connection of a login.
func (s *Server) withSwitch(ctx context.Context, login string, f func(switches.Switch) error) error {
	l := s.store.Get().switchLogin(login)
	if l == nil {
		return errors.New("the access to this switch was removed")
	}
	c := s.switchConn(login)
	c.use.Lock()
	defer c.use.Unlock()
	b, _ := json.Marshal(l.Login)
	if c.sw != nil && c.with != string(b) {
		c.sw.Close()
		c.sw = nil
	}
	if c.sw == nil {
		x := l.Login
		if err := x.Validate(); err != nil {
			return fmt.Errorf("%w. Open the switch on the network map and enter its access again", err)
		}
		sw, err := s.openSwitch(ctx, x)
		if err != nil {
			return err
		}
		c.sw, c.with = sw, string(b)
	}
	err := f(c.sw)
	if err != nil { // the next one begins anew
		c.sw.Close()
		c.sw = nil
	}
	return err
}

// readSwitch asks a login for all its switches.
func (s *Server) readSwitch(ctx context.Context, login string) ([]*switches.Device, error) {
	var l []*switches.Device
	err := s.withSwitch(ctx, login, func(w switches.Switch) (err error) {
		l, err = w.Read(ctx)
		return err
	})
	s.keepSwitch(login, l, err)
	return l, err
}

func (s *Server) keepSwitch(login string, l []*switches.Device, err error) {
	c, m, now := s.switchConn(login), &s.sw, time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		c.err, c.next = err.Error(), now.Add(30*time.Second)
		return
	}
	for k, x := range m.marks {
		// After a restart it may have forgotten what was not saved there.
		if k.login == login && (c.err != "" && x.state == markFailed || x.state == markOK && !carried(l, k)) {
			delete(m.marks, k)
		}
	}
	c.last, c.at, c.err = l, now, ""
}

// watchSwitches reads the switches every now and then.
func (s *Server) watchSwitches() {
	t := time.NewTicker(switchEvery)
	defer t.Stop()
	for {
		s.pollSwitches()
		s.followSwitches(s.ctx)
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) pollSwitches() {
	st, now := s.store.Get(), time.Now()
	s.sw.mu.Lock()
	for id, c := range s.sw.conns {
		if st.switchLogin(id) == nil && !c.busy {
			delete(s.sw.conns, id)
			go func() {
				c.use.Lock()
				defer c.use.Unlock()
				if c.sw != nil {
					c.sw.Close()
				}
			}()
		}
	}
	s.sw.mu.Unlock()
	for _, l := range st.Switches {
		c := s.switchConn(l.ID)
		s.sw.mu.Lock()
		if c.busy || now.Before(c.next) {
			s.sw.mu.Unlock()
			continue
		}
		c.busy = true
		s.sw.mu.Unlock()
		go func() {
			ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
			defer cancel()
			d, err := s.readSwitch(ctx, l.ID)
			s.sw.mu.Lock()
			c.busy = false
			if err == nil {
				c.next = time.Now().Add(switchEvery * 4 / 5)
				if l.Kind == switches.KindSNMP || l.Kind == switches.KindMikroTik && l.Device != "" {
					c.next = time.Now().Add(switchLook)
				}
			}
			s.sw.mu.Unlock()
			if err == nil {
				s.foundSwitches(l.ID, d)
			}
			s.feedMap(l.ID, d, err)
		}()
	}
}

// foundSwitches keeps the list of a login's switches up to date.
func (s *Server) foundSwitches(login string, l []*switches.Device) {
	update := func(x *SwitchLogin) bool {
		if x == nil || x.Device != "" {
			return false
		}
		changed := false
		for _, d := range l {
			addr := cmp.Or(d.Address, x.Host())
			i := slices.IndexFunc(x.Found, func(n *NetDevice) bool { return n.Switch == d.ID })
			if i < 0 {
				x.Found = append(x.Found, &NetDevice{ID: "n" + randomHex(4), Switch: d.ID, OnMap: true})
				i = len(x.Found) - 1
			}
			if n := x.Found[i]; n.Name != d.Name || n.Model != d.Model || n.Address != addr {
				n.Name, n.Model, n.Address, changed = d.Name, d.Model, addr, true
			}
		}
		n := len(x.Found)
		x.Found = slices.DeleteFunc(x.Found, func(n *NetDevice) bool {
			return !slices.ContainsFunc(l, func(d *switches.Device) bool { return d.ID == n.Switch })
		})
		return changed || len(x.Found) != n
	}
	probe := s.store.Get().switchLogin(login)
	if probe == nil {
		return
	}
	// Most of the time nothing changed, and then nothing is written.
	y := *probe
	y.Found = nil
	for _, d := range probe.Found {
		x := *d
		y.Found = append(y.Found, &x)
	}
	if update(&y) {
		s.store.Update(func(st *State) error { update(st.switchLogin(login)); return nil })
	}
}

// feedMap gives the network map what a login says about its switches.
func (s *Server) feedMap(login string, l []*switches.Device, err error) {
	st, n, now := s.store.Get(), &s.net, time.Now()
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.devices == nil {
		n.devices = map[string]*polled{}
	}
	for _, d := range st.mapDevices() {
		x, id := st.loginOf(d)
		if x == nil || x.ID != login || st.fedBy(d) == nil {
			continue
		}
		p := n.devices[d.ID]
		if p == nil || p.mon != nil {
			p = &polled{a: d.Access}
			n.devices[d.ID] = p
		}
		if err != nil {
			p.err = err.Error()
			continue
		}
		i := slices.IndexFunc(l, func(y *switches.Device) bool { return y.ID == id })
		if i < 0 {
			p.err = "the controller doesn't know this switch any more"
			continue
		}
		y, last, dt := l[i], map[string][2]uint64{}, now.Sub(p.at).Seconds()
		p.ports = nil
		for k, q := range y.Ports {
			if q.ID == y.Router {
				continue
			}
			t := netscan.PortTraffic{Index: k + 1, Name: q.Name, Alias: q.Alias, Enabled: q.Enabled, Up: q.Up, SpeedMb: q.SpeedMb, Errors: q.Errors, Dropped: q.Drops, MACs: append([]string{}, q.MACs...)}
			if was, ok := p.last[q.ID]; ok && dt > 0 && q.RxBytes >= was[0] && q.TxBytes >= was[1] {
				t.InPS, t.OutPS = math.Round(float64(q.RxBytes-was[0])/dt), math.Round(float64(q.TxBytes-was[1])/dt)
			}
			last[q.ID] = [2]uint64{q.RxBytes, q.TxBytes}
			p.ports = append(p.ports, t)
		}
		p.at, p.err, p.last, p.own, p.name, p.model = now, "", last, y.Own, y.Name, y.Model
	}
}

// ---- where a VLAN is wanted ----

// portTarget is a port that has to carry a VLAN.
type portTarget struct {
	portKey
	device  string // of the network map
	name    string // of the switch
	label   string // of the port
	path    bool
	clients []int
}

func (t *portTarget) what() string { return t.label + " of " + t.name }

// vlanWant is an adapter whose switch is to follow.
type vlanWant struct {
	client  int
	kind    string // "vm" or "ct"
	id, mac string
	adapter string
	vlan    int
	router  bool
	found   bool         // the port of the client is known
	targets []portTarget // none when why is set
	why     string       // it can't be done
	hand    []string     // what somebody has to do on other switches
}

// switchWants lists them. They are not looked for yet.
func (s *State) switchWants() []vlanWant {
	var l []vlanWant
	add := func(c *Client, kind, id, mac, adapter string, v int, sw string) {
		if v != 0 && sw != "" {
			l = append(l, vlanWant{client: c.ID, kind: kind, id: id, mac: mac, adapter: adapter, vlan: v, router: sw == proto.SwitchRouter})
		}
	}
	for _, c := range s.machines() {
		for _, r := range c.VMs {
			if g, _ := s.guestOf(c.ID, r.ID); g != nil {
				continue // it counts where it is
			}
			for _, n := range r.Config.NICs {
				add(c, "vm", r.ID, n.MAC, n.Adapter, n.VLAN, n.Switch)
			}
		}
		for _, x := range c.Containers {
			for _, n := range x.Config.NICs {
				add(c, "ct", x.ID, n.MAC, n.Adapter, n.VLAN, n.Switch)
			}
		}
	}
	return l
}

// lookout is what is known about the switches at one moment.
type lookout struct {
	st     *State
	devs   map[string]*polled
	cables []netLink
	read   map[string][]*switches.Device
	errs   map[string]string
}

// look takes what the last answers said.
func (s *Server) look(st *State) *lookout {
	o := &lookout{st: st, devs: map[string]*polled{}, read: map[string][]*switches.Device{}, errs: map[string]string{}}
	s.net.mu.Lock()
	for id, p := range s.net.current(st, time.Now()) {
		x := *p // its slices are replaced and never changed
		o.devs[id] = &x
	}
	s.net.mu.Unlock()
	o.cables = between(o.devs)
	s.sw.mu.Lock()
	defer s.sw.mu.Unlock()
	for id, c := range s.sw.conns {
		o.read[id] = c.last
		if c.err != "" {
			o.errs[id] = c.err
		}
	}
	return o
}

func (o *lookout) device(login, id string) *switches.Device {
	for _, d := range o.read[login] {
		if d.ID == id {
			return d
		}
	}
	return nil
}

func (o *lookout) nameOf(dev string) string {
	n := ""
	if p := o.devs[dev]; p != nil {
		n = p.name
	}
	if d := o.st.mapDevice(dev); d != nil {
		n = cmp.Or(n, d.Name, d.Address)
		for id, p := range o.devs { // new UniFi switches are all called like their model
			if x := o.st.mapDevice(id); id != dev && p.name == n && x != nil && d.Address != "" {
				return fmt.Sprintf("%s (%s)", n, d.Address)
			}
		}
	}
	return n
}

func portLabel(name string) string {
	if _, err := strconv.Atoi(name); err == nil {
		return "Port " + name
	}
	return name
}

// target finds a port of the map in what its login says.
func (o *lookout) target(dev string, p *netscan.PortTraffic, vlan int, router bool) (portTarget, *switches.Device, *switches.Port, error) {
	t := portTarget{device: dev, name: o.nameOf(dev), label: portLabel(p.Name)}
	d := o.st.mapDevice(dev)
	if d == nil {
		return t, nil, nil, errors.New("the switch was removed from the network map")
	}
	l, id := o.st.loginOf(d)
	if l == nil {
		return t, nil, nil, fmt.Errorf("this server may only read %s. Open it on the network map and choose Allow changes", t.name)
	}
	x := o.device(l.ID, id)
	if x == nil {
		if e := o.errs[l.ID]; e != "" {
			return t, nil, nil, fmt.Errorf("%s can't be changed now: %s", t.name, e)
		}
		return t, nil, nil, fmt.Errorf("the ports of %s are still being read", t.name)
	}
	q := x.Find(p.Index, p.Name)
	if q != nil && router && q.Fixed != "" && x.Router != "" { // the router is this device itself
		q = x.Port(x.Router)
		t.label = "Router itself"
	}
	if q == nil {
		return t, nil, nil, fmt.Errorf("%s shows no VLANs for %s, so it can't be changed here", t.name, t.label)
	}
	t.portKey = portKey{l.ID, id, q.ID, vlan}
	return t, x, q, nil
}

// wayOut lists the ports between a switch and the router.
func (o *lookout) wayOut(from string) ([]place, error) {
	type hop struct {
		dev string
		way []place
	}
	named := func(dev, name string) *netscan.PortTraffic {
		if d := o.devs[dev]; d != nil {
			for i := range d.ports {
				if d.ports[i].Name == name {
					return &d.ports[i]
				}
			}
		}
		return nil
	}
	seen, next, roots := map[string]bool{from: true}, []hop{{dev: from}}, 0
	for _, d := range o.st.mapDevices() {
		if d.Uplink != "" {
			roots++
		}
	}
	if roots == 0 {
		return nil, errors.New("the way to the router is not known. Open the switch on the network map and choose its port to the internet")
	}
	for len(next) > 0 {
		h := next[0]
		next = next[1:]
		if d := o.st.mapDevice(h.dev); d != nil && d.Uplink != "" {
			if p := named(h.dev, d.Uplink); p != nil {
				return append(h.way, place{h.dev, p}), nil
			}
		}
		for _, c := range o.cables {
			a, ap, b, bp := c.Device, c.Port, c.Peer, c.PeerPort
			if b == h.dev {
				a, ap, b, bp = b, bp, a, ap
			}
			if a != h.dev || seen[b] {
				continue
			}
			seen[b] = true
			way := slices.Clone(h.way)
			if p := named(a, ap); p != nil {
				way = append(way, place{a, p})
			}
			if p := named(b, bp); p != nil {
				way = append(way, place{b, p})
			}
			next = append(next, hop{b, way})
		}
	}
	return nil, errors.New("the switches on the network map show no way from this client to the router")
}

// find fills in the ports of a want.
func (o *lookout) find(w *vlanWant) {
	at, err := o.portOf(w.adapter, w.mac)
	if err != nil {
		w.why = err.Error()
		return
	}
	w.found = true
	t, d, p, err := o.target(at.dev, at.port, w.vlan, false)
	if err == nil {
		err = d.Refuses(p, w.vlan)
	}
	if err != nil {
		w.why = err.Error()
		return
	}
	t.clients = []int{w.client}
	w.targets = []portTarget{t}
	// Something between the client and this port is a switch that we don't know.
	others := 0
	for _, c := range o.st.Clients {
		if c.ID != w.client && slices.ContainsFunc(append([]string{c.BootMAC}, c.MACs...), func(m string) bool { return slices.Contains(at.port.MACs, strings.ToLower(m)) }) {
			others++
		}
	}
	if others > 0 {
		w.hand = append(w.hand, fmt.Sprintf("Other clients are on %s too, so another switch is in between. If it keeps VLANs apart, set VLAN %d there by hand", t.what(), w.vlan))
	}
	if !w.router {
		return
	}
	way, err := o.wayOut(at.dev)
	if err != nil {
		w.hand = append(w.hand, sentenceOf(err.Error()))
		return
	}
	for _, x := range way {
		t, d, p, err := o.target(x.dev, x.port, w.vlan, true)
		if err == nil {
			err = d.Refuses(p, w.vlan)
		}
		if err != nil {
			w.hand = append(w.hand, fmt.Sprintf("Let %s carry VLAN %d with its tag by hand: %s", t.what(), w.vlan, err))
			continue
		}
		t.path, t.clients = true, []int{w.client}
		if !slices.ContainsFunc(w.targets, func(y portTarget) bool { return y.portKey == t.portKey }) {
			w.targets = append(w.targets, t)
		}
	}
}

func sentenceOf(s string) string { return strings.ToUpper(s[:min(1, len(s))]) + s[min(1, len(s)):] }

// portOf finds the port that an adapter of a client is plugged into. When the
// switches haven't seen the adapter itself, its VM shows the way.
func (o *lookout) portOf(adapter, mac string) (place, error) {
	if len(o.st.mapDevices()) == 0 {
		return place{}, errors.New("no switch is on the network map. Add yours there")
	}
	at, ok := where(o.devs, []string{adapter})
	if !ok && mac != "" {
		at, ok = where(o.devs, []string{mac})
	}
	if !ok {
		return place{}, errors.New("no switch on the network map sees this adapter now. Its client has to be on")
	}
	return at, nil
}

// uses says whether a want needs what was set on a port. A client whose port
// isn't known now keeps what it had.
func (w *vlanWant) uses(v *PortVLAN) bool {
	if w.vlan != v.VLAN {
		return false
	}
	if v.Auto {
		return len(w.targets) == 0 || slices.ContainsFunc(w.targets, func(t portTarget) bool { return t.login == v.Login && t.sw == v.Switch })
	}
	if slices.ContainsFunc(w.targets, func(t portTarget) bool { return t.portKey == v.key() }) {
		return true
	}
	if v.Path {
		return w.router && (!w.found || len(w.hand) > 0)
	}
	return w.client == v.Client && len(w.targets) == 0
}

// resolve finds the ports of all wants, and what nothing needs any more.
func (o *lookout) resolve() (wants []vlanWant, unused []*PortVLAN) {
	wants = o.st.switchWants()
	for i := range wants {
		o.find(&wants[i])
	}
	for _, v := range o.st.PortVLANs {
		if !slices.ContainsFunc(wants, func(w vlanWant) bool { return w.uses(v) }) {
			unused = append(unused, v)
		}
	}
	return wants, unused
}

// ---- changing ----

// followSwitches starts what has to be done. What is set already, or was tried
// and failed, is left alone until something changes.
func (s *Server) followSwitches(ctx context.Context) {
	st := s.store.Get()
	if len(st.Switches) == 0 {
		return
	}
	s.switchConn(st.Switches[0].ID) // makes the maps
	wants, _ := s.look(st).resolve()
	m, todo, now := &s.sw, []portTarget{}, map[portKey]bool{}
	m.mu.Lock()
	for _, w := range wants {
		for _, t := range w.targets {
			now[t.portKey] = true
			if i := slices.IndexFunc(todo, func(x portTarget) bool { return x.portKey == t.portKey }); i >= 0 {
				if !slices.Contains(todo[i].clients, w.client) {
					todo[i].clients = append(todo[i].clients, w.client)
				}
			} else if _, ok := m.marks[t.portKey]; !ok {
				m.marks[t.portKey] = portMark{state: markWorking}
				todo = append(todo, t)
			}
		}
	}
	for k, x := range m.marks {
		if !now[k] && x.state != markWorking {
			delete(m.marks, k) // wanted again later, it is looked at again
		}
	}
	m.mu.Unlock()
	if len(todo) > 0 {
		go s.setPorts(ctx, todo)
	}
}

func (s *Server) mark(k portKey, err error) {
	s.sw.mu.Lock()
	defer s.sw.mu.Unlock()
	if err != nil {
		s.sw.marks[k] = portMark{markFailed, err.Error()}
	} else {
		s.sw.marks[k] = portMark{state: markOK}
	}
}

// portChange is one change of one switch.
type portChange struct {
	login, sw string
	vlan      int
	targets   []portTarget
	done      switches.Done
	err       error
}

func (c *portChange) ports(of []portTarget) []string {
	var l []string
	for _, t := range of {
		if !slices.Contains(l, t.port) {
			l = append(l, t.port)
		}
	}
	return l
}

func (c *portChange) what() string {
	var l []string
	for _, t := range c.targets {
		l = append(l, t.label)
	}
	return fmt.Sprintf("%s: let %s carry VLAN %d", c.targets[0].name, strings.Join(l, ", "), c.vlan)
}

func (s *Server) vlanName(id int) string {
	for _, v := range s.store.Get().VLANs {
		if v.ID == id {
			return v.Name
		}
	}
	return ""
}

func carried(l []*switches.Device, t portKey) bool {
	for _, d := range l {
		if d.ID == t.sw {
			p := d.Port(t.port)
			return p != nil && d.Carries(p, t.vlan)
		}
	}
	return false
}

// setPorts lets the ports carry their VLANs. It reads the switches first, and
// makes a task only when something is missing.
func (s *Server) setPorts(ctx context.Context, todo []portTarget) {
	s.sw.work.Lock()
	working := true // while this is the only one that changes something
	free := func() {
		if working {
			working = false
			s.sw.work.Unlock()
		}
	}
	defer free()
	read := map[string][]*switches.Device{}
	var changes []*portChange
	for _, t := range todo {
		l, ok := read[t.login]
		if !ok {
			rctx, cancel := context.WithTimeout(s.ctx, time.Minute)
			var err error
			l, err = s.readSwitch(rctx, t.login)
			cancel()
			if err != nil {
				s.mark(t.portKey, err)
				continue
			}
			read[t.login] = l
		}
		if carried(l, t.portKey) {
			s.mark(t.portKey, nil)
			continue
		}
		i := slices.IndexFunc(changes, func(c *portChange) bool { return c.login == t.login && c.sw == t.sw && c.vlan == t.vlan })
		if i < 0 {
			changes = append(changes, &portChange{login: t.login, sw: t.sw, vlan: t.vlan})
			i = len(changes) - 1
		}
		changes[i].targets = append(changes[i].targets, t)
	}
	if len(changes) == 0 {
		return
	}
	var vlans []string
	var clients []int
	for _, c := range changes {
		if v := strconv.Itoa(c.vlan); !slices.Contains(vlans, v) {
			vlans = append(vlans, v)
		}
		for _, t := range c.targets {
			for _, x := range t.clients {
				if !slices.Contains(clients, x) {
					clients = append(clients, x)
				}
			}
		}
	}
	client := 0
	if len(clients) == 1 {
		client = clients[0]
	}
	what := "Set up the switch for VLAN "
	if len(vlans) > 1 {
		what = "Set up the switch for the VLANs "
	}
	ctx, t := s.events.begin(ctx, client, what+strings.Join(vlans, ", "))
	t.end(s.runChanges(ctx, t, changes, clients, free))
}

func (s *Server) runChanges(ctx context.Context, t *work, changes []*portChange, clients []int, free func()) error {
	w := s.sw.watch
	var plan []string
	for _, c := range changes {
		plan = append(plan, c.what())
	}
	t.plan(append(plan, "Read the switch again", "See whether everything still answers")...)
	online := map[int]bool{}
	for _, id := range clients {
		online[id] = s.hub.get(id) != nil
	}
	var errs []error
	change := func(ctx context.Context, c *portChange) {
		sctx, st := s.events.begin(ctx, 0, c.what())
		c.err = s.change(sctx, c)
		st.end(c.err)
		if c.err != nil {
			errs = append(errs, c.err)
			s.undo(ctx, c)
		}
	}
	for _, c := range changes {
		change(ctx, c)
	}
	changes = slices.DeleteFunc(changes, func(c *portChange) bool { return c.err != nil })
	if len(changes) == 0 {
		return errors.Join(errs...)
	}

	// A controller takes a while until it says that the switch has it.
	_, st := s.events.begin(ctx, 0, "Read the switch again")
	err := s.confirmPorts(ctx, changes, w)
	st.end(err)
	if err == nil {
		// That takes a minute, so others may change something meanwhile.
		free()
		_, st = s.events.begin(ctx, 0, "See whether everything still answers")
		err = s.stillThere(ctx, changes, online, w)
		st.end(err)
		s.sw.work.Lock()
		defer s.sw.work.Unlock()
		if err == nil {
			err = s.confirmPorts(ctx, changes, w)
		}
	}
	for _, c := range slices.Backward(changes) {
		if c.err == nil {
			continue
		}
		// A VLAN of a controller stays when another of its switches uses it now.
		if i := slices.IndexFunc(changes, func(x *portChange) bool { return x.err == nil && x.login == c.login && x.vlan == c.vlan }); i >= 0 && c.done.Created {
			changes[i].done.Created, c.done.Created = true, false
		}
		s.undo(ctx, c)
	}
	for _, c := range changes {
		if c.err != nil {
			continue
		}
		s.remember(c)
		for _, t := range c.targets {
			s.mark(t.portKey, nil)
		}
	}
	return errors.Join(append(errs, err)...)
}

// change does one change, or what is missing of it.
func (s *Server) change(ctx context.Context, c *portChange) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	return s.withSwitch(ctx, c.login, func(w switches.Switch) error {
		done, err := w.Change(ctx, switches.Change{Device: c.sw, Ports: c.ports(c.targets), VLAN: c.vlan, Name: s.vlanName(c.vlan), On: true})
		c.done.Created = c.done.Created || done.Created
		for _, id := range done.Ports {
			if !slices.Contains(c.done.Ports, id) {
				c.done.Ports = append(c.done.Ports, id)
			}
		}
		for id, was := range done.Was {
			if _, ok := c.done.Was[id]; !ok {
				if c.done.Was == nil {
					c.done.Was = map[string]string{}
				}
				c.done.Was[id] = was
			}
		}
		return err
	})
}

// confirmPorts reads the ports until they carry their VLANs. A controller that
// puts something else there meanwhile is asked again.
func (s *Server) confirmPorts(ctx context.Context, changes []*portChange, w switchWaits) error {
	var errs []error
	for _, c := range changes {
		for end := time.Now().Add(w.settle); ; {
			rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			l, err := s.readSwitch(rctx, c.login)
			cancel()
			if err == nil {
				if i := slices.IndexFunc(c.targets, func(t portTarget) bool { return !carried(l, t.portKey) }); i >= 0 {
					err = fmt.Errorf("%s took the change, but %s still doesn't carry VLAN %d", c.targets[i].name, c.targets[i].label, c.vlan)
				}
			}
			if c.err = err; err == nil {
				break
			}
			if time.Now().After(end) || !pause(ctx, w.step) {
				errs = append(errs, err)
				break
			}
			s.change(ctx, c)
		}
	}
	return errors.Join(errs...)
}

// stillThere watches the clients and the switches for a while after the change.
func (s *Server) stillThere(ctx context.Context, changes []*portChange, online map[int]bool, w switchWaits) error {
	gone, silent := map[int]time.Time{}, map[string]time.Time{}
	var errs []error
	lost := func(since time.Time) bool { return !since.IsZero() && time.Since(since) >= w.lost }
	for end := time.Now().Add(w.watch); ; {
		for id, was := range online {
			if s.hub.get(id) != nil || !was || s.store.Get().client(id) == nil {
				delete(gone, id)
			} else if gone[id].IsZero() {
				gone[id] = time.Now()
			}
		}
		for _, c := range changes {
			if c.err != nil {
				continue
			}
			rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			if _, err := s.readSwitch(rctx, c.login); err == nil {
				delete(silent, c.login)
			} else if silent[c.login].IsZero() {
				silent[c.login] = time.Now()
			}
			cancel()
			if lost(silent[c.login]) {
				c.err = fmt.Errorf("%s stopped answering after the change", c.targets[0].name)
			}
			for _, t := range c.targets {
				if !slices.ContainsFunc(t.clients, func(id int) bool { return !lost(gone[id]) }) {
					c.err = fmt.Errorf("the client behind %s stopped answering after the change", t.what())
				}
			}
			if c.err != nil {
				errs = append(errs, c.err)
			}
		}
		if !slices.ContainsFunc(changes, func(c *portChange) bool { return c.err == nil }) {
			break
		}
		if time.Now().After(end) && len(gone) == 0 && len(silent) == 0 || time.Now().After(end.Add(2*w.lost)) {
			break
		}
		if !pause(ctx, w.step) {
			break
		}
	}
	return errors.Join(errs...)
}

// undo takes back what a change did, and only that.
func (s *Server) undo(ctx context.Context, c *portChange) {
	for _, t := range c.targets {
		s.mark(t.portKey, c.err)
	}
	if c.done.Created && s.needed(c) {
		c.done.Created = false
	}
	if !c.done.Any() {
		return
	}
	w := s.sw.watch
	ctx, st := s.events.begin(ctx, 0, "Undo the change of "+c.targets[0].name)
	var err error
	for end := time.Now().Add(w.undo); ; {
		cctx, cancel := context.WithTimeout(ctx, time.Minute)
		err = s.withSwitch(cctx, c.login, func(w switches.Switch) error {
			_, err := w.Change(cctx, switches.Change{Device: c.sw, Ports: c.done.Ports, VLAN: c.vlan, Undo: &c.done})
			return err
		})
		cancel()
		if err == nil || time.Now().After(end) || !pause(ctx, w.step) {
			break
		}
	}
	if err != nil {
		err = fmt.Errorf("the change could not be undone: %w. Look at the VLANs of %s yourself. A switch that is changed over SNMP forgets it when it restarts", err, c.targets[0].name)
	}
	st.end(err)
	rctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	s.readSwitch(rctx, c.login)
}

// needed says whether another port uses the VLAN of a change by now.
func (s *Server) needed(c *portChange) bool {
	s.sw.mu.Lock()
	defer s.sw.mu.Unlock()
	for k, m := range s.sw.marks {
		if k.login == c.login && k.vlan == c.vlan && m.state != markFailed {
			return true
		}
	}
	return false
}

func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// remember keeps what this server added, so that it can offer to take it off.
func (s *Server) remember(c *portChange) {
	s.store.Update(func(st *State) error {
		for _, t := range c.targets {
			_, was := c.done.Was[t.port]
			auto := !slices.Contains(c.done.Ports, t.port) && !was
			if auto && !c.done.Created || len(st.PortVLANs) >= maxPortVLANs {
				continue // it was there before, or comes by itself
			}
			v := &PortVLAN{Created: c.done.Created, Auto: auto, ID: "v" + randomHex(4), Login: t.login, Switch: t.sw, Port: t.port, VLAN: t.vlan, Client: t.clients[0], Path: t.path, PortName: t.label, Name: t.name}
			if was {
				v.Was = map[string]string{t.port: c.done.Was[t.port]}
			}
			c.done.Created = false                                                                                 // once is enough
			if i := slices.IndexFunc(st.PortVLANs, func(x *PortVLAN) bool { return x.key() == v.key() }); i >= 0 { // somebody took it off on the switch
				v.Created = v.Created || st.PortVLANs[i].Created
			}
			st.PortVLANs = append(slices.DeleteFunc(st.PortVLANs, func(x *PortVLAN) bool { return x.key() == v.key() }), v)
		}
		return nil
	})
}

func (s *State) portVLAN(id string) *PortVLAN {
	for _, v := range s.PortVLANs {
		if v.ID == id {
			return v
		}
	}
	return nil
}

// lastOf says whether nothing else on the login uses the VLAN of v.
func (s *State) lastOf(v *PortVLAN) bool {
	return !slices.ContainsFunc(s.PortVLANs, func(x *PortVLAN) bool { return x.ID != v.ID && x.Login == v.Login && x.VLAN == v.VLAN }) &&
		!slices.ContainsFunc(s.switchWants(), func(w vlanWant) bool { return w.vlan == v.VLAN })
}

// takeOff removes VLANs that nothing needs from ports.
func (s *Server) takeOff(ctx context.Context, ids []string) {
	s.sw.work.Lock()
	defer s.sw.work.Unlock()
	_, unused := s.look(s.store.Get()).resolve()
	unused = slices.DeleteFunc(unused, func(v *PortVLAN) bool { return !slices.Contains(ids, v.ID) })
	if len(unused) == 0 {
		return
	}
	ctx, t := s.events.begin(ctx, 0, "Take unused VLANs off switch ports")
	var errs []error
	for _, v := range unused {
		v := s.store.Get().portVLAN(v.ID)
		if v == nil {
			continue
		}
		ch := switches.Change{Device: v.Switch, Ports: []string{v.Port}, VLAN: v.VLAN, Undo: &switches.Done{Was: v.Was, Created: v.Created && s.store.Get().lastOf(v)}}
		if v.Auto {
			ch.Ports = nil
		}
		sctx, st := s.events.begin(ctx, 0, fmt.Sprintf("%s of %s: take off VLAN %d", v.PortName, v.Name, v.VLAN))
		cctx, cancel := context.WithTimeout(sctx, time.Minute)
		err := s.withSwitch(cctx, v.Login, func(w switches.Switch) error {
			_, err := w.Change(cctx, ch)
			return err
		})
		cancel()
		st.end(err)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		s.store.Update(func(st *State) error {
			st.PortVLANs = slices.DeleteFunc(st.PortVLANs, func(x *PortVLAN) bool { return x.ID == v.ID })
			if i := slices.IndexFunc(st.PortVLANs, func(x *PortVLAN) bool { return x.Login == v.Login && x.VLAN == v.VLAN }); i >= 0 && v.Created {
				st.PortVLANs[i].Created = true // whoever is last removes the VLAN
			}
			return nil
		})
	}
	t.end(errors.Join(errs...))
}
