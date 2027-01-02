package server

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/agent"
)

// Whether the internet and DNS work for the clients. The server checks both
// the way a client uses them: through the router on the client network, and
// by asking its own DNS server.

const (
	reachEvery = time.Minute
	reachAlarm = 3 * time.Minute // a problem has to last that long before it is reported
	reachCalm  = 2               // good checks in a row until it is over
)

const (
	reachOff     = "off"     // not set up
	reachWaiting = "waiting" // not checked with these settings yet
	reachOK      = "ok"
	reachBad     = "bad"
)

// Any of these shows that the internet is there. The addresses need no DNS.
// The names are for networks that block the addresses.
var (
	reachAddresses = []string{"1.1.1.1:443", "8.8.8.8:443", "9.9.9.9:443"}
	reachNames     = []string{"deb.debian.org:443", "github.com:443"}
)

// reachDomain is reserved for examples. A random name below it is in no cache,
// so the answer that there is no such name has come all the way.
const reachDomain = "example.com"

type reachItem struct {
	Address string `json:"address,omitempty"` // of a DNS server
	State   string `json:"state"`
	Text    string `json:"text"`
	MS      int    `json:"ms,omitempty"`
}

type reachView struct {
	Internet reachItem   `json:"internet"`
	DNS      reachItem   `json:"dns"`     // our own server, as the clients use it
	Servers  []reachItem `json:"servers"` // that it forwards to
	At       time.Time   `json:"at"`
	Busy     bool        `json:"busy"`
}

type reachState struct {
	kick chan struct{}
	one  sync.Mutex // one check at a time

	mu      sync.Mutex
	last    reachView
	of      Settings // that last was measured with
	busy    bool
	asked   bool // the settings were saved
	outages map[string]*outage

	// Replaced in tests.
	probes reachProbes
}

type reachProbes struct {
	router func(ctx context.Context, iface string, from, to netip.Addr) error
	dial   func(ctx context.Context, iface, addr string) error
	dns    func(ctx context.Context, server, name string) (dnsAnswer, error)
	iface  func(mac string) (string, error)
}

func (s *Server) watchReach() {
	t := time.NewTicker(reachEvery)
	defer t.Stop()
	// The first check waits for the services, which start with the first apply.
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		case <-s.online.kick:
		}
		s.checkReach(s.ctx)
	}
}

// reachSaved asks for a check as soon as the services have the new settings.
func (s *Server) reachSaved() {
	s.online.mu.Lock()
	s.online.asked = true
	s.online.mu.Unlock()
}

func (s *Server) reachApplied() {
	r := &s.online
	r.mu.Lock()
	asked := r.asked || r.last.At.IsZero() // or the first setup is done
	r.asked = false
	r.mu.Unlock()
	if asked {
		select {
		case r.kick <- struct{}{}:
		default:
		}
	}
}

func (s *Server) checkReach(ctx context.Context) {
	r := &s.online
	r.one.Lock()
	defer r.one.Unlock()
	st := s.store.Get()
	if st.AdminHash == "" {
		return
	}
	r.mu.Lock()
	r.busy = true
	r.mu.Unlock()
	v := r.probes.check(ctx, st.Settings)
	r.mu.Lock()
	r.busy = false
	current := ctx.Err() == nil && !r.asked && reflect.DeepEqual(st.Settings, s.store.Get().Settings)
	if current {
		r.last, r.of = v, st.Settings
	}
	r.mu.Unlock()
	if current {
		s.followOutages(v, time.Now())
	}
}

// reachView is the last result, as far as it belongs to the current settings.
func (s *Server) reachView(c Settings) reachView {
	r := &s.online
	r.mu.Lock()
	defer r.mu.Unlock()
	v := r.last
	if v.At.IsZero() || r.asked || !reflect.DeepEqual(r.of, c) {
		v = reachView{Internet: reachItem{State: reachWaiting, Text: "Checking..."}, DNS: reachItem{State: reachWaiting, Text: "Checking..."}, Servers: []reachItem{}}
		if c.Router == "" {
			v.Internet = noRouter
		}
		for _, f := range forwarders(c) {
			v.Servers = append(v.Servers, reachItem{Address: f, State: reachWaiting, Text: "Checking..."})
		}
	}
	v.Busy = r.busy
	return v
}

