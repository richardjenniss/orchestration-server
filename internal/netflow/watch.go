package netflow

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/rawnet"
)

// Watcher reports the traffic of some adapters to some servers.
type Watcher struct {
	// Find says what Linux calls an adapter now. That of a VM is only there while it runs.
	Find func(s proto.FlowSource) (string, error)

	mu      sync.Mutex
	cfg     proto.NetFlow
	sources []*source
	targets []*target
	out     *exporter
	own     atomic.Pointer[[]netip.AddrPort] // where the reports go, which are not reported
	kick    chan struct{}
}

type source struct {
	proto.FlowSource
	st   proto.FlowSourceStatus
	tab  *table
	mu   sync.Mutex
	ring *rawnet.Ring
	stop atomic.Bool
	done chan struct{}
}

type target struct {
	st   proto.FlowTargetStatus
	conn *net.UDPConn
	to   netip.AddrPort
	next time.Time // when the name is looked up again
}

func New(find func(proto.FlowSource) (string, error)) *Watcher {
	return &Watcher{Find: find, kick: make(chan struct{}, 1)}
}

// Set takes new settings. Those that are the same change nothing.
func (w *Watcher) Set(c proto.NetFlow) {
	w.mu.Lock()
	defer w.mu.Unlock()
	same := func(a, b proto.FlowSource) bool { return a == b }
	if w.out != nil && c.Version == w.cfg.Version && c.Sampling == w.cfg.Sampling && slices.EqualFunc(c.Sources, w.cfg.Sources, same) && slices.Equal(c.Targets, w.cfg.Targets) {
		return
	}
	w.send(true)
	for _, s := range w.sources {
		s.end()
	}
	for _, t := range w.targets {
		if t.conn != nil {
			t.conn.Close()
		}
	}
	w.cfg, w.sources, w.targets = c, nil, nil
	w.out = &exporter{version: c.Version, sampling: c.Sampling, boot: time.Now().Add(-time.Hour)} // flows may be older than this
	if len(c.Targets) > 0 {
		for _, s := range c.Sources {
			w.sources = append(w.sources, &source{FlowSource: s, st: proto.FlowSourceStatus{Key: s.Key()}})
		}
	}
	if len(c.Sources) > 0 {
		for _, t := range c.Targets {
			w.targets = append(w.targets, &target{st: proto.FlowTargetStatus{Address: t}})
		}
	}
	select {
	case w.kick <- struct{}{}:
	default:
	}
}

// Run watches until ctx ends.
func (w *Watcher) Run(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		w.mu.Lock()
		w.step()
		w.mu.Unlock()
		select {
		case <-ctx.Done():
			w.Set(proto.NetFlow{})
			return
		case <-w.kick:
		case <-t.C:
		}
	}
}

func (w *Watcher) step() {
	if len(w.targets) == 0 {
		return
	}
	now := time.Now()
	for _, t := range w.targets {
		t.look(now)
	}
	var own []netip.AddrPort
	for _, t := range w.targets {
		own = append(own, t.to)
	}
	w.own.Store(&own)
	for _, s := range w.sources {
		s.follow(w)
	}
	w.send(false)
}

// look finds the address of a server, now and then again.
func (t *target) look(now time.Time) {
	if now.Before(t.next) {
		return
	}
	t.next = now.Add(10 * time.Minute)
	a, err := net.ResolveUDPAddr("udp4", t.st.Address)
	if err != nil {
		t.next = now.Add(20 * time.Second)
		if t.conn == nil {
			t.st.Error = "its name is unknown"
		}
		return
	}
	if p := a.AddrPort(); t.conn == nil || p != t.to {
		if t.conn != nil {
			t.conn.Close()
		}
		if t.conn, err = net.DialUDP("udp4", nil, a); err != nil {
			t.conn, t.next, t.st.Error = nil, now.Add(20*time.Second), "there is no way to it"
			return
		}
		t.to, t.st.Error = netip.AddrPortFrom(p.Addr().Unmap(), p.Port()), ""
	}
}

func (t *target) write(b []byte) {
	if t.conn == nil {
		return
	}
	if _, err := t.conn.Write(b); errors.Is(err, syscall.ECONNREFUSED) {
		t.st.Error = "nothing listens at this port"
		t.conn.Write(b) // the error belongs to the packet before
	} else if err != nil {
		t.st.Error = "there is no way to it"
		return
	} else {
		t.st.Error = ""
	}
	t.st.Sent++
}

