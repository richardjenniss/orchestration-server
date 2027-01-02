package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/vlan"
)

// VLANs of the network adapters of VMs and containers. The client does the work,
// see internal/vlan.

// VLANName is a VLAN that can be picked from a list.
type VLANName struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// checkVLAN checks the VLAN of an adapter, and whether the switch follows it.
func checkVLAN(id int, sw *string) error {
	if id == 0 {
		*sw = ""
	}
	if *sw != "" && *sw != proto.SwitchPort && *sw != proto.SwitchRouter {
		return errors.New("unknown choice for the switch")
	}
	return vlan.Check(id)
}

func (s *State) checkVLANs() error {
	seen := map[int]bool{}
	for _, v := range s.VLANs {
		if v.ID == 0 || vlan.Check(v.ID) != nil || seen[v.ID] || v.Name == "" {
			return errors.New("its list of VLANs is damaged")
		}
		seen[v.ID] = true
	}
	return nil
}

func (s *Server) vlanRoutes(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/vlans/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.PathValue("id"))
		var in struct {
			Name string `json:"name"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		if s.save(w, func(st *State) error {
			if id == 0 {
				return errors.New("a VLAN is a number from 2 to 4094")
			}
			if err := vlan.Check(id); err != nil {
				return err
			}
			n := strings.Join(strings.Fields(in.Name), " ")
			if n == "" || len(n) > 40 || unsafeText.MatchString(n) {
				return errors.New("give the VLAN a name of up to 40 letters, digits and spaces")
			}
			for _, v := range st.VLANs {
				if v.ID != id && strings.EqualFold(v.Name, n) {
					return errors.New("another VLAN already has that name")
				}
			}
			st.VLANs = append(slices.DeleteFunc(st.VLANs, func(v VLANName) bool { return v.ID == id }), VLANName{id, n})
			slices.SortFunc(st.VLANs, func(a, b VLANName) int { return a.ID - b.ID })
			return nil
		}) {
			s.events.add(r.Context(), 0, "Name of VLAN "+strconv.Itoa(id)+" saved", nil)
			writeJSON(w, map[string]bool{"ok": true})
		}
	})
	// Adapters in that VLAN stay in it.
	mux.HandleFunc("DELETE /api/vlans/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.PathValue("id"))
		if s.save(w, func(st *State) error {
			st.VLANs = slices.DeleteFunc(st.VLANs, func(v VLANName) bool { return v.ID == id })
			return nil
		}) {
			s.events.add(r.Context(), 0, "Name of VLAN "+strconv.Itoa(id)+" deleted", nil)
			writeJSON(w, map[string]bool{"ok": true})
		}
	})
}

// netOf is everything on a client that has network adapters, by what CmdVMNet
// and CmdCTNet call it.
type netOwner struct {
	cmd, id, what string
	vlans         map[string]int
}

func (c *Client) netOwners() []netOwner {
	var l []netOwner
	for _, r := range c.VMs {
		o := netOwner{proto.CmdVMNet, r.ID, c.vmTask("Change the VLAN of the VM", r.ID), map[string]int{}}
		for _, n := range r.Config.NICs {
			o.vlans[n.MAC] = n.VLAN
		}
		l = append(l, o)
	}
	for _, x := range c.Containers {
		o := netOwner{proto.CmdCTNet, x.ID, "Change the VLAN of the container " + x.Name, map[string]int{}}
		for _, n := range x.Config.NICs {
			o.vlans[n.MAC] = n.VLAN
		}
		l = append(l, o)
	}
	return l
}

// changeVLANs moves VMs and containers that run into the VLANs of their new
// settings. before is the state without them.
func (s *Server) changeVLANs(ctx context.Context, before *State) {
	go s.followSwitches(values(s.ctx, ctx))
	for _, c := range s.store.Get().machines() {
		o, a := before.client(c.ID), s.hub.get(c.ID)
		if o == nil || a == nil || a.version != Version {
			continue
		}
		old := map[string]map[string]int{}
		for _, x := range o.netOwners() {
			old[x.cmd+x.id] = x.vlans
		}
		for _, x := range c.netOwners() {
			for mac, id := range x.vlans {
				if was, ok := old[x.cmd+x.id][mac]; !ok || was == id {
					delete(x.vlans, mac)
				}
			}
			if len(x.vlans) > 0 && (x.cmd == proto.CmdVMNet && a.runs(x.id) != nil || x.cmd == proto.CmdCTNet && a.ctRuns(x.id)) {
				go s.command(ctx, c.ID, x.what, x.cmd, proto.NetChange{ID: x.id, VLANs: x.vlans}, time.Minute)
			}
		}
	}
}

// repeatVLANs is for a client that was away while settings may have changed. It
// does nothing for adapters that are in their VLAN already.
func (s *Server) repeatVLANs(id int, a *agentConn) {
	c := s.store.Get().client(id)
	if c == nil || a.version != Version {
		return
	}
	for _, x := range c.netOwners() {
		ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
		a.call(ctx, x.cmd, proto.NetChange{ID: x.id, VLANs: x.vlans}) // fails when it doesn't run
		cancel()
	}
}
