package glpi

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/netscan"
)

// FindDevice looks for a network device in every entity: by its serial number,
// or by its name when one side has no serial number.
func (c *Client) FindDevice(ctx context.Context, d *netscan.Device) (m *Match, err error) {
	err = c.everywhere(ctx, func() error {
		for _, x := range []struct{ field, name, value string }{{"serial", "serial number", d.Serial}, {"name", "name", d.Name}} {
			if x.value == "" {
				continue
			}
			l, err := c.findAll(ctx, "NetworkEquipment", x.field, x.value)
			if err != nil {
				return err
			}
			for _, r := range l {
				if r.Int("is_deleted") != 0 || r.Int("is_template") != 0 || x.field == "name" && d.Serial != "" && r.Str("serial") != "" {
					continue
				}
				m = &Match{ID: r.Int("id"), Name: r.Str("name"), By: x.name, URL: c.link("networkequipment", r.Int("id"))}
				return nil
			}
		}
		return nil
	})
	return m, err
}

var portTypes = map[string]string{netscan.Ethernet: "NetworkPortEthernet", netscan.FibreChannel: "NetworkPortFiberchannel",
	netscan.WiFi: "NetworkPortWifi", netscan.Aggregate: "NetworkPortAggregate",
	netscan.Virtual: "NetworkPortAlias", netscan.Loopback: "NetworkPortLocal"}

func bit(b bool) int {
	if b {
		return 1
	}
	return 0
}

func portFields(p *netscan.Port) F {
	state := func(n int) string {
		if n == 0 {
			return ""
		}
		return strconv.Itoa(n)
	}
	f := F{"name": p.Name, "logical_number": p.Index, "mac": p.MAC, "ifdescr": p.Descr, "ifalias": p.Alias, "ifmtu": p.MTU,
		"ifspeed": p.Mbit * 1_000_000, "ifinternalstatus": state(p.Admin), "ifstatus": state(p.Oper), "trunk": bit(p.Trunk), "portduplex": ""}
	if p.Duplex == 2 || p.Duplex == 3 {
		f["portduplex"] = state(p.Duplex)
	}
	if p.Role == netscan.Ethernet || p.Role == netscan.FibreChannel {
		f["speed"] = p.Mbit
	}
	if p.Role == netscan.Ethernet {
		f["type"] = p.Media
		if p.Socket == "RJ45" {
			f["type"] = "T"
		}
	}
	return f
}

var socketLineRE = regexp.MustCompile(`(?m)^Socket type:.*$`)

// socketComment puts the socket's type into a comment and keeps the other
// lines that are there. It is not set as the socket model, because GLPI's form
// for cables hides sockets that have a model until the same model is chosen there.
func socketComment(p *netscan.Port, old string) string {
	line := "Socket type: " + p.Socket
	if p.Source != "" {
		line += " (" + p.Source + ")"
	}
	old = strings.ReplaceAll(old, "\r", "")
	if at := socketLineRE.FindStringIndex(old); at != nil {
		return old[:at[0]] + line + old[at[1]:]
	}
	return strings.TrimSpace(strings.TrimSpace(old) + "\n" + line)
}

const socketType = `Glpi\Socket`

// SendDevice adds a network device with its ports, VLANs and sockets, or
// brings the entry with the id old in line with it.
func (c *Client) SendDevice(ctx context.Context, d *netscan.Device, kind string, old int, rep *Report) (string, error) {
	s := &sender{Client: c, Report: rep, ctx: ctx}
	s.step(1, "Adding the device")
	var was Row
	if old != 0 {
		if err := c.call(ctx, "GET", fmt.Sprintf("NetworkEquipment/%d", old), nil, &was, nil); err != nil {
			return "", err
		}
		if e := was.Int("entities_id"); e != c.entity {
			own := c.entity
			c.entity = e
			c.cache = map[string]int{}
			defer func() { c.entity, c.cache = own, map[string]int{}; c.activate(context.WithoutCancel(ctx), own) }()
			if err := c.activate(ctx, e); err != nil {
				return "", err
			}
		}
	}
	f := F{"name": d.Name, "serial": d.Serial, "sysdescr": d.Descr, "contact": d.Contact, "manufacturers_id": s.maker(d.Manufacturer),
		"networkequipmentmodels_id": s.drop("NetworkEquipmentModel", d.Model, nil)}
	// A location that GLPI knows is used, but none is made from free text in the device.
	place := 0
	if d.Location != "" && s.err == nil {
		l, err := s.findAll(ctx, "Location", "name", d.Location)
		if s.try("Location", err) && len(l) > 0 {
			place = l[0].Int("id")
			f["locations_id"] = place
		}
	}
	id := old
	if old == 0 {
		notes := []string{fmt.Sprintf("Read over SNMP from %s on %s", d.Address, time.Now().Format(time.DateOnly))}
		if d.Software != "" {
			notes = append(notes, "Software: "+d.Software)
		}
		if d.Location != "" && place == 0 {
			notes = append(notes, "Location set on the device: "+d.Location)
		}
		if len(d.Units) > 1 {
			for i, u := range d.Units {
				notes = append(notes, fmt.Sprintf("Stack unit %d: %s, serial %s", i+1, u.Model, u.Serial))
			}
		}
		f["entities_id"], f["comment"] = c.entity, strings.Join(notes, "\n")
		f["networkequipmenttypes_id"] = s.drop("NetworkEquipmentType", kind, nil)
		if s.err != nil {
			return "", s.err
		}
		var err error
		if id, err = c.add(ctx, "NetworkEquipment", f); err != nil {
			return "", err
		}
	} else {
		for k, v := range f {
			if v == "" || v == 0 {
				delete(f, k)
			}
		}
		if s.err != nil {
			return "", s.err
		}
		if err := c.update(ctx, "NetworkEquipment", old, f); err != nil {
			return "", err
		}
	}
	s.network(d, id, cmp.Or(place, was.Int("locations_id")), old != 0)
	return c.link("networkequipment", id), s.err
}

