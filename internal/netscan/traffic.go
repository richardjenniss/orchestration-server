package netscan

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"slices"
	"strings"
	"time"
)

// PortTraffic is what one port of a switch or router does right now. In is
// what the device receives on the port, so what the machine there sends.
type PortTraffic struct {
	Index   int     `json:"index"`
	Name    string  `json:"name"`
	Alias   string  `json:"alias,omitempty"`
	Enabled bool    `json:"enabled"`
	Up      bool    `json:"up"`
	SpeedMb int     `json:"speedMb"`
	InPS    float64 `json:"inPs"` // bytes per second
	OutPS   float64 `json:"outPs"`
	Errors  uint64  `json:"errors"`  // damaged packets since the server watches this port
	Dropped uint64  `json:"dropped"` // packets that were thrown away, such as on a full link
	// MACs are the machines that the device sees behind the port.
	MACs []string `json:"macs"`
}

// Monitor reads the traffic of one device again and again. It only ever sends
// read requests.
type Monitor struct {
	Name, Model string
	Own         []string // the device's own addresses
	Ports       []PortTraffic
	Took        time.Duration // of the last round
	Ready       bool          // there are speeds, which takes two rounds
	NoTable     bool          // the device doesn't tell which machine is on which port

	a       Access
	src     source
	conn    *client
	vendor  int
	list    []*Port
	listAt  time.Time
	tableAt time.Time
	macs    map[int][]string
	last    map[int]counts
	errs    map[int][2]uint64
	at      time.Time
	narrow  bool // the device has only the old 32-bit counters
	now     func() time.Time
}

// counts are a port's counters. hw are those of a MikroTik's switch chip.
type counts struct{ in, out, hwIn, hwOut, errs, drops uint64 }

const (
	listEvery  = time.Hour
	tableEvery = time.Minute
	maxMACs    = 4096

	mikrotikStats = "1.3.6.1.4.1.14988.1.1.14.1.1."
)

func NewMonitor(a Access) *Monitor {
	return &Monitor{a: a, last: map[int]counts{}, errs: map[int][2]uint64{}, macs: map[int][]string{}, now: time.Now}
}

func (m *Monitor) Close() {
	if m.conn != nil {
		m.conn.close()
		m.conn, m.src = nil, nil
	}
}

