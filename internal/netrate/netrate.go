//go:build linux

// Package netrate measures the traffic of a Linux machine's network adapters.
package netrate

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

type sample struct {
	rx, tx uint64
	at     time.Time
	max    int
}

// Reader remembers the last counters, so that it can tell the speed.
type Reader struct {
	mu   sync.Mutex
	sys  string // /sys/class/net
	last map[string]sample
}

func New() *Reader { return &Reader{sys: "/sys/class/net", last: map[string]sample{}} }

func read(p string) string {
	b, _ := os.ReadFile(p)
	return strings.TrimSpace(string(b))
}

// Speed is what an adapter and its switch agreed on, in Mbps.
func Speed(name string) int {
	n := 0
	fmt.Sscan(read(filepath.Join("/sys/class/net", name, "speed")), &n)
	return max(n, 0) // -1 without a link
}

func per(now, before uint64, dt float64) float64 {
	if now < before || dt <= 0 {
		return 0
	}
	return math.Round(float64(now-before) / dt)
}

// Read measures the adapters of the hardware. The speed is the average since
// the last call, and nothing at the first one.
func (r *Reader) Read() []proto.NetRate {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []proto.NetRate{}
	l, _ := filepath.Glob(r.sys + "/*/device")
	for _, d := range l {
		d = filepath.Dir(d)
		name, now := filepath.Base(d), time.Now()
		n := func(f string) uint64 { v, _ := strconv.ParseUint(read(d+"/statistics/"+f), 10, 64); return v }
		s := sample{rx: n("rx_bytes"), tx: n("tx_bytes"), at: now}
		x := proto.NetRate{Name: name, MAC: read(d + "/address"), Up: read(d+"/carrier") == "1", SpeedMb: Speed(name)}
		if old, ok := r.last[name]; ok {
			dt := now.Sub(old.at).Seconds()
			x.RxPS, x.TxPS, s.max = per(s.rx, old.rx, dt), per(s.tx, old.tx, dt), old.max
		} else {
			s.max = MaxSpeed(name)
		}
		x.MaxMb = s.max
		r.last[name] = s
		out = append(out, x)
	}
	return out
}

// modeSpeed gives the speed in Mbps of the kernel's link modes, by bit.
var modeSpeed = func() map[int]int {
	m := map[int]int{}
	for speed, bits := range map[int][]int{10: {0, 1}, 100: {2, 3}, 1000: {4, 5, 17, 41}, 2500: {15, 47}, 5000: {48},
		10000: {12, 18, 19, 20, 42, 43, 44, 45, 46}, 20000: {21, 22}, 25000: {31, 32, 33}, 40000: {23, 24, 25, 26},
		50000: {34, 35, 40}, 56000: {27, 28, 29, 30}, 100000: {36, 37, 38, 39}} {
		for _, b := range bits {
			m[b] = speed
		}
	}
	return m
}()

// MaxSpeed asks the driver for the fastest link the adapter can have, in
// Mbps. It is 0 when the driver doesn't say.
func MaxSpeed(name string) int {
	if len(name) >= unix.IFNAMSIZ {
		return 0
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return 0
	}
	defer unix.Close(fd)
	// struct ethtool_link_settings and after it the lists of link modes.
	const head, words = 48, 127 * 3
	var b struct {
		cmd  uint32
		rest [head - 4 + words*4]byte
	}
	b.cmd = unix.ETHTOOL_GLINKSETTINGS
	var req struct {
		name [unix.IFNAMSIZ]byte
		data unsafe.Pointer
		_    [16]byte
	}
	copy(req.name[:], name)
	req.data = unsafe.Pointer(&b)
	ask := func() bool {
		_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), unix.SIOCETHTOOL, uintptr(unsafe.Pointer(&req)))
		return e == 0
	}
	const nwords = 15 - 4 // where the number of words per list is, after cmd
	if !ask() {
		return 0
	}
	n := -int(int8(b.rest[nwords])) // the first answer says how many words the kernel wants to send
	if n < 1 {
		return 0
	}
	b.cmd, b.rest[nwords] = unix.ETHTOOL_GLINKSETTINGS, byte(n)
	if !ask() {
		return 0
	}
	best := 0
	for bit := range n * 32 {
		if b.rest[head-4+bit/32*4+bit%32/8]>>(bit%8)&1 == 1 { // little endian, as on every PC
			best = max(best, modeSpeed[bit])
		}
	}
	return best
}
