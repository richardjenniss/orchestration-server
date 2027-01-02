package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// The address of a client: what DHCP gave it, or a static one.
//
// A machine always starts with DHCP, because iPXE and its firmware do. So DHCP keeps
// the static address for it, and Linux then uses it without asking. A change
// while the client runs is saved only when the client is back at the new address.

func (c *Client) hasStatic(address string) bool {
	a, _, _ := strings.Cut(staticAddress(c), "/")
	return address != "" && a == address
}

func staticAddress(c *Client) string {
	if c.Static == nil {
		return ""
	}
	return c.Static.Address
}

// staticArgs are for the kernel's command line.
func (c *Client) staticArgs() []string {
	if c.Static == nil {
		return nil
	}
	l := []string{"orch.ip=" + c.Static.Address}
	if c.Static.Gateway != "" {
		l = append(l, "orch.gw="+c.Static.Gateway)
	}
	return l
}

// checkStatic says what is wrong with an address, apart from who else has it.
func (s *Settings) checkStatic(x *proto.StaticNet) error {
	p, err := netip.ParsePrefix(x.Address)
	if err != nil || !p.Addr().Is4() || p.Bits() < 8 || p.Bits() > 30 {
		return errors.New("the address must look like 10.77.0.20/24")
	}
	a := p.Addr()
	if a == p.Masked().Addr() || a == lastAddr(p) || a.IsMulticast() || a.IsLoopback() || a.As4()[0] == 0 || a.As4()[0] >= 224 {
		return fmt.Errorf("%s can't be the address of a computer", a)
	}
	gw := netip.Addr{}
	if x.Gateway != "" {
		if gw, err = parseV4("the gateway", x.Gateway); err != nil {
			return err
		}
		if !p.Contains(gw) || gw == a || gw == p.Masked().Addr() || gw == lastAddr(p) {
			return fmt.Errorf("the gateway must be another address in %s", p.Masked())
		}
	}
	if l := s.lanOf(a.String()); l != nil && l.prefix.Bits() != p.Bits() {
		return fmt.Errorf("the address is in %s, so it must end with /%d", l.name(), l.prefix.Bits())
	}
	if own, err := netip.ParseAddr(s.IP()); err == nil && !p.Contains(own) && !gw.IsValid() {
		return errors.New("this server is in another network, so the client needs a gateway to reach it")
	}
	if who := s.takenBy(a.String()); who != "" {
		return fmt.Errorf("%s is the address of %s", a, who)
	}
	return nil
}

func (s *State) checkStatic(c *Client, x *proto.StaticNet) error {
	if err := s.Settings.checkStatic(x); err != nil {
		return err
	}
	a, _, _ := strings.Cut(x.Address, "/")
	return s.addressFree(c, a)
}

// addressFree says which other machine has an address, as far as the settings know.
func (s *State) addressFree(c *Client, a string) error {
	for _, r := range s.Reservations {
		if r.Address == a && !slices.Contains(c.MACs, r.MAC) {
			return fmt.Errorf("the address %s is kept for another machine, under Network, DHCP", a)
		}
	}
	for _, x := range s.Services {
		if x.Address == a && !slices.Contains(c.MACs, x.MAC) {
			return fmt.Errorf("the address %s belongs to %s on this server", a, x.name())
		}
	}
	for _, x := range s.Clients {
		if x.ID != c.ID && (x.LastIP == a || x.hasFixed(a) || x.hasStatic(a)) {
			return fmt.Errorf("the address %s already belongs to %s", a, x.Name)
		}
	}
	return nil
}

// ---- changing it while the client runs ----

type netTrial struct {
	id     string
	client int
	want   *proto.StaticNet
	until  time.Time
	failed string // why it didn't work. It is shown until the next change
}

type netTrials struct {
	mu sync.Mutex
	m  map[int]*netTrial
}

// trialView is what the web interface shows about it.
type trialView struct {
	Address string `json:"address"` // empty for DHCP
	Running bool   `json:"running"`
	Failed  string `json:"failed,omitempty"`
}

