package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/agent"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/svc"
)

// containerHost is agent.Host, or a stand-in for the tests.
type containerHost interface {
	Run(ctx context.Context)
	Recovered() []string
	Start(ctx context.Context, in proto.StartCT) error
	Stop(ctx context.Context, id string, kill bool) error
	Status() []proto.CTStatus
	Running(id string) bool
	Ready(ctx context.Context, id string, patience time.Duration) error
	Script(ctx context.Context, id, script string, line func(string)) error
	Put(ctx context.Context, id, name string, r io.Reader) error
	Get(ctx context.Context, id, name string, w io.Writer) error
	Shell(id string) (net.Conn, error)
	Pipe(ctx context.Context, id string, in io.Reader, out io.Writer, name string, args ...string) error
}

// serviceHub is what happens with the services right now.
type serviceHub struct {
	mu    sync.Mutex
	host  containerHost // nil until the bridge is there
	busy  map[string]*serviceWork
	held  map[string]*Storage // writable because of a running container
	again map[string]retry
	kick  chan struct{}
	proxy *svc.Proxy
}

// serviceWork is the one thing that is being done with a service.
type serviceWork struct {
	What   string `json:"what"`
	Task   string `json:"task"`
	cancel context.CancelFunc
}

type retry struct {
	at    time.Time
	tries int
	why   string
}

func newServiceHub() serviceHub {
	return serviceHub{busy: map[string]*serviceWork{}, held: map[string]*Storage{}, again: map[string]retry{}, kick: make(chan struct{}, 1), proxy: svc.NewProxy()}
}

// proxyPort is where containers reach svc.Proxy.
const proxyPort = "3142"

var errNoContainers = errors.New("containers can't run on this server yet. Its network is being changed for them, or it has no LXC. Try again in a minute")

func (x *serviceHub) containers() (containerHost, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.host == nil {
		return nil, errNoContainers
	}
	return x.host, nil
}

func (x *serviceHub) running(id string) bool {
	h, err := x.containers()
	return err == nil && h.Running(id)
}

func (x *serviceHub) look() {
	select {
	case x.kick <- struct{}{}:
	default:
	}
}

// serviceTask does something with a service in the background, one thing at a
// time. after is called in the end, also when it failed.
func (s *Server) serviceTask(from context.Context, id, what string, stop bool, f func(ctx context.Context, t *work) error) (string, error) {
	x := &s.svc
	x.mu.Lock()
	defer x.mu.Unlock()
	if b := x.busy[id]; b != nil {
		return "", fmt.Errorf("wait until this is done: %s", b.What)
	}
	ctx, cancel := context.WithCancel(values(s.ctx, from))
	ctx, t := s.events.begin(about(ctx, aboutService(id)), 0, what)
	b := &serviceWork{What: what, Task: t.id, cancel: cancel}
	x.busy[id] = b
	if stop {
		t.stopWith(cancel)
	}
	st := s.store.Get()
	if v := st.service(id); v != nil {
		t.hide(st.serviceSecrets(v)...)
	}
	go func() {
		defer cancel()
		err := f(ctx, t)
		if err != nil && ctx.Err() != nil && s.ctx.Err() == nil {
			err = errCanceledTask
		}
		x.mu.Lock()
		delete(x.busy, id)
		x.mu.Unlock()
		t.end(err)
		x.look()
	}()
	return t.id, nil
}

// ---- start and stop ----

