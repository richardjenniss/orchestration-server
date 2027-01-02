package nettest

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// end is one of the two ends, near or far.
type end interface {
	prepare([]Flow) error
	start([]Flow, time.Duration) error
	halt() error
	sent() ([]Sent, error)
	counted(context.Context) (*Counted, error)
	delay() ([]Delay, error)
}

// engine carries out a test from this end.
type engine struct {
	ctx    context.Context
	t      *proto.StartNetTest
	near   *port
	far    far
	link   float64 // Mbit/s that both ends can do, or the limit
	report func(step string, percent float64, r *proto.NetResult)

	r       *proto.NetResult
	begin   time.Time
	step    string
	done    float64 // seconds of the plan that are over
	plan    float64
	pcDrops uint64 // frames that a PC could not count
	idle    bool   // only the delay matters now, not the speed
	slow    bool   // a PC could not send as fast as it was asked to
}

// way is one of the two ways.
type way struct {
	name string
	id   string // the name without what is in brackets, for tables
	tx   end
	rx   end
	back bool
}

var bracketRE = regexp.MustCompile(` \([^()]*\)$`)

func (e *engine) ways() [][]way {
	a, b := bracketRE.ReplaceAllString(e.t.Name, ""), bracketRE.ReplaceAllString(e.t.Peer, "")
	out := way{name: e.r.Forward, id: a + " to " + b, tx: e.near, rx: e.far}
	back := way{name: e.r.Reverse, id: b + " to " + a, tx: e.far, rx: e.near, back: true}
	switch e.t.Way {
	case proto.WayOut:
		return [][]way{{out}}
	case proto.WayBack:
		return [][]way{{back}}
	case proto.WayBoth:
		return [][]way{{out, back}}
	}
	return [][]way{{out}, {back}}
}

// outcome is what one way of a trial did.
type outcome struct {
	flows []Flow
	sent  []Sent
	got   Counted
	delay []Delay
}

func (o *outcome) lost(i int) uint64 {
	return o.sent[i].Frames - min(o.sent[i].Frames, o.got.Services[i].Frames)
}

func (o *outcome) lossOf(i int) float64 {
	if o.sent[i].Frames == 0 {
		return 100
	}
	return float64(o.lost(i)) * 100 / float64(o.sent[i].Frames)
}

// total of all services.
func (o *outcome) total() (sent, lost uint64) {
	for i := range o.sent {
		sent, lost = sent+o.sent[i].Frames, lost+o.lost(i)
	}
	return sent, lost
}

// loss in percent of all services.
func (o *outcome) loss() float64 {
	s, l := o.total()
	if s == 0 {
		return 100
	}
	return float64(l) * 100 / float64(s)
}

// sentMb is the speed on the wire at which a service was sent.
func (o *outcome) sentMb(i int) float64 {
	return wireMb(float64(o.sent[i].Frames), o.flows[i].Size, float64(o.sent[i].NS))
}

// late says that a PC sent less than it was asked to.
func (o *outcome) late() bool {
	for _, s := range o.sent {
		if float64(s.Frames) < float64(s.Want)*.99 {
			return true
		}
	}
	return false
}

// tell reports how far the test is. What it hands over doesn't change anymore.
func tell(e *engine, percent float64) {
	r := *e.r
	r.Tables = slices.Clone(r.Tables)
	e.report(e.step, percent, &r)
}

func (e *engine) percent(extra float64) float64 {
	if e.plan <= 0 {
		return 0
	}
	return min((e.done+extra)/e.plan*100, 99)
}

const settle = 400 * time.Millisecond // until the last frames are there