const noNewAddress = "The client didn't reach this server with the new address within a minute, so it went back to the old one. Nothing was changed. Check the address, its size and the gateway, and that no other machine has that address"

func (t *netTrials) view(id int, now time.Time) *trialView {
	t.mu.Lock()
	defer t.mu.Unlock()
	x := t.m[id]
	if x == nil {
		return nil
	}
	v := &trialView{Running: x.failed == "" && now.Before(x.until), Failed: x.failed}
	if x.want != nil {
		v.Address = x.want.Address
	}
	if !v.Running && v.Failed == "" {
		v.Failed = noNewAddress
	}
	return v
}

func (t *netTrials) set(id int, x *netTrial) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if x == nil {
		delete(t.m, id)
		return
	}
	if t.m == nil {
		t.m = map[int]*netTrial{}
	}
	t.m[id] = x
}

func (t *netTrials) running(id int) bool {
	v := t.view(id, time.Now())
	return v != nil && v.Running
}

// netReport takes what a client says about its address when it connects. The
// result tells it to keep the one that it tries.
func (s *Server) netReport(id int, h *proto.Hello) bool {
	s.trials.mu.Lock()
	x := s.trials.m[id]
	s.trials.mu.Unlock()
	if x == nil {
		return false
	}
	what := "Address changed to " + addressName(x.want)
	if h.NetFailed == x.id && x.failed == "" {
		s.trials.set(id, &netTrial{id: x.id, client: id, want: x.want, failed: noNewAddress})
		s.events.add(s.ctx, id, what, errors.New("the client didn't reach this server with it within a minute, so it went back to the old address"))
		return false
	}
	if h.NetTry != x.id || x.failed != "" || time.Now().After(x.until) {
		return false
	}
	err := s.store.Update(func(st *State) error {
		c := st.client(id)
		if c == nil {
			return errors.New("the client was deleted")
		}
		if x.want != nil {
			if err := st.checkStatic(c, x.want); err != nil {
				return err
			}
		}
		c.Static = x.want
		return nil
	})
	s.events.add(s.ctx, id, what, err)
	if err != nil {
		s.trials.set(id, &netTrial{id: x.id, client: id, want: x.want, failed: sentenceOf(err.Error())})
		return false
	}
	s.trials.set(id, nil)
	s.changed()
	return true
}

func addressName(x *proto.StaticNet) string {
	if x == nil {
		return "automatic (DHCP)"
	}
	return x.Address
}

// busyNet says what a change of the address would break.
func busyNet(a *agentConn) error {
	a.mu.Lock()
	st := a.status
	a.mu.Unlock()
	if st == nil {
		return errors.New("the client is still connecting")
	}
	const later = ", and its connections would break. Shut it down first, or let the new address begin at the next start"
	for _, v := range st.Running() {
		_ = v
		return errors.New("a VM runs on this client" + later)
	}
	for _, x := range st.Containers {
		if x.State == proto.VMRunning {
			return errors.New("a container runs on this client" + later)
		}
	}
	if st.Job.Running() {
		return errors.New("a job runs on this client. Wait for it, or let the new address begin at the next start")
	}
	if st.Terminal.Busy() {
		return errors.New("somebody uses a remote terminal on this client. Let the new address begin at the next start")
	}
	if a.mode == proto.ModeStorage {
		return errors.New("other computers may use the drives of this client now. Let the new address begin at the next start")
	}
	return nil
}

// changeAddress saves another address for a client, or has the client try it first.
func (s *Server) changeAddress(ctx context.Context, id int, want *proto.StaticNet, now bool) (trying bool, err error) {
	st := s.store.Get()
	c := st.client(id)
	if c == nil {
		return false, errors.New("no such client")
	}
	if s.trials.running(id) {
		return false, errors.New("the client is trying another address right now. Wait a minute")
	}
	if want != nil {
		if err := st.checkStatic(c, want); err != nil {
			return false, err
		}
		if err := s.leaseFree(c, want.Address); err != nil {
			return false, err
		}
	}
	a := s.hub.get(id)
	if !now || a == nil {
		if err := s.store.Update(func(st *State) error {
			c := st.client(id)
			if c == nil {
				return errors.New("no such client")
			}
			c.Static = want
			return nil
		}); err != nil {
			return false, err
		}
		s.trials.set(id, nil)
		s.changed()
		s.events.add(ctx, id, "Address set to "+addressName(want)+" from the next start on", nil)
		return false, nil
	}
	if err := busyNet(a); err != nil {
		return false, err
	}
	x := &netTrial{id: randomHex(8), client: id, want: want, until: time.Now().Add(proto.NetTryTime + 30*time.Second)}
	s.trials.set(id, x)
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := a.call(cctx, proto.CmdNetTry, proto.NetTry{ID: x.id, Static: want}); err != nil {
		s.trials.set(id, nil)
		return false, err
	}
	return true, nil
}

