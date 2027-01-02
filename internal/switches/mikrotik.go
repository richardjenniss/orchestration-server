package switches

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// MikroTik's RouterOS. Its bridge keeps VLANs apart when vlan-filtering is on,
// and a table says which ports carry which VLAN. A change is saved at once.

type mikroTik struct {
	c     *rosConn
	l     Login
	ports map[string]rosRow // of bridges, by interface
	table []rosRow
}

// Our entries carry this, so that only those are removed again.
const rosComment = "Orchestration Server"

const untaggedOnly = "admit-only-untagged-and-priority-tagged"

func openMikroTik(ctx context.Context, l Login) (Switch, error) {
	m := &mikroTik{l: l}
	c, err := dialROS(ctx, &l, &m.l.Cert)
	if err != nil {
		return nil, err
	}
	m.c = c
	return m, nil
}

func (m *mikroTik) Login() Login { return m.l }
func (m *mikroTik) Close()       { m.c.c.Close() }

func words(s string) []string {
	return slices.DeleteFunc(strings.Split(s, ","), func(x string) bool { return strings.TrimSpace(x) == "" })
}

// vlanIDs reads "20" and "30,40-42".
func vlanIDs(s string) []int {
	var out []int
	for _, x := range words(s) {
		a, b, ok := strings.Cut(x, "-")
		from, _ := strconv.Atoi(a)
		to := from
		if ok {
			to, _ = strconv.Atoi(b)
		}
		for v := from; v > 0 && v <= min(to, 4095); v++ {
			out = append(out, v)
		}
	}
	return out
}

func count(s string) uint64 { n, _ := strconv.ParseUint(s, 10, 64); return n }

// optional is for menus that not every model or version has.
func (m *mikroTik) optional(ctx context.Context, words ...string) ([]rosRow, error) {
	r, err := m.c.call(ctx, words...)
	var e *rosError
	if errors.As(err, &e) {
		return nil, nil
	}
	return r, err
}

