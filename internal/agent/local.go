package agent

import (
	"context"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// The server looks at its own machine with the same code as a client. These
// are the parts that it uses.

// LocalHardware is the record of this machine for GLPI, without what is on its drives.
func LocalHardware(ctx context.Context) proto.Hardware { return collectHardware(ctx) }

// Rescan makes the buses look for new devices.
func Rescan(ctx context.Context) { rescan(ctx) }

// WatchDevices sends on ch after hardware was plugged in or pulled, until ctx ends.
func WatchDevices(ctx context.Context, ch chan<- struct{}) error { return watchDevices(ctx, ch) }

// Stats measures this machine. Every rate is the average since the call before.
type Stats struct {
	r           *statReader
	read, write rate
	disk        string
}

func NewStats() *Stats { return &Stats{r: newStatReader()} }

func (s *Stats) Host() proto.HostStatus { return s.r.host() }

// Disk returns how many bytes per second are read from and written to a drive, such as sda.
func (s *Stats) Disk(name string) (read, write float64) {
	if name != s.disk {
		s.read, s.write, s.disk = rate{}, rate{}, name
	}
	f := strings.Fields(readFile("/sys/class/block/" + name + "/stat"))
	if name == "" || len(f) < 7 {
		return 0, 0
	}
	sectors := func(i int) uint64 { n, _ := strconv.ParseUint(f[i], 10, 64); return n * 512 }
	now := time.Now()
	return math.Round(s.read.per(sectors(2), now)), math.Round(s.write.per(sectors(6), now))
}