var noRouter = reachItem{State: reachOff, Text: "No router is set, so clients have no internet"}

func (p *reachProbes) check(ctx context.Context, c Settings) reachView {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	f := forwarders(c)
	v := reachView{Internet: noRouter, Servers: make([]reachItem, len(f))}
	var wg sync.WaitGroup
	if c.Router != "" {
		wg.Go(func() { v.Internet = p.internet(ctx, c) })
	}
	for i, x := range f {
		wg.Go(func() { v.Servers[i] = p.forwarder(ctx, x) })
	}
	wg.Go(func() { v.DNS = p.own(ctx, c, len(f) > 0) })
	wg.Wait()
	v.At = time.Now()
	return v
}

func (p *reachProbes) internet(ctx context.Context, c Settings) reachItem {
	iface, err := p.iface(c.Interface)
	if err != nil {
		return reachItem{State: reachBad, Text: "The client network adapter is not in this server"}
	}
	if c.Bridge {
		iface = agent.HostBridge
	}
	var wg sync.WaitGroup
	var there error
	wg.Go(func() {
		own, _ := netip.ParseAddr(c.IP())
		to, _ := netip.ParseAddr(c.Router)
		there = p.router(ctx, iface, own, to)
	})
	ok := p.any(ctx, iface, reachAddresses) || p.any(ctx, iface, reachNames)
	wg.Wait()
	switch {
	case ok:
		return reachItem{State: reachOK, Text: "The internet works"}
	case there != nil:
		return reachItem{State: reachBad, Text: fmt.Sprintf("The router %s doesn't answer", c.Router)}
	}
	return reachItem{State: reachBad, Text: "The router answers, but there's no internet behind it"}
}

// any says whether one of the addresses can be reached, without waiting for the others.
func (p *reachProbes) any(ctx context.Context, iface string, addrs []string) bool {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	done := make(chan error, len(addrs))
	for _, a := range addrs {
		go func() { done <- p.dial(ctx, iface, a) }()
	}
	for range addrs {
		if <-done == nil {
			return true
		}
	}
	return false
}

func (p *reachProbes) forwarder(ctx context.Context, server string) reachItem {
	it := reachItem{Address: server, State: reachBad}
	a, err := p.dns(ctx, server, randomName())
	switch {
	case err != nil:
		it.Text = "Doesn't answer"
	case !a.found():
		it.Text = "Answers, but can't look up names on the internet (" + a.reason() + ")"
	default:
		it.State, it.MS = reachOK, max(1, int(a.took.Milliseconds()))
		it.Text = fmt.Sprintf("Works, answered in %d ms", it.MS)
	}
	return it
}

// own asks our DNS server for a name of its own, then for one on the internet.
func (p *reachProbes) own(ctx context.Context, c Settings, outside bool) reachItem {
	a, err := p.dns(ctx, c.IP(), "server."+c.Domain)
	if err != nil || a.code != 0 || a.count == 0 {
		return reachItem{State: reachBad, Text: "The DNS server on this machine doesn't answer"}
	}
	if !outside {
		return reachItem{State: reachOK, Text: "Works for the names of your clients. Names on the internet need a router or a DNS server under Forward to"}
	}
	if a, err = p.dns(ctx, c.IP(), randomName()); err != nil || !a.found() {
		return reachItem{State: reachBad, Text: "Clients can't look up names on the internet"}
	}
	return reachItem{State: reachOK, Text: "Clients can look up names", MS: max(1, int(a.took.Milliseconds()))}
}

func randomName() string { return "check-" + randomHex(6) + "." + reachDomain }

// ---- the probes ----

