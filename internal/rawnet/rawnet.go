// Package rawnet reads and sends Ethernet frames at a network adapter, below the
// system's own network.
package rawnet

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Ring gets the frames that come in, many at a time and with the time at which the
// system got them (TPACKET_V3).
type Ring struct {
	fd   int
	mem  []byte
	lost uint64 // frames that found no room
}

const (
	blockSize = 512 << 10
	blocks    = 32
)

func htons(v uint16) uint16 { return v<<8 | v>>8 }

// Open listens at an adapter. own is for frames that this PC sends, too. Rings of one group share the frames, and the
// frames of one stream always come to the same one.
func Open(ifindex, group int, filter []unix.SockFilter, own bool) (*Ring, error) {
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("listening at the adapter: %w", err)
	}
	r := &Ring{fd: fd}
	fail := func(what string, err error) (*Ring, error) {
		r.Close()
		return nil, fmt.Errorf("listening at the adapter: %s: %w", what, err)
	}
	if err := setFilter(fd, filter); err != nil {
		return fail("filter", err)
	}
	if err := unix.SetsockoptInt(fd, unix.SOL_PACKET, unix.PACKET_VERSION, unix.TPACKET_V3); err != nil {
		return fail("version", err)
	}
	if !own {
		unix.SetsockoptInt(fd, unix.SOL_PACKET, unix.PACKET_IGNORE_OUTGOING, 1)
	}
	req := unix.TpacketReq3{Block_size: blockSize, Block_nr: blocks, Frame_size: 2048, Frame_nr: blockSize / 2048 * blocks, Retire_blk_tov: 1}
	if err := unix.SetsockoptTpacketReq3(fd, unix.SOL_PACKET, unix.PACKET_RX_RING, &req); err != nil {
		return fail("buffer", err)
	}
	if r.mem, err = unix.Mmap(fd, 0, blockSize*blocks, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED); err != nil {
		return fail("buffer", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: htons(unix.ETH_P_ALL), Ifindex: ifindex}); err != nil {
		return fail("adapter", err)
	}
	// Frames with a VLAN tag reach us only when the adapter takes everything.
	m := unix.PacketMreq{Ifindex: int32(ifindex), Type: unix.PACKET_MR_PROMISC}
	unix.SetsockoptPacketMreq(fd, unix.SOL_PACKET, unix.PACKET_ADD_MEMBERSHIP, &m)
	if group > 0 {
		if err := unix.SetsockoptInt(fd, unix.SOL_PACKET, unix.PACKET_FANOUT, group|unix.PACKET_FANOUT_HASH<<16); err != nil {
			return fail("sharing", err)
		}
	}
	return r, nil
}

// Filter replaces the filter.
func (r *Ring) Filter(f []unix.SockFilter) error { return setFilter(r.fd, f) }

func setFilter(fd int, f []unix.SockFilter) error {
	return unix.SetsockoptSockFprog(fd, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &unix.SockFprog{Len: uint16(len(f)), Filter: &f[0]})
}

// Close ends it, after Run has.
func (r *Ring) Close() {
	if r.mem != nil {
		unix.Munmap(r.mem)
		r.mem = nil
	}
	unix.Close(r.fd)
}

// Info is what the system knows of a frame.
type Info struct {
	At  int64  // in ns since 1970
	Tag uint16 // the VLAN tag that the system took off, or 0
	Len int    // the whole frame, without the checksum
	Out bool   // this PC sends it
}

