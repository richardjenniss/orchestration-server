package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/netscan"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/switches"
)

// What the web interface sees of switches.go, and its requests.

type foundView struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Model   string `json:"model"`
	Address string `json:"address"`
	OnMap   bool   `json:"onMap"`
}

type switchLoginView struct {
	ID          string          `json:"id"`
	Kind        string          `json:"kind"`
	Address     string          `json:"address"`
	Port        int             `json:"port"`
	User        string          `json:"user"`
	Site        string          `json:"site"`
	Plain       bool            `json:"plain"`
	Device      string          `json:"device"`
	SNMP        *netscan.Access `json:"snmp,omitempty"` // without its secrets
	HasPassword bool            `json:"hasPassword"`
	HasKey      bool            `json:"hasKey"`
	Error       string          `json:"error"`
	Found       []foundView     `json:"found"`
}

// adapterPort is where an adapter of a client is plugged in.
type adapterPort struct {
	Text string `json:"text"`
	Can  bool   `json:"can"`
	Why  string `json:"why"` // it can't be changed, or isn't known
}

// switchUse is an adapter of a VM or container that the switch follows.
type switchUse struct {
	Client int      `json:"client"`
	Kind   string   `json:"kind"`
	ID     string   `json:"id"`
	VLAN   int      `json:"vlan"`
	State  string   `json:"state"` // markWorking, markOK, markFailed, or "waiting"
	Error  string   `json:"error"`
	Ports  string   `json:"ports"`
	Hand   []string `json:"hand"`
}

type unusedView struct {
	ID     string `json:"id"`
	Text   string `json:"text"`
	VLAN   int    `json:"vlan"`
	Whole  bool   `json:"whole"` // the VLAN itself goes too
	Client int    `json:"client"`
}

type switchesView struct {
	Logins   []switchLoginView      `json:"logins"`
	Adapters map[string]adapterPort `json:"adapters"`
	Uses     []switchUse            `json:"uses"`
	Unused   []unusedView           `json:"unused"`
}

func (s *State) unusedView(v *PortVLAN) unusedView {
	x := unusedView{ID: v.ID, VLAN: v.VLAN, Client: v.Client, Text: fmt.Sprintf("VLAN %d on %s of %s", v.VLAN, v.PortName, v.Name), Whole: v.Created && s.lastOf(v)}
	if v.Auto {
		x.Text = fmt.Sprintf("VLAN %d on %s", v.VLAN, v.Name)
	}
	return x
}

func (s *Server) switchesView(st *State) switchesView {
	v := switchesView{Logins: []switchLoginView{}, Adapters: map[string]adapterPort{}, Uses: []switchUse{}, Unused: []unusedView{}}
	o := s.look(st)
	for _, l := range st.Switches {
		x := switchLoginView{ID: l.ID, Kind: l.Kind, Address: l.Host(), Port: l.Port, User: l.User, Site: l.Site, Plain: l.Plain, Device: l.Device, HasPassword: l.Password != "", HasKey: l.APIKey != "", Error: o.errs[l.ID], Found: []foundView{}}
		if l.SNMP != nil {
			a := *l.SNMP
			a.Community, a.AuthKey, a.PrivKey = "", "", ""
			x.SNMP = &a
		}
		for _, d := range l.Found {
			x.Found = append(x.Found, foundView{d.ID, d.Name, d.Model, d.Address, d.OnMap})
		}
		v.Logins = append(v.Logins, x)
	}
	if len(st.mapDevices()) > 0 {
		for _, c := range st.Clients {
			if c.Inventory == nil {
				continue
			}
			for _, n := range c.Inventory.NICs {
				v.Adapters[n.MAC] = o.adapterPort(n.MAC)
			}
		}
	}
	wants, unused := o.resolve()
	s.sw.mu.Lock()
	defer s.sw.mu.Unlock()
	for _, w := range wants {
		u := switchUse{Client: w.client, Kind: w.kind, ID: w.id, VLAN: w.vlan, State: markOK, Hand: append([]string{}, w.hand...)}
		if w.why != "" {
			u.State, u.Error = "waiting", w.why
		}
		var on []string
		for _, t := range w.targets {
			on = append(on, t.what())
			switch m := s.sw.marks[t.portKey]; {
			case m.state == markFailed && u.State != markFailed:
				u.State, u.Error = markFailed, m.err
			case m.state != markOK && u.State == markOK:
				u.State = markWorking
			}
		}
		u.Ports = strings.Join(on, ", ")
		v.Uses = append(v.Uses, u)
	}
	for _, x := range unused {
		v.Unused = append(v.Unused, st.unusedView(x))
	}
	return v
}

