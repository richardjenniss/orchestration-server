package nettest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/rawnet"
)

// port is this end of a test.
type port struct {
	nic   string
	index int
	key   uint32
	seal  []byte
	self  addr

	mu    sync.Mutex // for what follows
	peer  addr
	known bool
	flows []Flow // that come in
	echo  [][]byte
	heads []int // where the head of an echo starts
	nics  Counters
	drops uint64
	run   *sending

	rings  []*rawnet.Ring
	counts []*counter
	outs   []*rawnet.Sender // of the rings, for echoes
	out    *rawnet.Sender   // for orders
	outMu  sync.Mutex
	delays [16]delays

	asks    chan order // for the end that answers
	replies sync.Map   // number -> chan []byte
	seq     atomic.Uint32
	stop    atomic.Bool
	wg      sync.WaitGroup
}

type order struct {
	seq      uint32
	body     []byte
	mac      [6]byte
	ip, self [4]byte
	tag      uint16
}

var groups atomic.Int32

// openPort starts to listen. self has the address that frames come from.
func openPort(nic string, key []byte, self addr) (*port, error) {
	if len(key) < 32 {
		return nil, errors.New("the test has no key")
	}
	i, err := net.InterfaceByName(nic)
	if err != nil {
		return nil, err
	}
	p := &port{nic: nic, index: i.Index, self: self, seal: key, asks: make(chan order, 64)}
	p.key = uint32(key[0])<<24 | uint32(key[1])<<16 | uint32(key[2])<<8 | uint32(key[3])
	copy(p.self.mac[:], i.HardwareAddr)
	n := max(1, min(4, runtime.NumCPU()))
	group := 0
	if n > 1 {
		group = int(time.Now().UnixNano()/1000+int64(groups.Add(1)))&0x7fff | 1
	}
	fail := func(err error) (*port, error) { p.close(); return nil, err }
	if p.out, err = rawnet.NewSender(p.index); err != nil {
		return fail(err)
	}
	for range n {
		r, err := rawnet.Open(p.index, group, testFilter(p.key, 96), false)
		if err != nil {
			return fail(err)
		}
		p.rings = append(p.rings, r)
		o, err := rawnet.NewSender(p.index)
		if err != nil {
			return fail(err)
		}
		p.outs = append(p.outs, o)
		p.counts = append(p.counts, &counter{})
	}
	p.guard(true)
	for i, r := range p.rings {
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			runtime.LockOSThread()
			c := p.counts[i]
			r.Run(&c.mu, p.stop.Load, func(b []byte, x rawnet.Info) { p.take(c, p.outs[i], b, x.At, x.Tag) })
		}()
	}
	return p, nil
}

func (p *port) close() {
	p.halt()
	p.stop.Store(true)
	p.wg.Wait()
	for _, r := range p.rings {
		r.Close()
	}
	for _, s := range p.outs {
		s.Close()
	}
	if p.out != nil {
		p.out.Close()
	}
	if len(p.rings) > 0 {
		p.guard(false)
	}
}

// guard keeps the frames of the test away from the bridge, the VMs and this PC's own
// network, which would only lose time with them. The test works without it too.
func (p *port) guard(on bool) {
	table := fmt.Sprintf("orch_nettest_%d", p.index)
	exec.Command("nft", "delete", "table", "netdev", table).Run()
	if on {
		exec.Command("nft", fmt.Sprintf(`table netdev %s { chain in { type filter hook ingress device "%s" priority -100; meta protocol ip udp dport %d-%d drop; }; }`, table, p.nic, portFirst, portCtl)).Run()
	}
}

