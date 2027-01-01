package netscan

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

// lab is a small MikroTik with five ports, as RouterOS 7 answers.
type lab map[string]value

func (l lab) rows() recording {
	var r recording
	for k, v := range l {
		r = append(r, entry{k, v})
	}
	slices.SortFunc(r, func(a, b entry) int { return slices.Compare(numbers(a.index), numbers(b.index)) })
	return r
}
func (l lab) get(oid string) (value, error)    { return l.rows().get(oid) }
func (l lab) walk(oid string) ([]entry, error) { return l.rows().walk(oid) }

func newLab(vendor int) lab {
	l := lab{mib2 + "1.2.0": fmt.Sprintf("1.3.6.1.4.1.%d.1", vendor), mib2 + "1.1.0": []byte("RouterOS RB750Gr3"), mib2 + "1.5.0": []byte("lab"),
		mib2 + "17.1.1.0": []byte{0x48, 0x8f, 0x5a, 0, 0, 9}}
	for i := 1; i <= 6; i++ {
		kind, name := 6, fmt.Sprintf("ether%d", i)
		if i == 6 {
			kind, name = 209, "bridge"
		}
		for k, v := range map[string]value{"2.2.1.2": []byte(name), "2.2.1.3": int64(kind), "2.2.1.6": []byte{0x48, 0x8f, 0x5a, 0, 0, byte(i)}, "2.2.1.7": int64(1), "2.2.1.8": int64(1),
			"31.1.1.1.1": []byte(name), "31.1.1.1.6": int64(1000), "31.1.1.1.10": int64(1000), "31.1.1.1.15": int64(1000), "31.1.1.1.17": int64(2 - min(kind, 7)%2), "2.2.1.14": int64(0)} {
			l[fmt.Sprintf("%s%s.%d", mib2, k, i)] = v
		}
		if i < 6 {
			l[fmt.Sprintf("%s17.1.4.1.2.%d", mib2, i+10)] = int64(i)
			l[fmt.Sprintf("%s31.1.1.1.17.%d", mib2, i)] = int64(1)
		}
	}
	return l
}

func (l lab) learn(mac string, port, status int) {
	l[mib2+"17.4.3.1.2."+mac], l[mib2+"17.4.3.1.3."+mac] = int64(port), int64(status)
}

func TestMonitor(t *testing.T) {
	l, now := newLab(mikrotik), time.Unix(1e9, 0)
	l.learn("170.187.204.0.0.1", 12, 3)
	l.learn("170.187.204.0.0.2", 12, 3)
	l.learn("72.143.90.0.0.9", 11, 4) // its own
	l.learn("170.187.204.0.0.3", 0, 3)
	m := NewMonitor(Access{Address: "192.0.2.1"})
	m.src, m.now = l, func() time.Time { return now }
	poll := func() {
		t.Helper()
		if err := m.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	poll()
	if m.Ready || len(m.Ports) != 5 || m.Ports[1].InPS != 0 || !m.Ports[1].Up || m.Ports[1].SpeedMb != 1000 {
		t.Fatalf("%+v", m.Ports)
	}
	if !slices.Equal(m.Ports[1].MACs, []string{"aa:bb:cc:00:00:01", "aa:bb:cc:00:00:02"}) || len(m.Ports[0].MACs) != 0 {
		t.Errorf("machines: %+v", m.Ports)
	}
	if !slices.Contains(m.Own, "48:8f:5a:00:00:09") || m.NoTable {
		t.Error("own addresses", m.Own, m.NoTable)
	}
	// The switch chip moved most of it, and only its own table knows.
	now = now.Add(10 * time.Second)
	l[mib2+"31.1.1.1.6.2"] = int64(1000 + 50_000)
	l[mikrotikStats+"31.2"], l[mikrotikStats+"61.2"] = int64(900_000_000), int64(0)
	l[mib2+"2.2.1.14.2"] = int64(7)
	poll()
	if p := m.Ports[1]; !m.Ready || p.InPS != 90_000_000 || p.OutPS != 0 || p.Errors != 7 {
		t.Errorf("%+v", p)
	}
	// Counters that the device has not renewed yet.
	now = now.Add(5 * time.Second)
	poll()
	if p := m.Ports[1]; p.InPS != 90_000_000 {
		t.Errorf("%+v", p)
	}
	now = now.Add(5 * time.Second)
	l[mikrotikStats+"31.2"] = int64(1_000_000_000)
	poll()
	if p := m.Ports[1]; p.InPS != 10_000_000 {
		t.Errorf("%+v", p)
	}
	// A restart of the device gives no nonsense.
	now = now.Add(10 * time.Second)
	l[mib2+"31.1.1.1.6.2"], l[mikrotikStats+"31.2"], l[mib2+"2.2.1.14.2"] = int64(5), int64(5), int64(0)
	poll()
	if p := m.Ports[1]; p.InPS != 0 || p.Errors != 7 {
		t.Errorf("%+v", p)
	}
}

func TestMonitorOldCounters(t *testing.T) {
	l, now := newLab(9), time.Unix(1e9, 0)
	for i := 1; i <= 6; i++ {
		delete(l, fmt.Sprintf("%s31.1.1.1.6.%d", mib2, i))
		delete(l, fmt.Sprintf("%s31.1.1.1.10.%d", mib2, i))
		l[fmt.Sprintf("%s2.2.1.10.%d", mib2, i)], l[fmt.Sprintf("%s2.2.1.16.%d", mib2, i)] = int64(1<<32-1000), int64(0)
	}
	m := NewMonitor(Access{Address: "192.0.2.1"})
	m.src, m.now = l, func() time.Time { return now }
	if err := m.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(10 * time.Second)
	l[mib2+"2.2.1.10.3"] = int64(9000) // went past 32 bits
	if err := m.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p := m.Ports[2]; p.InPS != 1000 || !m.NoTable {
		t.Errorf("%+v %v", p, m.NoTable)
	}
}