func (s *sender) network(d *netscan.Device, id, place int, update bool) {
	had, plugged := map[string]Row{}, map[int]Row{} // by port name, and sockets by port id
	if update {
		l, err := s.children(s.ctx, "NetworkEquipment", id, "NetworkPort")
		if !s.try("Ports in GLPI", err) {
			return // without this list everything would be added twice
		}
		for _, r := range l {
			had[r.Str("name")] = r
		}
		if l, err = s.list(s.ctx, socketType, F{"items_id": id}); !s.try("Sockets in GLPI", err) {
			return
		}
		for _, r := range l {
			if r.Int("items_id") == id && r.Str("itemtype") == "NetworkEquipment" {
				plugged[r.Int("networkports_id")] = r
			}
		}
	}
	ids, fresh := s.devicePorts(d, id, had, plugged)
	s.deviceAddresses(d, ids, fresh)
	s.deviceVLANs(d, ids, fresh)
	s.deviceSockets(d, id, place, ids, plugged)
	if s.err != nil {
		return
	}
	for _, p := range d.Ports {
		delete(had, p.Name)
	}
	if len(had) > 0 {
		s.Problems = append(s.Problems, "In GLPI but no longer on the device, left alone: "+strings.Join(slices.Sorted(maps.Keys(had)), ", "))
	}
}

// devicePorts returns the GLPI id of each port, and which ports are new there.
func (s *sender) devicePorts(d *netscan.Device, id int, had map[string]Row, plugged map[int]Row) (ids map[int]int, fresh map[int]bool) {
	ids, fresh = map[int]int{}, map[int]bool{}
	// Aggregates come last, because they refer to their member ports.
	ports := slices.Clone(d.Ports)
	slices.SortStableFunc(ports, func(a, b *netscan.Port) int {
		return bit(a.Role == netscan.Aggregate) - bit(b.Role == netscan.Aggregate)
	})
	for i, p := range ports {
		if s.err != nil {
			return
		}
		s.step(5+55*float64(i)/float64(len(ports)), "Adding the ports, %d of %d", i+1, len(ports))
		f := portFields(p)
		f["_create_children"] = 1 // GLPI passes speed, type and members on to the port's subtype
		if p.Role == netscan.Aggregate {
			members := []int{}
			for _, m := range d.Ports {
				if m.LAG == p.Index && m.Index != p.Index && ids[m.Index] != 0 {
					members = append(members, ids[m.Index])
				}
			}
			f["networkports_id_list"] = members
		}
		if r, ok := had[p.Name]; ok {
			n := r.Int("id")
			if x, ok := plugged[n]; ok { // GLPI unplugs the port's socket unless it is named here
				f["sockets_id"] = x.Int("id")
			}
			s.try("Port "+p.Name, s.update(s.ctx, "NetworkPort", n, f))
			ids[p.Index] = n
			continue
		}
		if len(p.IPs) > 0 {
			f["NetworkName_name"], f["NetworkName__ipaddresses"] = "", addresses(p.IPs)
		}
		n, err := s.add(s.ctx, "NetworkPort", with(f, F{"items_id": id, "itemtype": "NetworkEquipment", "entities_id": s.entity,
			"instantiation_type": portTypes[p.Role]}))
		if s.try("Port "+p.Name, err) {
			ids[p.Index], fresh[p.Index] = n, true
		}
	}
	return
}