func (p *port) take(c *counter, out *rawnet.Sender, b []byte, at int64, tag uint16) {
	if len(b) < offData {
		return
	}
	var h head
	h.get(b[offHead:])
	switch h.kind {
	case kindData:
		c.take(&h, b, at)
	case kindProbe:
		c.take(&h, b, at)
		p.mu.Lock()
		defer p.mu.Unlock()
		if n := int(h.stream >> 4); n < len(p.echo) {
			e := p.echo[n][p.heads[n]:]
			h.kind = kindEcho
			h.put(e)
			t := stamp(now() - at)
			e[14], e[15], e[16], e[17] = byte(t>>24), byte(t>>16), byte(t>>8), byte(t)
			out.One(p.echo[n])
		}
	case kindEcho:
		if len(b) >= offData+4 {
			e := b[offData:]
			stay := uint32(e[0])<<24 | uint32(e[1])<<16 | uint32(e[2])<<8 | uint32(e[3])
			p.delays[h.stream>>4].add(since(stamp(at)-h.ts, stay))
		}
	case kindAsk, kindReply:
		if len(b) < offData+sealLen+2 {
			return
		}
		n := int(b[offData+sealLen])<<8 | int(b[offData+sealLen+1])
		body := b[offData+sealLen+2:]
		if n > len(body) || string(seal(p.seal, h.kind, h.seq, body[:n])) != string(b[offData:offData+sealLen]) {
			return
		}
		body = slices.Clone(body[:n]) // the ring is used again
		if h.kind == kindReply {
			if ch, ok := p.replies.Load(h.seq); ok {
				select {
				case ch.(chan []byte) <- body:
				default:
				}
			}
			return
		}
		o := order{seq: h.seq, body: body, tag: tag}
		copy(o.mac[:], b[6:])
		copy(o.ip[:], b[ethLen+12:])
		copy(o.self[:], b[ethLen+16:])
		select {
		case p.asks <- o:
		default:
		}
	}
}

// order sends an order or the reply to one.
func (p *port) order(kind byte, seq uint32, body []byte) error {
	if len(body) > 1400 {
		return errors.New("an order is too long for a frame")
	}
	p.mu.Lock()
	to := p.peer
	p.mu.Unlock()
	b, at := build(offData+sealLen+2+len(body)+fcsLen+tagLen, &p.self, &to, portCtl, portCtl)
	(&head{key: p.key, kind: kind, seq: seq}).put(b[at:])
	rest := b[at+headLen:]
	copy(rest, seal(p.seal, kind, seq, body))
	rest[sealLen], rest[sealLen+1] = byte(len(body)>>8), byte(len(body))
	copy(rest[sealLen+2:], body)
	p.outMu.Lock()
	defer p.outMu.Unlock()
	return p.out.One(b)
}

// ---- what both ends can be told ----

