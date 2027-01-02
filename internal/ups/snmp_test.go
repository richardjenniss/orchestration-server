package ups

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// card plays the network card of a CyberPower UPS, with the objects of CPS-MIB.
type card struct {
	mu   sync.Mutex
	v    map[string]any
	sets []string
}

const cps = "1.3.6.1.4.1.3808.1.1.1."

func (c *card) set(k string, v any) { c.mu.Lock(); c.v[k] = v; c.mu.Unlock() }

func (c *card) pdu(oid string) gosnmp.SnmpPDU {
	switch v := c.v[oid].(type) {
	case int:
		return gosnmp.SnmpPDU{Name: "." + oid, Type: gosnmp.Integer, Value: v}
	case uint32:
		return gosnmp.SnmpPDU{Name: "." + oid, Type: gosnmp.TimeTicks, Value: v}
	case string:
		if strings.HasPrefix(v, ".1.3") {
			return gosnmp.SnmpPDU{Name: "." + oid, Type: gosnmp.ObjectIdentifier, Value: v}
		}
		return gosnmp.SnmpPDU{Name: "." + oid, Type: gosnmp.OctetString, Value: []byte(v)}
	}
	return gosnmp.SnmpPDU{Name: "." + oid, Type: gosnmp.Null}
}

func (c *card) serve(t *testing.T) int {
	l, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		b, g := make([]byte, 65536), &gosnmp.GoSNMP{Version: gosnmp.Version1, Logger: gosnmp.Logger{}}
		for {
			n, from, err := l.ReadFrom(b)
			if err != nil {
				return
			}
			q, err := g.SnmpDecodePacket(b[:n])
			if err != nil || q.Community != "ups" {
				continue
			}
			r := &gosnmp.SnmpPacket{Version: q.Version, Community: q.Community, PDUType: gosnmp.GetResponse, RequestID: q.RequestID}
			c.mu.Lock()
			for i, p := range q.Variables {
				x := c.pdu(strings.TrimPrefix(p.Name, "."))
				if q.PDUType == gosnmp.SetRequest {
					c.sets = append(c.sets, strings.TrimPrefix(p.Name, "."))
					x = p
				} else if x.Type == gosnmp.Null || q.PDUType == gosnmp.GetNextRequest {
					r.Error, r.ErrorIndex, x = gosnmp.NoSuchName, uint8(i+1), gosnmp.SnmpPDU{Name: p.Name, Type: gosnmp.Null}
				}
				r.Variables = append(r.Variables, x)
			}
			c.mu.Unlock()
			if out, err := r.MarshalMsg(); err == nil {
				l.WriteTo(out, from)
			}
		}
	}()
	return l.LocalAddr().(*net.UDPAddr).Port
}

// TestCyberPowerCard reads a played network card with the real SNMP driver.
func TestCyberPowerCard(t *testing.T) {
	if _, err := os.Stat("/lib/nut/snmp-ups"); err != nil {
		t.Skip("needs the package nut-snmp")
	}
	c := &card{v: map[string]any{
		"1.3.6.1.2.1.1.2.0": ".1.3.6.1.4.1.3808.1.1.1", "1.3.6.1.2.1.1.1.0": "UPS SNMP Card",
		cps + "1.1.1.0": "OR1500LCDRM1U", cps + "1.2.1.0": "1.0", cps + "1.2.3.0": "ABC123",
		cps + "2.1.1.0": 2, cps + "2.2.1.0": 100, cps + "2.2.4.0": uint32(180000), cps + "2.2.5.0": 1,
		cps + "3.2.1.0": 1210, cps + "3.2.4.0": 600, cps + "4.1.1.0": 2, cps + "4.2.1.0": 1200, cps + "4.2.3.0": 21, cps + "7.2.3.0": 1,
		cps + "6.2.1.0": 1, cps + "6.2.3.0": 1, cps + "6.2.4.0": 1, cps + "6.2.6.0": 1, cps + "7.2.2.0": 1, cps + "7.2.4.0": 1, cps + "7.2.5.0": 1, cps + "7.2.6.0": 1,
	}}
	dir, err := os.MkdirTemp("/tmp", "ups")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	os.Chmod(dir, 0o755)
	r := New(filepath.Join(dir, "run"))
	os.Mkdir(r.Dir, 0o755)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.Set(ctx, []proto.UPSConfig{{ID: "c1", Driver: "snmp-ups", Options: map[string]string{"port": "127.0.0.1:" + strconv.Itoa(c.serve(t)), "mibs": "auto", "snmp_version": "v1", "community": "ups", "pollfreq": "2", "pollinterval": "1", "snmp_retries": "1", "snmp_timeout": "1"}}})
	until := func(what string, f func(x proto.UPSReport) bool) proto.UPSReport {
		t.Helper()
		for range 400 {
			if x := r.Reports()[0]; f(x) {
				return x
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("%s: %+v", what, r.Reports())
		return proto.UPSReport{}
	}
	x := until("start", func(x proto.UPSReport) bool { return x.Up })
	t.Log(x.Commands)
	if !strings.HasPrefix(x.Vars["input.voltage"], "121") || !strings.Contains(x.Vars["ups.status"], "OL") || x.Vars["battery.runtime"] == "" {
		t.Errorf("%+v", x.Vars)
	}
	if !slices.Contains(x.Commands, "test.battery.start") {
		t.Errorf("no battery test: %v", x.Commands)
	}
	dctx, dc := context.WithTimeout(ctx, 15*time.Second)
	defer dc()
	if err := r.Do(dctx, proto.UPSDo{ID: "c1", Command: "test.battery.start"}); err != nil {
		t.Error(err)
	}
	c.mu.Lock()
	if !slices.Contains(c.sets, cps+"7.2.2.0") {
		t.Error("the card got no command: ", c.sets)
	}
	c.mu.Unlock()
	c.set(cps+"4.1.1.0", 3)
	c.set(cps+"3.2.1.0", 0)
	x = until("power cut", func(x proto.UPSReport) bool {
		return len(x.Changes) > 1 && proto.OnBattery(x.Changes[len(x.Changes)-1].Status, "0")
	})
	until("voltage", func(x proto.UPSReport) bool { return strings.HasPrefix(x.Vars["input.voltage"], "0") })
}
