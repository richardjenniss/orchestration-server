package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/svc"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// DHCP, DNS and TFTP can move from this server into a container each. Those that come
// with the server stay as they are and take over again whenever the container is off or
// doesn't answer. Only one of the two works at any time.
//
// The old address keeps working: this server passes on what still comes to it, see
// relay.go, and remembers who asked.

const (
	svcDHCP = "dhcp"
	svcDNS  = "dns"
	svcTFTP = "tftp"
)

// bootKinds in the order in which they start, before all other services.
var bootKinds = []string{svcDNS, svcTFTP, svcDHCP}

// bootUnits are the built-in ones.
var bootUnits = map[string]string{svcDHCP: "kea-dhcp4-server", svcDNS: "named", svcTFTP: "tftpd-hpa"}

func (v *Service) boots() bool { return bootUnits[v.Kind] != "" }

const (
	keaLeases = "/var/lib/kea/kea-leases4.csv"
	movedFile = "/run/orch-moved.json" // gone after a restart of the machine, as is the container
)

// bootMoves knows which of them work in their container now. System asks it, too.
type bootMoves struct {
	mu   sync.Mutex // held while one moves, and while System changes a built-in one
	at   sync.Map   // address of the container, by kind
	path string
	kea  func(in io.Reader, out io.Writer) error // the control socket in the container
}

func (b *bootMoves) address(kind string) string {
	if b == nil {
		return ""
	}
	a, _ := b.at.Load(kind)
	x, _ := a.(string)
	return x
}

func (b *bootMoves) set(kind, address string) {
	if address == "" {
		b.at.Delete(kind)
	} else {
		b.at.Store(kind, address)
	}
	l := map[string]string{}
	b.at.Range(func(k, v any) bool { l[k.(string)] = v.(string); return true })
	j, _ := json.Marshal(l)
	if err := os.WriteFile(b.path, j, 0o600); err != nil {
		log.Printf("moved services: %v", err)
	}
}

func (b *bootMoves) load() {
	var l map[string]string
	if j, err := os.ReadFile(b.path); err == nil && json.Unmarshal(j, &l) == nil {
		for k, a := range l {
			b.at.Store(k, a)
		}
	}
}

// bootState is for the loop that looks after them.
type bootState struct {
	moves  *bootMoves
	kick   chan struct{}
	relays relays

	mu     sync.Mutex
	pushed map[string]string // digest of the settings in the container, by ID of the service
	fails  map[string]int    // tests in a row that failed
	tested map[string]time.Time
	again  map[string]retry     // when to move it back into the container, and why it isn't there
	since  map[string]time.Time // when it moved into the container
	leases []keaLease           // of the container, as of the last look
	pulled time.Time
}

func newBootState(sys *System) *bootState {
	b := &bootState{moves: &bootMoves{path: sys.path(movedFile)}, kick: make(chan struct{}, 1), pushed: map[string]string{}, fails: map[string]int{}, tested: map[string]time.Time{}, again: map[string]retry{}, since: map[string]time.Time{}}
	os.MkdirAll(filepath.Dir(b.moves.path), 0o755)
	b.moves.load()
	sys.moves = b.moves
	return b
}

// ---- addresses for others ----

// serving is a service that is meant to be used.
func (s *State) serving(kind string) *Service {
	if v := s.ready(kind); v != nil && v.On {
		return v
	}
	return nil
}

// nameServers is what DHCP hands out to clients without their own. This server
// answers too, so a client gets on while the container is off.
func (s *State) nameServers() []string {
	l := s.Settings.nameServers()
	if v := s.serving(svcDNS); v != nil {
		l = append([]string{v.Address}, l...)
	}
	return l
}

// ---- the loop ----

const (
	bootTest     = 15 * time.Second // between two tests
	bootPatience = 3                // tests in a row that may fail
	leasePull    = 30 * time.Second
)

func (s *Server) watchBoot() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		st := s.store.Get()
		for _, k := range bootKinds {
			s.tend(st, k)
		}
		s.tendRelays(st)
		select {
		case <-s.ctx.Done():
			s.boot.relays.stop()
			return
		case <-t.C:
		case <-s.boot.kick:
		}
	}
}

