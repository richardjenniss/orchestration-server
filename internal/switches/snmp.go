package switches

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/richardjenniss/orchestration-server/internal/netscan"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// Switches with the standard tables of Q-BRIDGE-MIB (RFC 4363). A VLAN is a row
// there, and the ports that carry it are the bits of a mask.

const (
	bridgePorts = "1.3.6.1.2.1.17.1.4.1.2" // the number of a port here, and its interface
	qBridge     = "1.3.6.1.2.1.17.7.1.4."  //
	staticName  = qBridge + "3.1.1"        // by VLAN
	staticPorts = qBridge + "3.1.2"        // all ports that carry it
	staticNever = qBridge + "3.1.3"        // ports that may not
	staticBare  = qBridge + "3.1.4"        // those of staticPorts that leave the tag out
	staticRow   = qBridge + "3.1.5"        // RowStatus
	ownVLAN     = qBridge + "5.1.1"        // the VLAN of frames without a tag, by port
	ifName      = "1.3.6.1.2.1.31.1.1.1.1" //
	ifDescr     = "1.3.6.1.2.1.2.2.1.2"    //
	ifOper      = "1.3.6.1.2.1.2.2.1.8"    //
	sysName     = "1.3.6.1.2.1.1.5.0"      //
	sysDescr    = "1.3.6.1.2.1.1.1.0"      //

	rowActive, rowGo, rowWait, rowDestroy = 1, 4, 5, 6
)

type snmpSwitch struct {
	w     *netscan.Writer
	l     Login
	masks map[int][]byte // of staticPorts
	never map[int][]byte
	bare  map[int][]byte
}

func openSNMP(ctx context.Context, l Login) (Switch, error) {
	if l.SNMP == nil {
		return nil, errors.New("the access over SNMP is missing")
	}
	w, err := netscan.NewWriter(ctx, *l.SNMP)
	if err != nil {
		return nil, err
	}
	return &snmpSwitch{w: w, l: l}, nil
}

func (s *snmpSwitch) Login() Login { return s.l }
func (s *snmpSwitch) Close()       { s.w.Close() }

func (s *snmpSwitch) column(ctx context.Context, oid string) (map[int]netscan.Entry, error) {
	l, err := s.w.Walk(ctx, oid)
	out := map[int]netscan.Entry{}
	for _, e := range l {
		if n, err := strconv.Atoi(e.Index); err == nil {
			out[n] = e
		}
	}
	return out, err
}

func bit(mask []byte, port int) bool {
	i := port - 1
	return i >= 0 && i/8 < len(mask) && mask[i/8]&(0x80>>(i%8)) != 0
}

func withBit(mask []byte, port int, on bool) []byte {
	i, out := port-1, slices.Clone(mask)
	for len(out) <= i/8 {
		out = append(out, 0)
	}
	if on {
		out[i/8] |= 0x80 >> (i % 8)
	} else {
		out[i/8] &^= 0x80 >> (i % 8)
	}
	return out
}

func (s *snmpSwitch) Read(ctx context.Context) ([]*Device, error) {
	t := map[string]map[int]netscan.Entry{}
	for _, oid := range []string{bridgePorts, staticName, staticPorts, staticNever, staticBare, ownVLAN, ifName, ifDescr, ifOper} {
		c, err := s.column(ctx, oid)
		if err != nil {
			return nil, err
		}
		t[oid] = c
	}
	d := &Device{VLANs: map[int]string{}}
	d.Name, _ = s.w.Text(ctx, sysName)
	d.Model, _ = s.w.Text(ctx, sysDescr)
	if strings.Contains(d.Model, "RouterOS") {
		return nil, errors.New("this is a MikroTik. Its VLANs can't be changed over SNMP. Use its own API")
	}
	if len(t[staticPorts]) == 0 {
		return nil, errors.New("this switch doesn't show its VLANs in the standard table (Q-BRIDGE-MIB), so they can't be changed from here. That is so for many models by Cisco, and for switches whose SNMP access is limited")
	}
	s.masks, s.never, s.bare = map[int][]byte{}, map[int][]byte{}, map[int][]byte{}
	for v, e := range t[staticPorts] {
		s.masks[v], s.never[v], s.bare[v] = e.Bytes, t[staticNever][v].Bytes, t[staticBare][v].Bytes
		d.VLANs[v] = string(t[staticName][v].Bytes)
	}
	ports := t[bridgePorts]
	if len(ports) == 0 {
		return nil, errors.New("the switch doesn't tell which of its interfaces are ports")
	}
	nums := make([]int, 0, len(ports))
	for n := range ports {
		nums = append(nums, n)
	}
	slices.Sort(nums)
	for _, n := range nums {
		i := ports[n].Int
		name := string(t[ifName][i].Bytes)
		if name == "" {
			name = string(t[ifDescr][i].Bytes)
		}
		if name == "" {
			name = fmt.Sprintf("port %d", n)
		}
		p := Port{ID: strconv.Itoa(n), Index: i, Name: strings.TrimRight(name, "\x00"), Up: t[ifOper][i].Int == 1, Enabled: true, Untagged: t[ownVLAN][n].Int}
		for v := range s.masks {
			if bit(s.masks[v], n) {
				if bit(t[staticBare][v].Bytes, n) {
					if p.Untagged == 0 {
						p.Untagged = v
					}
				} else {
					p.Tagged = append(p.Tagged, v)
				}
			}
		}
		slices.Sort(p.Tagged)
		d.Ports = append(d.Ports, p)
	}
	return []*Device{d}, nil
}