func (o *lookout) adapterPort(mac string) adapterPort {
	at, err := o.portOf(mac, "")
	if err != nil {
		return adapterPort{Why: err.Error()}
	}
	t, _, p, err := o.target(at.dev, at.port, 0, false)
	x := adapterPort{Text: fmt.Sprintf("%s, %s", t.name, lowerFirst(t.label)), Can: err == nil}
	if err == nil && p.Fixed != "" {
		err, x.Can = errors.New(p.Fixed), false
	}
	if err != nil {
		x.Why = err.Error()
	}
	return x
}

func lowerFirst(s string) string {
	if strings.HasPrefix(s, "Port ") {
		return "p" + s[1:]
	}
	return s
}

// switchPlan is what saving the network adapters would do to the switches.
type switchPlan struct {
	Changes  []string     `json:"changes"`
	Problems []string     `json:"problems"`
	Notes    []string     `json:"notes"`
	Remove   []unusedView `json:"remove"`
}

type previewRequest struct {
	Client  int           `json:"client"`
	Kind    string        `json:"kind"`    // "vm" or "ct"
	ID      string        `json:"id"`      // of the VM or container
	Profile bool          `json:"profile"` // it is a profile, and for all clients that have it
	New     bool          `json:"new"`
	NICs    []proto.VMNIC `json:"nics"`
}

// withNICs puts other network adapters into a copy of the state.
func (in *previewRequest) withNICs(st *State) error {
	ct := []proto.CTNIC{}
	for _, n := range in.NICs {
		ct = append(ct, proto.CTNIC{Adapter: n.Adapter, MAC: n.MAC, VLAN: n.VLAN, Switch: n.Switch})
	}
	if in.Profile {
		if in.New {
			return nil // nobody has it yet
		}
		if p := st.profile(in.ID); in.Kind == "vm" && p != nil {
			p.Config.NICs = in.NICs
		} else if p := st.ctProfile(in.ID); in.Kind == "ct" && p != nil {
			p.Config.NICs = ct
		} else {
			return errors.New("that profile does not exist any more")
		}
		for _, c := range st.Clients {
			st.followProfiles(c, true)
			st.followCTProfiles(c)
		}
		return nil
	}
	c := st.client(in.Client)
	if c == nil {
		return errors.New("no such client")
	}
	if in.New && in.Kind == "vm" {
		c.MoreVMs = append(c.MoreVMs, &ClientVM{ID: "new", Config: proto.VMConfig{NICs: in.NICs}})
	} else if in.New {
		c.Containers = append(c.Containers, &ClientCT{ID: "new", Config: proto.CTConfig{NICs: ct}})
	} else if r := c.vm(in.ID); in.Kind == "vm" && r != nil {
		r.Config.NICs = in.NICs
	} else if x := c.container(in.ID); in.Kind == "ct" && x != nil {
		x.Config.NICs = ct
	} else {
		return errors.New("that VM or container does not exist any more")
	}
	return nil
}

