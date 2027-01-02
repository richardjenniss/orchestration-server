package nettest

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// ring gets the frames that come in, many at a time and with the time at which the
// system got them (TPACKET_V3).
type ring struct {
	fd   int
	mem  []byte
	lost uint64 // frames that found no room
}

const (
	blockSize = 512 << 10
	blocks    = 32
)

func htons(v uint16) uint16 { return v<<8 | v>>8 }

// openRing listens at an adapter. Rings of one group share the frames, and the
// frames of one stream always come to the same one.
func openRing(ifindex, group int, filter []unix.SockFilter) (*ring, error) {
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("listening at the adapter: %w", err)
	}
	r := &ring{fd: fd}
	fail := func(what string, err error) (*ring, error) {
		r.close()
		return nil, fmt.Errorf("listening at the adapter: %s: %w", what, err)
	}
	if err := setFilter(fd, filter); err != nil {
		return fail("filter", err)
	}
	if err := unix.SetsockoptInt(fd, unix.SOL_PACKET, unix.PACKET_VERSION, unix.TPACKET_V3); err != nil {
		return fail("version", err)
	}
	unix.SetsockoptInt(fd, unix.SOL_PACKET, unix.PACKET_IGNORE_OUTGOING, 1)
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

func setFilter(fd int, f []unix.SockFilter) error {
	return unix.SetsockoptSockFprog(fd, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &unix.SockFprog{Len: uint16(len(f)), Filter: &f[0]})
}

func (r *ring) close() {
	if r.mem != nil {
		unix.Munmap(r.mem)
		r.mem = nil
	}
	unix.Close(r.fd)
}

// run hands the frames over until stop says so. lock is held while a block of them
// is read. tag is the VLAN tag that the system took off, or 0.
func (r *ring) run(lock sync.Locker, stop func() bool, f func(frame []byte, at int64, tag uint16)) {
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
			var tag uint16
			if p.Status&unix.TP_STATUS_VLAN_VALID != 0 {
				tag = uint16(p.Hv1.Vlan_tci)
			}
			f(b[off+int(p.Mac):off+int(p.Mac)+int(p.Snaplen)], int64(p.Sec)*1e9+int64(p.Nsec), tag)
			if p.Next_offset == 0 {
				break
			}
			off += int(p.Next_offset)
		}
		lock.Unlock()
		atomic.StoreUint32(&h.Block_status, unix.TP_STATUS_KERNEL)
	}
}

// drops are the frames since the start that came faster than this PC could count.
func (r *ring) drops() uint64 {
	if s, err := unix.GetsockoptTpacketStatsV3(r.fd, unix.SOL_PACKET, unix.PACKET_STATISTICS); err == nil {
		r.lost += uint64(s.Drops) // asking sets it back to 0
	}
	return r.lost
}

// sender puts frames on an adapter, past the queues of the system.
type sender struct {
	fd   int
	msgs []mmsg
	iovs []unix.Iovec
}

type mmsg struct {
	hdr unix.Msghdr
	n   uint32
	_   [4]byte
}

func openSender(ifindex int) (*sender, error) {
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
	return &sender{fd: fd}, nil
}

func (s *sender) close() { unix.Close(s.fd) }

func (s *sender) one(b []byte) error {
	_, err := unix.Write(s.fd, b)
	return err
}

// load sets the frames that many sends.
func (s *sender) load(frames [][]byte) {
	s.msgs, s.iovs = make([]mmsg, len(frames)), make([]unix.Iovec, len(frames))
	for i, f := range frames {
		s.iovs[i].Base = &f[0]
		s.iovs[i].SetLen(len(f))
		s.msgs[i].hdr.Iov = &s.iovs[i]
		s.msgs[i].hdr.SetIovlen(1)
	}
}

// many sends the loaded frames from i up to n and says how many the adapter took. 0
// without an error means that it is full.
func (s *sender) many(i, n int) (int, error) {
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

// testFilter lets only the frames of this test through, with snap bytes of each.
// Orders come in whole.
func testFilter(key uint32, snap int) []unix.SockFilter {
	return []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_H | unix.BPF_ABS, K: 12},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: 0x0800, Jf: 11},
		{Code: unix.BPF_LD | unix.BPF_H | unix.BPF_ABS, K: 14}, // no options
		{Code: unix.BPF_ALU | unix.BPF_AND | unix.BPF_K, K: 0xff00},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: 0x4500, Jf: 8},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: offHead},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: key, Jf: 6},
		{Code: unix.BPF_LD | unix.BPF_H | unix.BPF_ABS, K: ethLen + ipLen + 2},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: portCtl, Jt: 3},
		{Code: unix.BPF_JMP | unix.BPF_JGT | unix.BPF_K, K: portCtl, Jt: 3},
		{Code: unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K, K: portFirst, Jf: 2},
		{Code: unix.BPF_RET | unix.BPF_K, K: uint32(snap)},
		{Code: unix.BPF_RET | unix.BPF_K, K: 1 << 18},
		{Code: unix.BPF_RET | unix.BPF_K},
	}
}

// Counters are the adapter's own.
type Counters struct {
	CRC    uint64 `json:"c,omitempty"` // damaged frames, which it throws away
	Missed uint64 `json:"m,omitempty"` // had no room for
	Errors uint64 `json:"e,omitempty"` // all errors
}

func sysfs(nic, name string) string {
	b, _ := os.ReadFile("/sys/class/net/" + nic + "/" + name)
	return strings.TrimSpace(string(b))
}

func counters(nic string) Counters {
	n := func(name string) uint64 { v, _ := strconv.ParseUint(sysfs(nic, "statistics/"+name), 10, 64); return v }
	return Counters{CRC: n("rx_crc_errors"), Missed: n("rx_missed_errors") + n("rx_fifo_errors"), Errors: n("rx_errors") + n("tx_errors")}
}

func (c Counters) minus(o Counters) Counters {
	d := func(a, b uint64) uint64 { return a - min(a, b) }
	return Counters{CRC: d(c.CRC, o.CRC), Missed: d(c.Missed, o.Missed), Errors: d(c.Errors, o.Errors)}
}

// speed of the link in Mbit/s, 0 when it is not known.
func speed(nic string) int { n, _ := strconv.Atoi(sysfs(nic, "speed")); return max(n, 0) }

// ByMAC finds the real adapter with an address. A bridge has the address of one of
// its adapters too.
func ByMAC(mac string) (string, error) {
	all, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	found := ""
	for _, i := range all {
		if !strings.EqualFold(i.HardwareAddr.String(), mac) {
			continue
		}
		if _, err := os.Stat("/sys/class/net/" + i.Name + "/device"); err == nil {
			return i.Name, nil
		}
		if _, err := os.Stat("/sys/class/net/" + i.Name + "/bridge"); err != nil {
			found = i.Name
		}
	}
	if found == "" {
		return "", errors.New("this client has no such network adapter anymore")
	}
	return found, nil
}

// wait sleeps when there is time for that, and spins for the rest.
func wait(until time.Time) {
	for {
		d := time.Until(until)
		if d <= 0 {
			return
		}
		if d > 150*time.Microsecond {
			ts := syscall.NsecToTimespec(int64(d - 100*time.Microsecond))
			syscall.Nanosleep(&ts, nil)
		}
	}
}