// set writes, and records it the way snmpset would do it.
func (s *snmpSwitch) set(ctx context.Context, l ...netscan.Set) error {
	err := s.w.Set(ctx, l...)
	trace.Note(ctx, s.w.Line(l...), "", err)
	return err
}

func at(oid string, n int) string { return oid + "." + strconv.Itoa(n) }

func (s *snmpSwitch) Change(ctx context.Context, c Change) (done Done, err error) {
	l, err := s.Read(trace.Off(ctx))
	if err != nil {
		return done, err
	}
	d, row := l[0], func(v int) netscan.Set { return netscan.Set{OID: at(staticRow, c.VLAN), Int: v} }
	_, known := d.VLANs[c.VLAN]
	if !c.On {
		if !known {
			return done, nil
		}
		mask := s.masks[c.VLAN]
		for _, id := range c.Ports {
			p := d.Port(id)
			if n, _ := strconv.Atoi(id); p != nil && p.Untagged != c.VLAN && bit(mask, n) && !bit(s.bare[c.VLAN], n) {
				mask = withBit(mask, n, false)
				done.Ports = append(done.Ports, id)
			}
		}
		if len(done.Ports) > 0 {
			if err := s.set(ctx, netscan.Set{OID: at(staticPorts, c.VLAN), Bytes: mask}); err != nil {
				return Done{}, err
			}
		}
		// Only without any port left: somebody may use the new VLAN already.
		if c.Undo != nil && c.Undo.Created && !slices.ContainsFunc(mask, func(b byte) bool { return b != 0 }) {
			err = s.set(ctx, row(rowDestroy))
			done.Created = err == nil
		}
		return done, err
	}
	var add []int
	for _, id := range c.Ports {
		p := d.Port(id)
		if p == nil {
			return done, fmt.Errorf("%s has no port %s any more", d.Name, id)
		}
		if err := d.Refuses(p, c.VLAN); err != nil {
			return done, err
		}
		n, _ := strconv.Atoi(id)
		if bit(s.never[c.VLAN], n) {
			return done, fmt.Errorf("%s of %s is set to never carry VLAN %d (forbidden). Change that on the switch", p.Name, d.Name, c.VLAN)
		}
		if bit(s.bare[c.VLAN], n) && bit(s.masks[c.VLAN], n) {
			return done, fmt.Errorf("%s of %s carries VLAN %d without a tag, which is not changed here", p.Name, d.Name, c.VLAN)
		}
		if !d.Carries(p, c.VLAN) {
			add = append(add, n)
			done.Ports = append(done.Ports, id)
		}
	}
	size := 0
	for _, m := range s.masks {
		size = max(size, len(m))
	}
	mask := s.masks[c.VLAN]
	if !known {
		name := netscan.Set{OID: at(staticName, c.VLAN), Bytes: []byte(named(c)), Text: true}
		// Switches differ in what they want to get together with a new row.
		if err = s.set(ctx, row(rowGo)); errors.Is(err, netscan.ErrRefused) {
			if err = s.set(ctx, name, row(rowGo)); errors.Is(err, netscan.ErrRefused) {
				if err = s.set(ctx, row(rowWait)); err == nil {
					if err = s.set(ctx, name); err == nil {
						err = s.set(ctx, row(rowActive))
					}
				}
			}
		}
		if err != nil {
			s.set(ctx, row(rowDestroy)) // what may be there half
			return Done{}, fmt.Errorf("VLAN %d can't be created: %w", c.VLAN, err)
		}
		done.Created = true
		s.set(ctx, name) // some allow no name
		mask = make([]byte, size)
		if now, err := s.column(ctx, staticPorts); err == nil && len(now[c.VLAN].Bytes) > 0 {
			mask = now[c.VLAN].Bytes
		}
		// A new row may leave out the tag for ports, as the standard doesn't say.
		if bare, err := s.column(ctx, staticBare); err == nil {
			b := bare[c.VLAN].Bytes
			clear := b
			for _, n := range add {
				if bit(b, n) {
					clear = withBit(clear, n, false)
				}
			}
			if string(clear) != string(b) {
				if err := s.set(ctx, netscan.Set{OID: at(staticBare, c.VLAN), Bytes: clear}); err != nil {
					done.Ports = nil
					return done, err
				}
			}
		}
	}
	for _, n := range add {
		mask = withBit(mask, n, true)
	}
	if len(add) > 0 {
		if err := s.set(ctx, netscan.Set{OID: at(staticPorts, c.VLAN), Bytes: mask}); err != nil {
			done.Ports = nil
			return done, err
		}
	}
	return done, nil
}

// CanWrite writes what is there already: the ports of a VLAN.
func (s *snmpSwitch) CanWrite(ctx context.Context) (string, error) {
	if _, err := s.Read(ctx); err != nil {
		return "", err
	}
	v := 0
	for x := range s.masks {
		if v <= 1 || x > 1 && x < v { // the first VLAN is special on many switches
			v = x
		}
	}
	err := s.set(ctx, netscan.Set{OID: at(staticPorts, v), Bytes: s.masks[v]})
	if err != nil && v == 1 && errors.Is(err, netscan.ErrRefused) {
		return "", fmt.Errorf("%w. It has only VLAN 1, which some switches protect. Add another VLAN on the switch and test again", err)
	}
	return "", err
}
