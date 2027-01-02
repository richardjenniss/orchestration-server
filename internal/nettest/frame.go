// Package nettest measures a network between two machines of ours, in the way of
// RFC 2544, ITU-T Y.1564 and a bit error test. Both ends send and count Ethernet
// frames themselves, below the system's own network, so that bridges, addresses
// and firewalls don't matter. See docs/DESIGN.md, "Network tests".
package nettest

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"net"
	"net/netip"
	"time"
)

// The ports are all that other programs see of a test.
const (
	portFirst = 49184
	portCtl   = portFirst + 15
)

// What a frame is for.
const (
	kindData  = 1
	kindProbe = 2 // data that also wants an answer, for the delay
	kindEcho  = 3 // the answer
	kindAsk   = 4
	kindReply = 5
)

// Behind the addresses, 14 bytes: key 4, stream 1, kind 1, number 4, time 4. An
// echo adds the 4 bytes of the time it stayed. So it all fits into 64 bytes.
const (
	ethLen  = 14
	ipLen   = 20
	udpLen  = 8
	headLen = 14
	offHead = ethLen + ipLen + udpLen
	offData = offHead + headLen
	fcsLen  = 4
	tagLen  = 4
	wireGap = 20 // preamble and the gap between frames, which take time too
)

type addr struct {
	mac  [6]byte
	ip   [4]byte
	vlan int
	prio int
}

func (a *addr) tagged() bool { return a.vlan > 0 || a.prio > 0 }

func macOf(s string) (m [6]byte, err error) {
	h, err := net.ParseMAC(s)
	if err == nil && len(h) != 6 {
		err = net.InvalidAddrError("not a MAC address")
	}
	copy(m[:], h)
	return m, err
}

func ip4(s string) (b [4]byte, err error) {
	a, err := netip.ParseAddr(s)
	if err == nil && !a.Is4() {
		err = net.InvalidAddrError("not an IPv4 address")
	}
	if err != nil {
		return b, err
	}
	return a.As4(), nil
}

// build makes a frame of size bytes, as they are on the wire with the checksum
// that the adapter adds. It returns where the head starts.
func build(size int, from, to *addr, sport, dport uint16) ([]byte, int) {
	b := make([]byte, max(size-fcsLen, 60))
	copy(b, to.mac[:])
	copy(b[6:], from.mac[:])
	o := 12
	if to.tagged() {
		binary.BigEndian.PutUint16(b[o:], 0x8100)
		binary.BigEndian.PutUint16(b[o+2:], uint16(to.prio<<13|to.vlan))
		o += 4
	}
	binary.BigEndian.PutUint16(b[o:], 0x0800)
	ip := b[o+2:]
	ip[0], ip[1] = 0x45, byte(to.prio<<5) // the class of the priority
	binary.BigEndian.PutUint16(ip[2:], uint16(len(ip)))
	ip[6] = 0x40 // don't split it
	ip[8], ip[9] = 64, 17
	copy(ip[12:], from.ip[:])
	copy(ip[16:], to.ip[:])
	var sum uint32
	for i := 0; i < ipLen; i += 2 {
		sum += uint32(binary.BigEndian.Uint16(ip[i:]))
	}
	for sum>>16 > 0 {
		sum = sum&0xffff + sum>>16
	}
	binary.BigEndian.PutUint16(ip[10:], ^uint16(sum))
	udp := ip[ipLen:]
	binary.BigEndian.PutUint16(udp, sport)
	binary.BigEndian.PutUint16(udp[2:], dport)
	binary.BigEndian.PutUint16(udp[4:], uint16(len(udp)))
	return b, o + 2 + ipLen + udpLen
}

type head struct {
	key    uint32
	stream byte
	kind   byte
	seq    uint32
	ts     uint32
}

func (h *head) put(b []byte) {
	binary.BigEndian.PutUint32(b, h.key)
	b[4], b[5] = h.stream, h.kind
	binary.BigEndian.PutUint32(b[6:], h.seq)
	binary.BigEndian.PutUint32(b[10:], h.ts)
}

func (h *head) get(b []byte) {
	h.key = binary.BigEndian.Uint32(b)
	h.stream, h.kind = b[4], b[5]
	h.seq = binary.BigEndian.Uint32(b[6:])
	h.ts = binary.BigEndian.Uint32(b[10:])
}

// stamp is a time in units of 100 ns. Only differences count, up to 3 minutes.
func stamp(ns int64) uint32   { return uint32(uint64(ns) / 100) }
func since(a, b uint32) int64 { return int64(int32(a-b)) * 100 }
func now() int64              { return time.Now().UnixNano() }

const sealLen = 16

// seal proves that an order comes from the other end: only it knows the key.
func seal(key []byte, kind byte, seq uint32, body []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(binary.BigEndian.AppendUint32([]byte{kind}, seq))
	h.Write(body)
	return h.Sum(nil)[:sealLen]
}

// rate is what frames need on the wire, in Mbit/s.
func wireMb(frames float64, size int, ns float64) float64 {
	if ns <= 0 {
		return 0
	}
	return frames * float64(size+wireGap) * 8 * 1000 / ns
}

// perSecond is how many frames of a size a speed on the wire carries.
func perSecond(mb float64, size int) float64 { return mb * 1e6 / 8 / float64(size+wireGap) }