// deviceAddresses adds new addresses to ports that were already in GLPI.
func (s *sender) deviceAddresses(d *netscan.Device, ids map[int]int, fresh map[int]bool) {
	for _, p := range d.Ports {
		if s.err != nil {
			return
		}
		if fresh[p.Index] || ids[p.Index] == 0 || len(p.IPs) == 0 {
			continue
		}
		label := "Addresses of " + p.Name
		names, err := s.children(s.ctx, "NetworkPort", ids[p.Index], "NetworkName")
		if !s.try(label, err) {
			continue
		}
		known := map[string]bool{}
		for _, n := range names {
			l, e := s.children(s.ctx, "NetworkName", n.Int("id"), "IPAddress")
			if e != nil {
				err = e
			}
			for _, r := range l {
				known[r.Str("name")] = true
			}
		}
		if !s.try(label, err) {
			continue
		}
		missing := slices.DeleteFunc(slices.Clone(p.IPs), func(ip string) bool { return known[ip] })
		switch {
		case len(missing) == 0:
		case len(names) > 0:
			s.try(label, s.update(s.ctx, "NetworkName", names[0].Int("id"), F{"entities_id": s.entity, "_ipaddresses": addresses(missing)}))
		default:
			_, err := s.add(s.ctx, "NetworkName", F{"itemtype": "NetworkPort", "name": "", "items_id": ids[p.Index],
				"entities_id": s.entity, "_ipaddresses": addresses(missing)})
			s.try(label, err)
		}
	}
}

func (s *sender) deviceVLANs(d *netscan.Device, ids map[int]int, fresh map[int]bool) {
	if len(d.VLANs) == 0 || s.err != nil {
		return
	}
	s.step(62, "Adding the VLANs")
	l, err := s.list(s.ctx, "Vlan", nil)
	if !s.try("VLANs in GLPI", err) {
		return
	}
	known := map[int][]Row{}
	for _, r := range l {
		known[r.Int("tag")] = append(known[r.Int("tag")], r)
	}
	vlan := map[int]int{}
	for _, v := range slices.Sorted(maps.Keys(d.VLANs)) {
		if s.err != nil {
			return
		}
		name := d.VLANs[v]
		if have := known[v]; len(have) > 0 {
			i := max(0, slices.IndexFunc(have, func(r Row) bool { return same(r.Str("name"), name) }))
			vlan[v] = have[i].Int("id")
			continue
		}
		n, err := s.add(s.ctx, "Vlan", F{"name": cmp.Or(name, fmt.Sprintf("VLAN %d", v)), "tag": v, "entities_id": s.entity})
		s.try(fmt.Sprintf("VLAN %d", v), err)
		vlan[v] = n
	}
	var links []F
	for i, p := range d.Ports {
		if s.err != nil {
			return
		}
		if ids[p.Index] == 0 {
			continue
		}
		want := map[int]int{} // VLAN in GLPI -> tagged
		for v, tagged := range p.VLANs {
			if vlan[v] != 0 {
				want[vlan[v]] = bit(tagged)
			}
		}
		if !fresh[p.Index] {
			s.step(65+10*float64(i)/float64(len(d.Ports)), "Comparing the VLANs of the ports")
			l, err := s.children(s.ctx, "NetworkPort", ids[p.Index], "NetworkPort_Vlan")
			if !s.try("VLANs of "+p.Name, err) {
				continue
			}
			for _, r := range l {
				v := r.Int("vlans_id")
				t, wanted := want[v]
				switch {
				case wanted && t == r.Int("tagged"):
					delete(want, v) // already right
				case d.VLANsComplete:
					s.try("VLANs of "+p.Name, s.remove(s.ctx, "NetworkPort_Vlan", r.Int("id")))
				default:
					delete(want, v)
				}
			}
		}
		for _, v := range slices.Sorted(maps.Keys(want)) {
			links = append(links, F{"networkports_id": ids[p.Index], "vlans_id": v, "tagged": want[v]})
		}
	}
	if s.err != nil {
		return
	}
	_, problems, err := s.addMany(s.ctx, "NetworkPort_Vlan", links, func(n int) {
		s.step(75+10*float64(n)/float64(len(links)), "Adding the VLANs to the ports")
	})
	for _, p := range problems {
		s.Problems = appendNew(s.Problems, "VLAN on a port: "+p)
	}
	s.err = err
}

func (s *sender) deviceSockets(d *netscan.Device, id, place int, ids map[int]int, plugged map[int]Row) {
	if s.err != nil {
		return
	}
	s.step(86, "Adding the sockets")
	var rows []F
	for _, p := range d.Ports {
		n := ids[p.Index]
		if p.Socket == "" || n == 0 || s.err != nil {
			continue
		}
		if r, ok := plugged[n]; ok {
			note := socketComment(p, r.Str("comment"))
			if r.Int("socketmodels_id") != 0 || !same(r.Str("comment"), note) {
				s.try("Socket "+p.Name, s.update(s.ctx, socketType, r.Int("id"), F{"socketmodels_id": 0, "comment": note}))
			}
			continue
		}
		rows = append(rows, F{"name": p.Name, "position": p.Index, "wiring_side": sideFront, "itemtype": "NetworkEquipment", "items_id": id,
			"networkports_id": n, "locations_id": place, "comment": socketComment(p, "")})
	}
	if s.err != nil {
		return
	}
	_, problems, err := s.addMany(s.ctx, socketType, rows, func(n int) {
		s.step(86+14*float64(n)/float64(len(rows)), "Adding the sockets")
	})
	for _, p := range problems {
		s.Problems = appendNew(s.Problems, "Socket: "+p)
	}
	s.err = err
}
