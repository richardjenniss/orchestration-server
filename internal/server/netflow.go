package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/svc"
	"github.com/richardjenniss/orchestration-server/internal/switches"
)

// NetFlow: clients report the traffic at their adapters, see internal/netflow. The
// NetFlow server is a service of this server like the others. data/netflow.sh puts
// nfcapd and nfsen-ng into its container.

const flowPort = "9995" // for NetFlow and IPFIX, over UDP

var (
	flowProfiles = []string{"Viewer"}
	flowRights   = []groupRight{{svc.ReadOnly, "Viewer"}, {"technicians", "Viewer"}, {svc.Administrators, "Viewer"}}
)

type flowService struct {
	Days   int          `json:"days"` // that reports are kept
	GB     int          `json:"gb"`   // and how much room they get
	Rights []groupRight `json:"rights"`
	// Routers are the switch logins of routers that were told to report here.
	Routers []string `json:"routers,omitempty"`
}

func (f *flowService) check(disk int) error {
	switch {
	case f == nil:
		return errors.New("the settings of the NetFlow server are missing")
	case f.Days < 1 || f.Days > 3650:
		return errors.New("reports can be kept from 1 to 3650 days")
	case f.GB < 1 || f.GB > disk-8:
		return fmt.Errorf("with a disk of %d GB, the reports can take from 1 to %d GB", disk, max(1, disk-8))
	}
	return nil
}

// ClientFlow is what a client reports, and to whom.
type ClientFlow struct {
	On       bool               `json:"on"`
	Sources  []proto.FlowSource `json:"sources"`
	Here     bool               `json:"here"` // the NetFlow server of this server, wherever it is
	Targets  []string           `json:"targets"`
	Version  int                `json:"version"`
	Sampling int                `json:"sampling"`
}

func (s *State) flowServer() *Service { return s.ready(svcFlow) }

// flowsOf is what the client does, without what has gone in the meantime.
func (s *State) flowsOf(c *Client) proto.NetFlow {
	f := c.NetFlow
	if f == nil || !f.On {
		return proto.NetFlow{Version: proto.FlowV9}
	}
	out := proto.NetFlow{Version: f.Version, Sampling: f.Sampling, Targets: slices.Clone(f.Targets)}
	if v := s.flowServer(); f.Here && v != nil {
		if t := net.JoinHostPort(v.Address, flowPort); !slices.Contains(out.Targets, t) {
			out.Targets = append([]string{t}, out.Targets...)
		}
	}
	for _, x := range f.Sources {
		if x.Guest == "" || c.hasGuestNIC(x.VM, x.Guest) {
			out.Sources = append(out.Sources, x)
		}
	}
	return out
}

func (c *Client) hasGuestNIC(vm, mac string) bool {
	r := c.vm(vm)
	return r != nil && slices.ContainsFunc(r.Config.NICs, func(n proto.VMNIC) bool { return strings.EqualFold(n.MAC, mac) })
}

// checkFlow checks new settings and brings them into order.
func (c *Client) checkFlow(f *ClientFlow) error {
	for i := range f.Targets {
		f.Targets[i] = strings.TrimSpace(f.Targets[i])
		if t := f.Targets[i]; t != "" && !strings.Contains(t, ":") {
			f.Targets[i] = net.JoinHostPort(t, flowPort)
		}
	}
	f.Targets = slices.DeleteFunc(f.Targets, func(t string) bool { return t == "" })
	p := proto.NetFlow{Sources: f.Sources, Targets: f.Targets, Version: f.Version, Sampling: f.Sampling}
	if err := p.Check(); err != nil {
		return err
	}
	f.Version = p.Version
	if f.On && len(f.Sources) == 0 {
		return errors.New("choose at least one network adapter")
	}
	if f.On && len(f.Targets) == 0 && !f.Here {
		return errors.New("choose at least one NetFlow server")
	}
	if len(f.Targets) == 4 && f.Here {
		return errors.New("up to 4 NetFlow servers are possible")
	}
	for i := range f.Sources {
		x := &f.Sources[i]
		if x.Guest != "" {
			if x.MAC, x.Listen = "", false; !c.hasGuestNIC(x.VM, x.Guest) {
				return errors.New("a chosen VM has no such network adapter anymore")
			}
			continue
		}
		x.VM = ""
		if c.Inventory == nil || !slices.ContainsFunc(c.Inventory.NICs, func(n proto.NIC) bool { return strings.EqualFold(n.MAC, x.MAC) }) {
			return errors.New("this client has no such network adapter")
		}
		if !x.Listen {
			continue
		}
		if strings.EqualFold(x.MAC, c.BootMAC) {
			return errors.New("the client is connected to this server with that adapter, so it can't be for listening only")
		}
		for _, r := range c.vms() {
			if slices.ContainsFunc(r.Config.NICs, func(n proto.VMNIC) bool { return strings.EqualFold(n.Adapter, x.MAC) }) {
				return fmt.Errorf("the VM %s uses that adapter, so it can't be for listening only", r.Name)
			}
		}
	}
	return nil
}

