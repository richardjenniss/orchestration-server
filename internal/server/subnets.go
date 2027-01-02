package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Other networks whose machines boot from this server. A router or switch there
// passes their DHCP requests on to us (a DHCP relay) and leads to our network.

// Subnet is one of them.
type Subnet struct {
	ID      uint32 `json:"id"` // made from the network's address, which no two of them share
	Name    string `json:"name"`
	Network string `json:"network"` // 10.80.0.0/24
	Router  string `json:"router"`  // the gateway of its machines
	// Relay is the address that the relay uses, when it is not in the network.
	Relay     string `json:"relay,omitempty"`
	DHCPStart string `json:"dhcpStart"`
	DHCPEnd   string `json:"dhcpEnd"`
	// Via is the router in the client network that leads there, when it is not
	// the one that leads to the internet.
	Via string `json:"via,omitempty"`
}

const maxSubnets = 64

func (c *Settings) subnet(id string) *Subnet {
	for _, n := range c.Subnets {
		if fmt.Sprint(n.ID) == id {
			return n
		}
	}
	return nil
}

// A lan is a network with addresses that we give out: the client network, or one of Subnets.
type lan struct {
	prefix     netip.Prefix
	router     string
	start, end netip.Addr
	sub        *Subnet // nil for the client network
}

func (l *lan) name() string {
	if l.sub == nil {
		return "the client network " + l.prefix.String()
	}
	return l.sub.Name + " (" + l.prefix.String() + ")"
}

// host says whether a machine in this network can have the address.
func (l *lan) host(a netip.Addr) bool {
	return l.prefix.Contains(a) && a != l.prefix.Addr() && a != lastAddr(l.prefix)
}

func (l *lan) inRange(a netip.Addr) bool {
	return l.start.IsValid() && l.end.IsValid() && !a.Less(l.start) && !l.end.Less(a)
}

// lans has the client network first.
func (c *Settings) lans() []lan {
	p, err := netip.ParsePrefix(c.Address)
	if err != nil {
		return nil
	}
	a, _ := netip.ParseAddr(c.DHCPStart)
	b, _ := netip.ParseAddr(c.DHCPEnd)
	out := []lan{{prefix: p.Masked(), router: c.Router, start: a, end: b}}
	for _, n := range c.Subnets {
		p, err := netip.ParsePrefix(n.Network)
		if err != nil {
			continue
		}
		a, _ := netip.ParseAddr(n.DHCPStart)
		b, _ := netip.ParseAddr(n.DHCPEnd)
		out = append(out, lan{p, n.Router, a, b, n})
	}
	return out
}

// lanOf finds the network of an address, or nil when it is none of ours.
func (c *Settings) lanOf(address string) *lan {
	a, err := netip.ParseAddr(address)
	if err != nil {
		return nil
	}
	for _, l := range c.lans() {
		if l.prefix.Contains(a) {
			return &l
		}
	}
	return nil
}

// lanFor is the network that a client was in last. A new one counts to the client network.
func (c *Settings) lanFor(cl *Client) lan {
	if l := c.lanOf(cl.LastIP); l != nil {
		return *l
	}
	if l := c.lans(); len(l) > 0 {
		return l[0]
	}
	return lan{}
}

// networks are all that our services answer.
func (c *Settings) networks() []string {
	var out []string
	for _, l := range c.lans() {
		out = append(out, l.prefix.String())
	}
	return out
}

// takenBy names the part of the network that has this address, or is empty.
func (c *Settings) takenBy(address string) string {
	switch address {
	case "":
		return ""
	case c.IP():
		return "this server"
	case c.Router:
		return "the router"
	case c.DNS2:
		return "the secondary DNS server"
	}
	for _, n := range c.Subnets {
		switch address {
		case n.Router, n.Relay:
			return "the router of " + n.Name
		case n.Via:
			return "the router to " + n.Name
		}
	}
	return ""
}

