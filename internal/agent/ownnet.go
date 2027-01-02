package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// The client's own address, on the adapter that it booted from. It asks DHCP, or
// has a static one from the boot file. A static address that doesn't lead to the
// server is never the end: at the start the client asks DHCP instead, and a change
// while it runs is taken back.

const (
	addressFile = "10-br0.network"
	networkDir  = "/run/systemd/network"
	leaseDir    = "/run/systemd/netif/leases"
)

// addressConfig is the network configuration of the bridge.
func addressConfig(x *proto.StaticNet, server string) string {
	s := "[Match]\nName=" + bootBridge + "\n\n[Network]\nLinkLocalAddressing=no\nIPv6AcceptRA=no\n"
	if x == nil {
		return s + "DHCP=ipv4\n\n[DHCPv4]\nClientIdentifier=mac\nUseDomains=yes\n"
	}
	// The server sends the DNS settings as soon as there is a connection. An address
	// that another machine has already is not used.
	s += "DNS=" + server + "\n\n[Address]\nAddress=" + x.Address + "\nDuplicateAddressDetection=ipv4\n"
	if x.Gateway != "" {
		s += "\n[Route]\nGateway=" + x.Gateway + "\n"
	}
	return s
}

// checkStatic makes sure that nothing else gets into that file.
func checkStatic(x *proto.StaticNet) error {
	if x == nil {
		return nil
	}
	p, err := netip.ParsePrefix(x.Address)
	if err != nil || !p.Addr().Is4() {
		return errors.New("the static address is not valid")
	}
	if g, err := netip.ParseAddr(x.Gateway); x.Gateway != "" && (err != nil || !g.Is4()) {
		return errors.New("the gateway is not valid")
	}
	return nil
}

// netState is kept in the working directory, for when this program restarts.
type netState struct {
	Static   *proto.StaticNet `json:"static"`
	Fallback bool             `json:"fallback"`
}

type ownNet struct {
	mac, server, file string
	changed           func()
	reached           atomic.Bool // the server answered since this program started

	op sync.Mutex // one change at a time

	mu     sync.Mutex
	now    netState
	usual  proto.DNS // for a static address, see proto.Welcome
	dns    proto.DNS // what was chosen for this client
	drop   func()    // ends the connection to the server
	tryID  string    // of the address that is being tried
	kept   chan struct{}
	failed string // the last one that didn't work, until the server knows

	shown   *proto.NetStatus
	shownAt time.Time
}

func newOwnNet(b Boot, runDir string, changed func()) *ownNet {
	n := &ownNet{mac: b.MAC, server: b.Server, file: filepath.Join(runDir, "net.json"), changed: changed, now: netState{Static: b.Static}}
	if s, err := os.ReadFile(n.file); err == nil {
		json.Unmarshal(s, &n.now)
	}
	return n
}

// apply gives the client another address. The caller holds op.
func (n *ownNet) apply(ctx context.Context, s netState) error {
	body := addressConfig(s.Static, n.server)
	if err := os.WriteFile(filepath.Join(networkDir, addressFile), []byte(body), 0o644); err != nil {
		return err
	}
	n.mu.Lock()
	n.now, n.shown = s, nil
	n.mu.Unlock()
	b, _ := json.Marshal(s)
	os.WriteFile(n.file, b, 0o600)
	// What resolvectl set belongs to the old address. The server sends it again.
	run(ctx, "resolvectl", "revert", bootBridge)
	if err := run(ctx, "networkctl", "reload"); err != nil {
		return err
	}
	return run(ctx, "networkctl", "reconfigure", bootBridge)
}

// session takes what ends the connection, until the result is called.
func (n *ownNet) session(cancel func()) func() {
	n.mu.Lock()
	n.drop = cancel
	n.mu.Unlock()
	return func() {
		n.mu.Lock()
		n.drop = nil
		n.mu.Unlock()
	}
}

func (n *ownNet) endSession() {
	n.mu.Lock()
	f := n.drop
	n.mu.Unlock()
	if f != nil {
		f()
	}
}