func (s *Server) startRequest(st *State, v *Service) (proto.StartCT, error) {
	t := st.template(v.Template)
	if t == nil {
		return proto.StartCT{}, errors.New("the container template of this service is gone")
	}
	for _, id := range []string{v.Storage, t.Storage} {
		x := st.storage(id)
		if x == nil {
			return proto.StartCT{}, errors.New("the storage of this service was removed")
		}
		if l := s.storage.Live(id); !l.Online {
			return proto.StartCT{}, fmt.Errorf("the storage %q is not available: %s", x.Name, l.Error)
		}
	}
	bytes := uint64(v.DiskGB) << 30
	var binds []proto.CTBind
	if v.Kind == svcTFTP { // so new boot files are there at once
		binds = []proto.CTBind{{From: s.cfg.TFTPDir, To: "srv/tftp"}}
	}
	return proto.StartCT{Binds: binds, ID: v.ID, Name: v.name(), Host: v.Host,
		Config: proto.CTConfig{Template: t.ID, Cores: v.Cores, MemoryMB: v.MemoryMB, NoScreen: true, NICs: []proto.CTNIC{{Adapter: st.Settings.Interface, MAC: v.MAC, VLAN: v.VLAN}},
			Disk: proto.VMDisk{Kind: proto.DiskFile, Storage: v.Storage, File: v.File, Format: "qcow2", Bytes: bytes}},
		Template: &proto.DiskSource{Label: "the container template", Local: filepath.Join(s.cfg.StorageDir, t.Storage), File: t.File, ReadOnly: true},
		Source:   &proto.DiskSource{Label: "the disk of " + v.name(), Local: filepath.Join(s.cfg.StorageDir, v.Storage), File: v.File, Format: "qcow2", Create: bytes},
	}, nil
}

func (s *Server) startService(ctx context.Context, id string) error {
	h, err := s.svc.containers()
	if err != nil {
		return err
	}
	if h.Running(id) {
		return nil
	}
	st := s.store.Get()
	v := st.service(id)
	if v == nil {
		return errNoService
	}
	in, err := s.startRequest(st, v)
	if err != nil {
		return err
	}
	if v.Kind == svcWazuh {
		s.manyMaps()
	}
	if err := s.holdFor(v); err != nil {
		return err
	}
	if err := h.Start(ctx, in); err != nil {
		s.releaseFor(id)
		return err
	}
	patience := 2 * time.Minute
	if v.Kind == svcWazuh {
		patience = 12 * time.Minute // its programs tell when they work, which takes long after a hard stop
	}
	return h.Ready(ctx, id, patience)
}

func (s *Server) stopService(ctx context.Context, id string) error {
	if v := s.store.Get().service(id); v != nil && v.boots() {
		s.bringBack(ctx, v.Kind, "its container was stopped")
	}
	h, err := s.svc.containers()
	if err != nil {
		return err
	}
	if h.Running(id) {
		if err := h.Stop(ctx, id, false); err != nil {
			return err
		}
		if err := s.wait(ctx, 2*time.Minute, errors.New("the container did not stop"), func() (bool, error) {
			return !h.Running(id) && !slices.ContainsFunc(h.Status(), func(c proto.CTStatus) bool { return c.ID == id && c.State != proto.CTStopped }), nil
		}); err != nil {
			return err
		}
	}
	s.releaseFor(id)
	return nil
}

// holdFor keeps the storage of a service writable while its container runs.
func (s *Server) holdFor(v *Service) error {
	x := &s.svc
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.held[v.ID] != nil {
		return nil
	}
	st := s.store.Get().storage(v.Storage)
	if st == nil {
		return errors.New("the storage of this service was removed")
	}
	if err := s.storage.hold(st); err != nil {
		return err
	}
	x.held[v.ID] = st
	return nil
}

func (s *Server) releaseFor(id string) {
	x := &s.svc
	x.mu.Lock()
	st := x.held[id]
	delete(x.held, id)
	x.mu.Unlock()
	if st != nil {
		if err := s.storage.release(st); err != nil {
			log.Printf("storage %s: %v", st.Name, err)
		}
		s.storage.Kick()
	}
}

var errNoService = errors.New("this service is not there any more")

// ---- keeping them as they should be ----

func (s *Server) watchServices() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		s.followFlows(s.store.Get())
		s.watchLogs(s.store.Get(), time.Now())
		s.lookAtServices()
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		case <-s.svc.kick:
		}
	}
}