func (b *bootState) look() {
	select {
	case b.kick <- struct{}{}:
	default:
	}
}

// tend sees to it that exactly one of the built-in service and the container works.
func (s *Server) tend(st *State, kind string) {
	b, v := s.boot, st.serviceOf(kind)
	at := b.moves.address(kind)
	if v == nil {
		if at != "" {
			s.bringBack(s.ctx, kind, "the service was deleted")
		}
		b.forget(kind)
		return
	}
	running, busy := s.svc.running(v.ID), s.svc.working(v.ID) != nil
	switch {
	case at != "" && !running:
		s.bringBack(s.ctx, kind, "its container is off")
		return
	case busy || !running || v.State != svcReady || !v.On:
		return
	case at == "" || at != v.Address:
		b.mu.Lock()
		wait := time.Now().Before(b.again[kind].at)
		b.mu.Unlock()
		if wait {
			return
		}
		ctx, cancel := context.WithTimeout(trace.Off(s.ctx), 2*time.Minute)
		defer cancel()
		if b.failed(kind, s.moveOut(ctx, v)) == nil {
			s.events.add(about(s.ctx, aboutService(v.ID)), 0, v.name()+" works in its container now", nil)
		}
		return
	}
	ctx, cancel := context.WithTimeout(trace.Off(s.ctx), time.Minute)
	defer cancel()
	if err := s.pushBoot(ctx, st, v); err != nil {
		if b.noted(kind, err) {
			s.events.add(about(s.ctx, aboutService(v.ID)), 0, "Bring the settings into "+v.name(), err)
		}
	}
	b.mu.Lock()
	wait, pull := time.Since(b.tested[kind]) < bootTest, kind == svcDHCP && time.Since(b.pulled) > leasePull
	b.mu.Unlock()
	if pull {
		s.pullLeases()
	}
	if wait {
		return
	}
	err := s.testBoot(ctx, st, v)
	b.mu.Lock()
	b.tested[kind] = time.Now()
	if err == nil {
		b.fails[kind] = 0
		if time.Since(b.since[kind]) > 10*time.Minute { // before, it may fail again soon
			delete(b.again, kind)
		}
	} else {
		b.fails[kind]++
	}
	over := b.fails[kind] >= bootPatience
	b.mu.Unlock()
	if over {
		s.bringBack(s.ctx, kind, err.Error())
	}
}

func (b *bootState) forget(kind string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.again, kind)
	delete(b.fails, kind)
	delete(b.tested, kind)
}

// failed notes why a service could not move, and waits longer before each new try.
func (b *bootState) failed(kind string, err error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.again[kind]
	if err == nil {
		r.at, r.why = time.Time{}, ""
		b.again[kind] = r
		b.fails[kind], b.tested[kind], b.since[kind] = 0, time.Now(), time.Now()
		return nil
	}
	r.tries++
	r.at, r.why = time.Now().Add(min(time.Minute<<min(r.tries-1, 5), 30*time.Minute)), err.Error()
	b.again[kind] = r
	return err
}

// noted tells whether this is a new problem.
func (b *bootState) noted(kind string, err error) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.again[kind]
	if r.why == err.Error() {
		return false
	}
	r.why = err.Error()
	b.again[kind] = r
	return true
}

// why says what keeps a service out of its container.
func (b *bootState) why(kind string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.again[kind].why
}

// ---- moving ----