// Poll reads everything once. The speed is the average since the last call.
func (m *Monitor) Poll(ctx context.Context) error {
	start, limit := time.Now(), 30*time.Second
	if m.list == nil || m.now().Sub(m.listAt) >= listEvery {
		limit = 3 * time.Minute // a large device lists its VLANs slowly
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if m.src == nil {
		c, err := dial(ctx, &m.a)
		if err != nil {
			return err
		}
		m.conn, m.src = c, c
	}
	if m.conn != nil {
		m.conn.g.Context = ctx
	}
	err := m.poll(ctx)
	if err != nil {
		m.Close()
		m.last = map[int]counts{} // no average over the gap
		return explain(ctx, err, &m.a)
	}
	m.Took = time.Since(start)
	return nil
}

func (m *Monitor) poll(ctx context.Context) error {
	now := m.now()
	if m.list == nil || now.Sub(m.listAt) >= listEvery {
		s := &scanner{source: m.src, ctx: ctx}
		d, err := s.scanForMonitor(m.a.Address)
		if err != nil {
			return err
		}
		m.Name, m.Model, m.vendor, m.list, m.listAt = d.Name, strings.TrimSpace(d.Manufacturer+" "+d.Model), d.Vendor, d.Ports, now
		m.Own = nil
		for _, p := range d.Ports {
			if p.MAC != "" && !slices.Contains(m.Own, p.MAC) {
				m.Own = append(m.Own, p.MAC)
			}
		}
		if b := octets(s.get(mib2 + "17.1.1.0")); len(b) == 6 && slices.Max(b) > 0 {
			if x := net.HardwareAddr(b).String(); !slices.Contains(m.Own, x) {
				m.Own = append(m.Own, x)
			}
		}
	}
	col := func(oid string) (map[int]value, error) {
		l, err := m.src.walk(oid)
		return table(l).byInt(), err
	}
	const i2, ix = mib2 + "2.2.1.", mib2 + "31.1.1.1."
	oids := []string{ix + "6", ix + "10", i2 + "7", i2 + "8", ix + "15", i2 + "13", i2 + "14", i2 + "19", i2 + "20"}
	if m.vendor == mikrotik {
		oids = append(oids, mikrotikStats+"31", mikrotikStats+"61")
	}
	t := make([]map[int]value, 11)
	at := m.now()
	for i, oid := range oids {
		var err error
		if t[i], err = col(oid); err != nil {
			return err
		}
		if i == 1 {
			if m.narrow = len(t[0]) == 0; m.narrow {
				if t[0], err = col(i2 + "10"); err == nil {
					t[1], err = col(i2 + "16")
				}
				if err != nil {
					return err
				}
			}
			at = m.now() // right after the counters that matter
		}
	}
	if len(t[3]) == 0 {
		return errors.New("the device answered but listed no interfaces. The community or user may be restricted to part of the data")
	}
	if now.Sub(m.tableAt) >= tableEvery {
		macs, err := m.addressTable()
		if err != nil {
			return err
		}
		m.macs, m.tableAt = macs, now
		m.NoTable = len(macs) == 0
	}

	n := func(c, i int) uint64 { return uint64(max(0, int64(num(t[c][i])))) }
	dt, ports, last := at.Sub(m.at).Seconds(), []PortTraffic{}, map[int]counts{}
	for _, p := range m.list {
		if !p.Physical() && p.Role != WiFi && p.Role != Aggregate {
			continue
		}
		i := p.Index
		c := counts{in: n(0, i), out: n(1, i), errs: n(6, i) + n(8, i), drops: n(5, i) + n(7, i), hwIn: n(9, i), hwOut: n(10, i)}
		x := PortTraffic{Index: i, Name: p.Name, Alias: p.Alias, Enabled: num(t[2][i]) != 2, Up: num(t[3][i]) == 1, SpeedMb: num(t[4][i]), MACs: m.macs[i]}
		if t[3][i] == nil {
			x.Up = x.SpeedMb > 0 // small UniFi switches
		}
		if x.SpeedMb == 0 {
			x.SpeedMb = p.Mbit
		}
		if x.MACs == nil {
			x.MACs = []string{}
		}
		if old, ok := m.last[i]; ok && dt > 0 {
			// RouterOS counts what its switch chip handles by itself in a table
			// of its own. The normal counters may only have the rest.
			x.InPS = max(m.per(c.in, old.in, dt, x.SpeedMb), m.per(c.hwIn, old.hwIn, dt, x.SpeedMb))
			x.OutPS = max(m.per(c.out, old.out, dt, x.SpeedMb), m.per(c.hwOut, old.hwOut, dt, x.SpeedMb))
			e := m.errs[i]
			if c.errs >= old.errs {
				e[0] += c.errs - old.errs
			}
			if c.drops >= old.drops {
				e[1] += c.drops - old.drops
			}
			m.errs[i] = e
		}
		x.Errors, x.Dropped = m.errs[i][0], m.errs[i][1]
		last[i] = c
		ports = append(ports, x)
	}
	// Many devices renew their counters only every few seconds. When nothing
	// moved at all, the last speeds stay, and the next round averages over both.
	if moving := slices.ContainsFunc(m.Ports, func(p PortTraffic) bool { return p.InPS+p.OutPS > 0 }); moving && dt < 30 && maps.Equal(last, m.last) {
		for i := range ports {
			if j := slices.IndexFunc(m.Ports, func(p PortTraffic) bool { return p.Index == ports[i].Index }); j >= 0 {
				ports[i].InPS, ports[i].OutPS = m.Ports[j].InPS, m.Ports[j].OutPS
			}
		}
		m.Ports = ports
		return nil
	}
	m.Ready = len(m.last) > 0
	m.Ports, m.last, m.at = ports, last, at
	return nil
}

func (m *Monitor) per(now, old uint64, dt float64, mbit int) float64 {
	d := now - old
	if now < old {
		if !m.narrow {
			return 0 // the device was restarted
		}
		d = now + 1<<32 - old
	}
	r := float64(d) / dt
	if mbit > 0 && r > float64(mbit)*1.5*1e6/8 {
		return 0 // no link is that fast: the counter began again
	}
	return math.Round(r)
}

// addressTable reads behind which port the device sees which machine.
func (m *Monitor) addressTable() (map[int][]string, error) {
	const bridge = mib2 + "17."
	l, err := m.src.walk(bridge + "1.4.1.2")
	if err != nil {
		return nil, err
	}
	ifOf := table(l).byInt() // by the number that the bridge gives its ports
	out, total := map[int][]string{}, 0
	// The second table also knows the VLANs. Devices have one or both.
	for _, x := range []struct {
		oid  string
		skip int // parts of the index before the address
	}{{bridge + "4.3.1.", 0}, {bridge + "7.1.2.2.1.", 1}} {
		ports, err := m.src.walk(x.oid + "2")
		if err != nil {
			return nil, err
		}
		if len(ports) == 0 {
			continue
		}
		state := map[string]int{}
		if l, err := m.src.walk(x.oid + "3"); err == nil {
			for _, e := range l {
				state[e.index] = num(e.v)
			}
		}
		for _, e := range ports {
			ix := numbers(e.index)
			if len(ix) != x.skip+6 || state[e.index] == 4 { // 4: the device's own address
				continue
			}
			mac := make(net.HardwareAddr, 6)
			for i, b := range ix[x.skip:] {
				mac[i] = byte(b)
			}
			port := num(e.v)
			if v, ok := ifOf[port]; ok {
				port = num(v)
			} // else an old RouterOS, which names the interface itself
			if port == 0 || mac[0]&1 == 1 || bytes.Equal(mac, make([]byte, 6)) || total >= maxMACs {
				continue
			}
			if s := mac.String(); !slices.Contains(out[port], s) {
				out[port], total = append(out[port], s), total+1
			}
		}
	}
	for _, l := range out {
		slices.Sort(l)
	}
	return out, nil
}

// scanForMonitor is a scan without the parts that the map doesn't need.
func (s *scanner) scanForMonitor(host string) (*Device, error) {
	d, err := s.scan(host, func(string) {})
	if err != nil {
		return nil, err
	}
	if len(d.Ports) == 0 {
		return nil, errors.New("the device listed no ports")
	}
	return d, nil
}

func explain(ctx context.Context, err error, a *Access) error {
	var ne net.Error
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return errors.New("the device answers too slowly")
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.As(err, &ne) && ne.Timeout() || strings.Contains(err.Error(), "timeout") || strings.Contains(err.Error(), "refused"):
		return fmt.Errorf("the device doesn't answer. Check that SNMP is on, that the community or user is right, and that the device and any firewall allow UDP port %d from this server", a.Port)
	case a.Version == "3" && signInRE.MatchString(err.Error()):
		return errors.New("the device rejected the SNMPv3 user, a password or a protocol")
	}
	return err
}