// openHost starts to manage containers once the network is ready for them.
func (s *Server) openHost(st *State) bool {
	x := &s.svc
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.host != nil {
		return true
	}
	if !st.Settings.Bridge || s.cfg.Dev || agent.CanRun() != nil {
		return false
	}
	if _, err := net.InterfaceByName(agent.HostBridge); err != nil {
		return false
	}
	for _, m := range []string{"nf_tables", "nft_ct", "nft_reject_inet", "veth"} { // a container can't load them itself
		s.sys.run("modprobe", "-q", m)
	}
	h := agent.NewHost(st.Settings.Interface, x.look)
	for _, id := range h.Recovered() {
		if v := st.service(id); v != nil {
			s.storage.adopt(v.Storage)
			x.held[id] = st.storage(v.Storage)
		}
	}
	h.Recover() // before anybody sees them as stopped and gives their storage back
	x.host = h
	go h.Run(s.ctx)
	go s.serveProxy()
	return true
}

// serveProxy gives the containers a way to the package servers, see svc.Proxy.
func (s *Server) serveProxy() {
	l, err := net.Listen("tcp4", ":"+proxyPort)
	if err != nil {
		log.Printf("packages for services: %v", err)
		return
	}
	h := &http.Server{Handler: s.svc.proxy, ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 2 * time.Minute, ErrorLog: log.New(io.Discard, "", 0)}
	defer context.AfterFunc(s.ctx, func() { h.Close() })()
	h.Serve(l)
}

func (s *Server) lookAtServices() {
	st := s.store.Get()
	if len(st.Services) == 0 && s.svc.idle() || !s.openHost(st) {
		return
	}
	x := &s.svc
	s.releaseStopped()
	l := slices.Clone(st.Services)
	slices.SortStableFunc(l, func(a, b *Service) int { return b.rank() - a.rank() })
	for _, v := range l {
		if !v.boots() && s.bootWaits(st) {
			break // those that clients need to start come first
		}
		x.mu.Lock()
		busy, r := x.busy[v.ID] != nil, x.again[v.ID]
		x.mu.Unlock()
		if busy || v.State != svcReady || !v.On || time.Now().Before(r.at) {
			continue
		}
		running := x.running(v.ID)
		if !running {
			if _, err := s.startRequest(st, v); err != nil {
				x.failed(v.ID, err, 15*time.Second)
				continue
			}
			s.serviceTask(s.ctx, v.ID, "Start "+v.name(), false, func(ctx context.Context, t *work) error {
				return x.tried(v.ID, s.startService(ctx, v.ID))
			})
			continue
		}
		if l := s.unsettled(st, v); len(l) > 0 {
			s.serviceTask(s.ctx, v.ID, "Bring the settings into "+v.name(), false, func(ctx context.Context, t *work) error {
				return x.tried(v.ID, s.settle(ctx, v.ID))
			})
		} else if r.why != "" && x.host.Ready(s.ctx, v.ID, 0) == nil {
			x.forget(v.ID) // it only took longer
		}
	}
}

// rank is higher for a service that starts earlier.
func (v *Service) rank() int {
	if i := slices.Index(bootKinds, v.Kind); i >= 0 {
		return len(bootKinds) - i
	}
	return 0
}

// bootWaits tells whether one of bootKinds is still to start. One that failed is not waited for.
func (s *Server) bootWaits(st *State) bool {
	return slices.ContainsFunc(st.Services, func(v *Service) bool {
		if !v.boots() || v.State != svcReady || !v.On || s.svc.running(v.ID) && s.svc.working(v.ID) == nil {
			return false
		}
		s.svc.mu.Lock()
		defer s.svc.mu.Unlock()
		return s.svc.again[v.ID].tries == 0
	})
}

func (x *serviceHub) idle() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.host == nil || len(x.held) == 0
}

