package nettest

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/rawnet"
)

// Loop sends back what a tester sends: every UDP frame for this adapter, with its
// addresses and ports the other way round. So a tester at the other end of the
// network, such as one of EXFO, needs no second one. Frames for the services of this
// PC are left alone.
func Loop(ctx context.Context, t *proto.StartNetTest, report func(step string, percent float64, r *proto.NetResult)) (*proto.NetResult, error) {
	r := &proto.NetResult{Kind: t.Kind, Forward: "Sent back"}
	nic, err := ByMAC(t.NIC)
	if err != nil {
		return r, err
	}
	i, err := net.InterfaceByName(nic)
	if err != nil {
		return r, err
	}
	l := &looper{own: loopPorts(), last: make([]lastSeen, 4)}
	copy(l.mac[:], i.HardwareAddr)
	if m, err := net.ParseMAC(t.From); err == nil && len(m) == 6 {
		l.from = m
	} else if a, err := netip.ParseAddr(t.From); err == nil && a.Is4() {
		b := a.As4()
		l.fromIP = b[:]
	}
	var rings []*rawnet.Ring
	var outs []*rawnet.Sender
	stop := make(chan struct{})
	done := make(chan struct{}, 4)
	defer func() {
		close(stop)
		for range len(outs) {
			<-done
		}
		for _, x := range rings {
			x.Close()
		}
		for _, x := range outs {
			x.Close()
		}
	}()
	n := max(1, min(4, runtime.NumCPU()))
	group := 0
	if n > 1 {
		group = int(time.Now().UnixNano()/1000)&0x7fff | 1
	}
	for k := range n {
		x, err := rawnet.Open(i.Index, group, udpFilter, false)
		if err != nil {
			return r, err
		}
		rings = append(rings, x)
		o, err := rawnet.NewSender(i.Index)
		if err != nil {
			return r, err
		}
		outs = append(outs, o)
		go func() {
			runtime.LockOSThread()
			x.Run(noLock{}, func() bool {
				select {
				case <-stop:
					return true
				default:
					return false
				}
			}, func(b []byte, x rawnet.Info) { l.back(k, o, b, x.Tag) })
			done <- struct{}{}
		}()
	}
	table := fmt.Sprintf("orch_netloop_%d", i.Index)
	exec.Command("nft", "delete", "table", "netdev", table).Run()
	if t.From != "" { // the system would answer that nobody listens
		what := "ether saddr " + t.From
		if l.fromIP != nil {
			what = "ip saddr " + t.From
		}
		exec.Command("nft", fmt.Sprintf(`table netdev %s { chain in { type filter hook ingress device "%s" priority -100; ether daddr %s %s meta protocol ip ip protocol udp udp dport != { %s } drop; }; }`, table, nic, i.HardwareAddr, what, joinPorts(l.own))).Run()
		defer exec.Command("nft", "delete", "table", "netdev", table).Run()
	}
	begin, e := time.Now(), &engine{r: r}
	r.Facts = [][2]string{{"Adapter", fmt.Sprintf("%s, %s", nic, i.HardwareAddr)}, {"Link", Mb(float64(speed(nic)))}}
	nics := counters(nic)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	over := time.After(time.Duration(t.Seconds) * time.Second)
	var wasBytes uint64
	was := begin
	for end := false; !end; {
		select {
		case <-ctx.Done():
			end = true // that is how it ends most of the time
		case <-over:
			end = true
		case <-tick.C:
		}
		now, bytes := time.Now(), l.bytes.Load()
		if d := now.Sub(was).Seconds(); !end && d > 0 {
			e.live(proto.NetSample{At: round(now.Sub(begin).Seconds(), 1), Out: round(float64(bytes-wasBytes)*8/1e6/d, 1), Back: -1, Delay: -1})
			wasBytes, was = bytes, now
		}
		lost := uint64(0)
		for _, x := range rings {
			lost += x.Drops()
		}
		c := counters(nic).minus(nics)
		from := "nobody yet"
		if p := l.who.Load(); p != nil {
			from = *p
		}
		r.Tables = []proto.NetTable{{Title: "Sent back", Keys: 1, Head: []string{"Tester", "Frames", "Data", "Not sent back", "Damaged frames"},
			Rows: []proto.NetRow{{Cells: []string{from, frames(l.frames.Load()), fmt.Sprintf("%.1f MB", float64(bytes)/1e6), frames(l.failed.Load() + lost + c.Missed), frames(c.CRC)}}}}}
		r.Text = fmt.Sprintf("%s frames were sent back.", frames(l.frames.Load()))
		x := *r
		report("Sends back what the tester sends", min(time.Since(begin).Seconds()/float64(t.Seconds)*100, 99), &x)
	}
	if l.failed.Load() > 0 {
		r.Notes = append(r.Notes, "This PC could not send everything back in time. Those frames count as lost at the tester, although the network did not lose them.")
	}
	return r, nil
}

