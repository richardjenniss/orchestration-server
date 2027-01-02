// Package netflow watches the packets at network adapters and reports who talks
// with whom, as NetFlow version 5 or 9 or as IPFIX. See docs/DESIGN.md, "NetFlow".
package netflow

import (
	"encoding/binary"
	"math/rand/v2"
	"time"
)

// key is what makes packets one flow.
type key struct {
	src, dst     [16]byte
	sport, dport uint16
	vlan         uint16
	proto, tos   uint8
	v6, out      bool
}

type flow struct {
	first, last    int64 // ms since 1970
	packets, bytes uint64
	flags          uint8
}

type record struct {
	key
	flow
	nic uint32
}

const (
	idle    = 15 * time.Second // a flow that is silent for so long is over
	longest = time.Minute      // one that goes on is reported this often
	gone    = 2 * time.Second  // and this long after its end
	maxKept = 100000
)

// table has the flows of one adapter.
type table struct {
	flows map[key]*flow
	nic   uint32
	every int // one of so many packets counts
	skip  int

	packets, bytes, done uint64
	out                  []record
}

func newTable(nic uint32, every int) *table {
	t := &table{flows: map[key]*flow{}, nic: nic, every: max(every, 1)}
	t.skip = rand.IntN(t.every)
	return t
}

// frame is a packet with its Ethernet head. size is its length on the wire.
func (t *table) frame(b []byte, size int, at int64, tag uint16, out bool, own func(*key) bool) {
	t.packets++
	t.bytes += uint64(size)
	if t.every > 1 {
		if t.skip > 0 {
			t.skip--
			return
		}
		t.skip = t.every - 1
	}
	if len(b) < 14 {
		return
	}
	k := key{vlan: tag & 0xfff, out: out}
	kind, b, size := binary.BigEndian.Uint16(b[12:]), b[14:], size-14
	for kind == 0x8100 || kind == 0x88a8 {
		if len(b) < 4 {
			return
		}
		if k.vlan == 0 {
			k.vlan = binary.BigEndian.Uint16(b) & 0xfff
		}
		kind, b, size = binary.BigEndian.Uint16(b[2:]), b[4:], size-4
	}
	first := true // of a packet in parts only the first one has ports
	switch {
	case kind == 0x0800 && len(b) >= 20 && b[0]>>4 == 4:
		h := int(b[0]&0xf) * 4
		if n := int(binary.BigEndian.Uint16(b[2:])); n >= h { // short ones are filled up on the wire
			size = min(size, n)
		}
		k.tos, k.proto = b[1], b[9]
		copy(k.src[:], b[12:16])
		copy(k.dst[:], b[16:20])
		first = binary.BigEndian.Uint16(b[6:])&0x1fff == 0
		if h < 20 || h > len(b) {
			return
		}
		b = b[h:]
	case kind == 0x86dd && len(b) >= 40 && b[0]>>4 == 6:
		k.v6, k.tos, k.proto = true, b[0]<<4|b[1]>>4, b[6]
		copy(k.src[:], b[8:24])
		copy(k.dst[:], b[24:40])
		size = min(size, int(binary.BigEndian.Uint16(b[4:]))+40)
		b = b[40:]
	more:
		for range 6 { // heads between that of IPv6 and the real one
			switch k.proto {
			case 0, 43, 60:
				if len(b) < 8 || len(b) < int(b[1])*8+8 {
					break more
				}
				k.proto, b = b[0], b[int(b[1])*8+8:]
			case 44:
				if len(b) < 8 {
					break more
				}
				first = first && binary.BigEndian.Uint16(b[2:])&0xfff8 == 0
				k.proto, b = b[0], b[8:]
			default:
				break more
			}
		}
	default:
		return
	}
	flags, head := uint8(0), 40
	if first {
		switch k.proto {
		case 6:
			if len(b) >= 14 {
				k.sport, k.dport, flags = binary.BigEndian.Uint16(b), binary.BigEndian.Uint16(b[2:]), b[13]
			}
		case 17, 132, 136:
			if head = 28; len(b) >= 4 {
				k.sport, k.dport = binary.BigEndian.Uint16(b), binary.BigEndian.Uint16(b[2:])
			}
		case 1, 58:
			if len(b) >= 2 { // that is where ICMP's type and code go
				k.dport = uint16(b[0])<<8 | uint16(b[1])
			}
		}
	}
	if own != nil && own(&k) {
		return
	}
	// The adapter joins packets of one connection, and Linux sees them as one.
	packets, bytes := uint64(1), uint64(size)
	if size > 1514 && k.proto == 6 {
		packets = uint64(size-head+1447) / 1448
		bytes += (packets - 1) * 52
	}
	ms := at / 1e6
	f := t.flows[k]
	if f == nil {
		if len(t.flows) >= maxKept {
			t.expire(ms, true)
		}
		f = &flow{first: ms}
		t.flows[k] = f
	}
	f.last = ms
	f.packets += packets
	f.bytes += bytes
	f.flags |= flags
}

// expire moves the flows that are over, or all of them, to out.
func (t *table) expire(now int64, all bool) {
	for k, f := range t.flows {
		quiet := time.Duration(now-f.last) * time.Millisecond
		if all || quiet >= idle || f.flags&5 != 0 && quiet >= gone || time.Duration(now-f.first)*time.Millisecond >= longest {
			t.out = append(t.out, record{k, *f, t.nic})
			t.done++
			delete(t.flows, k)
		}
	}
}

// take returns what is to be reported.
func (t *table) take() []record {
	r := t.out
	t.out = nil
	return r
}