// releaseStopped gives back the storages of containers that ended by themselves.
func (s *Server) releaseStopped() {
	x := &s.svc
	x.mu.Lock()
	var gone []string
	for id := range x.held {
		if x.busy[id] == nil && !x.host.Running(id) && !slices.ContainsFunc(x.host.Status(), func(c proto.CTStatus) bool { return c.ID == id && c.State != proto.CTStopped }) {
			gone = append(gone, id)
		}
	}
	x.mu.Unlock()
	for _, id := range gone {
		s.releaseFor(id)
	}
}

// failed waits longer and longer before the next try.
func (x *serviceHub) failed(id string, err error, first time.Duration) {
	x.mu.Lock()
	defer x.mu.Unlock()
	r := x.again[id]
	r.tries++
	r.at, r.why = time.Now().Add(min(first<<min(r.tries-1, 10), 30*time.Minute)), err.Error()
	x.again[id] = r
}

func (x *serviceHub) tried(id string, err error) error {
	if err != nil {
		x.failed(id, err, time.Minute)
		return err
	}
	x.forget(id)
	return nil
}

func (x *serviceHub) forget(id string) {
	x.mu.Lock()
	delete(x.again, id)
	x.mu.Unlock()
	x.look()
}

// ---- what is in the container ----

// Parts of the settings that go into a container, in this order.
var serviceParts = []struct{ key, what string }{
	{"net", "Set the name and the address"}, {"zone", "Set the time zone"}, {"access", "Set the local login and the firewall"},
	{"cert", "Install the certificate"}, {"ldap", "Connect the sign-in with LDAP"}, {"app", "Set up the program"},
	{"mqtt", "Connect with the MQTT broker"}, {"syslog", "Connect with the syslog server"}, {"wazuh", "Install or remove the Wazuh agent"},
	{"cef", "Teach Wazuh the messages of UniFi and MikroTik"},
}

// wanted says by a short digest what each part should be.
func (s *State) wanted(v *Service) map[string]string {
	c := s.Settings
	sum := func(l ...any) string { return digest(append(l, s.ServiceKey)...) }
	open := func(b []byte) string { p, _ := s.unseal(b); return p }
	ca := ""
	if s.ServiceCA != nil {
		ca = s.ServiceCA.Cert
	}
	out := map[string]string{
		"net":    sum(v.Address, prefixBits(c.Address), c.Router, c.IP(), c.Domain, v.Host),
		"zone":   sum(s.zone().String()),
		"access": sum(v.Linux.User, open(v.Linux.Password), s.openPorts(v)),
		"cert":   sum(v.Cert, open(v.CertKey), ca),
	}
	var conn any
	if l := s.ldap(); l != nil && v.Kind != svcLDAP {
		conn = []any{l.ID, l.Created, s.fqdn(l), l.LDAP.Base, open(v.Bind), ca}
	}
	if v.kind().LDAP {
		out["ldap"] = sum(conn)
	}
	switch v.Kind {
	case svcLDAP:
		out["app"] = sum(open(v.App.Password))
	case svcGLPI:
		out["app"] = sum(s.fqdn(v), v.App.User, open(v.App.Password), open(v.GLPI.Password), open(v.GLPI.Token), v.GLPI.Rights, c.IP(), conn, s.wikiURL())
	case svcWiki:
		out["app"] = sum(s.wikiConfig(v), open(v.App.Password), s.wikiLinks(v), s.glpiURL())
	case svcWazuh:
		out["app"] = sum(s.fqdn(v), v.Address, v.App.User, open(v.App.Password), v.Wazuh.Rights, v.MemoryMB, conn)
	}
	if v.Kind == svcFlow {
		out["app"] = sum(s.fqdn(v), open(v.App.Password), v.Flow.Days, v.Flow.GB, v.Flow.Rights, s.flowNames(), conn)
	}
	if v.Kind == svcMQTT {
		in, err := s.mqttSetup(v)
		out["app"] = sum(in, err != nil)
	}
	if v.Kind == svcNodeRED {
		in, err := s.nodeSetup(v)
		out["app"] = sum(in, err != nil, ca)
	}
	if v.Kind == svcHome {
		in, err := s.homeSetup(v)
		out["app"] = sum(in, err != nil, ca)
	}
	if u := v.mqttUser(); u != "" {
		out["mqtt"] = "" // nothing to connect with
		if l, err := s.mqttLogin(u); l != nil || err != nil {
			out["mqtt"] = sum(l, err != nil, ca)
		}
	}
	if v.Kind == svcZabbix {
		out["app"] = sum(s.fqdn(v), open(v.App.Password), open(v.Zabbix.Password), v.Zabbix.Days, v.Zabbix.Years, v.Zabbix.Rights, conn)
	}
	if v.Kind == svcSyslog {
		out["app"] = sum(s.syslogSetup(v))
	} else {
		out["syslog"] = "" // not connected, which is how a service begins
		if in := s.logClient(v); in != nil {
			out["syslog"] = sum(in)
		}
	}
	if v.Kind != svcWazuh {
		out["wazuh"] = "" // not there, which is how a service begins
		// The one of the syslog server also reads what other devices sent.
		if w := s.wazuh(); w != nil && !v.kind().Closed && (w.Wazuh.Services || v.Kind == svcSyslog) {
			out["wazuh"] = sum(w.ID, w.Created, s.fqdn(w), w.Version)
		}
	} else if s.syslog() != nil {
		out["cef"] = sum(svc.WazuhCEF())
	}
	return out
}