var realProbes = reachProbes{router: arpPing, dial: dialThrough, dns: dnsAsk, iface: ifaceByMAC}

// dialThrough connects through the router of the client network, even when
// the server itself has a better way to the internet.
func dialThrough(ctx context.Context, iface, addr string) error {
	d := net.Dialer{Control: func(_, _ string, c syscall.RawConn) (err error) {
		if e := c.Control(func(fd uintptr) { err = unix.BindToDevice(int(fd), iface) }); e != nil {
			return e
		}
		return err
	}}
	conn, err := d.DialContext(ctx, "tcp4", addr)
	if err == nil {
		conn.Close()
	}
	return err
}

// arpPing finds out whether a machine is on the network. Unlike a ping, a
// router can't be told not to answer this.
func arpPing(ctx context.Context, iface string, from, to netip.Addr) error {
	ifi, err := net.InterfaceByName(iface)
	if err != nil {
		return err
	}
	if len(ifi.HardwareAddr) != 6 || !from.Is4() || !to.Is4() {
		return errors.New("not an Ethernet network")
	}
	proto := binary.BigEndian.Uint16(binary.NativeEndian.AppendUint16(nil, unix.ETH_P_ARP))
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, int(proto))
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	all := &unix.SockaddrLinklayer{Protocol: proto, Ifindex: ifi.Index, Halen: 6, Addr: [8]byte{255, 255, 255, 255, 255, 255}}
	if err := unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: proto, Ifindex: ifi.Index}); err != nil {
		return err
	}
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Usec: 200_000}); err != nil {
		return err
	}
	ask := []byte{0, 1, 8, 0, 6, 4, 0, 1}
	ask = append(append(ask, ifi.HardwareAddr...), from.AsSlice()...)
	ask = append(append(ask, make([]byte, 6)...), to.AsSlice()...)
	b := make([]byte, 128)
	for range 4 {
		if err := unix.Sendto(fd, ask, 0, all); err != nil {
			return err
		}
		for end := time.Now().Add(700 * time.Millisecond); time.Now().Before(end); {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			n, _, err := unix.Recvfrom(fd, b, 0)
			if err == nil && n >= 28 && b[7] == 2 && netip.AddrFrom4([4]byte(b[14:18])) == to {
				return nil
			}
			if err != nil && !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EINTR) {
				return err
			}
		}
	}
	return errors.New("no answer")
}

type dnsAnswer struct {
	code  int // the response code
	count int // of records in the answer
	took  time.Duration
}

// found is also true for "no such name", which only a working server can say.
func (a dnsAnswer) found() bool { return a.code == 0 || a.code == 3 }

func (a dnsAnswer) reason() string {
	switch a.code {
	case 2:
		return "its own lookup failed"
	case 5:
		return "it refuses"
	}
	return fmt.Sprintf("error %d", a.code)
}

// dnsAsk sends one question for an IPv4 address. Go's own resolver hides which
// server answered and how.
func dnsAsk(ctx context.Context, server, name string) (dnsAnswer, error) {
	q := binary.BigEndian.AppendUint16(nil, 0)
	q = append(q, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0) // recursion desired, one question
	for l := range strings.SplitSeq(strings.Trim(name, "."), ".") {
		if len(l) == 0 || len(l) > 63 {
			return dnsAnswer{}, errors.New("not a valid name")
		}
		q = append(append(q, byte(len(l))), l...)
	}
	q = append(q, 0, 0, 1, 0, 1)
	var last error
	for try := range 2 {
		a, err := dnsOnce(ctx, server, q, time.Duration(2+2*try)*time.Second)
		if err == nil {
			return a, nil
		}
		last = err
	}
	return dnsAnswer{}, last
}