func (s *Server) planSwitches(in *previewRequest) (*switchPlan, error) {
	st := s.store.Get()
	next, err := st.clone()
	if err != nil {
		return nil, err
	}
	for i := range in.NICs {
		if err := checkVLAN(in.NICs[i].VLAN, &in.NICs[i].Switch); err != nil {
			return nil, err
		}
	}
	if err := in.withNICs(next); err != nil {
		return nil, err
	}
	p := &switchPlan{Changes: []string{}, Problems: []string{}, Notes: []string{}, Remove: []unusedView{}}
	o := s.look(st)
	_, before := o.resolve()
	o.st = next
	wants, after := o.resolve()
	once := func(l *[]string, x string) {
		if !slices.Contains(*l, x) {
			*l = append(*l, x)
		}
	}
	id := in.ID
	if in.New {
		id = "new"
	}
	for _, w := range wants {
		if w.id != id || w.kind != in.Kind || !in.Profile && w.client != in.Client {
			continue
		}
		who := ""
		if in.Profile {
			if c := next.client(w.client); c != nil {
				who = c.Name + ": "
			}
		}
		if w.why != "" {
			once(&p.Problems, fmt.Sprintf("%sVLAN %d: %s", who, w.vlan, w.why))
		}
		for _, h := range w.hand {
			once(&p.Notes, who+h)
		}
		for _, t := range w.targets {
			d := o.device(t.login, t.sw)
			q := d.Port(t.port)
			if d.Carries(q, t.vlan) {
				continue
			}
			x := fmt.Sprintf("%s, %s: add VLAN %d tagged", t.name, lowerFirst(t.label), t.vlan)
			if q.Untagged != 0 {
				x += fmt.Sprintf(", keep VLAN %d untagged", q.Untagged)
			}
			once(&p.Changes, x)
			if q.Blocked != "" {
				once(&p.Changes, fmt.Sprintf("%s, %s: %s", t.name, lowerFirst(t.label), q.Blocked))
			}
			if _, known := d.VLANs[t.vlan]; !known {
				on := "on " + t.name
				if next.switchLogin(t.login).Kind == switches.KindUniFi {
					on = "in UniFi"
				}
				if name := s.vlanName(t.vlan); name != "" {
					once(&p.Notes, fmt.Sprintf("VLAN %d is new %s and is created there as %q.", t.vlan, on, name))
				} else {
					once(&p.Notes, fmt.Sprintf("VLAN %d is new %s and is created there.", t.vlan, on))
				}
				if len(d.Spreads) > 0 {
					once(&p.Notes, "UniFi lets every port that isn't limited carry a new VLAN, so other ports get it too.")
				}
			}
			if next.switchLogin(t.login).Kind == switches.KindSNMP {
				once(&p.Notes, t.name+" may forget this at its next restart, because saving it there isn't possible over SNMP. This server then sets it again.")
			}
		}
	}
	for _, v := range after {
		if !slices.ContainsFunc(before, func(x *PortVLAN) bool { return x.ID == v.ID }) {
			p.Remove = append(p.Remove, next.unusedView(v))
		}
	}
	return p, nil
}

// switchRequest is a login as somebody typed it.
type switchRequest struct {
	switches.Login
	Device  string `json:"device"`
	NewCert bool   `json:"newCert"`
	Test    bool   `json:"test"` // and don't save it
}

// complete fills in what was left out, from the device and from before.
func (in *switchRequest) complete(st *State, old *SwitchLogin) error {
	d := st.netDevice(in.Device)
	if in.Device != "" && d == nil {
		return errors.New("no such network device")
	}
	in.Cert = ""
	if in.Kind == switches.KindSNMP {
		if d == nil {
			return errors.New("add the switch to the network map first")
		}
		a, w := d.Access, in.SNMP
		if w == nil {
			w = &netscan.Access{}
		}
		if a.Version != "3" {
			a.Community = w.Community
			if a.Community == "" && old != nil && old.SNMP != nil {
				a.Community = old.SNMP.Community
			}
			a.Community = cmp.Or(a.Community, d.Community)
		} else if w.User != "" {
			if old != nil && old.SNMP != nil && old.SNMP.User == w.User {
				w.AuthKey, w.PrivKey = cmp.Or(w.AuthKey, old.SNMP.AuthKey), cmp.Or(w.PrivKey, old.SNMP.PrivKey)
			}
			if w.User == d.User {
				w.AuthKey, w.PrivKey = cmp.Or(w.AuthKey, d.AuthKey), cmp.Or(w.PrivKey, d.PrivKey)
			}
			a.User, a.AuthProto, a.AuthKey, a.PrivProto, a.PrivKey = w.User, w.AuthProto, w.AuthKey, w.PrivProto, w.PrivKey
		}
		in.SNMP = &a
		return in.Validate()
	}
	if d != nil && in.Address == "" {
		in.Address = d.Address
	}
	// Secrets that were left out go only to where they went before.
	if old != nil && strings.TrimSpace(in.Address) == old.Address && in.Kind == old.Kind {
		if in.APIKey == "" && in.User == "" {
			in.APIKey = old.APIKey
		}
		if strings.TrimSpace(in.User) == old.User && in.APIKey == "" {
			in.Password = cmp.Or(in.Password, old.Password)
		}
		if !in.NewCert && in.Plain == old.Plain {
			in.Cert = old.Cert
		}
	}
	return in.Validate()
}

// tried is what a login can do.
type triedSwitch struct {
	Note  string      `json:"note"`
	Found []foundView `json:"found"`
	Ports int         `json:"ports"`
}

