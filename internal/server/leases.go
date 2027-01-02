package server

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
)

// The addresses that DHCP gave out. Kea tells them over its control socket,
// through its library for lease commands.

const (
	keaSocket    = "/run/kea/kea4-ctrl-socket"
	keaLeaseCmds = "/usr/lib/x86_64-linux-gnu/kea/hooks/libdhcp_lease_cmds.so"
)

// Reservation is an address that DHCP always gives to the same machine.
type Reservation struct {
	MAC     string `json:"mac"`
	Address string `json:"address"`
	Name    string `json:"name,omitempty"` // what the machine called itself
}

const maxReservations = 4096

func (s *State) reservation(mac string) *Reservation {
	for _, r := range s.Reservations {
		if r.MAC == mac {
			return r
		}
	}
	return nil
}

// canReserve says why an address can't be kept for a machine.
func (c *Settings) canReserve(address string) error {
	a, err := parseV4("the address", address)
	if err != nil {
		return err
	}
	if l := c.lanOf(address); l == nil || !l.host(a) {
		return fmt.Errorf("%s is not in a network of this server", address)
	}
	if who := c.takenBy(address); who != "" {
		return fmt.Errorf("%s belongs to %s", address, who)
	}
	return nil
}

func (s *State) checkReservations() error {
	macs, addrs := map[string]bool{}, map[string]bool{}
	for _, r := range s.Reservations {
		if r == nil || !macRE.MatchString(r.MAC) || macs[r.MAC] || addrs[r.Address] || len(r.Name) > 255 {
			return errors.New("its list of reserved addresses is damaged")
		}
		if _, err := parseV4("a reserved address", r.Address); err != nil {
			return err
		}
		macs[r.MAC], addrs[r.Address] = true, true
	}
	return nil
}

// ---- Kea ----

type keaLease struct {
	Address  string `json:"ip-address"`
	MAC      string `json:"hw-address"`
	Hostname string `json:"hostname"`
	Given    int64  `json:"cltt"` // when the machine asked last
	Valid    int64  `json:"valid-lft"`
	State    int    `json:"state"`
	Client   string `json:"client-id,omitempty"`
	Subnet   uint32 `json:"subnet-id"`
	Pool     uint32 `json:"pool-id"`
}

const (
	keaAssigned = 0
	keaDeclined = 1 // the machine found somebody else using the address

	keaOK    = 0
	keaEmpty = 3 // nothing was found
)

var errKea = errors.New("the DHCP server does not answer. If you just saved the network settings, try again in a few seconds")