func (c *Settings) validateSubnets() error {
	if len(c.Subnets) > maxSubnets {
		return errors.New("there are too many other networks")
	}
	main, err := netip.ParsePrefix(c.Address)
	if err != nil {
		return err
	}
	var up netip.Prefix
	if c.Uplink.Interface != "" && c.Uplink.Mode == "static" {
		up, _ = netip.ParsePrefix(c.Uplink.Address)
	}
	seen := map[string]bool{}
	for i, n := range c.Subnets {
		if n == nil {
			return errors.New("the list of other networks is damaged")
		}
		n.Name = strings.TrimSpace(n.Name)
		if n.Name == "" || len(n.Name) > 60 || strings.ContainsFunc(n.Name, func(r rune) bool { return r < ' ' }) {
			return errors.New("the other network needs a name of up to 60 characters")
		}
		if k := strings.ToLower(n.Name); seen[k] {
			return fmt.Errorf("there are two networks with the name %s", n.Name)
		} else {
			seen[k] = true
		}
		p, err := netip.ParsePrefix(n.Network)
		if err != nil || !p.Addr().Is4() || p.Bits() < 8 || p.Bits() > 29 {
			return fmt.Errorf("the network of %s must look like 10.80.0.0/24, with a prefix from /8 to /29", n.Name)
		}
		p = p.Masked()
		if a := p.Addr(); a.IsMulticast() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.As4()[0] == 0 || a.As4()[0] >= 224 {
			return fmt.Errorf("%s is no network for computers", p)
		}
		n.Network, n.ID = p.String(), ipNumber(p.Addr())
		if p.Overlaps(main) {
			return fmt.Errorf("%s overlaps the client network %s. Machines in the same network need no relay", p, main.Masked())
		}
		if up.IsValid() && p.Overlaps(up) {
			return fmt.Errorf("%s overlaps the network of the second adapter, %s", p, up.Masked())
		}
		for _, o := range c.Subnets[:i] {
			if q, err := netip.ParsePrefix(o.Network); err == nil && p.Overlaps(q) {
				return fmt.Errorf("%s overlaps %s (%s)", p, o.Name, o.Network)
			}
		}
		l := lan{prefix: p}
		for _, x := range []struct {
			what string
			s    string
			to   *netip.Addr
		}{{"the router in " + n.Name, n.Router, new(netip.Addr)}, {"the first address of " + n.Name, n.DHCPStart, &l.start}, {"the last address of " + n.Name, n.DHCPEnd, &l.end}} {
			a, err := parseV4(x.what, x.s)
			if err != nil {
				return err
			}
			if !l.host(a) {
				return fmt.Errorf("%s must be an address in %s", x.what, p)
			}
			*x.to = a
		}
		if l.end.Less(l.start) {
			return fmt.Errorf("the address range of %s must be in order", n.Name)
		}
		if l.inRange(netip.MustParseAddr(n.Router)) {
			return fmt.Errorf("the address range of %s can't include its router", n.Name)
		}
		if n.Relay == n.Router {
			n.Relay = ""
		}
		if n.Relay != "" {
			a, err := parseV4("the address of the relay", n.Relay)
			if err != nil {
				return err
			}
			if l.inRange(a) {
				return fmt.Errorf("the address range of %s can't include its relay", n.Name)
			}
			for _, o := range c.Subnets[:i] {
				if o.Relay == n.Relay {
					return fmt.Errorf("%s has the same relay address. The server tells the networks apart by it", o.Name)
				}
			}
		}
		if n.Via == c.Router {
			n.Via = ""
		}
		if n.Via == "" && c.Router == "" {
			return fmt.Errorf("the server needs a way to %s. Enter the router in the client network that leads there", n.Name)
		}
		if n.Via != "" {
			a, err := parseV4("the router to "+n.Name, n.Via)
			if err != nil {
				return err
			}
			m := lan{prefix: main.Masked()}
			m.start, _ = netip.ParseAddr(c.DHCPStart)
			m.end, _ = netip.ParseAddr(c.DHCPEnd)
			if !m.host(a) || a == main.Addr() {
				return fmt.Errorf("the router to %s must be another address in the client network %s", n.Name, main.Masked())
			}
			if m.inRange(a) {
				return fmt.Errorf("the router to %s can't be in the DHCP range of the client network", n.Name)
			}
		}
	}
	return nil
}

// routes lead our answers back to the other networks.
func (c *Settings) routes() string {
	s := ""
	for _, n := range c.Subnets {
		s += fmt.Sprintf("\n[Route]\nDestination=%s\nGateway=%s\n", n.Network, cmp.Or(n.Via, c.Router))
	}
	return s
}

// ---- turning machines on ----