// followFlows tells each client what it should report. It runs every few seconds and
// does nothing as long as all of them know.
func (s *Server) followFlows(st *State) {
	for _, c := range st.Clients {
		a := s.hub.get(c.ID)
		if a == nil || a.version != Version || a.mode != proto.ModeHypervisor && a.mode != proto.ModeStorage && a.mode != proto.ModeInventory {
			continue
		}
		want := st.flowsOf(c)
		b, _ := json.Marshal(want)
		a.mu.Lock()
		same := a.flow == string(b) || a.flow == "" && len(want.Sources) == 0 && a.status != nil && a.status.NetFlow == nil
		now := a.status != nil && !a.flowBusy
		if now && !same {
			a.flowBusy = true
		}
		a.mu.Unlock()
		if same || !now {
			continue
		}
		go func() {
			ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
			defer cancel()
			err := a.call(ctx, proto.CmdNetFlow, want)
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.flowBusy = false; err == nil {
				a.flow = string(b)
			}
		}()
	}
}

// ---- the server ----

type flowView struct {
	*flowService
	Port    string       `json:"port"`
	Senders []flowSender `json:"senders"` // clients
	Known   []flowRouter `json:"known"`   // routers that can report too
}

type flowSender struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type flowRouter struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	On   bool   `json:"on"`
}

func (s *State) flowView(v *Service) *flowView {
	x := &flowView{flowService: v.Flow, Port: flowPort, Senders: []flowSender{}, Known: []flowRouter{}}
	for _, c := range s.Clients {
		if c.NetFlow != nil && c.NetFlow.On && c.NetFlow.Here {
			x.Senders = append(x.Senders, flowSender{c.ID, c.Name})
		}
	}
	x.Known = s.knownRouters(v.Flow.Routers)
	return x
}

// knownRouters are the MikroTik routers that this server can sign in to. on are those
// that it told to report.
func (s *State) knownRouters(on []string) []flowRouter {
	out := []flowRouter{}
	for _, l := range s.Switches {
		if l.Kind == switches.KindMikroTik {
			name := l.Address
			for _, d := range s.mapDevices() {
				if y, _ := s.loginOf(d); y != nil && y.ID == l.ID && d.Name != "" {
					name = d.Name
				}
			}
			out = append(out, flowRouter{l.ID, name, slices.Contains(on, l.ID)})
		}
	}
	return out
}

// flowNames are lines with the address and the name of each machine that may report.
func (s *State) flowNames() string {
	var b strings.Builder
	add := func(a, name string) {
		name = strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
				return r
			}
			return '-'
		}, name)
		if ip, err := netip.ParseAddr(a); err == nil && name != "" {
			fmt.Fprintf(&b, "%s %.60s\n", ip, name)
		}
	}
	for _, c := range s.Clients {
		if c.NetFlow != nil && c.NetFlow.On && c.NetFlow.Here {
			add(c.LastIP, c.Name)
		}
	}
	for _, d := range s.mapDevices() {
		add(d.Address, d.Name)
	}
	add(s.Settings.Router, "router")
	return b.String()
}

func (s *State) flowSetup(v *Service) (svc.Vars, error) {
	pw, err := s.unseal(v.App.Password)
	if err != nil {
		return nil, err
	}
	in, err := s.apacheSignIn(v)
	if err != nil {
		return nil, err
	}
	in["USER"], in["PASSWORD"], in["DAYS"], in["GB"], in["NAMES"] = v.App.User, pw, strconv.Itoa(v.Flow.Days), strconv.Itoa(v.Flow.GB), s.flowNames()
	return in, nil
}

