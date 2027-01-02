package nettest

import (
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/rawnet"
)

// Flow is what one service sends.
type Flow struct {
	Size    int     `json:"z"`
	Rate    float64 `json:"r"`           // frames per second
	Count   uint64  `json:"n,omitempty"` // instead of a time: so many, as fast as it goes
	VLAN    int     `json:"v,omitempty"`
	Prio    int     `json:"p,omitempty"`
	Pattern int     `json:"t,omitempty"`
	Probe   int     `json:"q,omitempty"` // ms between frames that ask for an answer, 0 is none
}

// pattern is how many bytes of a frame are left for the bit pattern.
func (f *Flow) pattern() int {
	if f.VLAN > 0 || f.Prio > 0 {
		return f.Size - offData - fcsLen - tagLen
	}
	return f.Size - offData - fcsLen
}

// Sent is what went out of one service.
type Sent struct {
	Frames uint64 `json:"f"`
	NS     int64  `json:"t"` // in this time
	Want   uint64 `json:"w"` // the time and rate asked for so many
}

type sending struct {
	stop atomic.Bool
	wg   sync.WaitGroup
	mu   sync.Mutex
	sent []Sent
	err  error
	live []atomic.Uint64
}

func (s *sending) done() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sent != nil
}

// workers is how many threads share a rate: small frames at high speeds are too many for one.
func workers(rate float64) int {
	n := int(math.Ceil(rate / 400000))
	return max(1, min(n, 4, runtime.NumCPU()-1))
}

// send starts the flows and returns at once. The caller holds mu.
func (p *port) send(flows []Flow, d time.Duration) *sending {
	from, to := p.self, p.peer // the caller holds mu
	s := &sending{live: make([]atomic.Uint64, len(flows))}
	type part struct {
		Sent
		begin, end int64
	}
	var mu sync.Mutex
	all := make([]part, len(flows))
	start := time.Now().Add(20 * time.Millisecond)
	for i, f := range flows {
		n := workers(f.Rate)
		if f.Count > 0 {
			n = min(n, int(max(f.Count, 1)))
		}
		for w := range n {
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				runtime.LockOSThread() // never unlocked: the thread ends with this
				x := f
				x.Rate /= float64(n)
				x.Count = f.Count / uint64(n)
				if w > 0 {
					x.Probe = 0
				}
				got, b, e, err := p.worker(s, from, to, i, w, x, start.Add(time.Duration(float64(w)/f.Rate*1e9)), d)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					s.mu.Lock()
					s.err = err
					s.mu.Unlock()
				}
				a := &all[i]
				a.Frames, a.Want = a.Frames+got.Frames, a.Want+got.Want
				if a.begin == 0 || b < a.begin {
					a.begin = b
				}
				a.end = max(a.end, e)
			}()
		}
	}
	go func() {
		s.wg.Wait()
		r := make([]Sent, len(flows))
		for i, a := range all {
			r[i] = a.Sent
			r[i].NS = a.end - a.begin
			if f := flows[i]; f.Count == 0 && a.Frames == a.Want { // the last frame has its time too
				r[i].NS = max(r[i].NS, int64(float64(a.Want)/f.Rate*1e9))
			}
		}
		s.mu.Lock()
		s.sent = r
		s.mu.Unlock()
	}()
	return s
}

func (p *port) worker(s *sending, from, to addr, service, w int, f Flow, start time.Time, d time.Duration) (r Sent, begin, end int64, err error) {
	out, err := rawnet.NewSender(p.index)
	if err != nil {
		return r, 0, 0, err
	}
	defer out.Close()
	const batch = 32
	to.vlan, to.prio = f.VLAN, f.Prio
	var frames [batch][]byte
	at := 0
	for i := range frames {
		frames[i], at = build(f.Size, &from, &to, uint16(portFirst+w), uint16(portFirst+service))
	}
	out.Load(frames[:])
	var bert *prbs
	if f.Pattern > 0 {
		bert = newPRBS(f.Pattern, f.pattern())
		bert.seek(0)
	}
	h := head{key: p.key, stream: byte(service<<4 | w)}
	every := 0.0 // ns from frame to frame
	total := uint64(math.Round(f.Rate * d.Seconds()))
	if f.Count > 0 {
		total = f.Count
	} else if every = 1e9 / f.Rate; total == 0 {
		total = 1
	}
	r.Want = total
	// As many at once as fit into 20 microseconds: waiting for each of them would not
	// reach the speed.
	group := uint64(1)
	if every > 0 {
		group = uint64(min(max(20000/every, 1), batch))
	} else {
		group = batch
	}
	wait(start)
	t0 := time.Now()
	wall := t0.UnixNano()
	begin = wall
	slip, probe := 0.0, int64(0)
	var n uint64
	for n < total && !s.stop.Load() {
		k := min(group, total-n)
		ideal := float64(n)*every + slip
		el := float64(time.Since(t0))
		if every > 0 {
			if need := ideal + float64(k-1)*every*.5; need > el {
				wait(t0.Add(time.Duration(ideal)))
				el = float64(time.Since(t0))
			} else if el-ideal > 2e6 { // the PC or the adapter is too slow. Don't catch up with a burst
				slip += el - ideal
				ideal = el
			}
			if late := (el - ideal) / every; late > float64(k) {
				k = min(uint64(late), batch, total-n)
			}
			if el > float64(d)+2e6 && f.Count == 0 {
				break
			}
		}
		for i := range int(k) {
			h.seq, h.kind = uint32(n)+uint32(i), kindData
			t := wall + int64(ideal+float64(i)*every)
			if every == 0 {
				t = wall + int64(el)
			}
			if i == 0 && f.Probe > 0 && t-probe >= int64(f.Probe)*1e6 {
				h.kind, probe = kindProbe, t
				t = now()
			}
			h.ts = stamp(t)
			h.put(frames[i][at:])
			if bert != nil {
				bert.fill(frames[i][at+headLen:])
			}
		}
		for i := 0; i < int(k) && !s.stop.Load(); {
			got, err := out.Many(i, int(k))
			if err != nil {
				return r, begin, now(), err
			}
			i += got
			r.Frames += uint64(got)
			s.live[service].Add(uint64(got))
		}
		n += k
	}
	return r, begin, wall + int64(time.Since(t0)), nil
}