// wake turns a client on. The signal doesn't pass routers, so for another network
// one of its clients sends it. how says which way it went.
func (s *Server) wake(ctx context.Context, c *Client) (how string, err error) {
	set := s.store.Get().Settings
	l := set.lanFor(c)
	own, err := netip.ParsePrefix(set.Address)
	if err != nil {
		return "", err
	}
	if l.sub == nil {
		return "", proto.Wake(own, c.MACs)
	}
	for _, x := range s.store.Get().Clients {
		a := s.hub.get(x.ID)
		if a == nil || x.ID == c.ID || a.local != nil {
			continue
		}
		if ip, err := netip.ParseAddr(a.ip); err != nil || !l.prefix.Contains(ip) {
			continue
		}
		actx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := a.call(actx, proto.CmdWake, proto.WakeUp{MACs: c.MACs})
		cancel()
		if err == nil {
			return "through " + x.Name, nil
		}
	}
	u, err := net.ListenUDP("udp4", &net.UDPAddr{IP: own.Addr().AsSlice()})
	if err != nil {
		return "", err
	}
	defer u.Close()
	return "through the router, which may not pass it on, because no other client is on in " + l.sub.Name, proto.WakeThrough(u, lastAddr(l.prefix), c.MACs)
}

// wakeWord is the line of the task list.
func wakeWord(how string) string {
	if how == "" {
		return "Turn on client (Wake-on-LAN sent)"
	}
	return "Turn on client (Wake-on-LAN sent " + how + ")"
}

// ---- tests ----

type netCheck struct {
	Name string  `json:"name"`
	OK   bool    `json:"ok"`
	Warn bool    `json:"warn,omitempty"` // it may still be all right
	Text string  `json:"text"`
	MS   float64 `json:"ms,omitempty"`
}

// serverPorts are what clients use, as far as this server offers it now.
func (s *Server) serverPorts(ctx context.Context) []proto.NetPort {
	l := []proto.NetPort{{Name: "Start files (TFTP)", Kind: "tftp", Port: 69}, {Name: "DNS", Kind: "dns", Port: 53}, {Name: "Start files (HTTP)", Kind: "tcp", Port: 80}, {Name: "Agent and web interface (HTTPS)", Kind: "tcp", Port: 443}}
	ip := s.store.Get().Settings.IP()
	for _, p := range []proto.NetPort{{Name: "Storage (NFS)", Kind: "tcp", Port: 2049}, {Name: "Storage for backups (SMB)", Kind: "tcp", Port: 445}} {
		c, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp4", net.JoinHostPort(ip, fmt.Sprint(p.Port)))
		if err == nil {
			c.Close()
			l = append(l, p)
		}
	}
	return l
}

// reachFrom lets a client try all of them.
func (s *Server) reachFrom(ctx context.Context, id int) ([]netCheck, error) {
	a := s.hub.get(id)
	if a == nil {
		return nil, errOffline
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	b, err := a.ask(ctx, proto.CmdNetReach, s.serverPorts(ctx))
	if err != nil {
		return nil, err
	}
	var l []proto.NetReach
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, err
	}
	out := []netCheck{}
	for _, r := range l {
		kind := "TCP"
		if r.UDP {
			kind = "UDP"
		}
		out = append(out, netCheck{Name: fmt.Sprintf("%s, %s %d", r.Name, kind, r.Port), OK: r.OK, Text: cmp.Or(r.Text, "Works"), MS: r.MS})
	}
	return out, nil
}

func (s *Server) pings(address string) bool {
	_, err := s.sys.run("ping", "-n", "-q", "-c", "2", "-i", "0.3", "-W", "1", address)
	return err == nil
}