// moveOut lets the container do the work. When that fails, the built-in service goes on.
func (s *Server) moveOut(ctx context.Context, v *Service) (err error) {
	b := s.boot
	b.moves.mu.Lock()
	defer b.moves.mu.Unlock()
	kind, unit := v.Kind, bootUnits[v.Kind]
	if b.moves.address(kind) == v.Address {
		return nil
	}
	st := s.store.Get()
	b.mu.Lock()
	delete(b.pushed, v.ID)
	b.mu.Unlock()
	if err := s.pushBoot(ctx, st, v); err != nil {
		return err
	}
	if kind != svcDHCP { // these may both work at the same time
		if err := s.testBoot(ctx, st, v); err != nil {
			return err
		}
	}
	sys := s.sys.with(ctx)
	if kind == svcDHCP {
		if b.moves.address(kind) == "" {
			l, err := s.sys.leases(time.Now())
			if err != nil && !s.sys.Dev {
				return err
			}
			if err := s.putLeases(ctx, v, l); err != nil {
				return err
			}
		}
	}
	if _, err := sys.run("systemctl", "stop", unit); err != nil {
		return err
	}
	b.moves.set(kind, v.Address)
	defer func() {
		if err != nil {
			b.moves.set(kind, "")
			s.boot.relays.end(kind)
			if kind == svcDHCP {
				s.keaUnit(context.WithoutCancel(ctx), v, "stop")
			}
			s.sys.run("systemctl", "start", unit)
		}
	}()
	if kind == svcDHCP {
		if err := s.keaUnit(ctx, v, "restart"); err != nil {
			return err
		}
	}
	s.tendRelays(st)
	if kind == svcDHCP {
		if err := s.wait(ctx, 20*time.Second, errors.New("the DHCP server in the container does not answer"), func() (bool, error) {
			return s.testBoot(ctx, st, v) == nil, nil
		}); err != nil {
			return err
		}
	}
	s.changed() // DHCP hands out its address now
	return nil
}

// bringBack lets the built-in service do the work again.
func (s *Server) bringBack(ctx context.Context, kind, why string) {
	b := s.boot
	b.moves.mu.Lock()
	defer b.moves.mu.Unlock()
	if b.moves.address(kind) == "" {
		return
	}
	v := s.store.Get().serviceOf(kind)
	if kind == svcDHCP {
		if v != nil && s.svc.running(v.ID) {
			s.pullLeases()
			s.keaUnit(trace.Off(ctx), v, "stop")
		}
		b.mu.Lock()
		l, known := b.leases, !b.pulled.IsZero()
		b.mu.Unlock()
		if known {
			if err := s.sys.writeLeases(l); err != nil {
				log.Printf("leases: %v", err)
			}
		}
	}
	b.moves.set(kind, "")
	b.relays.end(kind) // it has the port that the built-in service needs
	_, err := s.sys.run("systemctl", "restart", bootUnits[kind])
	name, whose := serviceKinds[kind].Name, s.ctx
	if v != nil {
		whose = about(s.ctx, aboutService(v.ID))
		if s.svc.running(v.ID) && v.On {
			b.failed(kind, errors.New(why))
		}
	}
	s.events.add(whose, 0, name+" works on this server itself again, because "+why, err)
	s.changed()
}

func (s *Server) keaUnit(ctx context.Context, v *Service, verb string) error {
	return s.inService(ctx, v, svc.Vars{"VERB": verb}, "dhcp-run")
}

// ---- settings ----

// bootConfig is the script with the settings of a service, and what they depend on.
func (s *State) bootConfig(v *Service, tftp string) (script string, vars svc.Vars, err error) {
	switch v.Kind {
	case svcDHCP:
		b, err := keaConfigFor(s, "eth0", tftp)
		return "dhcp-setup", svc.Vars{"CONFIG": string(b)}, err
	case svcDNS:
		options, local, fwd, rev, glpi := bindFilesFor(s, v.Address)
		return "dns-setup", svc.Vars{"OPTIONS": options, "LOCAL": local, "FORWARD": fwd, "REVERSE": rev, "GLPI": glpi}, nil
	case svcTFTP:
		return "tftp-setup", svc.Vars{}, nil
	}
	return "", nil, errors.New("unknown service")
}

func (y *System) tftpAddress(s *State) string {
	return cmp.Or(y.moves.address(svcTFTP), s.Settings.IP())
}

// pushBoot brings the settings into the container when they changed.
func (s *Server) pushBoot(ctx context.Context, st *State, v *Service) error {
	b := s.boot
	part, vars, err := st.bootConfig(v, s.sys.tftpAddress(st))
	if err != nil {
		return err
	}
	sum := digest(part, vars)
	b.mu.Lock()
	same := b.pushed[v.ID] == sum
	b.mu.Unlock()
	if same {
		return nil
	}
	if v.Kind == svcDNS {
		vars["SERIAL"] = fmt.Sprint(uint32(time.Now().Unix()))
	}
	if err := s.inService(ctx, v, vars, part); err != nil {
		return err
	}
	b.mu.Lock()
	b.pushed[v.ID] = sum
	b.mu.Unlock()
	return nil
}

