package server

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

// Relays pass on what machines still send to this server, after DHCP, DNS or TFTP moved
// into a container: those with a fixed address of the DNS server, routers that relay
// DHCP, DHCP servers of others that name this server for the start.

// lookupPort is where the DNS server in its container asks for names on the internet,
// when only this server has a way there.
const lookupPort = "1053"

const maxRelayed = 1024 // questions at the same time, for each relay

type relay struct {
	key   string // what it was made for
	close []io.Closer
}

type relays struct {
	mu   sync.Mutex
	list map[string]*relay // by kind, and "lookup"
	last map[string]map[string]time.Time

	dhcp   net.PacketConn
	offers map[uint32]chan struct{} // that a test waits for, by its number
	here   netip.Addr
	to     *net.UDPAddr
	own    map[string]bool // addresses that don't count as old
}

// tendRelays brings the relays in line with what moved.
func (s *Server) tendRelays(st *State) {
	r, ip := &s.boot.relays, st.Settings.IP()
	own := map[string]bool{ip: true, "127.0.0.1": true}
	for _, v := range st.Services {
		own[v.Address] = true
	}
	r.mu.Lock()
	r.own = own
	r.mu.Unlock()
	if s.sys.Dev {
		return
	}
	for _, kind := range bootKinds {
		to := s.boot.moves.address(kind)
		if to == "" {
			r.end(kind)
			continue
		}
		r.put(kind, ip+" "+to, func() (*relay, error) {
			switch kind {
			case svcDNS:
				return r.openDNS(ip+":53", []string{to + ":53"}, func(a string) bool { r.note(kind, a); return true })
			case svcTFTP:
				return r.openTFTP(ip+":69", to+":69")
			}
			return r.openDHCP(ip, to)
		})
	}
	dns, f := s.boot.moves.address(svcDNS), forwarders(st.Settings)
	if dns == "" || len(f) == 0 || st.Settings.Uplink.Interface == "" {
		r.end("lookup")
		return
	}
	for i, a := range f {
		if x, err := netip.ParseAddr(a); err == nil && x.Is4() {
			f[i] = net.JoinHostPort(a, "53")
		}
	}
	r.put("lookup", ip+" "+dns+" "+strings.Join(f, " "), func() (*relay, error) {
		return r.openDNS(net.JoinHostPort(ip, lookupPort), f, func(a string) bool { return a == dns })
	})
}

// put opens a relay, unless it is there already.
func (r *relays) put(kind, key string, open func() (*relay, error)) {
	r.mu.Lock()
	old := r.list[kind]
	r.mu.Unlock()
	if old != nil && old.key == key {
		return
	}
	r.end(kind)
	x, err := open()
	if err != nil {
		log.Printf("passing on %s: %v", kind, err) // tried again at the next look
		return
	}
	x.key = key
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.list == nil {
		r.list = map[string]*relay{}
	}
	r.list[kind] = x
}

func (r *relays) end(kind string) {
	r.mu.Lock()
	x := r.list[kind]
	delete(r.list, kind)
	if kind == svcDHCP {
		r.dhcp = nil
	}
	r.mu.Unlock()
	if x != nil {
		for _, c := range x.close {
			c.Close()
		}
	}
}

func (r *relays) stop() {
	r.mu.Lock()
	l := slices.Collect(maps.Keys(r.list))
	r.mu.Unlock()
	for _, k := range l {
		r.end(k)
	}
}

// note remembers who still uses the old address.
func (r *relays) note(kind, address string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.own[address] {
		return
	}
	if r.last == nil {
		r.last = map[string]map[string]time.Time{}
	}
	m := r.last[kind]
	if m == nil {
		m = map[string]time.Time{}
		r.last[kind] = m
	}
	if _, ok := m[address]; !ok && len(m) >= 4096 {
		return
	}
	m[address] = time.Now()
}

func (r *relays) seen(kind string) map[string]time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.last[kind])
}

