package server

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/netrate"
	"github.com/richardjenniss/orchestration-server/internal/netscan"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// The network map. The traffic comes from the machines themselves: clients on
// our Linux, PCs with an agent, and this server. So it also works with a
// switch that can't be asked anything. Switches and routers that answer SNMP
// add which machine is on which port, the other devices, and the traffic of
// machines that can't tell it.

const (
	netEvery   = 10 * time.Second
	netHistory = 360              // one hour
	netAlarm   = 3 * time.Minute  // a link has to be red for that long before it is reported
	netCalm    = 5 * time.Minute  // and not be red for that long before it is reported again
	netStale   = 90 * time.Second // older numbers of a switch are not shown
)

// NetLimits are the loads, in percent, from which a link changes its colour.
type NetLimits struct {
	Amber int `json:"amber"`
	Red   int `json:"red"`
}

func (s *State) netLimits() NetLimits {
	if s.NetLimits != nil {
		return *s.NetLimits
	}
	return NetLimits{70, 90}
}

// What a link leads to.
const (
	linkServer   = "server"
	linkClient   = "client"
	linkSwitch   = "switch"
	linkInternet = "internet"
)

// Where the numbers of a link come from.
const (
	fromServer = "server"
	fromClient = "client" // our Linux on the client
	fromAgent  = "agent"
	fromSwitch = "switch"
)

const (
	linkOK    = "ok"
	linkAmber = "amber"
	linkRed   = "red"
	linkDown  = "down"
	linkQuiet = "nodata"
)

type netLink struct {
	Key    string `json:"key"`
	Kind   string `json:"kind"`
	Client int    `json:"client,omitempty"`
	// Device and Port are the switch and its port. They are empty when no
	// switch tells them. Peer is the other switch of a link between two.
	Device   string  `json:"device,omitempty"`
	Port     string  `json:"port,omitempty"`
	Peer     string  `json:"peer,omitempty"`
	PeerPort string  `json:"peerPort,omitempty"`
	SpeedMb  int     `json:"speedMb"`
	ToPS     float64 `json:"toPs"` // bytes per second to the machine, and from it
	FromPS   float64 `json:"fromPs"`
	Percent  float64 `json:"percent"`
	Level    string  `json:"level"`
	Source   string  `json:"source"`
	Slow     string  `json:"slow,omitempty"` // why the link should be faster
	Errors   uint64  `json:"errors"`

	maxMb int
}

type netPoint struct {
	T    int64   `json:"t"`
	To   float64 `json:"to"`
	From float64 `json:"from"`
}

type polled struct {
	mon   *netscan.Monitor // nil when a SwitchLogin reads it
	a     netscan.Access
	busy  bool
	next  time.Time
	at    time.Time // of the last answer
	err   string
	ports []netscan.PortTraffic
	own   []string
	name  string
	model string
	noTab bool

	last map[string][2]uint64 // without mon: the counters of each port

	missed int // rounds in a row in which the switch counted far less than the machines did
}

type netMap struct {
	mu      sync.Mutex
	devices map[string]*polled
	history map[string][]netPoint
	red     map[string]time.Time // since when
	lastRed map[string]time.Time
	links   []netLink
	rates   *netrate.Reader
	server  []proto.NetRate
}

func (s *Server) watchNetwork() {
	t := time.NewTicker(netEvery)
	defer t.Stop()
	s.net.mu.Lock()
	s.net.rates = netrate.New()
	s.net.rates.Read()
	s.net.mu.Unlock()
	for {
		s.pollDevices()
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		s.measureNetwork(time.Now())
	}
}