// apacheSignIn is for a page that Apache itself protects with the LDAP server.
func (s *State) apacheSignIn(v *Service) (in svc.Vars, err error) {
	in = svc.Vars{"LDAP_URL": "", "LDAP_USER": "", "LDAP_PASSWORD": "", "GROUPS_ALLOWED": ""}
	l := s.ldap()
	if l == nil {
		return in, nil
	}
	if in["LDAP_PASSWORD"], err = s.unseal(v.Bind); err != nil {
		return nil, err
	}
	in["LDAP_USER"] = (&svc.Directory{Base: l.LDAP.Base}).Service(v.Kind)
	in["LDAP_URL"] = "ldaps://" + s.fqdn(l) + ":636/ou=people," + l.LDAP.Base + "?uid?one?(objectClass=posixAccount)"
	for _, r := range *v.rights() {
		in["GROUPS_ALLOWED"] += "cn=" + r.Group + ",ou=groups," + l.LDAP.Base + "\n"
	}
	return in, nil
}

// builtIn is the archive of a program that comes with this server.
func (s *Server) builtIn(kind string) (*os.File, error) {
	at, what := s.cfg.NFSen, "nfsen-ng, the program of the NetFlow server"
	if kind == svcNodeRED {
		at, what = s.cfg.NodeRED, "Node-RED"
	}
	f, err := os.Open(at)
	if err != nil {
		return nil, errors.New("this server was built without " + what)
	}
	return f, nil
}

// webClient opens the page of a service by its name, without asking our DNS.
func (s *State) webClient(v *Service) *http.Client {
	pool := x509.NewCertPool()
	if v.OwnCert {
		if p, err := x509.SystemCertPool(); err == nil {
			pool = p
		}
		pool.AppendCertsFromPEM([]byte(v.Cert))
	} else if s.ServiceCA != nil {
		pool.AppendCertsFromPEM([]byte(s.ServiceCA.Cert))
	}
	return &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: s.fqdn(v), MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, net.JoinHostPort(v.Address, "443"))
		}}}
}

// pingFlow tells whether the page opens with the local login, and the collector runs.
func (s *Server) pingFlow(ctx context.Context, st *State, v *Service) error {
	pw, err := st.unseal(v.App.Password)
	if err != nil {
		return err
	}
	c := st.webClient(v)
	r, err := http.NewRequestWithContext(ctx, "GET", "https://"+st.fqdn(v)+"/", nil)
	if err != nil {
		return err
	}
	r.SetBasicAuth(v.App.User, pw)
	a, err := c.Do(r)
	if err != nil {
		return err
	}
	defer a.Body.Close()
	b, err := io.ReadAll(io.LimitReader(a.Body, 4<<20))
	if err != nil {
		return err
	}
	if a.StatusCode == http.StatusUnauthorized {
		return errors.New("the web page refuses the local login")
	}
	if a.StatusCode != http.StatusOK || !bytes.Contains(b, []byte("nfsen-ng")) {
		return fmt.Errorf("the web page answers with %s", a.Status)
	}
	return s.inService(ctx, v, nil, "netflow-try")
}

// flowSeen asks the NetFlow server when it last heard from an address.
func (s *Server) flowSeen(ctx context.Context, v *Service, address string) (time.Time, error) {
	h, err := s.svc.containers()
	if err != nil {
		return time.Time{}, err
	}
	var at int64
	err = h.Script(ctx, v.ID, svc.Script(svc.Vars{"FROM": strings.ReplaceAll(address, ".", "-")}, "netflow-seen"), func(l string) {
		if x, ok := strings.CutPrefix(l, "SEEN "); ok {
			at, _ = strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		}
	})
	if at == 0 {
		return time.Time{}, err
	}
	return time.Unix(at, 0), err
}

// flowRouter tells a MikroTik router to report here, or to stop that.
func (s *Server) flowRouter(ctx context.Context, v *Service, login string, on bool) error {
	l := s.store.Get().switchLogin(login)
	if l == nil || l.Kind != switches.KindMikroTik {
		return errors.New("there is no such router")
	}
	return s.withSwitch(ctx, login, func(w switches.Switch) error {
		r, ok := w.(switches.FlowReporter)
		if !ok {
			return errors.New("this router can't report with NetFlow")
		}
		if err := r.ReportFlows(ctx, v.Address, flowPort, on); err != nil {
			return err
		}
		return s.store.Update(func(st *State) error {
			if x := st.service(v.ID); x != nil && x.Flow != nil {
				f := *x.Flow
				f.Routers = slices.DeleteFunc(slices.Clone(f.Routers), func(id string) bool { return id == login })
				if on {
					f.Routers = append(f.Routers, login)
				}
				x.Flow = &f
			}
			return nil
		})
	})
}