// unsettled lists the parts that are not in the container yet. Parts that need
// the LDAP server wait until that runs.
func (s *Server) unsettled(st *State, v *Service) (out []string) {
	want := st.wanted(v)
	for _, p := range serviceParts {
		if w, ok := want[p.key]; ok && v.Applied[p.key] != w {
			if l := st.ldap(); l != nil && v.Kind != svcLDAP && (p.key == "ldap" || p.key == "app") && !s.svc.running(l.ID) {
				continue
			}
			if b := st.mqtt(); p.key == "mqtt" && w != "" && !s.svc.running(b.ID) {
				continue
			}
			if l := st.syslog(); p.key == "syslog" && w != "" && !s.svc.running(l.ID) {
				continue
			}
			if x := st.wazuh(); p.key == "wazuh" && w != "" && (!s.svc.running(x.ID) || x.Wazuh.agent(false) == nil) {
				continue
			}
			out = append(out, p.key)
		}
	}
	return out
}

// settle brings what changed into a running container.
func (s *Server) settle(ctx context.Context, id string) error {
	if err := s.store.Update(func(st *State) error {
		v := st.service(id)
		if v == nil {
			return errNoService
		}
		return st.certify(v, time.Now())
	}); err != nil {
		return err
	}
	st := s.store.Get()
	for _, key := range s.unsettled(st, st.service(id)) {
		if err := s.applyPart(ctx, id, key); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) applyPart(ctx context.Context, id, key string) (err error) {
	st := s.store.Get()
	v := st.service(id)
	if v == nil {
		return errNoService
	}
	i := slices.IndexFunc(serviceParts, func(p struct{ key, what string }) bool { return p.key == key })
	ctx, t := s.events.begin(ctx, 0, serviceParts[i].what)
	defer func() { t.end(err) }()
	want := st.wanted(v)[key]
	open := func(b []byte) string {
		p, e := st.unseal(b)
		err = errors.Join(err, e)
		return p
	}
	switch key {
	case "net":
		vars := s.netVars(st, v)
		vars["ADDRESS_ONLY"] = "1"
		err = s.inService(ctx, v, vars, "prepare")
		if err == nil && v.Kind == svcGLPI {
			err = s.inService(ctx, v, svc.Vars{"NAME": st.fqdn(v), "ARCHIVE": "", "PROXY": ""}, "glpi")
		}
		if err == nil && (v.Kind == svcWiki || v.Kind == svcFlow || v.Kind == svcNodeRED || v.Kind == svcHome || v.Kind == svcZabbix) {
			err = s.installProgram(ctx, st, v, nil)
		}
	case "zone":
		err = s.inService(ctx, v, svc.Vars{"ZONE": st.zone().String()}, "zone")
	case "access":
		if vars := (svc.Vars{"USER": v.Linux.User, "PASSWORD": open(v.Linux.Password), "PORTS": st.openPorts(v), "CLOSED": v.closed()}); err == nil {
			err = s.inService(ctx, v, vars, "access")
		}
	case "cert":
		if vars := (svc.Vars{"CERT": v.Cert, "KEY": open(v.CertKey), "CA": st.ServiceCA.Cert}); err == nil {
			err = s.inService(ctx, v, vars, "cert")
		}
	case "ldap":
		l := st.ldap()
		if l == nil {
			err = s.inService(ctx, v, nil, "leave")
			break
		}
		pw := open(v.Bind)
		d, derr := st.directory()
		if err = errors.Join(err, derr); err != nil {
			break
		}
		if err = d.PutService(v.Kind, pw); err != nil {
			break
		}
		defer s.packages(st, v)()
		err = s.inService(ctx, v, svc.Vars{"LDAP_HOST": st.fqdn(l), "LDAP_BASE": l.LDAP.Base, "LDAP_USER": d.Service(v.Kind), "LDAP_PASSWORD": pw, "PROXY": s.proxyURL(st)}, "join")
	case "app":
		if v.boots() {
			err = s.pushBoot(ctx, st, v)
			break
		}
		if v.Kind == svcLDAP {
			if pw := open(v.App.Password); err == nil {
				err = s.inService(ctx, v, svc.Vars{"ADMIN_PASSWORD": pw}, "ldap-password")
			}
			break
		}
		if v.Kind == svcWazuh {
			var vars svc.Vars
			if vars, err = st.wazuhSetup(v); err == nil {
				err = s.inService(ctx, v, vars, "wazuh-setup")
			}
			break
		}
		if v.Kind == svcWiki {
			if in, e := st.wikiSetup(v); e != nil {
				err = e
			} else {
				err = s.inService(ctx, v, in, "wiki-setup")
			}
			break
		}
		if v.Kind == svcFlow {
			if in, e := st.flowSetup(v); e != nil {
				err = e
			} else {
				err = s.inService(ctx, v, in, "netflow-setup")
			}
			break
		}
		if v.Kind == svcNodeRED {
			if in, e := st.nodeSetup(v); e != nil {
				err = e
			} else {
				err = s.inService(ctx, v, in, "nodered-setup")
			}
			break
		}
		if v.Kind == svcHome {
			if in, e := st.homeSetup(v); e != nil {
				err = e
			} else {
				err = s.inService(ctx, v, in, "home-talk", "home-setup")
			}
			break
		}
		if v.Kind == svcSyslog {
			err = s.inService(ctx, v, st.syslogSetup(v), "syslog-setup")
			break
		}
		if v.Kind == svcMQTT {
			if in, e := st.mqttSetup(v); e != nil {
				err = e
			} else {
				err = s.inService(ctx, v, in, "mqtt-setup")
			}
			break
		}
		if v.Kind == svcZabbix {
			var vars svc.Vars
			if vars, err = st.zabbixVars(v); err == nil {
				err = s.inService(ctx, v, vars, "zabbix-setup")
			}
			if err == nil {
				err = s.setUpZabbix(ctx, st, v)
			}
			break
		}
		var set []byte
		if set, err = st.glpiSetup(v); err == nil {
			err = s.inService(ctx, v, svc.Vars{"SETUP": svc.GLPISetup(), "SETTINGS": string(set)}, "glpi-setup")
		}
		if err == nil && v.State == svcReady {
			err = s.fillGLPI(ctx, id, false)
		}
	}
	if key == "mqtt" && want != "" {
		err = s.connectMQTT(ctx, st, v)
	}
	if key == "syslog" {
		err = s.connectSyslog(ctx, st, v)
	}
	if key == "cef" {
		err = s.inService(ctx, v, svc.Vars{"PROGRAM": svc.WazuhCEF()}, "wazuh-syslog")
	}
	if key == "wazuh" {
		err = s.agentPart(ctx, st, v, want != "")
	}
	if err != nil {
		return err
	}
	return s.markPart(id, key, want)
}

func (s *Server) netVars(st *State, v *Service) svc.Vars {
	c := st.Settings
	return svc.Vars{"ADDRESS": v.Address, "PREFIX": prefixBits(c.Address), "GATEWAY": c.Router, "DNS": c.IP(), "DOMAIN": c.Domain, "HOST": v.Host, "PROXY": s.proxyURL(st)}
}

func (s *Server) proxyURL(st *State) string {
	return "http://" + net.JoinHostPort(st.Settings.IP(), proxyPort)
}

// packages lets a container load the packages of its system until the result is called.
func (s *Server) packages(st *State, v *Service) func() {
	hosts := v.kind().System.Mirrors
	if v.Kind == svcWazuh {
		hosts = append(slices.Clone(hosts), "packages.wazuh.com")
	}
	return s.svc.proxy.Allow(v.Address, hosts...)
}

// inService runs scripts of internal/svc in the container. What they say about
// their progress is shown in the task.
func (s *Server) inService(ctx context.Context, v *Service, vars svc.Vars, parts ...string) error {
	h, err := s.svc.containers()
	if err != nil {
		return err
	}
	return h.Script(ctx, v.ID, svc.Script(vars, parts...), func(l string) {
		if what, ok := strings.CutPrefix(l, "STEP "); ok {
			s.svc.at(s, v.ID, what)
		} else if n, ok := strings.CutPrefix(l, "VERSION "); ok && len(n) < 40 {
			s.store.Update(func(st *State) error {
				if v := st.service(v.ID); v != nil {
					v.Version = strings.TrimSpace(n)
				}
				return nil
			})
		}
	})
}

// at shows what a script does now.
func (x *serviceHub) at(s *Server, id, what string) {
	x.mu.Lock()
	b := x.busy[id]
	x.mu.Unlock()
	if b != nil {
		(&work{l: s.events, id: b.Task}).with(func(e *entry) { e.Step = what })
	}
}

// directory is the LDAP server of this server.
func (s *State) directory() (*svc.Directory, error) {
	l := s.serviceOf(svcLDAP)
	if l == nil || s.ServiceCA == nil {
		return nil, errors.New("there is no LDAP server. Deploy it first, under Server > Deployments > Server services")
	}
	pw, err := s.unseal(l.App.Password)
	if err != nil {
		return nil, err
	}
	return &svc.Directory{Address: l.Address, Name: s.fqdn(l), Base: l.LDAP.Base, CA: s.ServiceCA.Cert, Admin: pw}, nil
}

// glpiSetup is what glpi-setup.php reads.
func (s *State) glpiSetup(v *Service) ([]byte, error) {
	var err error
	open := func(b []byte) string {
		p, e := s.unseal(b)
		err = errors.Join(err, e)
		return p
	}
	in := m{
		"first": v.State == svcDeploying, "url": "https://" + s.fqdn(v),
		"admin": m{"user": v.App.User, "password": open(v.App.Password)},
		"api":   m{"user": apiUser, "password": open(v.GLPI.Password), "token": open(v.GLPI.Token), "address": s.Settings.IP()},
		"ldap":  nil, "wiki": s.wikiURL(),
	}
	if l := s.ldap(); l != nil {
		d, derr := s.directory()
		if derr != nil {
			return nil, derr
		}
		rights := v.GLPI.Rights
		if len(rights) == 0 {
			rights = glpiRights
		}
		in["ldap"] = m{"host": s.fqdn(l), "base": l.LDAP.Base, "user": d.Service(v.Kind), "password": open(v.Bind), "rights": rights}
	}
	b, jerr := json.Marshal(in)
	return b, cmp.Or(err, jerr)
}