// leaseFree asks the DHCP server whether another machine uses an address now.
func (s *Server) leaseFree(c *Client, address string) error {
	a, _, _ := strings.Cut(address, "/")
	l, err := s.sys.leases(time.Now())
	if err != nil {
		return nil // the client notices it too, before it takes the address
	}
	for _, x := range l {
		if x.Address == a && x.State == keaAssigned && !slices.Contains(c.MACs, strings.ToLower(x.MAC)) {
			return fmt.Errorf("another machine has the address %s now: %s", a, cmp.Or(strings.TrimSuffix(x.Hostname, "."), x.MAC))
		}
	}
	return nil
}

// ---- for the web interface ----

type clientNetView struct {
	Network string      `json:"network"` // the one it is in, such as 10.77.0.0/24
	Name    string      `json:"name"`    // of another network
	Prefix  int         `json:"prefix"`
	Router  string      `json:"router"`
	Known   bool        `json:"known"` // it is one of ours
	Own     []leaseView `json:"own"`   // what DHCP gave the machine itself
	Guests  []leaseView `json:"guests"`
	Error   string      `json:"error,omitempty"` // why there are no leases
}

func (s *Server) clientNet(id int) *clientNetView {
	st := s.store.Get()
	c := st.client(id)
	if c == nil {
		return nil
	}
	l := st.Settings.lanFor(c)
	v := &clientNetView{Network: l.prefix.String(), Prefix: l.prefix.Bits(), Router: l.router, Known: c.LastIP == "" || st.Settings.lanOf(c.LastIP) != nil, Own: []leaseView{}, Guests: []leaseView{}}
	if l.sub != nil {
		v.Name = l.sub.Name
	}
	all, err := s.sys.leases(time.Now())
	if err != nil {
		v.Error = err.Error()
		return v
	}
	for _, x := range s.leasesView(st, all).Leases {
		switch {
		case x.Client != id:
		case x.Kind == "client":
			v.Own = append(v.Own, x)
		default:
			v.Guests = append(v.Guests, x)
		}
	}
	return v
}

func (s *Server) clientNetRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("GET /api/clients/{id}/network", func(w http.ResponseWriter, r *http.Request) {
		if id, found := s.pathClient(w, r); found {
			writeJSON(w, s.clientNet(id))
		}
	})
	mux.HandleFunc("PUT /api/clients/{id}/network", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		var in struct {
			Static *proto.StaticNet `json:"static"` // null for DHCP
			Now    bool             `json:"now"`    // or else from the next start on
		}
		if !readJSON(w, r, &in) {
			return
		}
		if in.Static != nil {
			in.Static.Address, in.Static.Gateway = strings.TrimSpace(in.Static.Address), strings.TrimSpace(in.Static.Gateway)
		}
		trying, err := s.changeAddress(r.Context(), id, in.Static, in.Now)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true, "trying": trying})
	})
	mux.HandleFunc("POST /api/clients/{id}/network/renew", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		a := s.hub.get(id)
		err := errOffline
		if a != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
			defer cancel()
			err = a.call(ctx, proto.CmdNetRenew, nil)
		}
		s.events.add(r.Context(), id, "Renew the address from DHCP", err)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, ok)
	})
	mux.HandleFunc("POST /api/clients/{id}/network/test", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		l, err := s.reachFrom(r.Context(), id)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, l)
	})
}