func (m *mikroTik) Read(ctx context.Context) ([]*Device, error) {
	d := &Device{VLANs: map[int]string{1: ""}, MaxVLAN: 4094}
	var faces, bridges, ports, hosts, res, id, chip, board []rosRow
	for _, x := range []struct {
		to       *[]rosRow
		optional bool
		words    []string
	}{
		{&res, false, []string{"/system/resource/print"}},
		{&id, false, []string{"/system/identity/print"}},
		{&board, true, []string{"/system/routerboard/print"}},
		{&faces, false, []string{"/interface/print"}},
		{&bridges, false, []string{"/interface/bridge/print"}},
		{&ports, false, []string{"/interface/bridge/port/print"}},
		{&m.table, false, []string{"/interface/bridge/vlan/print"}},
		{&hosts, false, []string{"/interface/bridge/host/print"}},
		{&chip, true, []string{"/interface/ethernet/switch/port/print"}},
	} {
		r, err := m.c.call(ctx, x.words...)
		if e := (*rosError)(nil); x.optional && errors.As(err, &e) {
			err = nil
		}
		if err != nil {
			return nil, err
		}
		*x.to = r
	}
	if len(id) > 0 {
		d.Name = id[0]["name"]
	}
	if len(res) > 0 {
		d.Model, d.Version = "MikroTik "+res[0]["board-name"], res[0]["version"]
	}
	if len(board) > 0 && board[0]["model"] != "" {
		d.Model = "MikroTik " + board[0]["model"]
	}
	filters, bridge := map[string]bool{}, map[string]rosRow{}
	for _, b := range bridges {
		if b["disabled"] != "true" {
			bridge[b["name"]], filters[b["name"]] = b, b["vlan-filtering"] == "true"
		}
	}
	m.ports = map[string]rosRow{}
	for _, p := range ports {
		if p["disabled"] != "true" {
			m.ports[p["interface"]] = p
		}
	}
	// A menu from before the bridge could do it. Both at once get in each other's way.
	old := map[string]bool{}
	for _, c := range chip {
		if v := c["vlan-mode"]; v != "" && v != "disabled" && v != "fallback" {
			old[c["name"]] = true
		}
	}
	rates, err := m.rates(ctx, faces)
	if err != nil {
		return nil, err
	}
	for _, v := range m.table {
		if v["disabled"] != "true" && filters[v["bridge"]] {
			for _, n := range vlanIDs(v["vlan-ids"]) {
				if d.VLANs[n] == "" && v["comment"] != "added by pvid" && v["comment"] != rosComment {
					d.VLANs[n] = v["comment"]
				} else if _, ok := d.VLANs[n]; !ok {
					d.VLANs[n] = ""
				}
			}
		}
	}
	used := 0
	for _, f := range faces {
		name, b := f["name"], m.ports[f["name"]]
		if f["mac-address"] != "" && f["mac-address"] != "00:00:00:00:00:00" {
			if x := strings.ToLower(f["mac-address"]); !slices.Contains(d.Own, x) {
				d.Own = append(d.Own, x)
			}
		}
		if f["type"] != "ether" && b == nil && bridge[name] == nil {
			continue
		}
		p := Port{ID: name, Name: name, Alias: f["comment"], Up: f["running"] == "true", Enabled: f["disabled"] != "true", SpeedMb: rates[name],
			RxBytes: count(f["rx-byte"]), TxBytes: count(f["tx-byte"]), Errors: count(f["rx-error"]) + count(f["tx-error"]), Drops: count(f["rx-drop"]) + count(f["tx-drop"])}
		in := ""
		switch {
		case bridge[name] != nil: // the router itself, behind this bridge
			in, d.Router = name, name
			p.Untagged, _ = strconv.Atoi(bridge[name]["pvid"])
			if p.Untagged == 0 {
				p.Untagged = 1
			}
		case b != nil:
			in = b["bridge"]
			p.Untagged, _ = strconv.Atoi(b["pvid"])
			if b["frame-types"] == untaggedOnly {
				p.Blocked = "it only lets frames without a tag in (frame-types)"
			}
			used++
		default:
			p.Fixed = fmt.Sprintf("%s of %s is not part of a bridge, so it has no VLANs that could be set here", name, d.Name)
		}
		if in != "" && !filters[in] {
			// Such a bridge passes frames on with the tag they have.
			p.Open, p.Blocked = true, ""
		}
		if old[name] {
			p.Open, p.Fixed = false, fmt.Sprintf("%s of %s has its VLANs in the menu of the switch chip (Interfaces > Ethernet > Switch). Set them there", name, d.Name)
		}
		for _, v := range m.table {
			if v["disabled"] == "true" || v["bridge"] != in || in == "" || !filters[in] {
				continue
			}
			if slices.Contains(words(v["tagged"]), name) || slices.Contains(words(v["current-tagged"]), name) {
				p.Tagged = append(p.Tagged, vlanIDs(v["vlan-ids"])...)
			}
		}
		slices.Sort(p.Tagged)
		p.Tagged = slices.Compact(p.Tagged)
		for _, h := range hosts {
			x := strings.ToLower(h["mac-address"])
			if h["local"] != "true" && h["on-interface"] == name && !slices.Contains(p.MACs, x) {
				p.MACs = append(p.MACs, x)
			}
		}
		d.Ports = append(d.Ports, p)
	}
	if used == 0 {
		return nil, fmt.Errorf("%s has no bridge with ports, so it doesn't work as a switch", d.Name)
	}
	return []*Device{d}, nil
}

// rates are the speeds of the links. Only monitor tells them.
func (m *mikroTik) rates(ctx context.Context, faces []rosRow) (map[string]int, error) {
	var l []string
	for _, f := range faces {
		if f["type"] == "ether" && f["running"] == "true" {
			l = append(l, f["name"])
		}
	}
	out := map[string]int{}
	if len(l) == 0 {
		return out, nil
	}
	r, err := m.optional(ctx, "/interface/ethernet/monitor", "=numbers="+strings.Join(l, ","), "=once=")
	for _, x := range r {
		s := strings.ToLower(x["rate"]) // 1Gbps, 100Mbps, 2.5Gbps, and 2.5G-baseT in newer versions
		if i := strings.IndexFunc(s, func(r rune) bool { return (r < '0' || r > '9') && r != '.' }); i > 0 {
			n, _ := strconv.ParseFloat(s[:i], 64)
			if s[i] == 'g' {
				n *= 1000
			}
			out[x["name"]] = int(n)
		}
	}
	return out, err
}

// entry is what the table says about a VLAN on a bridge, without what the router
// added by itself.
func (m *mikroTik) entry(bridge string, vlan int) rosRow {
	for _, v := range m.table {
		if v["bridge"] == bridge && v["dynamic"] != "true" && v["disabled"] != "true" && slices.Contains(vlanIDs(v["vlan-ids"]), vlan) {
			return v
		}
	}
	return nil
}

func (m *mikroTik) bridgeOf(id string) string {
	if p := m.ports[id]; p != nil {
		return p["bridge"]
	}
	return id
}