// ---- tests ----

// testBoot asks the service in the container for what clients ask it.
func (s *Server) testBoot(ctx context.Context, st *State, v *Service) error {
	if s.sys.Dev {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	switch v.Kind {
	case svcDNS:
		a, err := dnsAsk(ctx, v.Address, "server."+st.Settings.Domain)
		if err != nil {
			return errors.New("the DNS server in the container does not answer")
		}
		if a.code != 0 || a.count == 0 {
			return errors.New("the DNS server in the container does not know this server")
		}
	case svcTFTP:
		want, err := os.ReadFile(filepath.Join(s.cfg.TFTPDir, "boot.ipxe"))
		if err != nil {
			return err
		}
		got, err := tftpStart(ctx, v.Address, "boot.ipxe")
		if err != nil {
			return errors.New("the TFTP server in the container does not answer")
		}
		if !bytes.HasPrefix(want, got) {
			return errors.New("the TFTP server in the container has other files than this server")
		}
	case svcDHCP:
		if s.boot.relays.offer(ctx) == nil {
			return nil
		}
		// With no address left it has nothing to offer, but it works.
		l, err := s.sys.leases(time.Now())
		if err != nil {
			return errors.New("the DHCP server in the container does not answer")
		}
		if x := st.Settings.lans(); len(x) > 0 && x[0].start.Is4() && x[0].end.Is4() {
			n := 0
			for _, k := range l {
				if a, err := netip.ParseAddr(k.Address); err == nil && x[0].inRange(a) {
					n++
				}
			}
			if n >= int(ipNumber(x[0].end)-ipNumber(x[0].start))+1 {
				return nil
			}
		}
		return errors.New("the DHCP server in the container offers no address")
	}
	return nil
}

// tftpStart gets the first part of a file.
func tftpStart(ctx context.Context, server, name string) ([]byte, error) {
	c, err := net.ListenPacket("udp4", ":0")
	if err != nil {
		return nil, err
	}
	defer c.Close()
	to, err := net.ResolveUDPAddr("udp4", net.JoinHostPort(server, "69"))
	if err != nil {
		return nil, err
	}
	b := make([]byte, 1500)
	for range 3 {
		if ctx.Err() != nil {
			break
		}
		if _, err := c.WriteTo([]byte("\x00\x01"+name+"\x00octet\x00"), to); err != nil {
			return nil, err
		}
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, from, err := c.ReadFrom(b)
		if err != nil {
			continue
		}
		c.WriteTo([]byte("\x00\x05\x00\x00done\x00"), from) // so that it doesn't send it again
		if n < 4 || b[0] != 0 || b[1] != 3 {
			return nil, errors.New("it does not have the file")
		}
		return b[4:n], nil
	}
	return nil, errors.New("no answer")
}

// ---- leases ----

// Kea's own file, in the form of Kea 2.6.
const leaseHead = "address,hwaddr,client_id,valid_lifetime,expire,subnet_id,fqdn_fwd,fqdn_rev,hostname,state,user_context,pool_id\n"

func leaseFile(l []keaLease) string {
	var b strings.Builder
	b.WriteString(leaseHead)
	for _, x := range l {
		name := x.Hostname
		if strings.ContainsFunc(name, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '.' || r == '_')
		}) {
			name = "" // the machine tells it again
		}
		fmt.Fprintf(&b, "%s,%s,%s,%d,%d,%d,0,0,%s,%d,,%d\n", x.Address, x.MAC, x.Client, x.Valid, x.Given+x.Valid, x.Subnet, name, x.State, x.Pool)
	}
	return b.String()
}

// putLeases tells the container which addresses are in use.
func (s *Server) putLeases(ctx context.Context, v *Service, l []keaLease) error {
	h, err := s.svc.containers()
	if err != nil {
		return err
	}
	if err := h.Put(ctx, v.ID, "/root/leases.csv", strings.NewReader(leaseFile(l))); err != nil {
		return fmt.Errorf("the addresses in use could not be copied into the container: %w", err)
	}
	return s.inService(ctx, v, nil, "dhcp-leases")
}