// trial sends the flows on all the ways at once and counts.
func (e *engine) trial(l []way, flows []Flow, d time.Duration) ([]outcome, error) {
	fail := func(err error) ([]outcome, error) {
		e.near.halt()
		e.far.halt()
		if e.ctx.Err() != nil {
			return nil, e.ctx.Err()
		}
		return nil, err
	}
	for _, w := range l {
		if err := w.rx.prepare(flows); err != nil {
			return fail(err)
		}
	}
	for _, w := range l {
		if err := w.tx.start(flows, d); err != nil {
			return fail(err)
		}
	}
	t0 := time.Now()
	type seen struct {
		bytes, lost uint64
		at          time.Time
	}
	was := map[bool]seen{}
	for _, w := range l {
		was[w.back] = seen{at: t0}
	}
	sample := func() {
		s := proto.NetSample{At: round(time.Since(e.begin).Seconds(), 1), Out: -1, Back: -1, Delay: -1}
		for _, w := range l {
			ctx, cancel := context.WithTimeout(e.ctx, 400*time.Millisecond)
			c, err := w.rx.counted(ctx)
			other, _ := w.tx.counted(ctx)
			cancel()
			if err != nil || len(c.Services) != len(flows) {
				continue // busy. The next time
			}
			var bytes, lost uint64
			for _, x := range c.Services {
				bytes += x.Bytes + x.Frames*wireGap
				lost += x.Last - min(x.Last, x.Frames)
			}
			now, p := time.Now(), was[w.back]
			mb := round(float64(bytes-min(bytes, p.bytes))*8/1e6/now.Sub(p.at).Seconds(), 1)
			if was[w.back] = (seen{bytes, lost, now}); w.back {
				s.Back = mb
			} else {
				s.Out = mb
			}
			s.Lost += lost - min(lost, p.lost)
			if other != nil && other.Delay >= 0 {
				s.Delay = max(s.Delay, round(other.Delay, 3))
			}
		}
		if e.idle {
			s.Out, s.Back = -1, -1
		}
		e.live(s)
	}
	// An order every few seconds also tells the far end that this one is still there.
	gap := time.Second
	if d > 10*time.Minute {
		gap = 5 * time.Second
	}
	tick := time.NewTicker(gap)
	defer tick.Stop()
	for over := time.After(d); ; {
		select {
		case <-e.ctx.Done():
			return fail(e.ctx.Err())
		case <-tick.C:
			sample()
			tell(e, e.percent(time.Since(t0).Seconds()))
			continue
		case <-over:
		}
		break
	}
	r := make([]outcome, len(l))
	for i, w := range l {
		r[i].flows = flows
		for limit := time.Now().Add(d/10 + 20*time.Second); r[i].sent == nil; {
			s, err := w.tx.sent()
			if err != nil {
				return fail(err)
			}
			if r[i].sent = s; s == nil {
				if time.Now().After(limit) {
					return fail(errors.New("an end does not stop sending"))
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
	}
	time.Sleep(settle)
	for i, w := range l {
		c, err := w.rx.counted(e.ctx)
		if err != nil {
			return fail(err)
		}
		if len(c.Services) != len(flows) || len(r[i].sent) != len(flows) {
			return fail(errors.New("the far end started again. Try once more"))
		}
		r[i].got = *c
		if r[i].delay, err = w.tx.delay(); err != nil {
			return fail(err)
		}
		if len(r[i].delay) != len(flows) {
			return fail(errors.New("the far end started again. Try once more"))
		}
		e.pcDrops += c.Drops + c.NIC.Missed
		e.slow = e.slow || r[i].late()
	}
	e.done += d.Seconds()
	tell(e, e.percent(0))
	return r, nil
}

// live keeps at most 300 points for the graph. When there are more, two become one.
func (e *engine) live(s proto.NetSample) {
	l := append(append([]proto.NetSample{}, e.r.Live...), s) // the old slice may be read right now
	if len(l) > 300 {
		// The older half gets thinner.
		k := 0
		for i := 0; i < len(l); i++ {
			x := l[i]
			if i < len(l)/2 && i+1 < len(l)/2 {
				y := l[i+1]
				x.Out, x.Back, x.Delay, x.Lost = mean(x.Out, y.Out), mean(x.Back, y.Back), max(x.Delay, y.Delay), x.Lost+y.Lost
				i++
			}
			l[k] = x
			k++
		}
		l = l[:k]
	}
	e.r.Live = l
}

func mean(a, b float64) float64 {
	if a < 0 {
		return b
	}
	if b < 0 {
		return a
	}
	return round((a+b)/2, 1)
}

func round(v float64, digits int) float64 {
	p := 1.0
	for range digits {
		p *= 10
	}
	if v < 0 {
		return -1
	}
	return float64(int64(v*p+.5)) / p
}

// Run is this end of a test with two ends. report gets the state every second.
func Run(ctx context.Context, t *proto.StartNetTest, report func(step string, percent float64, r *proto.NetResult)) (*proto.NetResult, error) {
	r := &proto.NetResult{Kind: t.Kind, Forward: t.Name + " to " + t.Peer, Reverse: t.Peer + " to " + t.Name}
	e := &engine{ctx: ctx, t: t, r: r, begin: time.Now(), step: "Calling " + t.Peer, report: report}
	nic, err := ByMAC(t.NIC)
	if err != nil {
		return r, err
	}
	if sysfs(nic, "carrier") == "0" {
		return r, fmt.Errorf("no cable is connected to the adapter %s", nic)
	}
	self, peer, err := ends(ctx, t, nic)
	if err != nil {
		return r, err
	}
	tell(e, 0)
	if e.near, err = openPort(nic, t.Key, self); err != nil {
		return r, err
	}
	defer e.near.close()
	peer.vlan, peer.prio = t.VLAN, t.Priority
	if t.Kind == proto.NetY1564 {
		peer.vlan, peer.prio = t.Services[0].VLAN, t.Services[0].Priority
	}
	e.near.mu.Lock()
	e.near.peer = peer
	e.near.mu.Unlock()
	e.far = far{e.near, ctx}
	x, err := e.near.ask(ctx, request{Op: "about"}, 30*time.Second)
	if err != nil {
		if errors.Is(err, errNoAnswer) {
			err = fmt.Errorf("%s does not answer at this adapter. Are both connected to the same network, and does the switch let the VLAN through?", t.Peer)
		}
		return r, err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		e.near.ask(ctx, request{Op: "bye"}, 2*time.Second)
	}()
	here, there := e.near.about(), x.About
	if there == nil {
		return r, errNoAnswer
	}
	if err := e.speed(here, *there); err != nil {
		return r, err
	}
	for _, f := range e.sizes() {
		if f-ethLen-fcsLen > min(here.MTU, there.MTU) {
			return r, fmt.Errorf("frames of %d bytes are larger than both adapters are set to. Leave this size out", f)
		}
	}
	switch t.Kind {
	case proto.NetQuick:
		err = e.quick()
	case proto.NetRFC:
		err = e.rfc2544()
	case proto.NetY1564:
		err = e.y1564()
	case proto.NetBERT:
		err = e.bert()
	default:
		err = errors.New("unknown test")
	}
	if e.slow {
		r.Notes = append(r.Notes, "A PC could not send as fast as it was asked to. Where a speed is below the speed of the link, this can be the limit of the PC and not of the network. Small frames need the most work.")
	}
	if e.pcDrops > 0 {
		r.Notes = append(r.Notes, fmt.Sprintf("%s of the lost frames reached the PC, which was too busy to count them. They were not lost in the network.", frames(e.pcDrops)))
	}
	return r, err
}

func (e *engine) sizes() []int {
	if e.t.Kind != proto.NetY1564 {
		return e.t.Sizes
	}
	var l []int
	for _, s := range e.t.Services {
		l = append(l, s.Size)
	}
	return l
}

// speed finds out how fast the test may go.
func (e *engine) speed(here, there about) error {
	e.r.LinkMb = here.Speed
	if there.Speed > 0 && (there.Speed < here.Speed || here.Speed == 0) {
		e.r.LinkMb = there.Speed
	}
	e.link = float64(e.r.LinkMb)
	if l := float64(e.t.LimitMb); l > 0 && (l < e.link || e.link == 0) {
		e.link = l
	}
	if e.link == 0 {
		return errors.New("the speed of the link is unknown. Set a speed limit")
	}
	name := func(mb int) string {
		if mb == 0 {
			return "unknown"
		}
		return Mb(float64(mb))
	}
	e.r.Facts = [][2]string{{"Link at " + e.t.Name, name(here.Speed)}, {"Link at " + e.t.Peer, name(there.Speed)}}
	if here.Speed != there.Speed && here.Speed > 0 && there.Speed > 0 {
		e.r.Notes = append(e.r.Notes, "The two ends have links of different speed. 100 % is the slower one.")
	}
	if e.t.LimitMb > 0 {
		e.r.Facts = append(e.r.Facts, [2]string{"Speed limit", Mb(float64(e.t.LimitMb))})
	}
	if e.t.VLAN > 0 || e.t.Priority > 0 {
		e.r.Facts = append(e.r.Facts, [2]string{"VLAN", fmt.Sprintf("%d, priority %d", e.t.VLAN, e.t.Priority)})
	}
	return nil
}

// ends are the addresses in the frames. In one network the frames have addresses that
// are made for such tests, through a router they need the real ones.
func ends(ctx context.Context, t *proto.StartNetTest, nic string) (self, peer addr, err error) {
	self.ip, peer.ip = [4]byte{198, 18, 0, 1}, [4]byte{198, 18, 0, 2}
	mac := t.PeerMAC
	if t.Via != "" {
		if self.ip, err = ip4(t.IP); err != nil {
			return
		}
		if peer.ip, err = ip4(t.PeerIP); err != nil {
			return
		}
		exec.CommandContext(ctx, "ping", "-c", "1", "-W", "1", t.Via).Run()
		out, _ := exec.CommandContext(ctx, "ip", "-4", "neigh", "show", "to", t.Via).Output()
		f := strings.Fields(string(out))
		mac = ""
		for i := range f {
			if f[i] == "lladdr" && i+1 < len(f) {
				mac = f[i+1]
			}
		}
		if mac == "" {
			err = fmt.Errorf("the router %s does not answer", t.Via)
			return
		}
	}
	peer.mac, err = macOf(mac)
	return
}

// ---- how numbers are written ----

// Mb writes a speed.
func Mb(v float64) string {
	switch {
	case v < 0:
		return ""
	case v >= 1000:
		return trim(v/1000, 3) + " Gbit/s"
	case v >= 100:
		return trim(v, 1) + " Mbit/s"
	}
	return trim(v, 2) + " Mbit/s"
}

func trim(v float64, digits int) string {
	s := fmt.Sprintf("%.*f", digits, v)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}

func frames(n uint64) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// ms writes a time.
func ms(v float64) string {
	switch {
	case v < 0:
		return "no answer"
	case v < 1:
		return fmt.Sprintf("%.3f ms", v)
	case v < 100:
		return fmt.Sprintf("%.2f ms", v)
	}
	return fmt.Sprintf("%.0f ms", v)
}

func percent(v float64) string {
	if v > 0 && v < 0.0001 {
		return "below 0.0001 %"
	}
	return trim(v, 4) + " %"
}