func (s *Server) trySwitch(ctx context.Context, l switches.Login) (*triedSwitch, switches.Login, []*switches.Device, error) {
	sw, err := s.openSwitch(ctx, l)
	if err != nil {
		return nil, l, nil, err
	}
	defer sw.Close()
	out := &triedSwitch{Found: []foundView{}}
	if out.Note, err = sw.CanWrite(ctx); err != nil {
		return nil, l, nil, err
	}
	d, err := sw.Read(ctx)
	if err != nil {
		return nil, l, nil, err
	}
	for _, x := range d {
		out.Ports += len(x.Ports)
		out.Found = append(out.Found, foundView{Name: x.Name, Model: x.Model, Address: x.Address})
	}
	return out, sw.Login(), d, nil
}

func (s *Server) putSwitch(w http.ResponseWriter, r *http.Request) {
	var in switchRequest
	if !readJSON(w, r, &in) {
		return
	}
	id, st := r.PathValue("id"), s.store.Get()
	old := st.switchLogin(id)
	if id != "" && old == nil {
		httpError(w, http.StatusNotFound, errors.New("the access to this switch was removed"))
		return
	}
	if err := in.complete(st, old); err != nil {
		httpError(w, http.StatusBadRequest, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	tried, login, found, err := s.trySwitch(ctx, in.Login)
	if err != nil {
		httpError(w, http.StatusBadGateway, err)
		return
	}
	if in.Test {
		writeJSON(w, tried)
		return
	}
	isNew := id == ""
	if isNew {
		id = "w" + randomHex(4)
	}
	if !s.save(w, func(st *State) error {
		device := in.Device
		if login.Kind == switches.KindMikroTik && device == "" {
			for _, d := range st.NetDevices { // it answers SNMP as well
				if d.Address == login.Address {
					device, d.OnMap = d.ID, true
				}
			}
		}
		for _, x := range st.Switches {
			if x.ID != id && (device != "" && x.Device == device || x.Kind == login.Kind && x.Kind != switches.KindSNMP && strings.EqualFold(x.Address, login.Address) && x.Port == login.Port && x.Site == login.Site) {
				return errors.New("this server has an access to that switch already")
			}
		}
		if isNew {
			if len(st.Switches) >= maxSwitches {
				return errors.New("the list of switches is full")
			}
			st.Switches = append(st.Switches, &SwitchLogin{ID: id})
		}
		l := st.switchLogin(id)
		if l == nil {
			return errors.New("the access to this switch was removed")
		}
		if l.Login, l.Device = login, device; device != "" {
			l.Found = nil
		}
		return nil
	}) {
		return
	}
	s.keepSwitch(id, found, nil)
	s.foundSwitches(id, found)
	s.feedMap(id, found, nil)
	s.retrySwitches(id)
	s.events.add(r.Context(), 0, "Access to the switch "+login.Host()+" saved", nil)
	s.pollDevices()
	go s.followSwitches(values(s.ctx, r.Context()))
	writeJSON(w, map[string]any{"id": id, "note": tried.Note, "found": tried.Found, "ports": tried.Ports})
}

// retrySwitches forgets what failed. Without a login, that is for all.
func (s *Server) retrySwitches(login string) {
	s.sw.mu.Lock()
	defer s.sw.mu.Unlock()
	for k, m := range s.sw.marks {
		if m.state == markFailed && (login == "" || k.login == login) {
			delete(s.sw.marks, k)
		}
	}
}

func (s *Server) switchRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("POST /api/switches", s.putSwitch)
	mux.HandleFunc("PUT /api/switches/{id}", s.putSwitch)
	mux.HandleFunc("DELETE /api/switches/{id}", func(w http.ResponseWriter, r *http.Request) {
		l := s.store.Get().switchLogin(r.PathValue("id"))
		if l == nil {
			httpError(w, http.StatusNotFound, errors.New("the access to this switch was removed already"))
			return
		}
		if s.save(w, func(st *State) error {
			st.dropSwitches(func(x *SwitchLogin) bool { return x.ID == l.ID })
			return nil
		}) {
			s.events.add(r.Context(), 0, "Access to the switch "+l.Host()+" removed", nil)
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("POST /api/switches/preview", func(w http.ResponseWriter, r *http.Request) {
		var in previewRequest
		if !readJSON(w, r, &in) {
			return
		}
		p, err := s.planSwitches(&in)
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, p)
	})
	mux.HandleFunc("POST /api/switches/unused", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			IDs []string `json:"ids"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		go s.takeOff(values(s.ctx, r.Context()), in.IDs)
		writeJSON(w, ok)
	})
	mux.HandleFunc("POST /api/switches/retry", func(w http.ResponseWriter, r *http.Request) {
		s.retrySwitches("")
		go s.followSwitches(values(s.ctx, r.Context()))
		writeJSON(w, ok)
	})
}
