package agent

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func meminfo() map[string]uint64 {
	out := map[string]uint64{}
	for _, l := range strings.Split(readFile("/proc/meminfo"), "\n") {
		k, v, ok := strings.Cut(l, ":")
		if f := strings.Fields(v); ok && len(f) > 0 {
			n, _ := strconv.ParseUint(f[0], 10, 64)
			out[k] = n * 1024
		}
	}
	return out
}

func counter(p string) uint64 {
	n, _ := strconv.ParseUint(readFile(p), 10, 64)
	return n
}

// rate turns a growing counter into units per second.
type rate struct {
	last uint64
	at   time.Time
}

func (r *rate) per(now uint64, t time.Time) float64 {
	prev := *r
	*r = rate{now, t}
	dt := t.Sub(prev.at).Seconds()
	if prev.at.IsZero() || now < prev.last || dt <= 0 {
		return 0
	}
	return math.Round(float64(now-prev.last)/dt*100) / 100
}

type statReader struct {
	mu          sync.Mutex
	idle, total uint64
	rx, tx      map[string]*rate
	last        proto.HostStatus
	lastAt      time.Time
}

func newStatReader() *statReader {
	return &statReader{rx: map[string]*rate{}, tx: map[string]*rate{}}
}

func (s *statReader) host() proto.HostStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.lastAt) < time.Second {
		return s.last // too short an interval gives meaningless rates
	}
	mi := meminfo()
	h := proto.HostStatus{MemTotal: mi["MemTotal"], MemUsed: mi["MemTotal"] - min(mi["MemTotal"], mi["MemAvailable"]),
		SwapTotal: mi["SwapTotal"], SwapUsed: mi["SwapTotal"] - min(mi["SwapTotal"], mi["SwapFree"]), NICs: []proto.NetRate{}}
	var up float64
	fmt.Sscan(readFile("/proc/uptime"), &up)
	h.UptimeSec = int64(up)
	fmt.Sscan(readFile("/proc/loadavg"), &h.Load)

	line, _, _ := strings.Cut(readFile("/proc/stat"), "\n")
	var idle, total uint64
	for i, f := range strings.Fields(line) {
		if i == 0 || i > 8 { // guest time is already part of user time
			continue
		}
		n, _ := strconv.ParseUint(f, 10, 64)
		total += n
		if i == 4 || i == 5 {
			idle += n
		}
	}
	if s.total > 0 && total > s.total {
		h.CPUPercent = math.Round(1000*(1-float64(idle-min(idle, s.idle))/float64(total-s.total))) / 10
	}
	s.idle, s.total = idle, total

	now := time.Now()
	for _, n := range physicalNICs() {
		if s.rx[n.Name] == nil {
			s.rx[n.Name], s.tx[n.Name] = &rate{}, &rate{}
		}
		d := "/sys/class/net/" + n.Name + "/statistics/"
		h.NICs = append(h.NICs, proto.NetRate{Name: n.Name, MAC: n.MAC, Up: n.Carrier, SpeedMb: max(n.SpeedMb, 0), MaxMb: n.MaxMb,
			RxPS: s.rx[n.Name].per(counter(d+"rx_bytes"), now), TxPS: s.tx[n.Name].per(counter(d+"tx_bytes"), now)})
	}
	s.last, s.lastAt = h, now
	return h
}