type noLock struct{}

func (noLock) Lock()   {}
func (noLock) Unlock() {}

type lastSeen struct {
	mac [6]byte
	ip  [4]byte
}

type looper struct {
	mac    [6]byte
	from   []byte
	fromIP []byte
	own    []uint16
	last   []lastSeen // of each ring

	frames, bytes, failed atomic.Uint64
	who                   atomic.Pointer[string]
}

var udpFilter = []unix.SockFilter{
	{Code: unix.BPF_LD | unix.BPF_H | unix.BPF_ABS, K: 12},
	{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: 0x0800, Jf: 5},
	{Code: unix.BPF_LD | unix.BPF_B | unix.BPF_ABS, K: ethLen + 9},
	{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: 17, Jf: 3},
	{Code: unix.BPF_LD | unix.BPF_H | unix.BPF_ABS, K: ethLen + 6},
	{Code: unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K, K: 0x3fff, Jt: 1}, // parts of a packet have no ports
	{Code: unix.BPF_RET | unix.BPF_K, K: 1 << 18},
	{Code: unix.BPF_RET | unix.BPF_K},
}

// loopPorts are the UDP ports that programs of this PC use, and ones that never belong to a tester.
func loopPorts() []uint16 {
	l := []uint16{53, 67, 68, 69, 111, 123, 137, 138, 161, 162, 514, 546, 547, 1900, 2049, 4789, 5353, 5355}
	for _, p := range []string{"/proc/net/udp", "/proc/net/udp6"} {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		for s := bufio.NewScanner(f); s.Scan(); {
			if x := strings.Fields(s.Text()); len(x) > 1 {
				if i := strings.LastIndexByte(x[1], ':'); i >= 0 {
					if n, err := strconv.ParseUint(x[1][i+1:], 16, 16); err == nil {
						l = append(l, uint16(n))
					}
				}
			}
		}
		f.Close()
	}
	slices.Sort(l)
	return slices.Compact(l)
}

func joinPorts(l []uint16) string {
	s := make([]string, len(l))
	for i, p := range l {
		s[i] = fmt.Sprint(p)
	}
	return strings.Join(s, ", ")
}

func (l *looper) back(ring int, out *rawnet.Sender, b []byte, tag uint16) {
	h := int(b[ethLen]&0xf) * 4
	if len(b) < ethLen+h+udpLen || [6]byte(b[:6]) != l.mac {
		return
	}
	ip, udp := b[ethLen:], b[ethLen+h:]
	sport, dport := binary.BigEndian.Uint16(udp), binary.BigEndian.Uint16(udp[2:])
	_, a := slices.BinarySearch(l.own, dport)
	_, c := slices.BinarySearch(l.own, sport)
	if a || c && sport < 1024 || l.from != nil && string(b[6:12]) != string(l.from) || l.fromIP != nil && string(ip[12:16]) != string(l.fromIP) {
		return
	}
	// Changing places leaves both checksums right.
	swap := func(x, y []byte) {
		for i := range x {
			x[i], y[i] = y[i], x[i]
		}
	}
	swap(b[:6], b[6:12])
	swap(ip[12:16], ip[16:20])
	swap(udp[:2], udp[2:4])
	if x := (lastSeen{[6]byte(b[:6]), [4]byte(ip[16:20])}); l.last[ring] != x {
		l.last[ring] = x
		s := fmt.Sprintf("%s (%s)", netip.AddrFrom4(x.ip), net.HardwareAddr(x.mac[:]))
		l.who.Store(&s)
	}
	n := len(b) + fcsLen
	if tag != 0 {
		b = append(append(append(make([]byte, 0, len(b)+4), b[:12]...), 0x81, 0, byte(tag>>8), byte(tag)), b[12:]...)
		n += 4
	}
	for try := 0; ; try++ {
		err := out.One(b)
		if err == nil {
			break
		}
		if try == 20 {
			l.failed.Add(1)
			return
		}
		runtime.Gosched()
	}
	l.frames.Add(1)
	l.bytes.Add(uint64(n))
}
