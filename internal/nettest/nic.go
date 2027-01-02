package nettest

import (
	"errors"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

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