// Run hands the frames over until stop says so. lock is held while a block of them
// is read.
func (r *Ring) Run(lock sync.Locker, stop func() bool, f func(frame []byte, i Info)) {
	pfd := []unix.PollFd{{Fd: int32(r.fd), Events: unix.POLLIN | unix.POLLERR}}
	for i := 0; !stop(); i = (i + 1) % blocks {
		b := r.mem[i*blockSize : (i+1)*blockSize]
		h := (*unix.TpacketHdrV1)(unsafe.Pointer(&b[8])) // behind the version and the offset of private data
		for atomic.LoadUint32(&h.Block_status)&unix.TP_STATUS_USER == 0 {
			if stop() {
				return
			}
			if unix.Poll(pfd, 100); pfd[0].Revents&unix.POLLERR != 0 { // the cable was pulled, for example
				unix.GetsockoptInt(r.fd, unix.SOL_SOCKET, unix.SO_ERROR)
				time.Sleep(20 * time.Millisecond)
			}
		}
		off := int(h.Offset_to_first_pkt)
		lock.Lock()
		for range h.Num_pkts {
			p := (*unix.Tpacket3Hdr)(unsafe.Pointer(&b[off]))
			i := Info{At: int64(p.Sec)*1e9 + int64(p.Nsec), Len: int(p.Len)}
			if p.Status&unix.TP_STATUS_VLAN_VALID != 0 {
				i.Tag = uint16(p.Hv1.Vlan_tci)
			}
			// Behind the head is a sockaddr_ll.
			i.Out = b[off+int(unsafe.Sizeof(*p))+10] == unix.PACKET_OUTGOING
			f(b[off+int(p.Mac):off+int(p.Mac)+int(p.Snaplen)], i)
			if p.Next_offset == 0 {
				break
			}
			off += int(p.Next_offset)
		}
		lock.Unlock()
		atomic.StoreUint32(&h.Block_status, unix.TP_STATUS_KERNEL)
	}
}

// Drops are the frames since the start that came faster than this PC could count.
func (r *Ring) Drops() uint64 {
	if s, err := unix.GetsockoptTpacketStatsV3(r.fd, unix.SOL_PACKET, unix.PACKET_STATISTICS); err == nil {
		r.lost += uint64(s.Drops) // asking sets it back to 0
	}
	return r.lost
}

// Sender puts frames on an adapter, past the queues of the system.
type Sender struct {
	fd   int
	msgs []mmsg
	iovs []unix.Iovec
}

type mmsg struct {
	hdr unix.Msghdr
	n   uint32
	_   [4]byte
}

func NewSender(ifindex int) (*Sender, error) {
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("sending at the adapter: %w", err)
	}
	unix.SetsockoptInt(fd, unix.SOL_PACKET, unix.PACKET_QDISC_BYPASS, 1)
	unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_SNDBUFFORCE, 2<<20)
	unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_SNDTIMEO, &unix.Timeval{Usec: 200000})
	if err := unix.Bind(fd, &unix.SockaddrLinklayer{Ifindex: ifindex}); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("sending at the adapter: %w", err)
	}
	return &Sender{fd: fd}, nil
}

func (s *Sender) Close() { unix.Close(s.fd) }

// One sends a frame.
func (s *Sender) One(b []byte) error {
	_, err := unix.Write(s.fd, b)
	return err
}

// Load sets the frames that Many sends.
func (s *Sender) Load(frames [][]byte) {
	s.msgs, s.iovs = make([]mmsg, len(frames)), make([]unix.Iovec, len(frames))
	for i, f := range frames {
		s.iovs[i].Base = &f[0]
		s.iovs[i].SetLen(len(f))
		s.msgs[i].hdr.Iov = &s.iovs[i]
		s.msgs[i].hdr.SetIovlen(1)
	}
}

// Many sends the loaded frames from i up to n and says how many the adapter took. 0
// without an error means that it is full.
func (s *Sender) Many(i, n int) (int, error) {
	r, _, e := unix.Syscall6(unix.SYS_SENDMMSG, uintptr(s.fd), uintptr(unsafe.Pointer(&s.msgs[i])), uintptr(n-i), 0, 0, 0)
	switch e {
	case 0:
		return int(r), nil
	case unix.ENOBUFS, unix.EAGAIN, unix.EINTR:
		return 0, nil
	case unix.ENETDOWN, unix.ENXIO: // the cable was pulled. It may come back
		time.Sleep(5 * time.Millisecond)
		return 0, nil
	}
	return 0, e
}