// fallBack asks DHCP when the static address of the boot file leads nowhere.
func (n *ownNet) fallBack(ctx context.Context, tell func()) {
	n.mu.Lock()
	static := n.now.Static != nil
	n.mu.Unlock()
	if !static {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(proto.NetTryTime):
	}
	if n.reached.Load() {
		return
	}
	n.op.Lock()
	defer n.op.Unlock()
	tell()
	if err := n.apply(ctx, netState{Fallback: true}); err != nil {
		log.Print("network: ", err)
	}
	n.endSession()
}

// try changes the address after the answer is out. Without a word from the server
// at the new address, the old one comes back.
func (n *ownNet) try(in *proto.NetTry) error {
	if err := checkStatic(in.Static); err != nil {
		return err
	}
	if !n.op.TryLock() {
		return errors.New("the address of this client is being changed right now")
	}
	kept := make(chan struct{})
	n.mu.Lock()
	old := n.now
	n.mu.Unlock()
	go func() {
		defer n.op.Unlock()
		ctx := context.Background()
		time.Sleep(500 * time.Millisecond)
		n.mu.Lock()
		n.tryID, n.kept, n.failed = in.ID, kept, ""
		n.mu.Unlock()
		err := n.apply(ctx, netState{Static: in.Static})
		n.endSession()
		if err == nil {
			select {
			case <-kept:
				return
			case <-time.After(proto.NetTryTime):
				err = errors.New("the server could not be reached")
			}
		}
		n.mu.Lock()
		select {
		case <-kept: // at the last moment
			n.mu.Unlock()
			return
		default:
		}
		n.tryID, n.kept, n.failed = "", nil, in.ID
		n.mu.Unlock()
		log.Print("network: back to the old address: ", err)
		if err := n.apply(ctx, old); err != nil {
			log.Print("network: ", err)
		}
		n.endSession()
	}()
	return nil
}

func (n *ownNet) trying() (now, failed string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.tryID, n.failed
}

// welcome takes the server's word about the address. told is the failure that it has heard of.
func (n *ownNet) welcome(keep bool, told string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if keep && n.kept != nil {
		close(n.kept)
		n.tryID, n.kept = "", nil
	}
	if n.failed == told {
		n.failed = ""
	}
}

// setDNS takes the DNS settings that were chosen for this client. usual, if
// given, is what a static address has without them.
func (n *ownNet) setDNS(ctx context.Context, d proto.DNS, usual *proto.DNS) error {
	n.mu.Lock()
	before, told := n.dns, usual == nil
	if usual != nil {
		n.usual = *usual
	}
	n.dns, n.shown = d, nil
	static := n.now.Static != nil
	if static {
		if len(d.Servers) == 0 {
			d.Servers = n.usual.Servers
		}
		if d.Search == "" {
			d.Search = n.usual.Search
		}
	}
	n.mu.Unlock()
	defer n.changed()
	if !static && (told && len(d.Servers) == 0 && d.Search == "" || len(d.Servers) == 0 && len(before.Servers) > 0 || d.Search == "" && before.Search != "") {
		// Back to what DHCP says.
		if err := run(ctx, "resolvectl", "revert", bootBridge); err != nil {
			return err
		}
		if err := run(ctx, "networkctl", "renew", bootBridge); err != nil {
			return err
		}
	}
	if len(d.Servers) > 0 {
		if err := run(ctx, "resolvectl", append([]string{"dns", bootBridge}, d.Servers...)...); err != nil {
			return err
		}
	}
	if d.Search != "" {
		return run(ctx, "resolvectl", "domain", bootBridge, d.Search)
	}
	return nil
}

func (n *ownNet) renew(ctx context.Context) error {
	n.mu.Lock()
	static := n.now.Static != nil
	n.mu.Unlock()
	if static {
		return errors.New("this client has a static address, so DHCP doesn't give it one")
	}
	before := n.read().Lease
	if err := run(ctx, "networkctl", "renew", bootBridge); err != nil {
		return err
	}
	for range 20 {
		time.Sleep(500 * time.Millisecond)
		if s := n.read(); s.Lease != nil && (before == nil || s.Lease.Given.After(before.Given.Add(time.Second))) {
			n.mu.Lock()
			n.shown, n.shownAt = s, time.Now()
			n.mu.Unlock()
			return nil
		}
	}
	return errors.New("the DHCP server did not answer. The client keeps its address for now")
}

