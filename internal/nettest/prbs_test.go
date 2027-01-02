package nettest

import (
	"bytes"
	"testing"
)

func TestPRBS(t *testing.T) {
	for n, m := range taps {
		const per = 1459
		p := newPRBS(n, per)
		// the slow way, bit by bit
		s, want := uint32(1<<n-1), make([]byte, per*40)
		for i := range want {
			for range 8 {
				b := (s>>(n-1) ^ s>>(m-1)) & 1
				s = (s<<1 | b) & (1<<n - 1)
				want[i] = want[i]<<1 | byte(b)
			}
		}
		got := make([]byte, len(want))
		p.seek(0)
		for i := 0; i < 40; i++ {
			p.fill(got[i*per : (i+1)*per])
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("2^%d: wrong pattern", n)
		}
		buf := make([]byte, per)
		for _, f := range []uint32{7, 3, 39, 0} {
			p.seek(f)
			x := bytes.Clone(want[int(f)*per : (int(f)+1)*per])
			x[100] ^= 5
			if e := p.errorsIn(x, buf); e != 2 {
				t.Fatalf("2^%d: %d wrong bits in frame %d, want 2", n, e, f)
			}
		}
		// It repeats after 2^n-1 bits, and not before.
		if n <= 15 {
			l := 1<<n - 1
			all := make([]byte, l*2)
			p = newPRBS(n, l)
			p.seek(0)
			p.fill(all)
			if !bytes.Equal(all[:l], all[l:]) {
				t.Errorf("2^%d does not repeat", n)
			}
			p.seek(1)
			p.fill(all[:l])
			if !bytes.Equal(all[:l], all[l:]) {
				t.Errorf("2^%d: seek goes elsewhere", n)
			}
		}
	}
}

func BenchmarkPRBS(b *testing.B) {
	p, x := newPRBS(31, 1458), make([]byte, 1458)
	p.seek(0)
	b.SetBytes(1458)
	for b.Loop() {
		p.fill(x)
	}
}