// pullLeases keeps a copy for the case that the container breaks.
func (s *Server) pullLeases() {
	l, err := s.sys.leases(time.Now())
	if err != nil {
		return
	}
	s.boot.mu.Lock()
	defer s.boot.mu.Unlock()
	s.boot.leases, s.boot.pulled = l, time.Now()
	if err := s.sys.writeLeases(l); err != nil { // also for a restart of the whole server
		log.Printf("leases: %v", err)
	}
}

// writeLeases is for the built-in DHCP server while that is off.
func (y *System) writeLeases(l []keaLease) error {
	p, body := y.path(keaLeases), leaseFile(l)
	if old, err := os.ReadFile(p); err == nil && string(old) == body {
		return nil
	}
	// What is left of a cleanup would count as newer.
	if old, err := filepath.Glob(p + ".*"); err == nil {
		for _, x := range old {
			os.Remove(x)
		}
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return err
	}
	tmp := p + ".orch"
	if err := os.WriteFile(tmp, []byte(body), 0o640); err != nil {
		return err
	}
	if d, err := os.Stat(filepath.Dir(p)); err == nil { // Kea has an account of its own
		chownLike(tmp, d)
	}
	return os.Rename(tmp, p)
}

// keaInside talks with the control socket in the container.
func (s *Server) keaInside(in io.Reader, out io.Writer) error {
	v := s.store.Get().serviceOf(svcDHCP)
	h, err := s.svc.containers()
	if err != nil || v == nil {
		return errKea
	}
	ctx, cancel := context.WithTimeout(trace.Off(s.ctx), 10*time.Second)
	defer cancel()
	return h.Pipe(ctx, v.ID, in, out, "/usr/bin/perl", "-MIO::Socket::UNIX", "-e", keaPipe)
}

const keaPipe = `my $s = IO::Socket::UNIX->new(Peer => "` + keaSocket + `") or exit 1; local $/; my $q = <STDIN>; print $s $q; $s->flush; print while sysread($s, $_, 65536);`

// ---- for the web interface ----

type movedView struct {
	// Inside is set while the container does the work. Otherwise it is this server itself.
	Inside bool      `json:"inside"`
	Why    string    `json:"why"`
	Old    []bootOld `json:"old"`
}

// bootOld is a machine that still asks the address of this server.
type bootOld struct {
	Address string    `json:"address"`
	Name    string    `json:"name"`
	At      time.Time `json:"at"`
}

const oldFor = 7 * 24 * time.Hour // without a question, until a machine is forgotten

func (s *Server) movedView(st *State, v *Service) *movedView {
	if !v.boots() {
		return nil
	}
	out := &movedView{Inside: s.boot.moves.address(v.Kind) != "", Why: s.boot.why(v.Kind), Old: []bootOld{}}
	names := st.logNames(&syslogService{})
	for a, at := range s.boot.relays.seen(v.Kind) {
		if time.Since(at) < oldFor {
			out.Old = append(out.Old, bootOld{a, names[a], at})
		}
	}
	slices.SortFunc(out.Old, func(a, b bootOld) int {
		x, _ := netip.ParseAddr(a.Address)
		y, _ := netip.ParseAddr(b.Address)
		return x.Compare(y)
	})
	return out
}

// bootNotices is for the Summary, when a container doesn't do its work.
func (s *Server) bootNotices(st *State) (out []Notice) {
	for _, k := range bootKinds {
		v := st.serving(k)
		if v == nil || s.boot.moves.address(k) != "" || s.svc.working(v.ID) != nil {
			continue
		}
		if why := s.boot.why(k); why != "" {
			out = append(out, Notice{NoticeWarn, fmt.Sprintf("%s works on this server itself, not in its container: %s.", v.name(), why), "#server/services/" + v.ID})
		}
	}
	return out
}

func (v *Service) closed() string {
	if v.kind().Closed {
		return "1"
	}
	return ""
}

// chownLike gives a file the owner of its folder.
func chownLike(p string, d os.FileInfo) {
	if x, ok := d.Sys().(*syscall.Stat_t); ok {
		os.Chown(p, int(x.Uid), int(x.Gid))
	}
}