func (p *port) prepare(flows []Flow) error {
	snap := 96
	p.mu.Lock()
	p.flows, p.echo, p.heads = flows, nil, nil
	for i, f := range flows {
		to := p.peer
		to.vlan, to.prio = f.VLAN, f.Prio
		b, at := build(f.Size, &p.self, &to, portFirst+8, uint16(portFirst+i))
		p.echo, p.heads = append(p.echo, b), append(p.heads, at)
		if f.Pattern > 0 {
			snap = 1 << 18
		}
	}
	p.mu.Unlock()
	for i, r := range p.rings {
		if err := r.Filter(testFilter(p.key, snap)); err != nil {
			return err
		}
		p.counts[i].reset(flows)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nics, p.drops = counters(p.nic), p.dropped()
	return nil
}

func (p *port) dropped() (n uint64) {
	for _, r := range p.rings {
		n += r.Drops()
	}
	return n
}

func (p *port) start(flows []Flow, d time.Duration) error {
	p.halt()
	for i := range p.delays {
		p.delays[i].take()
		p.delays[i].recent()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.run = p.send(flows, d)
	return nil
}

func (p *port) halt() error {
	p.mu.Lock()
	r := p.run
	p.mu.Unlock()
	if r != nil {
		r.stop.Store(true)
		r.wg.Wait()
	}
	return nil
}

// sent is nil while it still sends.
func (p *port) sent() ([]Sent, error) {
	p.mu.Lock()
	r := p.run
	p.mu.Unlock()
	if r == nil || !r.done() {
		return nil, nil
	}
	return r.sent, r.err
}

func (p *port) counted(context.Context) (*Counted, error) {
	r := &Counted{Delay: -1}
	for _, c := range p.counts {
		c.mu.Lock()
		if r.Services == nil {
			r.Services = make([]Count, len(c.services))
		}
		for i := range c.services {
			r.Services[i].add(&c.services[i])
		}
		c.mu.Unlock()
	}
	sum, n := 0.0, uint64(0)
	for i := range p.delays {
		s, k := p.delays[i].recent()
		sum, n = sum+s, n+k
	}
	if n > 0 {
		r.Delay = sum / float64(n) / 1e6
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	r.NIC = counters(p.nic).minus(p.nics)
	r.Drops = p.dropped() - p.drops
	return r, nil
}

func (p *port) delay() ([]Delay, error) {
	p.mu.Lock()
	n := 0
	if p.run != nil {
		n = len(p.run.live)
	}
	p.mu.Unlock()
	r := make([]Delay, n)
	for i := range r {
		r[i] = p.delays[i].take()
	}
	return r, nil
}

// about is what the other end wants to know first.
type about struct {
	Speed int `json:"speed"`
	MTU   int `json:"mtu"`
	Cores int `json:"cores"`
}

func (p *port) about() about {
	r := about{Speed: speed(p.nic), Cores: runtime.NumCPU()}
	if i, err := net.InterfaceByName(p.nic); err == nil {
		r.MTU = i.MTU
	}
	return r
}

// ---- telling the other end ----

type request struct {
	Op    string        `json:"o"`
	Flows []Flow        `json:"f,omitempty"`
	Time  time.Duration `json:"d,omitempty"`
}

type response struct {
	Err     string   `json:"x,omitempty"`
	About   *about   `json:"a,omitempty"`
	Sent    []Sent   `json:"s,omitempty"`
	Counted *Counted `json:"c,omitempty"`
	Delay   []Delay  `json:"y,omitempty"`
}

var errNoAnswer = errors.New("the far end does not answer")

// ask repeats an order until the answer is there.
func (p *port) ask(ctx context.Context, in request, patience time.Duration) (*response, error) {
	body, _ := json.Marshal(in)
	seq, ch := p.seq.Add(1), make(chan []byte, 1)
	p.replies.Store(seq, ch)
	defer p.replies.Delete(seq)
	end := time.Now().Add(patience)
	for gap := 50 * time.Millisecond; ; gap = min(gap*2, time.Second) {
		if err := p.order(kindAsk, seq, body); err != nil && !time.Now().Before(end) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case b := <-ch:
			var r response
			if err := json.Unmarshal(b, &r); err != nil {
				return nil, err
			}
			if r.Err != "" {
				return nil, errors.New("the far end: " + r.Err)
			}
			return &r, nil
		case <-time.After(gap):
			if time.Now().After(end) {
				return nil, errNoAnswer
			}
		}
	}
}

// far is the other end, told what to do in frames between the tests.
type far struct {
	p   *port
	ctx context.Context
}

const patience = 15 * time.Second

func (f far) prepare(flows []Flow) error {
	_, err := f.p.ask(f.ctx, request{Op: "prepare", Flows: flows}, patience)
	return err
}

func (f far) start(flows []Flow, d time.Duration) error {
	_, err := f.p.ask(f.ctx, request{Op: "start", Flows: flows, Time: d}, patience)
	return err
}

func (f far) halt() error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(f.ctx), 3*time.Second)
	defer cancel()
	_, err := f.p.ask(ctx, request{Op: "halt"}, 3*time.Second)
	return err
}

func (f far) sent() ([]Sent, error) {
	r, err := f.p.ask(f.ctx, request{Op: "sent"}, patience)
	if err != nil {
		return nil, err
	}
	return r.Sent, nil
}