func hostOf(a net.Addr) string {
	h, _, _ := net.SplitHostPort(a.String())
	return h
}

// ---- DNS ----

// openDNS asks the first of the servers, and the next ones when that is silent.
func (r *relays) openDNS(at string, to []string, may func(address string) bool) (*relay, error) {
	u, err := net.ListenPacket("udp4", at)
	if err != nil {
		return nil, err
	}
	t, err := net.Listen("tcp4", at)
	if err != nil {
		u.Close()
		return nil, err
	}
	room := make(chan struct{}, maxRelayed)
	enter := func() bool {
		select {
		case room <- struct{}{}:
			return true
		default:
			return false // the machine asks again
		}
	}
	go func() {
		b := make([]byte, 65535)
		for {
			n, from, err := u.ReadFrom(b)
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil || n < 12 || !may(hostOf(from)) || !enter() {
				continue
			}
			q := slices.Clone(b[:n])
			go func() {
				defer func() { <-room }()
				if a := askDNS(q, to); a != nil {
					u.WriteTo(a, from)
				}
			}()
		}
	}()
	go func() {
		for {
			c, err := t.Accept()
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			if !may(hostOf(c.RemoteAddr())) || !enter() {
				c.Close()
				continue
			}
			go func() {
				defer func() { <-room }()
				defer c.Close()
				for _, x := range to {
					d, err := net.DialTimeout("tcp4", x, 3*time.Second)
					if err != nil {
						continue
					}
					defer d.Close()
					end := time.Now().Add(time.Minute)
					c.SetDeadline(end)
					d.SetDeadline(end)
					go func() { io.Copy(d, c); d.(*net.TCPConn).CloseWrite() }()
					io.Copy(c, d)
					return
				}
			}()
		}
	}()
	return &relay{close: []io.Closer{u, t}}, nil
}

func askDNS(q []byte, to []string) []byte {
	wait := 5 * time.Second
	if len(to) > 1 {
		wait = 2 * time.Second
	}
	b := make([]byte, 65535)
	for _, x := range to {
		c, err := net.Dial("udp4", x)
		if err != nil {
			continue
		}
		c.SetDeadline(time.Now().Add(wait))
		c.Write(q)
		for {
			n, err := c.Read(b)
			if err != nil {
				break
			}
			if n >= 12 && b[0] == q[0] && b[1] == q[1] {
				c.Close()
				return b[:n]
			}
		}
		c.Close()
	}
	return nil
}

// ---- TFTP ----

// openTFTP has a pair of ports for each file, as the protocol wants it.
func (r *relays) openTFTP(at, to string) (*relay, error) {
	u, err := net.ListenPacket("udp4", at)
	if err != nil {
		return nil, err
	}
	server, err := net.ResolveUDPAddr("udp4", to)
	if err != nil {
		u.Close()
		return nil, err
	}
	here := hostOf(u.LocalAddr())
	room := make(chan struct{}, maxRelayed)
	go func() {
		b := make([]byte, 65535)
		for {
			n, from, err := u.ReadFrom(b)
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil || n < 4 || b[0] != 0 || b[1] != 1 { // only to read
				continue
			}
			select {
			case room <- struct{}{}:
			default:
				continue
			}
			r.note(svcTFTP, hostOf(from))
			q := slices.Clone(b[:n])
			go func() {
				defer func() { <-room }()
				passFile(here, q, from, server)
			}()
		}
	}()
	return &relay{close: []io.Closer{u}}, nil
}

const fileSilence = 30 * time.Second // then a transfer is over

