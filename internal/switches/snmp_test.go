package switches

import (
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"

	"github.com/richardjenniss/orchestration-server/internal/netscan"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// agent is a switch that answers SNMP. Only the community "rw" may write.
type agent struct {
	mu    sync.Mutex
	v     map[string]any // int or []byte
	picky bool           // a new VLAN needs its name in the same request
	bare  bool           // and begins with port 2 in it, without a tag
}

func newAgent() *agent {
	a := &agent{v: map[string]any{sysName: []byte("closet"), sysDescr: []byte("Lab Switch")}}
	for n := 1; n <= 4; n++ {
		a.v[at(bridgePorts, n)] = 100 + n
		a.v[at(ifName, 100+n)] = []byte(fmt.Sprintf("gi%d", n))
		a.v[at(ifOper, 100+n)] = 1
		a.v[at(ownVLAN, n)] = 1
	}
	a.row(1, "default", 0xE0, 0xE0)
	a.row(30, "phones", 0x50, 0x10) // tagged on port 2, without a tag on port 4
	a.v[at(ownVLAN, 4)] = 30
	return a
}

func (a *agent) row(v int, name string, ports, bare byte) {
	a.v[at(staticName, v)], a.v[at(staticRow, v)] = []byte(name), rowActive
	a.v[at(staticPorts, v)], a.v[at(staticBare, v)], a.v[at(staticNever, v)] = []byte{ports, 0}, []byte{bare, 0}, []byte{0, 0}
}

func oidLess(a, b string) int {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := range min(len(x), len(y)) {
		m, _ := strconv.Atoi(x[i])
		n, _ := strconv.Atoi(y[i])
		if m != n {
			return m - n
		}
	}
	return len(x) - len(y)
}

func (a *agent) pdu(oid string) gosnmp.SnmpPDU {
	switch v := a.v[oid].(type) {
	case int:
		return gosnmp.SnmpPDU{Name: "." + oid, Type: gosnmp.Integer, Value: v}
	case []byte:
		return gosnmp.SnmpPDU{Name: "." + oid, Type: gosnmp.OctetString, Value: v}
	}
	return gosnmp.SnmpPDU{Name: "." + oid, Type: gosnmp.NoSuchInstance}
}

func (a *agent) write(l []gosnmp.SnmpPDU) gosnmp.SNMPError {
	for _, p := range l {
		oid := strings.TrimPrefix(p.Name, ".")
		i := strings.LastIndex(oid, ".")
		col, v := oid[:i], 0
		v, _ = strconv.Atoi(oid[i+1:])
		_, known := a.v[at(staticRow, v)]
		if col == staticRow {
			switch p.Value.(int) {
			case rowGo:
				if known || a.picky && len(l) < 2 {
					return gosnmp.InconsistentValue
				}
				a.row(v, "", 0, 0)
				if a.bare {
					a.row(v, "", 0x40, 0x40)
				}
				continue
			case rowDestroy:
				for _, c := range []string{staticName, staticPorts, staticBare, staticNever, staticRow} {
					delete(a.v, at(c, v))
				}
				continue
			}
			return gosnmp.WrongValue
		}
		b, _ := p.Value.([]byte)
		if len(l) == 1 && !known {
			return gosnmp.NoCreation
		}
		if known && len(b) > 0 {
			a.v[oid] = slices.Clone(b)
		}
	}
	for _, p := range l { // names that came together with their new row
		if oid := strings.TrimPrefix(p.Name, "."); strings.HasPrefix(oid, staticName) {
			a.v[oid] = slices.Clone(p.Value.([]byte))
		}
	}
	return gosnmp.NoError
}

func (a *agent) answer(q *gosnmp.SnmpPacket) *gosnmp.SnmpPacket {
	a.mu.Lock()
	defer a.mu.Unlock()
	r := &gosnmp.SnmpPacket{Version: q.Version, Community: q.Community, PDUType: gosnmp.GetResponse, RequestID: q.RequestID}
	all := make([]string, 0, len(a.v))
	for k := range a.v {
		all = append(all, k)
	}
	slices.SortFunc(all, oidLess)
	switch q.PDUType {
	case gosnmp.GetRequest:
		for _, p := range q.Variables {
			r.Variables = append(r.Variables, a.pdu(strings.TrimPrefix(p.Name, ".")))
		}
	case gosnmp.GetNextRequest, gosnmp.GetBulkRequest:
		n := 1
		if q.PDUType == gosnmp.GetBulkRequest {
			n = int(q.MaxRepetitions)
		}
		from := strings.TrimPrefix(q.Variables[0].Name, ".")
		for _, k := range all {
			if oidLess(k, from) > 0 && len(r.Variables) < n {
				r.Variables = append(r.Variables, a.pdu(k))
			}
		}
		if len(r.Variables) == 0 {
			r.Variables = []gosnmp.SnmpPDU{{Name: "." + from, Type: gosnmp.EndOfMibView}}
		}
	case gosnmp.SetRequest:
		if r.Error = gosnmp.NoAccess; q.Community == "rw" {
			r.Error = a.write(q.Variables)
		}
		r.Variables = q.Variables
	}
	return r
}

func (a *agent) serve(t *testing.T) int {
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	go func() {
		b, g := make([]byte, 65536), &gosnmp.GoSNMP{Version: gosnmp.Version2c, Logger: gosnmp.Logger{}}
		for {
			n, from, err := c.ReadFrom(b)
			if err != nil {
				return
			}
			q, err := g.SnmpDecodePacket(b[:n])
			if err != nil {
				continue
			}
			if out, err := a.answer(q).MarshalMsg(); err == nil {
				c.WriteTo(out, from)
			}
		}
	}()
	return c.LocalAddr().(*net.UDPAddr).Port
}

func TestSNMP(t *testing.T) {
	for _, kind := range []string{"plain", "picky", "bare"} {
		t.Run(kind, func(t *testing.T) {
			a := newAgent()
			a.picky, a.bare = kind == "picky", kind == "bare"
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			var lines []string
			ctx = trace.With(ctx, func(c proto.TaskCommand) { lines = append(lines, c.Line) })
			l := Login{Kind: KindSNMP, SNMP: &netscan.Access{Address: "127.0.0.1", Port: a.serve(t), Version: "2c", Community: "rw"}}
			if err := l.Validate(); err != nil {
				t.Fatal(err)
			}
			s, err := Open(ctx, l)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			read := func() *Device {
				t.Helper()
				d, err := s.Read(ctx)
				if err != nil {
					t.Fatal(err)
				}
				return d[0]
			}
			d := read()
			if p := d.Find(102, ""); d.Name != "closet" || len(d.Ports) != 4 || p == nil || p.Name != "gi2" || p.Untagged != 1 || !slices.Equal(p.Tagged, []int{30}) || d.Port("4").Untagged != 30 {
				t.Fatalf("%+v", d)
			}
			if d.Refuses(d.Port("4"), 30) == nil {
				t.Error("the network without a tag may not be changed")
			}
			if _, err := s.CanWrite(ctx); err != nil {
				t.Error(err)
			}

			// A new VLAN, and back.
			done, err := s.Change(ctx, Change{Ports: []string{"2", "3"}, VLAN: 20, Name: "Office", On: true})
			if err != nil || !done.Created || len(done.Ports) != 2 {
				t.Fatal(done, err)
			}
			d = read()
			if d.VLANs[20] != "Office" || !d.Carries(d.Port("2"), 20) || !d.Carries(d.Port("3"), 20) || d.Carries(d.Port("1"), 20) || d.Port("2").Untagged != 1 {
				t.Errorf("%+v", d)
			}
			if !slices.ContainsFunc(lines, func(x string) bool { return strings.HasPrefix(x, "snmpset -v2c 127.0.0.1 ") }) || slices.ContainsFunc(lines, func(x string) bool { return strings.Contains(x, "rw") }) {
				t.Error(lines)
			}
			if _, err := s.Change(ctx, Change{Ports: done.Ports, VLAN: 20, Undo: &done}); err != nil {
				t.Fatal(err)
			}
			if d = read(); len(d.VLANs) != 2 {
				t.Errorf("the VLAN is still there: %v", d.VLANs)
			}

			// A known one: only this port changes.
			done, err = s.Change(ctx, Change{Ports: []string{"3"}, VLAN: 30, On: true})
			if err != nil || done.Created || hex.EncodeToString(a.v[at(staticPorts, 30)].([]byte)) != "7000" || hex.EncodeToString(a.v[at(staticBare, 30)].([]byte)) != "1000" {
				t.Error(done, err, a.v[at(staticPorts, 30)])
			}
			if _, err = s.Change(ctx, Change{Ports: []string{"3"}, VLAN: 30, Undo: &done}); err != nil || hex.EncodeToString(a.v[at(staticPorts, 30)].([]byte)) != "5000" {
				t.Error(err, a.v[at(staticPorts, 30)])
			}
		})
	}

	// Without the right to write, the check says so and nothing is half done.
	a := newAgent()
	s, err := Open(t.Context(), Login{Kind: KindSNMP, SNMP: &netscan.Access{Address: "127.0.0.1", Port: a.serve(t), Version: "2c", Community: "public"}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.CanWrite(t.Context()); err == nil {
		t.Error("public may not write")
	}
	if done, err := s.Change(t.Context(), Change{Ports: []string{"1"}, VLAN: 20, On: true}); err == nil || done.Any() {
		t.Error(done, err)
	}
}