// pollDevices asks each device on its own, so that a slow one doesn't hold up
// the others.
func (s *Server) pollDevices() {
	n, st, now := &s.net, s.store.Get(), time.Now()
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.devices == nil {
		n.devices = map[string]*polled{}
	}
	for id, p := range n.devices {
		if d := st.mapDevice(id); (d == nil || !d.OnMap || d.Access != p.a || (p.mon == nil) != (st.fedBy(d) != nil)) && !p.busy {
			if p.mon != nil {
				p.mon.Close()
			}
			delete(n.devices, id)
		}
	}
	for _, d := range st.mapDevices() {
		if st.fedBy(d) != nil {
			continue // see feedMap
		}
		p := n.devices[d.ID]
		if p == nil {
			p = &polled{mon: netscan.NewMonitor(d.Access), a: d.Access}
			n.devices[d.ID] = p
		}
		if p.busy || now.Before(p.next) {
			continue
		}
		p.busy = true
		go func() {
			err := p.mon.Poll(s.ctx)
			n.mu.Lock()
			defer n.mu.Unlock()
			p.busy = false
			if err != nil {
				p.err, p.next = err.Error(), time.Now().Add(30*time.Second)
				return
			}
			p.err = ""
			if !p.mon.Ready {
				p.next = time.Now().Add(3 * time.Second) // the second round gives the first speeds
				time.AfterFunc(3*time.Second+time.Millisecond, s.pollDevices)
				return
			}
			first := !p.fresh(time.Now())
			p.at, p.ports, p.own, p.name, p.model, p.noTab = time.Now(), p.mon.Ports, p.mon.Own, p.mon.Name, p.mon.Model, p.mon.NoTable
			if st := s.store.Get(); first {
				n.links = s.buildLinks(st, n.current(st, time.Now()), n.server)
			}
			// Measurements too close to each other say nothing, and a slow
			// device is not kept busy.
			p.next = time.Now().Add(max(netEvery*4/5, min(2*p.mon.Took, time.Minute)))
		}()
	}
}

func (p *polled) fresh(now time.Time) bool { return !p.at.IsZero() && now.Sub(p.at) < netStale }

type place struct {
	dev  string
	port *netscan.PortTraffic
}

// where finds the port that a machine is plugged into. Every switch on the way
// knows its address, so the right port is the one with the fewest others.
func where(devs map[string]*polled, macs []string) (place, bool) {
	best := place{}
	for _, id := range sortedKeys(devs) {
		for i := range devs[id].ports {
			p := &devs[id].ports[i]
			if slices.ContainsFunc(macs, func(m string) bool { return slices.Contains(p.MACs, strings.ToLower(m)) }) &&
				(best.port == nil || len(p.MACs) < len(best.port.MACs)) {
				best = place{id, p}
			}
		}
	}
	return best, best.port != nil
}