// kea runs one command and returns its result code.
func (y *System) kea(command string, args, out any) (int, error) {
	in := m{"command": command}
	if args != nil {
		in["arguments"] = args
	}
	var conn io.Reader
	if y.moves.address(svcDHCP) != "" && y.moves.kea != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		var back bytes.Buffer
		if y.moves.kea(bytes.NewReader(b), &back) != nil {
			return 0, errKea
		}
		conn = &back
	} else {
		c, err := net.DialTimeout("unix", y.path(keaSocket), 3*time.Second)
		if err != nil {
			return 0, errKea
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(10 * time.Second))
		if err := json.NewEncoder(c).Encode(in); err != nil {
			return 0, errKea
		}
		conn = c
	}
	var res struct {
		Result    int             `json:"result"`
		Text      string          `json:"text"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.NewDecoder(io.LimitReader(conn, 64<<20)).Decode(&res); err != nil {
		return 0, errKea
	}
	if res.Result != keaOK && res.Result != keaEmpty {
		return res.Result, fmt.Errorf("the DHCP server says: %s", clip(res.Text, 300))
	}
	if out != nil && res.Result == keaOK {
		return res.Result, json.Unmarshal(res.Arguments, out)
	}
	return res.Result, nil
}

// leases are those that are in use now. Kea keeps old ones for a while.
func (y *System) leases(now time.Time) ([]keaLease, error) {
	var out struct {
		Leases []keaLease `json:"leases"`
	}
	if _, err := y.kea("lease4-get-all", nil, &out); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(out.Leases, func(l keaLease) bool {
		return l.State != keaAssigned && l.State != keaDeclined || l.Given+l.Valid <= now.Unix()
	}), nil
}

// ---- for the web interface ----

type leaseView struct {
	Address  string     `json:"address"`
	MAC      string     `json:"mac"` // empty when the address is blocked
	Name     string     `json:"name"`
	Client   int        `json:"client,omitempty"` // that it is or belongs to
	Kind     string     `json:"kind"`             // client, vm, container, device or empty for an unknown machine
	Maker    string     `json:"maker,omitempty"`
	Given    *time.Time `json:"given"` // null for a reserved address that nobody has now
	Expires  *time.Time `json:"expires"`
	Blocked  bool       `json:"blocked"`
	Reserved bool       `json:"reserved"`
	Problem  string     `json:"problem,omitempty"` // why the reservation has no effect
	InUse    bool       `json:"inUse"`             // the client is connected right now
	Network  string     `json:"network,omitempty"` // name of the other network that it is in
	Static   bool       `json:"static,omitempty"`  // the client uses it without asking DHCP
}

type leasesView struct {
	Leases []leaseView `json:"leases"`
	Total  int         `json:"total"` // addresses in the range
	Free   int         `json:"free"`
}

// machineNames tells by MAC address which machines are known.
func (s *Server) machineNames(st *State) map[string]leaseView {
	known := map[string]leaseView{}
	n := &s.net
	n.mu.Lock()
	for id, p := range n.devices {
		if d := st.mapDevice(id); d != nil {
			for _, x := range p.own {
				known[strings.ToLower(x)] = leaseView{Kind: "device", Name: cmp.Or(p.name, d.Name, d.Address)}
			}
		}
	}
	n.mu.Unlock()
	for _, c := range st.Clients {
		for _, r := range c.VMs {
			if g, _ := st.guestOf(c.ID, r.ID); g != nil {
				continue // the guest stands for it
			}
			for _, x := range r.Config.NICs {
				known[strings.ToLower(x.MAC)] = leaseView{Kind: "vm", Client: c.ID, Name: r.Name}
			}
		}
		for _, r := range c.Containers {
			for _, x := range r.Config.NICs {
				known[strings.ToLower(x.MAC)] = leaseView{Kind: "container", Client: c.ID, Name: r.Name}
			}
		}
		on := s.hub.get(c.ID) != nil || s.win.pc(c.ID) != nil
		for _, x := range append([]string{c.BootMAC}, c.MACs...) {
			known[strings.ToLower(x)] = leaseView{Kind: "client", Client: c.ID, Name: c.Name, InUse: on}
		}
	}
	return known
}

func (s *Server) leasesView(st *State, l []keaLease) leasesView {
	c := st.Settings
	known, v := s.machineNames(st), leasesView{Leases: []leaseView{}}
	lans := c.lans()
	for _, n := range lans {
		if n.start.Is4() && n.end.Is4() {
			v.Total += int(ipNumber(n.end)-ipNumber(n.start)) + 1
		}
	}
	used := map[netip.Addr]bool{}
	use := func(address string) {
		if x, err := netip.ParseAddr(address); err == nil && slices.ContainsFunc(lans, func(n lan) bool { return n.inRange(x) }) {
			used[x] = true
		}
	}
	entry := func(mac, address, name string) leaseView {
		x, ok := known[mac]
		if !ok {
			x = leaseView{Name: name, Maker: macMaker(mac)}
		}
		x.MAC, x.Address = mac, address
		if n := c.lanOf(address); n != nil && n.sub != nil {
			x.Network = n.sub.Name
		}
		if o := st.client(x.Client); o != nil && x.Kind == "client" {
			x.Static = o.hasStatic(address)
		}
		return x
	}
	has := map[string]bool{} // reserved addresses that are in use
	for _, k := range l {
		mac := strings.ToLower(k.MAC)
		given, expires := time.Unix(k.Given, 0), time.Unix(k.Given+k.Valid, 0)
		x := leaseView{Address: k.Address, Blocked: true}
		if k.State == keaAssigned {
			x = entry(mac, k.Address, strings.TrimSuffix(strings.TrimSuffix(k.Hostname, "."), "."+c.Domain))
			r := st.reservation(mac)
			x.InUse = x.InUse && st.client(x.Client).LastIP == k.Address
			if r != nil {
				x.Name = cmp.Or(x.Name, r.Name)
			}
			if r != nil && r.Address == k.Address {
				x.Reserved, x.Problem, has[mac] = true, errText(c.canReserve(r.Address)), true
			}
		}
		x.Given, x.Expires = &given, &expires
		use(k.Address)
		v.Leases = append(v.Leases, x)
	}
	for _, r := range st.Reservations {
		err := c.canReserve(r.Address)
		if err == nil {
			use(r.Address)
		}
		if has[r.MAC] {
			continue
		}
		x := entry(r.MAC, r.Address, r.Name)
		x.Reserved, x.InUse, x.Problem = true, false, errText(err)
		v.Leases = append(v.Leases, x)
	}
	slices.SortStableFunc(v.Leases, func(a, b leaseView) int {
		x, _ := netip.ParseAddr(a.Address)
		y, _ := netip.ParseAddr(b.Address)
		return x.Compare(y)
	})
	v.Free = v.Total - len(used)
	return v
}

func ipNumber(a netip.Addr) uint32 {
	b := a.As4()
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

var makers sync.Map // by MAC address

// macMaker names the company that made a network adapter. The list comes with
// the system.
func macMaker(mac string) string {
	if !macRE.MatchString(mac) {
		return ""
	}
	if strings.ContainsRune("2367abef", rune(mac[1])) {
		return "" // made up by software, such as the private addresses of phones
	}
	if v, ok := makers.Load(mac); ok {
		return v.(string)
	}
	out, err := exec.Command("systemd-hwdb", "query", "OUI:"+strings.ToUpper(strings.ReplaceAll(mac, ":", ""))).Output()
	if err != nil {
		return ""
	}
	name := ""
	for l := range strings.Lines(string(out)) {
		if x, ok := strings.CutPrefix(strings.TrimSpace(l), "ID_OUI_FROM_DATABASE="); ok {
			name = x
		}
	}
	makers.Store(mac, name)
	return name
}

func (s *Server) leaseRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("GET /api/network/leases", func(w http.ResponseWriter, r *http.Request) {
		l, err := s.sys.leases(time.Now())
		if err != nil {
			httpError(w, http.StatusServiceUnavailable, err)
			return
		}
		writeJSON(w, s.leasesView(s.store.Get(), l))
	})
	mux.HandleFunc("DELETE /api/network/leases/{address}", func(w http.ResponseWriter, r *http.Request) {
		a, err := parseV4("the address", r.PathValue("address"))
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		l, err := s.sys.leases(time.Now())
		if err != nil {
			httpError(w, http.StatusServiceUnavailable, err)
			return
		}
		for _, x := range s.leasesView(s.store.Get(), l).Leases {
			if x.Address == a.String() && x.InUse {
				httpError(w, http.StatusConflict, fmt.Errorf("%s is connected and uses this address. Shut it down first", x.Name))
				return
			}
		}
		code, err := s.sys.kea("lease4-del", m{"ip-address": a.String()}, nil)
		if err == nil && code == keaEmpty {
			err = errors.New("nobody has this address any more")
		}
		s.events.add(r.Context(), 0, "Release the address "+a.String(), err)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, ok)
	})
	mux.HandleFunc("PUT /api/network/reservations/{mac}", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Address string `json:"address"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		mac := strings.ToLower(r.PathValue("mac"))
		if !macRE.MatchString(mac) {
			httpError(w, http.StatusBadRequest, errors.New("the MAC address is not valid"))
			return
		}
		l, err := s.sys.leases(time.Now())
		if err != nil {
			httpError(w, http.StatusServiceUnavailable, err)
			return
		}
		name := ""
		for _, x := range l {
			if strings.EqualFold(x.MAC, mac) {
				name = clip(x.Hostname, 200)
			} else if x.Address == in.Address {
				httpError(w, http.StatusConflict, errors.New("another machine has this address now"))
				return
			}
		}
		if s.save(w, func(st *State) error {
			if err := st.Settings.canReserve(in.Address); err != nil {
				return err
			}
			if slices.ContainsFunc(st.Reservations, func(x *Reservation) bool { return x.Address == in.Address && x.MAC != mac }) {
				return errors.New("this address is kept for another machine")
			}
			for _, x := range st.Clients {
				if x.hasFixed(in.Address) && !slices.Contains(x.MACs, mac) {
					return fmt.Errorf("Linux on %s has this fixed address", x.Name)
				}
				if x.hasStatic(in.Address) && !slices.Contains(x.MACs, mac) {
					return fmt.Errorf("%s has this static address", x.Name)
				}
			}
			if x := st.reservation(mac); x != nil {
				x.Address = in.Address
				return nil
			}
			if len(st.Reservations) >= maxReservations {
				return errors.New("there are too many reserved addresses")
			}
			st.Reservations = append(st.Reservations, &Reservation{MAC: mac, Address: in.Address, Name: name})
			return nil
		}) {
			s.events.add(r.Context(), 0, fmt.Sprintf("Always give %s to %s", in.Address, mac), nil)
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("DELETE /api/network/reservations/{mac}", func(w http.ResponseWriter, r *http.Request) {
		mac := strings.ToLower(r.PathValue("mac"))
		if s.save(w, func(st *State) error {
			n := len(st.Reservations)
			st.Reservations = slices.DeleteFunc(st.Reservations, func(x *Reservation) bool { return x.MAC == mac })
			if len(st.Reservations) == n {
				return errors.New("no address is kept for this machine")
			}
			return nil
		}) {
			s.events.add(r.Context(), 0, "No longer keep an address for "+mac, nil)
			writeJSON(w, ok)
		}
	})
}
