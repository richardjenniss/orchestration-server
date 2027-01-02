package server

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

// The time for the network: chrony asks time servers on the internet and answers the
// machines here. Without internet it gives them this server's own clock, because PCs that
// agree on a wrong time still make a log that can be compared.

const (
	maxTimeServers = 8
	usualTime      = "2.debian.pool.ntp.org"
)

func checkTimeServers(l []string) ([]string, error) {
	out := []string{}
	for _, x := range l {
		if x = strings.TrimSpace(x); x == "" || slices.Contains(out, x) {
			continue
		}
		if _, err := netip.ParseAddr(x); err != nil && !hostRE.MatchString(x) {
			return nil, fmt.Errorf("%q is not the name or address of a time server", x)
		}
		out = append(out, x)
	}
	if len(out) > maxTimeServers {
		return nil, errors.New("up to 8 time servers are possible")
	}
	return out, nil
}

func chronyConfig(s *State) string {
	var b strings.Builder
	b.WriteString("# Written by the orchestration server.\n")
	if len(s.TimeServers) == 0 {
		b.WriteString("pool " + usualTime + " iburst\n")
	}
	for _, x := range s.TimeServers {
		b.WriteString("server " + x + " iburst\n")
	}
	// rtcsync also tells the kernel that the clock is right, which clockUnsure asks.
	b.WriteString("driftfile /var/lib/chrony/chrony.drift\nntsdumpdir /var/lib/chrony\nleapseclist /usr/share/zoneinfo/leap-seconds.list\nrtcsync\nmakestep 1 3\nlocal stratum 10\n")
	for _, l := range s.Settings.lans() {
		b.WriteString("allow " + l.prefix.String() + "\n")
	}
	return b.String()
}

func (y *System) applyTime(s *State) error {
	changed, err := y.put("/etc/chrony/chrony.conf", chronyConfig(s), 0o644)
	if err != nil || !changed {
		return err
	}
	_, err = y.run("systemctl", "restart", "chrony")
	return err
}

type clockView struct {
	Unsure  bool     `json:"unsure"` // no time server has set it
	Servers []string `json:"servers"`
	Usual   string   `json:"usual"`
}