func passFile(here string, q []byte, client net.Addr, server *net.UDPAddr) {
	a, err := net.ListenPacket("udp4", net.JoinHostPort(here, "0")) // towards the client
	if err != nil {
		return
	}
	defer a.Close()
	b, err := net.ListenPacket("udp4", net.JoinHostPort(here, "0")) // towards the container
	if err != nil {
		return
	}
	defer b.Close()
	if _, err := b.WriteTo(q, server); err != nil {
		return
	}
	other := make(chan net.Addr, 1) // the port that the server took for this file
	go func() {
		defer b.Close()
		p := make([]byte, 65535)
		var to net.Addr
		for {
			a.SetReadDeadline(time.Now().Add(fileSilence))
			n, from, err := a.ReadFrom(p)
			if err != nil {
				return
			}
			if from.String() != client.String() {
				continue
			}
			if to == nil {
				select {
				case to = <-other:
				default:
					continue
				}
			}
			b.WriteTo(p[:n], to)
		}
	}()
	p := make([]byte, 65535)
	var from net.Addr
	for {
		b.SetReadDeadline(time.Now().Add(fileSilence))
		n, x, err := b.ReadFrom(p)
		if err != nil {
			return
		}
		if from == nil && hostOf(x) == server.IP.String() {
			from = x
			other <- x
		}
		if from == nil || x.String() != from.String() {
			continue
		}
		a.WriteTo(p[:n], client)
	}
}

// ---- DHCP ----

// openDHCP gets only what is sent to this server itself: by routers that relay, and by
// machines that want to keep the address they got from here. What everybody hears goes
// to the container anyway. It answers by itself.
func (r *relays) openDHCP(ip, to string) (*relay, error) {
	here, err := netip.ParseAddr(ip)
	if err != nil {
		return nil, err
	}
	server, err := net.ResolveUDPAddr("udp4", to+":67")
	if err != nil {
		return nil, err
	}
	u, err := net.ListenPacket("udp4", ip+":67")
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.dhcp, r.here, r.to = u, here, server
	r.mu.Unlock()
	go func() {
		b := make([]byte, 65535)
		for {
			n, from, err := u.ReadFrom(b)
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil || n < 240 {
				continue
			}
			if b[0] == 2 { // the answer to a test
				r.mu.Lock()
				c := r.offers[binary.BigEndian.Uint32(b[4:])]
				delete(r.offers, binary.BigEndian.Uint32(b[4:]))
				r.mu.Unlock()
				if c != nil && hostOf(from) == to {
					close(c)
				}
				continue
			}
			if b[0] != 1 {
				continue
			}
			r.note(svcDHCP, hostOf(from))
			u.WriteTo(b[:n], server)
		}
	}()
	return &relay{close: []io.Closer{u}}, nil
}

// offer asks for an address like a router that passes on the question of a new machine.
// The machine doesn't exist and never takes the address, so it stays free.
func (r *relays) offer(ctx context.Context) error {
	for range 3 {
		r.mu.Lock()
		u, here, to := r.dhcp, r.here, r.to
		id := uint32(time.Now().UnixNano())
		c := make(chan struct{})
		if r.offers == nil {
			r.offers = map[uint32]chan struct{}{}
		}
		r.offers[id] = c
		r.mu.Unlock()
		forget := func() { r.mu.Lock(); delete(r.offers, id); r.mu.Unlock() }
		if u == nil {
			forget()
			return errors.New("the relay is not open")
		}
		if _, err := u.WriteTo(discover(id, here), to); err != nil {
			forget()
			return err
		}
		select {
		case <-c:
			return nil
		case <-ctx.Done():
			forget()
			return ctx.Err()
		case <-time.After(2 * time.Second):
			forget()
		}
	}
	return errors.New("no answer")
}

func discover(id uint32, relay netip.Addr) []byte {
	b := make([]byte, 236, 300)
	b[0], b[1], b[2], b[3] = 1, 1, 6, 1
	binary.BigEndian.PutUint32(b[4:], id)
	g := relay.As4()
	copy(b[24:], g[:])
	copy(b[28:], []byte{0x02, 'o', 'r', 'c', 'h', 0}) // an address that no real adapter has
	b = append(b, 99, 130, 83, 99, 53, 1, 1, 255)
	return append(b, make([]byte, 300-len(b))...)
}
