package nettest

import (
	"math"
	"math/bits"
	"sync"
)

// Count is what one end got of one service. The names are short because it travels
// inside a frame.
type Count struct {
	Frames uint64 `json:"f,omitempty"`
	Bytes  uint64 `json:"b,omitempty"` // with the checksums
	Last   uint64 `json:"l,omitempty"` // how many were sent at least, by their numbers
	Late   uint64 `json:"o,omitempty"` // came after a later one
	Bits   uint64 `json:"e,omitempty"` // wrong bits
	Bad    uint64 `json:"x,omitempty"` // frames with wrong bits
	Gap    int64  `json:"g,omitempty"` // ns, the longest time without a frame
	VarSum int64  `json:"v,omitempty"` // ns, the delay from one frame to the next
	VarN   uint64 `json:"n,omitempty"`
	VarMax int64  `json:"m,omitempty"`
	Begin  int64  `json:"s,omitempty"` // when the first and the last one came
	End    int64  `json:"t,omitempty"`
}

func (c *Count) add(o *Count) {
	c.Frames, c.Bytes, c.Last, c.Late, c.Bits, c.Bad = c.Frames+o.Frames, c.Bytes+o.Bytes, c.Last+o.Last, c.Late+o.Late, c.Bits+o.Bits, c.Bad+o.Bad
	c.Gap, c.VarMax = max(c.Gap, o.Gap), max(c.VarMax, o.VarMax)
	c.VarSum, c.VarN = c.VarSum+o.VarSum, c.VarN+o.VarN
	if c.Begin == 0 || o.Begin != 0 && o.Begin < c.Begin {
		c.Begin = o.Begin
	}
	c.End = max(c.End, o.End)
}

func (c *Count) variation() float64 {
	if c.VarN == 0 {
		return -1
	}
	return float64(c.VarSum) / float64(c.VarN) / 1e6
}

// Counted is the answer to "what did you get".
type Counted struct {
	Services []Count  `json:"s"`
	Drops    uint64   `json:"d,omitempty"` // came faster than this PC could count
	NIC      Counters `json:"n"`
	Delay    float64  `json:"y"` // ms, of what this end sent since it was asked last, or -1
}

func (c *Counted) total() (t Count) {
	for i := range c.Services {
		t.add(&c.Services[i])
	}
	return t
}

// delays is a histogram: 32 steps for every doubling, so 3 % exact.
type delays struct {
	mu       sync.Mutex
	n        [1024]uint64
	count    uint64
	sum      float64
	min, max int64

	newSum float64
	newN   uint64
}

func slot(ns int64) int {
	v := uint64(max(ns, 0)) / 100
	if v < 64 {
		return int(v)
	}
	e := bits.Len64(v) - 6
	return min(e*32+int(v>>e), 1023)
}

func slotValue(i int) int64 {
	if i < 64 {
		return int64(i) * 100
	}
	e := i/32 - 1
	return int64(i-e*32) << e * 100
}

func (d *delays) add(ns int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ns = max(ns, 0); d.count == 0 || ns < d.min {
		d.min = ns
	}
	d.max = max(d.max, ns)
	d.n[slot(ns)]++
	d.count++
	d.sum += float64(ns)
	d.newSum, d.newN = d.newSum+float64(ns), d.newN+1
}

// recent is the average since it was asked last.
func (d *delays) recent() (sum float64, n uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	sum, n = d.newSum, d.newN
	d.newSum, d.newN = 0, 0
	return sum, n
}

// Delay is in ms, there and back. All are -1 when nothing came back.
type Delay struct {
	Min float64 `json:"i"`
	Avg float64 `json:"a"`
	Max float64 `json:"x"`
	P99 float64 `json:"p"`
	N   uint64  `json:"n"`
}

func (d *delays) take() Delay {
	d.mu.Lock()
	defer d.mu.Unlock()
	r := Delay{Min: -1, Avg: -1, Max: -1, P99: -1, N: d.count}
	if d.count > 0 {
		r.Min, r.Avg, r.Max = float64(d.min)/1e6, d.sum/float64(d.count)/1e6, float64(d.max)/1e6
		want, have := uint64(math.Ceil(float64(d.count)*.99)), uint64(0)
		for i, n := range d.n {
			if have += n; have >= want {
				r.P99 = min(float64(slotValue(i))/1e6, r.Max)
				break
			}
		}
	}
	d.n, d.count, d.sum, d.min, d.max = [1024]uint64{}, 0, 0, 0, 0
	return r
}

// stream is what a ring remembers of the frames with one number behind the other.
type stream struct {
	on      bool
	next    uint32
	at      int64
	transit uint32
	bert    *prbs
}

// counter counts what one ring gets.
type counter struct {
	mu       sync.Mutex
	services []Count
	streams  [256]stream
	flows    []Flow
	want     []byte
}

func (c *counter) reset(flows []Flow) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.services, c.streams = make([]Count, len(flows)), [256]stream{}
	c.flows, c.want = flows, make([]byte, 10000)
}

// take counts a frame of data. size has the checksum. The caller holds mu.
func (c *counter) take(h *head, b []byte, at int64) {
	n := int(h.stream >> 4)
	if n >= len(c.services) {
		return
	}
	s, x, f := &c.services[n], &c.streams[h.stream], &c.flows[n]
	s.Frames++
	s.Bytes += uint64(f.Size)
	transit := stamp(at) - h.ts
	if !x.on {
		x.on, x.next = true, 0
		s.Begin = at
	} else {
		if at > x.at {
			s.Gap = max(s.Gap, at-x.at)
		}
		v := since(transit, x.transit)
		if v < 0 {
			v = -v
		}
		s.VarSum, s.VarN, s.VarMax = s.VarSum+v, s.VarN+1, max(s.VarMax, v)
	}
	x.at, x.transit, s.End = at, transit, at
	inOrder := h.seq == x.next
	if int32(h.seq-x.next) >= 0 {
		s.Last += uint64(h.seq-x.next) + 1
		x.next = h.seq + 1
	} else {
		s.Late++
	}
	if per := f.pattern(); f.Pattern > 0 && len(b) >= offData+per {
		if x.bert == nil {
			x.bert = newPRBS(f.Pattern, per)
			inOrder = false
		}
		if !inOrder {
			x.bert.seek(h.seq)
		}
		if e := x.bert.errorsIn(b[offData:offData+per], c.want); e > 0 {
			s.Bits, s.Bad = s.Bits+e, s.Bad+1
		}
		if !inOrder && h.seq+1 != x.next { // a late one: go back to where we were
			x.bert.seek(x.next)
		}
	}
}