func (s *Server) flowRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("PUT /api/clients/{id}/netflow", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		var in ClientFlow
		if !found || !readJSON(w, r, &in) {
			return
		}
		if id == hostID {
			httpError(w, http.StatusBadRequest, errors.New("only clients report with NetFlow"))
			return
		}
		if !s.save(w, func(st *State) error {
			c := st.client(id)
			if c == nil {
				return errors.New("no such client")
			}
			if err := c.checkFlow(&in); err != nil {
				return err
			}
			c.NetFlow = &in
			return nil
		}) {
			return
		}
		what := "NetFlow turned off"
		if in.On {
			what = "NetFlow settings saved"
		}
		s.events.add(r.Context(), id, what, nil)
		s.followFlows(s.store.Get())
		s.svc.look()
		writeJSON(w, ok)
	})
	// NetFlow has no answers. So this sends something and then looks who has heard it.
	mux.HandleFunc("POST /api/clients/{id}/netflow/test", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		st := s.store.Get()
		c, a := st.client(id), s.hub.get(id)
		if c == nil || a == nil || id == hostID {
			httpError(w, http.StatusConflict, errOffline)
			return
		}
		want := st.flowsOf(c)
		if len(want.Sources) == 0 || len(want.Targets) == 0 {
			httpError(w, http.StatusConflict, errors.New("turn NetFlow on and save the settings first"))
			return
		}
		type line struct {
			Name  string `json:"name"`
			State string `json:"state"` // ok, bad or unknown
			Text  string `json:"text"`
		}
		out := []line{}
		err := s.send(r.Context(), id, proto.CmdNetFlowTry, want, 20*time.Second)
		refused := map[string]string{}
		if err != nil {
			for _, l := range strings.Split(err.Error(), "\n") {
				if t, why, ok := strings.Cut(l, " "); ok && slices.Contains(want.Targets, t) {
					refused[t] = why
				}
			}
			if len(refused) == 0 {
				httpError(w, http.StatusConflict, err)
				return
			}
		}
		v := st.flowServer()
		for _, t := range want.Targets {
			x := line{Name: t, State: "unknown", Text: "The reports were sent and not refused. NetFlow servers don't answer, so look there whether they arrive."}
			if why := refused[t]; why != "" {
				x.State, x.Text = "bad", why
			}
			if v != nil && t == net.JoinHostPort(v.Address, flowPort) {
				x.Name = v.name() + " of this server"
				if x.State != "bad" {
					at, err := s.flowSeen(r.Context(), v, a.ip)
					switch {
					case !s.svc.running(v.ID):
						x.State, x.Text = "bad", "it is not running"
					case err != nil:
						x.State, x.Text = "bad", err.Error()
					case at.IsZero():
						x.State, x.Text = "bad", "nothing has arrived there from this client"
					default:
						x.State, x.Text = "ok", "The reports arrive."
					}
				}
			}
			out = append(out, x)
		}
		s.events.add(r.Context(), id, "NetFlow tested", nil)
		writeJSON(w, out)
	})
	mux.HandleFunc("PUT /api/services/{id}/router", func(w http.ResponseWriter, r *http.Request) {
		v := s.store.Get().service(r.PathValue("id"))
		var in struct {
			Login string `json:"login"`
			On    bool   `json:"on"`
		}
		if v == nil || v.Kind != svcFlow && v.Kind != svcSyslog {
			httpError(w, http.StatusNotFound, errNoService)
			return
		}
		if !readJSON(w, r, &in) {
			return
		}
		if in.On && v.State != svcReady {
			httpError(w, http.StatusConflict, errors.New("the deployment is not finished"))
			return
		}
		what := "Stop the NetFlow reports of the router"
		if in.On {
			what = "Let the router report with NetFlow"
		}
		tell := s.flowRouter
		if v.Kind == svcSyslog {
			if tell, what = s.logRouter, "Stop the log messages of the router"; in.On {
				what = "Let the router send its log"
			}
		}
		ctx, t := s.events.begin(about(r.Context(), aboutService(v.ID)), 0, what)
		err := tell(ctx, v, in.Login, in.On)
		t.end(err)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, ok)
	})
}