// testSubnet follows the way from here to the machines there.
func (s *Server) testSubnet(ctx context.Context, n *Subnet) []netCheck {
	st := s.store.Get()
	out := []netCheck{}
	add := func(name string, ok, warn bool, text string) {
		out = append(out, netCheck{Name: name, OK: ok, Warn: warn, Text: text})
	}
	near := cmp.Or(n.Via, st.Settings.Router)
	if s.pings(near) {
		add("Router in the client network, "+near, true, false, "Answers")
	} else {
		add("Router in the client network, "+near, false, true, "Doesn't answer a ping. Some routers never do")
	}
	if s.pings(n.Router) {
		add("Router in "+n.Name+", "+n.Router, true, false, "Answers")
	} else {
		add("Router in "+n.Name+", "+n.Router, false, true, "Doesn't answer a ping. Check that "+near+" leads there, and that the router has a way back to "+st.Settings.lans()[0].prefix.String())
	}
	l, err := s.sys.leases(time.Now())
	count := 0
	for _, x := range l {
		if a := st.Settings.lanOf(x.Address); a != nil && a.sub != nil && a.sub.ID == n.ID {
			count++
		}
	}
	switch {
	case err != nil:
		add("DHCP relay", false, false, err.Error())
	case count == 0:
		add("DHCP relay", false, true, "No machine there has an address from here yet. Start one, and if it gets none, check the relay")
	default:
		add("DHCP relay", true, false, fmt.Sprintf("Works, %d given out", count))
	}
	for _, c := range st.Clients {
		a := s.hub.get(c.ID)
		if a == nil || a.local != nil {
			continue
		}
		if x := st.Settings.lanOf(a.ip); x == nil || x.sub == nil || x.sub.ID != n.ID {
			continue
		}
		l, err := s.reachFrom(ctx, c.ID)
		if err != nil {
			add("Ports, tried by "+c.Name, false, false, err.Error())
			return out
		}
		for _, r := range l {
			r.Name += ", tried by " + c.Name
			out = append(out, r)
		}
		return out
	}
	add("Ports", false, true, "They are tried as soon as a client there is connected")
	return out
}

// ---- for the web interface ----

func (s *Server) subnetRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	put := func(w http.ResponseWriter, r *http.Request) {
		var in Subnet
		if !readJSON(w, r, &in) {
			return
		}
		id := r.PathValue("id")
		for _, x := range []*string{&in.Network, &in.Router, &in.Relay, &in.DHCPStart, &in.DHCPEnd, &in.Via} {
			*x = strings.TrimSpace(*x)
		}
		what := "Other network added: "
		before := s.store.Get().Settings
		if !s.save(w, func(st *State) error {
			c := &st.Settings
			if id == "" {
				c.Subnets = append(c.Subnets, &in)
			} else {
				old := c.subnet(id)
				if old == nil {
					return errors.New("that network is not in the list any more")
				}
				*old, what = in, "Other network changed: "
			}
			if err := c.validate(); err != nil {
				return err
			}
			return st.addressesFit(&in)
		}) {
			return
		}
		s.subnetsChanged(before)
		s.events.add(r.Context(), 0, what+strings.TrimSpace(in.Name), nil)
		writeJSON(w, ok)
	}
	mux.HandleFunc("POST /api/network/subnets", put)
	mux.HandleFunc("PUT /api/network/subnets/{id}", put)
	mux.HandleFunc("DELETE /api/network/subnets/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, name := r.PathValue("id"), ""
		before := s.store.Get().Settings
		if s.save(w, func(st *State) error {
			n := st.Settings.subnet(id)
			if n == nil {
				return errors.New("that network is not in the list any more")
			}
			name = n.Name
			st.Settings.Subnets = slices.DeleteFunc(st.Settings.Subnets, func(x *Subnet) bool { return x == n })
			return nil
		}) {
			s.subnetsChanged(before)
			s.events.add(r.Context(), 0, "Other network removed: "+name, nil)
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("POST /api/network/subnets/{id}/test", func(w http.ResponseWriter, r *http.Request) {
		n := s.store.Get().Settings.subnet(r.PathValue("id"))
		if n == nil {
			httpError(w, http.StatusNotFound, errors.New("that network is not in the list any more"))
			return
		}
		writeJSON(w, s.testSubnet(r.Context(), n))
	})
}

// addressesFit refuses a network whose router has the address of a machine.
func (s *State) addressesFit(n *Subnet) error {
	for _, c := range s.Clients {
		for _, a := range []string{n.Router, n.Relay, n.Via} {
			if a != "" && (c.hasStatic(a) || c.hasFixed(a)) {
				return fmt.Errorf("%s has the address %s", c.Name, a)
			}
		}
	}
	return nil
}

// subnetsChanged stops sharing files with networks that are gone. The rest follows by itself.
func (s *Server) subnetsChanged(before Settings) {
	now := s.store.Get().Settings
	for _, n := range before.networks() {
		if !slices.Contains(now.networks(), n) {
			s.storage.unexportAll(n)
		}
	}
	s.storage.Kick()
}