func (n *ownNet) wake(macs []string) error {
	p, err := netip.ParsePrefix(n.read().Address)
	if err != nil {
		return errors.New("this client has no address of its own")
	}
	return proto.Wake(p, macs)
}

// ---- what it has now ----

const netShown = 10 * time.Second // the status is sent more often than that

func (n *ownNet) status() *proto.NetStatus {
	if n.mac == "" { // the server itself
		return nil
	}
	n.mu.Lock()
	s := n.shown
	if time.Since(n.shownAt) > netShown {
		s = nil
	}
	n.mu.Unlock()
	if s == nil {
		s = n.read()
		n.mu.Lock()
		n.shown, n.shownAt = s, time.Now()
		n.mu.Unlock()
	}
	return s
}

func (n *ownNet) read() *proto.NetStatus {
	n.mu.Lock()
	now, dns, usual := n.now, n.dns, n.usual
	n.mu.Unlock()
	s := &proto.NetStatus{Mode: proto.NetDHCP, Fallback: now.Fallback, Adapter: n.mac}
	i, err := net.InterfaceByName(bootBridge)
	if err != nil {
		return s
	}
	if l, err := i.Addrs(); err == nil {
		for _, a := range l {
			if p, ok := a.(*net.IPNet); ok && p.IP.To4() != nil && s.Address == "" {
				s.Address = p.String()
			}
		}
	}
	s.Gateway = gatewayOf(readFile("/proc/net/route"), bootBridge)
	if now.Static != nil {
		s.Mode, s.DNS, s.Search = proto.NetStatic, usual.Servers, usual.Search
	} else if b, err := os.ReadFile(filepath.Join(leaseDir, strconv.Itoa(i.Index))); err == nil {
		if s.Lease = parseLease(string(b), leaseTime()); s.Lease != nil {
			s.DNS, s.Search = s.Lease.DNS, s.Lease.Domain
		}
	}
	if len(dns.Servers) > 0 {
		s.DNS = dns.Servers
	}
	if dns.Search != "" {
		s.Search = dns.Search
	}
	return s
}

// gatewayOf finds the default route in /proc/net/route.
func gatewayOf(table, dev string) string {
	for l := range strings.Lines(table) {
		f := strings.Fields(l)
		if len(f) < 8 || f[0] != dev || f[1] != "00000000" || f[2] == "00000000" {
			continue
		}
		if x, err := strconv.ParseUint(f[2], 16, 32); err == nil {
			return netip.AddrFrom4([4]byte{byte(x), byte(x >> 8), byte(x >> 16), byte(x >> 24)}).String()
		}
	}
	return ""
}

// leaseTime is when systemd-networkd got its lease, or renewed it.
func leaseTime() time.Time {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "networkctl", "status", "--json=short", bootBridge).Output()
	if err != nil {
		return time.Time{}
	}
	var v struct {
		Client struct {
			Lease struct {
				At int64 `json:"LeaseTimestampUSec"`
			} `json:"Lease"`
		} `json:"DHCPv4Client"`
	}
	var up unix.Timespec
	if json.Unmarshal(out, &v) != nil || v.Client.Lease.At == 0 || unix.ClockGettime(unix.CLOCK_BOOTTIME, &up) != nil {
		return time.Time{}
	}
	return time.Now().Add(time.Duration(v.Client.Lease.At)*time.Microsecond - time.Duration(up.Nano())).Round(time.Second)
}

// parseLease reads what systemd-networkd writes down about a lease.
func parseLease(s string, given time.Time) *proto.NetLease {
	v := map[string]string{}
	for line := range strings.Lines(s) {
		if k, x, ok := strings.Cut(strings.TrimSpace(line), "="); ok && !strings.HasPrefix(k, "#") {
			v[k] = x
		}
	}
	if v["ADDRESS"] == "" {
		return nil
	}
	l := &proto.NetLease{Server: v["SERVER_ADDRESS"], BootServer: v["NEXT_SERVER"], DNS: strings.Fields(v["DNS"]), Domain: v["DOMAINNAME"], Given: given}
	if r := strings.Fields(v["ROUTER"]); len(r) > 0 {
		l.Router = r[0]
	}
	l.MTU, _ = strconv.Atoi(v["MTU"])
	life, half := timeSpan(v["LIFETIME"]), timeSpan(v["T1"])
	if half == 0 {
		half = life / 2
	}
	if life > 0 && !given.IsZero() {
		l.Renew, l.Expires = given.Add(half), given.Add(life)
	}
	return l
}