// send reports what is over, or everything.
func (w *Watcher) send(all bool) {
	now := time.Now()
	var l []record
	for _, s := range w.sources {
		s.mu.Lock()
		if s.tab != nil {
			s.tab.expire(now.UnixMilli(), all)
			l = append(l, s.tab.take()...)
		}
		s.mu.Unlock()
	}
	if w.out == nil || len(w.targets) == 0 {
		return
	}
	var out [][]byte
	if w.out.due(now) {
		out = append(out, w.out.templates(now))
	}
	for _, b := range append(out, w.out.packets(l, now)...) {
		for _, t := range w.targets {
			t.write(b)
		}
	}
}

var everything = []unix.SockFilter{{Code: unix.BPF_RET | unix.BPF_K, K: 160}}

// follow starts to watch an adapter that has come, and stops at one that has gone.
func (s *source) follow(w *Watcher) {
	nic, err := w.Find(s.FlowSource)
	var i *net.Interface
	if err == nil {
		i, err = net.InterfaceByName(nic)
	}
	if err != nil {
		if s.ring != nil {
			s.end()
		}
		s.st.Error, s.st.NIC = err.Error(), ""
		return
	}
	if s.ring != nil {
		if s.tab.nic == uint32(i.Index) {
			return
		}
		s.end()
	}
	r, err := rawnet.Open(i.Index, 0, everything, true)
	if err != nil {
		s.st.Error = err.Error()
		return
	}
	s.mu.Lock()
	old := s.tab
	s.tab = newTable(uint32(i.Index), w.cfg.Sampling)
	if old != nil { // what it had is still to be reported
		s.tab.packets, s.tab.bytes, s.tab.done, s.tab.out = old.packets, old.bytes, old.done, old.out
	}
	tab := s.tab
	s.mu.Unlock()
	s.ring, s.done, s.st.NIC, s.st.Error = r, make(chan struct{}), nic, ""
	s.stop.Store(false)
	done := s.done
	go func() {
		defer close(done)
		r.Run(&s.mu, s.stop.Load, func(b []byte, x rawnet.Info) {
			tab.frame(b, x.Len, x.At, x.Tag, x.Out, func(k *key) bool {
				if k.proto != 17 || k.v6 {
					return false
				}
				p := w.own.Load()
				return p != nil && slices.Contains(*p, netip.AddrPortFrom(netip.AddrFrom4([4]byte(k.dst[:4])), k.dport))
			})
		})
	}()
}

func (s *source) end() {
	if s.ring == nil {
		return
	}
	s.stop.Store(true)
	<-s.done
	s.mu.Lock()
	s.tab.expire(time.Now().UnixMilli(), true)
	s.st.Dropped += s.ring.Drops()
	s.mu.Unlock()
	s.ring.Close()
	s.ring = nil
}

// Status is nil when nothing is to be watched.
func (w *Watcher) Status() *proto.FlowStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.sources) == 0 {
		return nil
	}
	r := &proto.FlowStatus{}
	for _, s := range w.sources {
		x := s.st
		s.mu.Lock()
		if s.tab != nil {
			x.Packets, x.Bytes, x.Active, x.Flows = s.tab.packets, s.tab.bytes, len(s.tab.flows), s.tab.done
		}
		s.mu.Unlock()
		if s.ring != nil {
			x.Dropped += s.ring.Drops()
		}
		r.Sources = append(r.Sources, x)
	}
	for _, t := range w.targets {
		r.Targets = append(r.Targets, t.st)
	}
	return r
}

// Try sends the templates to all servers twice and says which ones refuse them. A
// server that says nothing may be fine: NetFlow has no answers.
func (w *Watcher) Try() []proto.FlowTargetStatus {
	for range 2 {
		w.mu.Lock()
		if w.out != nil {
			b := (&exporter{version: proto.FlowV5, boot: time.Now()}).v5([]record{{key: key{src: [16]byte{192, 0, 2, 1}, dst: [16]byte{192, 0, 2, 2}, proto: 17}, flow: flow{first: time.Now().UnixMilli(), last: time.Now().UnixMilli(), packets: 1, bytes: 46}}}, time.Now())
			if w.cfg.Version != proto.FlowV5 {
				b = [][]byte{w.out.templates(time.Now())}
			}
			for _, t := range w.targets {
				t.write(b[0])
			}
		}
		w.mu.Unlock()
		time.Sleep(200 * time.Millisecond)
	}
	if s := w.Status(); s != nil {
		return s.Targets
	}
	return nil
}