func (f far) counted(ctx context.Context) (*Counted, error) {
	r, err := f.p.ask(ctx, request{Op: "counted"}, patience)
	if err != nil {
		return nil, err
	}
	if r.Counted == nil {
		return nil, errNoAnswer
	}
	return r.Counted, nil
}

func (f far) delay() ([]Delay, error) {
	r, err := f.p.ask(f.ctx, request{Op: "delay"}, patience)
	if err != nil {
		return nil, err
	}
	return r.Delay, nil
}

// Answer is the far end of a test. It does what the other end says until that says
// goodbye, or is silent for a while.
func Answer(ctx context.Context, nic string, key []byte, limitMb int) error {
	p, err := openPort(nic, key, addr{})
	if err != nil {
		return err
	}
	defer p.close()
	const first, silence = 60 * time.Second, 20 * time.Second
	quiet := time.NewTimer(first)
	var last uint32
	var reply []byte
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-quiet.C:
			if last == 0 {
				return errors.New("no frame of the other end came in. Are both in the same network, and the adapters connected?")
			}
			return errors.New("the other end is silent")
		case o := <-p.asks:
			quiet.Reset(silence)
			if int32(o.seq-last) < 0 {
				continue // an old one that was late
			}
			if o.seq != last || reply == nil {
				last = o.seq
				p.mu.Lock()
				p.peer = addr{mac: o.mac, ip: o.ip, vlan: int(o.tag & 0xfff), prio: int(o.tag >> 13)}
				p.self.ip = o.self
				p.mu.Unlock()
				var in request
				r, bye := &response{}, false
				if err := json.Unmarshal(o.body, &in); err != nil {
					r.Err = err.Error()
				} else {
					r, bye = p.obey(ctx, &in, limitMb)
				}
				reply, _ = json.Marshal(r)
				if bye {
					for range 3 {
						p.order(kindReply, o.seq, reply)
						time.Sleep(20 * time.Millisecond)
					}
					return nil
				}
			}
			p.order(kindReply, o.seq, reply)
		}
	}
}

func (p *port) obey(ctx context.Context, in *request, limitMb int) (r *response, bye bool) {
	r = &response{}
	var err error
	switch in.Op {
	case "about":
		a := p.about()
		r.About = &a
	case "prepare", "start":
		if err = checkFlows(in.Flows, limitMb); err != nil {
			break
		}
		if in.Op == "prepare" {
			err = p.prepare(in.Flows)
		} else {
			err = p.start(in.Flows, min(in.Time, 25*time.Hour))
		}
	case "halt":
		err = p.halt()
	case "sent":
		r.Sent, err = p.sent()
	case "counted":
		r.Counted, err = p.counted(ctx)
	case "delay":
		r.Delay, err = p.delay()
	case "alive":
	case "bye":
		return r, true
	default:
		err = errors.New("unknown order")
	}
	if err != nil {
		r.Err = err.Error()
	}
	return r, false
}

// checkFlows refuses what can't be built, and more than the limit.
func checkFlows(l []Flow, limitMb int) error {
	if len(l) == 0 || len(l) > 8 {
		return errors.New("a test has one to eight services")
	}
	mb := 0.0
	for _, f := range l {
		if f.Size < 64 || f.Size > 9022 || f.pattern() < 4 || f.Pattern != 0 && taps[f.Pattern] == 0 || f.Count == 0 && !(f.Rate > 0) || f.VLAN < 0 || f.VLAN > 4094 || f.Prio < 0 || f.Prio > 7 {
			return errors.New("these frames can't be built")
		}
		mb += f.Rate * float64(f.Size+wireGap) * 8 / 1e6
	}
	if limitMb > 0 && mb > float64(limitMb)*1.01 {
		return errors.New("this is faster than the speed limit of the test")
	}
	return nil
}