var spanUnits = map[string]time.Duration{"y": 31557600 * time.Second, "month": 2629800 * time.Second, "w": 7 * 24 * time.Hour, "d": 24 * time.Hour, "h": time.Hour, "min": time.Minute, "s": time.Second, "": time.Second}

// timeSpan reads the way in which systemd writes one, such as "1d 2h 30min".
// Older versions wrote only seconds.
func timeSpan(s string) (sum time.Duration) {
	for _, f := range strings.Fields(s) {
		i := strings.IndexFunc(f, func(r rune) bool { return r < '0' || r > '9' })
		if i < 0 {
			i = len(f)
		}
		n, err := strconv.Atoi(f[:i])
		u, ok := spanUnits[f[i:]]
		if err != nil || !ok {
			return 0
		}
		sum += time.Duration(n) * u
	}
	return sum
}

// ---- what of the server can be reached ----

const reachWait = 3 * time.Second

func reachServer(ctx context.Context, server string, data []byte) (json.RawMessage, error) {
	var ports []proto.NetPort
	if err := json.Unmarshal(data, &ports); err != nil {
		return nil, err
	}
	if len(ports) > 50 {
		return nil, errors.New("too many ports")
	}
	out := make([]proto.NetReach, len(ports))
	var wg sync.WaitGroup
	for i, p := range ports {
		wg.Go(func() {
			start, err := time.Now(), error(nil)
			addr := net.JoinHostPort(server, strconv.Itoa(p.Port))
			switch p.Kind {
			case "tcp":
				var c net.Conn
				if c, err = (&net.Dialer{Timeout: reachWait}).DialContext(ctx, "tcp4", addr); err == nil {
					c.Close()
				}
			case "dns":
				err = askUDP(addr, dnsQuestion, func(b []byte) bool { return len(b) > 2 && b[0] == dnsQuestion[0] && b[1] == dnsQuestion[1] })
			case "tftp": // the answer comes from another port, which a firewall has to allow too
				err = askUDP(addr, []byte("\x00\x01boot.ipxe\x00octet\x00"), func(b []byte) bool { return len(b) > 1 && b[0] == 0 && b[1] == 3 })
			default:
				err = fmt.Errorf("unknown kind %q", p.Kind)
			}
			r := proto.NetReach{Port: p.Port, UDP: p.Kind != "tcp", Name: p.Name, OK: err == nil, MS: float64(time.Since(start).Microseconds()) / 1000}
			if err != nil {
				r.Text = reachProblem(err)
			}
			out[i] = r
		})
	}
	wg.Wait()
	return json.Marshal(out)
}

func reachProblem(err error) string {
	var t net.Error
	switch {
	case errors.As(err, &t) && t.Timeout():
		return "No answer. A firewall may block it"
	case errors.Is(err, unix.ECONNREFUSED):
		return "Refused"
	case errors.Is(err, unix.ENETUNREACH), errors.Is(err, unix.EHOSTUNREACH):
		return "There is no route to the server"
	}
	return err.Error()
}

// dnsQuestion asks for the name servers of the root, which needs no name that exists.
var dnsQuestion = []byte{0x4f, 0x53, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 2, 0, 1}

func askUDP(addr string, question []byte, good func([]byte) bool) error {
	to, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		return err
	}
	c, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(reachWait))
	if _, err := c.WriteToUDP(question, to); err != nil {
		return err
	}
	b := make([]byte, 2048)
	for {
		k, from, err := c.ReadFromUDP(b)
		if err != nil {
			return err
		}
		if !from.IP.Equal(to.IP) {
			continue
		}
		if !good(b[:k]) {
			return errors.New("it gives a wrong answer")
		}
		return nil
	}
}