func (m *mikroTik) Change(ctx context.Context, c Change) (done Done, err error) {
	l, err := m.Read(trace.Off(ctx))
	if err != nil {
		return done, err
	}
	d, by := l[0], map[string][]string{} // the ports by their bridge
	done.Was = map[string]string{}
	vlan := strconv.Itoa(c.VLAN)
	if c.On {
		for _, id := range c.Ports {
			p := d.Port(id)
			if p == nil {
				return done, fmt.Errorf("%s has no port %s any more", d.Name, id)
			}
			if err := d.Refuses(p, c.VLAN); err != nil {
				return done, err
			}
			if e := m.entry(m.bridgeOf(id), c.VLAN); e != nil && !d.Carries(p, c.VLAN) && !slices.Contains(p.Tagged, c.VLAN) {
				if slices.Contains(words(e["untagged"]), id) {
					return done, fmt.Errorf("%s of %s carries VLAN %d without a tag, which is not changed here", id, d.Name, c.VLAN)
				}
				if len(vlanIDs(e["vlan-ids"])) > 1 {
					return done, fmt.Errorf("VLAN %d shares an entry with others on %s (vlan-ids=%s), so the port would get all of them. Give it an entry of its own under Bridge > VLANs", c.VLAN, d.Name, e["vlan-ids"])
				}
			}
		}
		for _, id := range c.Ports {
			p := d.Port(id)
			if p.Blocked != "" {
				if _, err := m.c.do(ctx, "/interface/bridge/port/set", "=.id="+m.ports[id][".id"], "=frame-types=admit-all"); err != nil {
					return done, err
				}
				done.Was[id] = untaggedOnly
			}
			if !p.Open && !slices.Contains(p.Tagged, c.VLAN) {
				by[m.bridgeOf(id)] = append(by[m.bridgeOf(id)], id)
			}
		}
		for b, add := range by {
			if e := m.entry(b, c.VLAN); e != nil {
				_, err = m.c.do(ctx, "/interface/bridge/vlan/set", "=.id="+e[".id"], "=tagged="+strings.Join(append(words(e["tagged"]), add...), ","))
			} else {
				_, err = m.c.do(ctx, "/interface/bridge/vlan/add", "=bridge="+b, "=vlan-ids="+vlan, "=tagged="+strings.Join(add, ","), "=comment="+rosComment)
				done.Created = done.Created || err == nil
			}
			if err != nil {
				return done, err
			}
			done.Ports = append(done.Ports, add...)
		}
		return done, nil
	}
	for _, id := range c.Ports {
		by[m.bridgeOf(id)] = append(by[m.bridgeOf(id)], id)
	}
	for b, gone := range by {
		e := m.entry(b, c.VLAN)
		if e == nil || len(vlanIDs(e["vlan-ids"])) > 1 {
			continue
		}
		left := slices.DeleteFunc(words(e["tagged"]), func(p string) bool { return slices.Contains(gone, p) })
		if len(left) == len(words(e["tagged"])) {
			continue
		}
		if len(left) == 0 && len(words(e["untagged"])) == 0 && e["comment"] == rosComment {
			_, err = m.c.do(ctx, "/interface/bridge/vlan/remove", "=.id="+e[".id"])
			done.Created = true
		} else {
			_, err = m.c.do(ctx, "/interface/bridge/vlan/set", "=.id="+e[".id"], "=tagged="+strings.Join(left, ","))
		}
		if err != nil {
			return done, err
		}
		done.Ports = append(done.Ports, gone...)
	}
	if c.Undo != nil {
		for id, was := range c.Undo.Was {
			if p := m.ports[id]; p != nil {
				if _, err := m.c.do(ctx, "/interface/bridge/port/set", "=.id="+p[".id"], "=frame-types="+was); err != nil {
					return done, err
				}
				done.Was[id] = was
			}
		}
	}
	return done, nil
}

func (m *mikroTik) CanWrite(ctx context.Context) (string, error) {
	const unsure = "The router doesn't tell what this user may do, so the first change will show it."
	u, err := m.optional(ctx, "/user/print", "?name="+m.l.User)
	if err != nil {
		return "", err
	}
	if len(u) == 0 {
		return unsure, nil
	}
	g, err := m.optional(ctx, "/user/group/print", "?name="+u[0]["group"])
	if err != nil {
		return "", err
	}
	if len(g) == 0 {
		return unsure, nil
	}
	if !slices.Contains(words(g[0]["policy"]), "write") {
		return "", fmt.Errorf("the user %s may only read. Its group %s needs the right \"write\"", m.l.User, u[0]["group"])
	}
	return "", nil
}
