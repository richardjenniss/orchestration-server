package nettest

import (
	"encoding/binary"
	"math/bits"
)

// prbs makes the bit patterns of ITU-T O.150: b[i] = b[i-n] ^ b[i-m], 2^n-1 bits
// until it repeats. The same rule holds for 2n and 2m, 4n and 4m and so on, so it
// makes 64 bits at once from ones that are far enough back.
type prbs struct {
	n, m int
	a, b int // the multiples, at least 64

	hist [11]uint64 // the last words, newest first. The oldest bit of a word is its highest
	rest [8]byte
	left int

	jump [32][31]uint32 // jump[i]: 2^i frames further
	per  int            // bytes of a frame
}

var taps = map[int]int{9: 5, 11: 9, 15: 14, 20: 3, 23: 18, 31: 28}

func newPRBS(n, perFrame int) *prbs {
	p := &prbs{n: n, m: taps[n], a: n, b: taps[n], per: perFrame}
	if p.m == 0 {
		return nil
	}
	for p.b < 64 {
		p.a, p.b = p.a*2, p.b*2
	}
	// One step moves the state, whose bit 0 is the newest, one bit further.
	var x [31]uint32
	for i := range n {
		x[i] = p.step(1 << i)
	}
	x = p.pow(x, uint64(perFrame)*8)
	for i := range p.jump {
		p.jump[i] = x
		x = p.mul(x, x)
	}
	return p
}

func (p *prbs) step(s uint32) uint32 {
	b := (s>>(p.n-1) ^ s>>(p.m-1)) & 1
	return (s<<1 | b) & (1<<p.n - 1)
}

func apply(m *[31]uint32, v uint32) (r uint32) {
	for ; v != 0; v &= v - 1 {
		r ^= m[bits.TrailingZeros32(v)]
	}
	return r
}

func (p *prbs) mul(a, b [31]uint32) (r [31]uint32) {
	for i := range p.n {
		r[i] = apply(&a, b[i])
	}
	return r
}

func (p *prbs) pow(a [31]uint32, e uint64) (r [31]uint32) {
	for i := range p.n {
		r[i] = 1 << i
	}
	for ; e > 0; e >>= 1 {
		if e&1 == 1 {
			r = p.mul(a, r)
		}
		a = p.mul(a, a)
	}
	return r
}

// seek goes to the start of a frame.
func (p *prbs) seek(frame uint32) {
	s := uint32(1<<p.n - 1)
	for i := 0; frame>>i != 0; i++ {
		if frame>>i&1 == 1 {
			s = apply(&p.jump[i], s)
		}
	}
	// The words before this frame: run the rule backwards, b[i-n] = b[i] ^ b[i-m].
	// Bit k of s is the bit k+1 places back.
	var back [11*64 + 31]byte
	for k := range p.n {
		back[k] = byte(s >> k & 1)
	}
	need := (p.a + 63) / 64 * 64
	for k := p.n; k < need; k++ {
		back[k] = back[k-p.n] ^ back[k-p.n+p.m]
	}
	for w := 0; w < need/64; w++ {
		var x uint64
		for k := 63; k >= 0; k-- {
			x = x<<1 | uint64(back[w*64+k])
		}
		p.hist[w] = x
	}
	p.left = 0
}

// bitsBack are the 64 bits that start d places back. d is at least 64.
func (p *prbs) bitsBack(d int) uint64 {
	w, o := (d-1)/64, uint(d-1)%64 // the first bit is bit o of word w
	if o == 63 {
		return p.hist[w]
	}
	return p.hist[w]<<(63-o) | p.hist[w-1]>>(o+1)
}

func (p *prbs) word() uint64 {
	x := p.bitsBack(p.a) ^ p.bitsBack(p.b)
	n := (p.a + 63) / 64
	copy(p.hist[1:n], p.hist[:n-1])
	p.hist[0] = x
	return x
}

func (p *prbs) fill(b []byte) {
	for p.left > 0 && len(b) > 0 {
		b[0], b, p.left = p.rest[8-p.left], b[1:], p.left-1
	}
	for len(b) >= 8 {
		binary.BigEndian.PutUint64(b, p.word())
		b = b[8:]
	}
	if len(b) > 0 {
		binary.BigEndian.PutUint64(p.rest[:], p.word())
		p.left = 8 - copy(b, p.rest[:])
	}
}

// errorsIn counts the wrong bits. want is used as a buffer.
func (p *prbs) errorsIn(b, want []byte) (n uint64) {
	want = want[:len(b)]
	p.fill(want)
	i := 0
	for ; i+8 <= len(b); i += 8 {
		n += uint64(bits.OnesCount64(binary.LittleEndian.Uint64(b[i:]) ^ binary.LittleEndian.Uint64(want[i:])))
	}
	for ; i < len(b); i++ {
		n += uint64(bits.OnesCount8(b[i] ^ want[i]))
	}
	return n
}