func sortedKeys[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// sees is the port of a behind which b is.
func sees(a, b *polled) *netscan.PortTraffic {
	for i := range a.ports {
		if slices.ContainsFunc(b.own, func(m string) bool { return slices.Contains(a.ports[i].MACs, m) }) {
			return &a.ports[i]
		}
	}
	return nil
}

// between lists the cables that connect the switches with each other.
func between(devs map[string]*polled) []netLink {
	var out []netLink
	ids := sortedKeys(devs)
	for i, a := range ids {
		for _, b := range ids[i+1:] {
			pa, pb := sees(devs[a], devs[b]), sees(devs[b], devs[a])
			if pa == nil && pb == nil {
				continue
			}
			// With a third one on the way, that one is seen on the same port.
			third := slices.ContainsFunc(ids, func(c string) bool {
				if c == a || c == b {
					return false
				}
				ca, cb := sees(devs[c], devs[a]), sees(devs[c], devs[b])
				return ca != nil && cb != nil && ca.Index != cb.Index
			})
			if third {
				continue
			}
			l := netLink{Key: "s:" + a + ":" + b, Kind: linkSwitch, Device: a, Peer: b, Source: fromSwitch}
			if pa != nil {
				l.Port, l.ToPS, l.FromPS, l.SpeedMb, l.Errors, l.Level = pa.Name, pa.OutPS, pa.InPS, pa.SpeedMb, pa.Errors, upLevel(pa.Up)
			}
			if pb != nil {
				l.PeerPort, l.Errors = pb.Name, l.Errors+pb.Errors
				if pa == nil {
					l.ToPS, l.FromPS, l.SpeedMb, l.Level = pb.InPS, pb.OutPS, pb.SpeedMb, upLevel(pb.Up)
				}
			}
			out = append(out, l)
		}
	}
	return out
}

// outward turns the cables so that they lead away from this server.
func outward(l []netLink, root string) []netLink {
	near := map[string]bool{root: true}
	for range l {
		for i := range l {
			x := &l[i]
			if near[x.Peer] && !near[x.Device] {
				x.Device, x.Port, x.Peer, x.PeerPort, x.ToPS, x.FromPS = x.Peer, x.PeerPort, x.Device, x.Port, x.FromPS, x.ToPS
			}
			if near[x.Device] {
				near[x.Peer] = true
			}
		}
	}
	return l
}

func upLevel(up bool) string {
	if up {
		return linkOK
	}
	return linkDown
}

// mainRate picks the adapter that is on the orchestration network.
func mainRate(l []proto.NetRate, c *Client) *proto.NetRate {
	for _, test := range []func(r *proto.NetRate) bool{
		func(r *proto.NetRate) bool { return r.Main },
		func(r *proto.NetRate) bool { return strings.EqualFold(r.MAC, c.BootMAC) },
		func(r *proto.NetRate) bool {
			return r.Up && slices.ContainsFunc(c.MACs, func(m string) bool { return strings.EqualFold(m, r.MAC) })
		},
		func(r *proto.NetRate) bool { return r.Up },
	} {
		for i := range l {
			if test(&l[i]) {
				return &l[i]
			}
		}
	}
	return nil
}

func (l *netLink) use(r *proto.NetRate, source string) {
	l.Source, l.Level, l.SpeedMb, l.ToPS, l.FromPS = source, upLevel(r.Up), cmp.Or(r.SpeedMb, l.SpeedMb), r.RxPS, r.TxPS
	l.maxMb = cmp.Or(r.MaxMb, l.maxMb)
}

// finish works out the load, the colour and the advice.
func (l *netLink) finish(lim NetLimits) {
	if l.Level == "" {
		l.Level = linkQuiet
	}
	if l.Level != linkOK {
		l.ToPS, l.FromPS = 0, 0
		return
	}
	if l.SpeedMb > 0 {
		l.Percent = math.Round(max(l.ToPS, l.FromPS)*8/float64(l.SpeedMb)/1e6*1000) / 10
		switch {
		case l.Percent >= float64(lim.Red):
			l.Level = linkRed
		case l.Percent >= float64(lim.Amber):
			l.Level = linkAmber
		}
	}
	switch {
	case l.SpeedMb == 0 || l.Kind == linkInternet:
	case l.maxMb > l.SpeedMb && l.SpeedMb < 1000: // a faster adapter on a gigabit switch is normal
		l.Slow = fmt.Sprintf("This link runs at %d Mbps, but the adapter can do %s. Check the cable and the port of the switch.", l.SpeedMb, speedName(l.maxMb))
	case l.maxMb == 0 && l.SpeedMb <= 100:
		l.Slow = fmt.Sprintf("This link runs at only %d Mbps. Nearly all PCs and switches can do 1 Gbps, so check the cable.", l.SpeedMb)
	}
}

func speedName(mb int) string {
	if mb >= 1000 {
		return fmt.Sprintf("%g Gbps", float64(mb)/1000)
	}
	return fmt.Sprintf("%d Mbps", mb)
}

// buildLinks puts the map together from everything that is known. serverMACs
// are this server's own addresses.
func (s *Server) buildLinks(st *State, devs map[string]*polled, server []proto.NetRate) []netLink {
	out := []netLink{}
	var port = func(l *netLink, macs []string) *netscan.PortTraffic {
		p, ok := where(devs, macs)
		if !ok {
			return nil
		}
		l.Device, l.Port, l.SpeedMb, l.Errors = p.dev, p.port.Name, p.port.SpeedMb, p.port.Errors
		l.Source, l.Level, l.ToPS, l.FromPS = fromSwitch, upLevel(p.port.Up), p.port.OutPS, p.port.InPS
		return p.port
	}

	// The server itself.
	sv := netLink{Key: "server", Kind: linkServer}
	var macs []string
	for _, r := range server {
		macs = append(macs, r.MAC)
	}
	me := &Client{BootMAC: st.Settings.Interface}
	r := mainRate(server, me)
	if r != nil {
		macs = []string{r.MAC}
	}
	p := port(&sv, macs)
	if r != nil {
		sv.use(r, fromServer)
		s.compare(devs, &sv, p)
	}
	out = append(out, sv)

	for _, c := range st.Clients {
		l := netLink{Key: fmt.Sprintf("c%d", c.ID), Kind: linkClient, Client: c.ID}
		if c.Inventory != nil {
			for _, n := range c.Inventory.NICs {
				if strings.EqualFold(n.MAC, c.BootMAC) {
					l.maxMb = n.MaxMb
				}
			}
		}
		p := port(&l, append([]string{c.BootMAC}, c.MACs...))
		var own *proto.NetRate
		source := fromClient
		if a := s.hub.get(c.ID); a != nil {
			a.mu.Lock()
			if a.status != nil {
				own = mainRate(a.status.Host.NICs, c)
			}
			a.mu.Unlock()
		} else if w := s.win.pc(c.ID); w != nil {
			source = fromAgent
			if x := w.last(); x != nil {
				own = mainRate(x.NICs, c)
			}
		} else if p == nil {
			l.Level = linkDown
		}
		if own != nil {
			l.use(own, source)
			s.compare(devs, &l, p)
		}
		out = append(out, l)
	}

	out = append(out, outward(between(devs), sv.Device)...)
	for _, d := range st.mapDevices() {
		if x := devs[d.ID]; x != nil && d.Uplink != "" {
			for _, p := range x.ports {
				if p.Name == d.Uplink {
					out = append(out, netLink{Key: "i:" + d.ID, Kind: linkInternet, Device: d.ID, Port: p.Name, SpeedMb: p.SpeedMb, Errors: p.Errors,
						ToPS: p.OutPS, FromPS: p.InPS, Source: fromSwitch, Level: upLevel(p.Up)})
				}
			}
		}
	}
	lim := st.netLimits()
	for i := range out {
		out[i].finish(lim)
	}
	return out
}

// compare notices a switch whose counters leave out what its chip moves by
// itself, which some models do.
func (s *Server) compare(devs map[string]*polled, l *netLink, p *netscan.PortTraffic) {
	const busy = 4e6 // bytes per second. With less, two measurements differ too much
	if d := devs[l.Device]; d != nil && p != nil && l.ToPS+l.FromPS > busy {
		if p.InPS+p.OutPS < (l.ToPS+l.FromPS)/4 {
			d.missed = min(d.missed+1, 20)
		} else {
			d.missed = max(d.missed-2, 0)
		}
	}
}

func (s *Server) measureNetwork(now time.Time) {
	n, st := &s.net, s.store.Get()
	n.mu.Lock()
	if n.rates != nil {
		n.server = n.rates.Read()
	}
	devs := n.current(st, now)
	n.links = s.buildLinks(st, devs, n.server)
	if n.history == nil {
		n.history, n.red, n.lastRed = map[string][]netPoint{}, map[string]time.Time{}, map[string]time.Time{}
	}
	t := now.UnixMilli()
	add := func(key string, to, from float64) {
		l := append(n.history[key], netPoint{t, to, from})
		if len(l) > netHistory {
			l = slices.Clone(l[len(l)-netHistory:])
		}
		n.history[key] = l
	}
	for _, l := range n.links {
		if l.Level != linkQuiet && l.Level != linkDown {
			add(l.Key, l.ToPS, l.FromPS)
		}
	}
	for id, d := range devs {
		for _, p := range d.ports {
			if p.Up {
				add("p:"+id+":"+p.Name, p.OutPS, p.InPS)
			}
		}
	}
	for k, l := range n.history {
		if t-l[len(l)-1].T > time.Hour.Milliseconds() {
			delete(n.history, k)
		}
	}
	var start, over []netLink
	for _, l := range n.links {
		since, red := n.red[l.Key]
		if l.Level == linkRed {
			n.lastRed[l.Key] = now
		}
		switch {
		case l.Level == linkRed && !red:
			n.red[l.Key] = now
		case l.Level == linkRed && now.Sub(since) >= netAlarm:
			start = append(start, l)
		case l.Level != linkRed:
			delete(n.red, l.Key)
			if now.Sub(n.lastRed[l.Key]) >= netCalm {
				delete(n.lastRed, l.Key)
				over = append(over, l)
			}
		}
	}
	n.mu.Unlock()
	for _, l := range start {
		name := s.linkName(st, &l)
		s.alert(AlertNetwork, l.Key, l.Client, "Network link full: "+name,
			fmt.Sprintf("The link of %s has been loaded to %d%% or more for %d minutes. Now: %s to it and %s from it, of %s.",
				name, st.netLimits().Red, int(netAlarm.Minutes()), mbps(l.ToPS), mbps(l.FromPS), speedName(l.SpeedMb)))
	}
	for _, l := range over {
		s.alertOver(AlertNetwork, l.Key)
	}
	s.pollDevices()
}

// current is what the devices said, as far as it is not too old.
func (n *netMap) current(st *State, now time.Time) map[string]*polled {
	out := map[string]*polled{}
	for id, p := range n.devices {
		if d := st.mapDevice(id); d != nil && d.OnMap && p.fresh(now) {
			out[id] = p
		}
	}
	return out
}

func mbps(bytesPS float64) string { return fmt.Sprintf("%.1f Mbps", bytesPS*8/1e6) }

func (s *Server) linkName(st *State, l *netLink) string {
	dev := func(id string) string {
		if d := st.mapDevice(id); d != nil {
			return cmp.Or(d.Name, d.Address)
		}
		return id
	}
	switch l.Kind {
	case linkServer:
		return "the orchestration server"
	case linkClient:
		if c := st.client(l.Client); c != nil {
			return fmt.Sprintf("client %d (%s)", c.ID, c.Name)
		}
	case linkSwitch:
		return dev(l.Device) + " to " + dev(l.Peer)
	case linkInternet:
		return dev(l.Device) + " to the internet"
	}
	return l.Key
}

// ---- for the web interface ----

type netMachine struct {
	MAC    string `json:"mac"`
	Name   string `json:"name,omitempty"`
	Client int    `json:"client,omitempty"`
	VM     bool   `json:"vm,omitempty"`
}

type netPortView struct {
	netscan.PortTraffic
	MACs     []netMachine `json:"macs"`
	Machines int          `json:"machines"` // how many there are. The list is cut
}

type mapDevice struct {
	ID      string        `json:"id"`
	Name    string        `json:"name"`
	Address string        `json:"address"`
	Model   string        `json:"model"`
	Uplink  string        `json:"uplink"`
	State   string        `json:"state"` // reading, ok or failed
	Error   string        `json:"error,omitempty"`
	NoTable bool          `json:"noTable"`
	Missing bool          `json:"missing"` // its counters leave something out
	Ports   []netPortView `json:"ports"`
}

type netView struct {
	Limits  NetLimits   `json:"limits"`
	Links   []netLink   `json:"links"`
	Devices []mapDevice `json:"devices"`
}

func (s *Server) networkView() netView {
	st, now, n := s.store.Get(), time.Now(), &s.net
	known := map[string]netMachine{}
	for _, c := range st.machines() {
		for _, m := range append([]string{c.BootMAC}, c.MACs...) {
			if c.ID == hostID { // see below
				break
			}
			known[strings.ToLower(m)] = netMachine{Client: c.ID, Name: c.Name}
		}
		for _, x := range c.vmNICs() {
			known[strings.ToLower(x.MAC)] = netMachine{Client: c.ID, Name: c.Name, VM: true}
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, r := range n.server {
		known[strings.ToLower(r.MAC)] = netMachine{Name: "This server"}
	}
	for id, p := range n.devices {
		for _, m := range p.own {
			if d := st.mapDevice(id); d != nil {
				known[m] = netMachine{Name: cmp.Or(p.name, d.Address)}
			}
		}
	}
	v := netView{Limits: st.netLimits(), Links: append([]netLink{}, n.links...), Devices: []mapDevice{}}
	on := func(id string) bool { d := st.mapDevice(id); return d != nil && d.OnMap }
	v.Links = slices.DeleteFunc(v.Links, func(l netLink) bool { // what was removed since the last round
		return l.Kind == linkClient && st.client(l.Client) == nil || l.Kind == linkSwitch && !(on(l.Device) && on(l.Peer)) || l.Kind == linkInternet && !on(l.Device)
	})
	for i := range v.Links {
		if l := &v.Links[i]; !on(l.Device) {
			l.Device, l.Port = "", ""
		}
	}
	for _, d := range st.mapDevices() {
		x := mapDevice{ID: d.ID, Name: cmp.Or(d.Name, d.Address), Address: d.Address, Model: d.Model, Uplink: d.Uplink, State: "reading", Ports: []netPortView{}}
		if p := n.devices[d.ID]; p != nil {
			x.Name, x.Model = cmp.Or(p.name, x.Name), cmp.Or(p.model, x.Model)
			if p.err != "" {
				x.State, x.Error = "failed", p.err
			}
			if p.fresh(now) {
				x.State, x.NoTable, x.Missing = "ok", p.noTab, p.missed >= 3
				for _, q := range p.ports {
					y := netPortView{PortTraffic: q, MACs: []netMachine{}, Machines: len(q.MACs)}
					for _, m := range q.MACs {
						k := known[m]
						k.MAC = m
						y.MACs = append(y.MACs, k)
					}
					slices.SortStableFunc(y.MACs, func(a, b netMachine) int { return cmp.Compare(rank(a), rank(b)) })
					y.MACs = y.MACs[:min(len(y.MACs), 100)]
					x.Ports = append(x.Ports, y)
				}
			}
		}
		v.Devices = append(v.Devices, x)
	}
	return v
}

// rank puts the machines with a name first.
func rank(m netMachine) int {
	switch {
	case m.Name == "":
		return 2
	case m.VM:
		return 1
	}
	return 0
}

func (s *Server) networkRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("GET /api/network/map", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, s.networkView()) })
	mux.HandleFunc("GET /api/network/history", func(w http.ResponseWriter, r *http.Request) {
		s.net.mu.Lock()
		l := append([]netPoint{}, s.net.history[r.URL.Query().Get("key")]...)
		s.net.mu.Unlock()
		writeJSON(w, l)
	})
	mux.HandleFunc("PUT /api/network/limits", func(w http.ResponseWriter, r *http.Request) {
		var in NetLimits
		if !readJSON(w, r, &in) {
			return
		}
		if in.Amber < 1 || in.Red > 100 || in.Amber >= in.Red {
			httpError(w, http.StatusBadRequest, errors.New("enter two numbers from 1 to 100, and the one for red has to be the higher one"))
			return
		}
		if s.save(w, func(st *State) error { st.NetLimits = &in; return nil }) {
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("PUT /api/network/devices/{id}", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			OnMap  *bool   `json:"onMap"`
			Uplink *string `json:"uplink"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		if in.Uplink != nil && len(*in.Uplink) > 200 {
			httpError(w, http.StatusBadRequest, errors.New("the name of the port is too long"))
			return
		}
		if s.save(w, func(st *State) error {
			d := st.mapDevice(r.PathValue("id"))
			if d == nil {
				return errors.New("no such network device")
			}
			if in.OnMap != nil {
				d.OnMap = *in.OnMap
			}
			if in.Uplink != nil {
				d.Uplink = *in.Uplink
			}
			return nil
		}) {
			s.pollDevices()
			writeJSON(w, ok)
		}
	})
}