func dnsOnce(ctx context.Context, server string, q []byte, wait time.Duration) (dnsAnswer, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "udp4", net.JoinHostPort(server, "53"))
	if err != nil {
		return dnsAnswer{}, err
	}
	defer conn.Close()
	start := time.Now()
	end := start.Add(wait)
	if d, ok := ctx.Deadline(); ok && d.Before(end) {
		end = d
	}
	conn.SetDeadline(end)
	id := uint16(start.UnixNano() >> 10)
	binary.BigEndian.PutUint16(q, id)
	if _, err := conn.Write(q); err != nil {
		return dnsAnswer{}, err
	}
	b := make([]byte, 1500)
	for {
		n, err := conn.Read(b)
		if err != nil {
			if errors.Is(err, syscall.ECONNREFUSED) && ctx.Err() == nil {
				time.Sleep(min(time.Until(end), 500*time.Millisecond)) // it may be about to start
			}
			return dnsAnswer{}, err
		}
		if n >= 12 && binary.BigEndian.Uint16(b) == id && b[2]&0x80 != 0 {
			return dnsAnswer{code: int(b[3] & 15), count: int(binary.BigEndian.Uint16(b[6:])), took: time.Since(start)}, nil
		}
	}
}

// ---- reporting ----

// An outage is a problem from its first bad check on.
type outage struct {
	since time.Time
	good  int
	told  bool
}

func (s *Server) followOutages(v reachView, now time.Time) {
	s.followOutage("internet", "The internet", v.Internet, now)
	dns := v.DNS
	if v.Internet.State == reachBad && dns.State == reachBad {
		dns.State = reachOff // one problem, one email
	}
	s.followOutage("dns", "DNS", dns, now)
}

// followOutage reports a problem that lasts, and then its end. The second
// email names both times, for when the first one could not be sent.
func (s *Server) followOutage(key, name string, it reachItem, now time.Time) {
	r := &s.online
	if r.outages == nil {
		r.outages = map[string]*outage{}
	}
	o := r.outages[key]
	if o == nil { // known from before a restart
		if since, open := s.store.Get().Alerts[AlertInternet+":"+key]; open {
			o = &outage{since: since, told: true}
			r.outages[key] = o
		}
	}
	zone := s.store.Get().zone()
	switch {
	case it.State == reachBad && o == nil:
		r.outages[key] = &outage{since: now}
	case it.State == reachBad:
		o.good = 0
		if o.told || now.Sub(o.since) < reachAlarm {
			return
		}
		o.told = true
		s.events.add(s.ctx, 0, "Check "+name, errors.New(it.Text))
		s.alertSince(AlertInternet, key, o.since, name+" stopped working",
			fmt.Sprintf("%s has not worked for your clients since %s.\n\n%s.\n\nSee Network in the web interface.", name, o.since.In(zone).Format("15:04"), it.Text))
	case o == nil:
	case it.State == reachOff:
		delete(r.outages, key)
		s.alertOver(AlertInternet, key)
	case it.State == reachOK:
		if !o.told {
			delete(r.outages, key)
			return
		}
		if o.good++; o.good < reachCalm {
			return
		}
		delete(r.outages, key)
		s.alertOver(AlertInternet, key)
		s.events.add(s.ctx, 0, name+" works again", nil)
		const day = "2006-01-02 15:04"
		text := fmt.Sprintf("%s works again for your clients.\n\nIt did not work from %s to %s, for %s.", name, o.since.In(zone).Format(day), now.In(zone).Format(day), lasted(now.Sub(o.since)))
		s.printEvent(AlertInternet, name+" works again", text)
		if s.store.Get().wantsMail(AlertInternet) {
			s.email(name+" works again", text)
		}
	}
}

func lasted(d time.Duration) string {
	m := max(1, int(d.Round(time.Minute).Minutes()))
	if m < 60 {
		return fmt.Sprintf("%d min", m)
	}
	if m < 24*60 {
		return fmt.Sprintf("%d h %d min", m/60, m%60)
	}
	return fmt.Sprintf("%d days and %d h", m/60/24, m/60%24)
}

func (s *Server) reachRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/network/check", func(w http.ResponseWriter, r *http.Request) {
		s.checkReach(s.ctx)
		writeJSON(w, s.reachView(s.store.Get().Settings))
	})
}
