package netflow

import (
	"encoding/binary"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// field is one value of a record: its number and its length. NetFlow 9 and IPFIX
// share the numbers.
type field struct{ id, n uint16 }

const (
	setV4     = 256
	setV6     = 257
	setOption = 258
)

// fields of a record. They have to fit record.put.
func fields(v6, ipfix bool) []field {
	l := []field{{1, 8}, {2, 8}, {4, 1}, {5, 1}, {6, 1}, {61, 1}, {7, 2}, {11, 2}, {58, 2}, {10, 4}, {14, 4}}
	if ipfix {
		l = append(l, field{152, 8}, field{153, 8})
	} else {
		l = append(l, field{22, 4}, field{21, 4})
	}
	if v6 {
		return append(l, field{27, 16}, field{28, 16})
	}
	return append(l, field{8, 4}, field{12, 4})
}

func length(l []field) (n int) {
	for _, f := range l {
		n += int(f.n)
	}
	return n
}

func (r *record) ports() (in, out uint32) {
	if r.out {
		return 0, r.nic
	}
	return r.nic, 0
}

func bool8(b bool) byte {
	if b {
		return 1
	}
	return 0
}

// exporter writes packets. What it counts is the same for all servers.
type exporter struct {
	version  int
	sampling int
	boot     time.Time
	seq      uint32
	told     time.Time // when the templates were sent
}

const most = 1400 // bytes of a packet

// templates are due at the start and then every minute: a server that starts later
// can't read the records without them.
func (e *exporter) due(now time.Time) bool {
	return e.version != proto.FlowV5 && now.Sub(e.told) >= time.Minute
}

func u16(b []byte, v ...int) []byte {
	for _, x := range v {
		b = binary.BigEndian.AppendUint16(b, uint16(x))
	}
	return b
}

func u32(b []byte, v uint32) []byte { return binary.BigEndian.AppendUint32(b, v) }

// set puts the head of a set before its body.
func set(id int, body []byte) []byte {
	for len(body)%4 != 0 {
		body = append(body, 0)
	}
	return append(u16(nil, id, len(body)+4), body...)
}

// head is the start of a packet of version 9 or 10.
func (e *exporter) head(now time.Time, sets []byte, records, domain int) []byte {
	var b []byte
	if e.version == proto.FlowIPFIX {
		b = u32(u32(u32(u16(nil, 10, len(sets)+16), uint32(now.Unix())), e.seq), uint32(domain))
		e.seq += uint32(records) // IPFIX counts records, NetFlow packets
	} else {
		b = u32(u32(u32(u32(u16(nil, 9, records), uint32(now.Sub(e.boot).Milliseconds())), uint32(now.Unix())), e.seq), uint32(domain))
		e.seq++
	}
	return append(b, sets...)
}

func (e *exporter) templates(now time.Time) []byte {
	ipfix := e.version == proto.FlowIPFIX
	var body []byte
	for i, v6 := range []bool{false, true} {
		l := fields(v6, ipfix)
		body = u16(body, setV4+i, len(l))
		for _, f := range l {
			body = u16(body, int(f.id), int(f.n))
		}
	}
	id, optionID := 0, 1
	if ipfix {
		id, optionID = 2, 3
	}
	sets := set(id, body)
	n := 2
	// The sampling: 34 is the interval, 35 how (1 is one of every N).
	if ipfix {
		sets = append(sets, set(optionID, u16(nil, setOption, 3, 1, 149, 4, 34, 4, 35, 1))...)
		sets = append(sets, set(setOption, append(u32(u32(nil, 1), uint32(max(e.sampling, 1))), 1))...)
	} else {
		sets = append(sets, set(optionID, u16(nil, setOption, 4, 8, 1, 4, 34, 4, 35, 1))...)
		sets = append(sets, set(setOption, append(u32(u32(nil, 1), uint32(max(e.sampling, 1))), 1))...)
	}
	n += 2
	if ipfix {
		n = 1 // the sampling is a record, templates are not
	}
	e.told = now
	return e.head(now, sets, n, 1)
}

func (e *exporter) packets(l []record, now time.Time) (out [][]byte) {
	if e.version == proto.FlowV5 {
		return e.v5(l, now)
	}
	ipfix := e.version == proto.FlowIPFIX
	for i, v6 := range []bool{false, true} {
		per := (most - 24) / length(fields(v6, ipfix))
		var body []byte
		n := 0
		flush := func() {
			if n > 0 {
				out = append(out, e.head(now, set(setV4+i, body), n, 1))
			}
			body, n = nil, 0
		}
		for k := range l {
			if r := &l[k]; r.v6 == v6 {
				body = r.put(body, ipfix, e.boot)
				if n++; n == per {
					flush()
				}
			}
		}
		flush()
	}
	return out
}

func (r *record) put(b []byte, ipfix bool, boot time.Time) []byte {
	b = binary.BigEndian.AppendUint64(b, r.bytes)
	b = binary.BigEndian.AppendUint64(b, r.packets)
	b = append(b, r.proto, r.tos, r.flags, bool8(r.out))
	b = u16(b, int(r.sport), int(r.dport), int(r.vlan))
	in, out := r.ports()
	b = u32(u32(b, in), out)
	if ipfix {
		b = binary.BigEndian.AppendUint64(b, uint64(r.first))
		b = binary.BigEndian.AppendUint64(b, uint64(r.last))
	} else {
		b = u32(u32(b, since(r.first, boot)), since(r.last, boot))
	}
	n := 4
	if r.v6 {
		n = 16
	}
	return append(append(b, r.src[:n]...), r.dst[:n]...)
}

// since is a time in ms after the exporter's start.
func since(ms int64, boot time.Time) uint32 { return uint32(max(ms-boot.UnixMilli(), 0)) }

// v5 knows no IPv6 and no VLAN.
func (e *exporter) v5(l []record, now time.Time) (out [][]byte) {
	var b []byte
	n := 0
	flush := func() {
		if n == 0 {
			return
		}
		h := u32(u16(nil, 5, n), uint32(now.Sub(e.boot).Milliseconds()))
		h = u32(u32(u32(h, uint32(now.Unix())), uint32(now.Nanosecond())), e.seq)
		h = append(h, 0, 0)
		sampling := 0
		if e.sampling > 1 {
			sampling = 1<<14 | e.sampling
		}
		out = append(out, append(u16(h, sampling), b...))
		e.seq += uint32(n)
		b, n = nil, 0
	}
	for i := range l {
		r := &l[i]
		if r.v6 {
			continue
		}
		in, to := r.ports()
		b = append(append(append(b, r.src[:4]...), r.dst[:4]...), 0, 0, 0, 0)
		b = u16(b, int(in), int(to))
		b = u32(u32(b, uint32(min(r.flow.packets, 1<<32-1))), uint32(min(r.bytes, 1<<32-1)))
		b = u32(u32(b, since(r.first, e.boot)), since(r.last, e.boot))
		b = u16(b, int(r.sport), int(r.dport))
		b = append(b, 0, r.flags, r.proto, r.tos, 0, 0, 0, 0, 0, 0, 0, 0)
		if n++; n == 30 {
			flush()
		}
	}
	flush()
	return out
}
