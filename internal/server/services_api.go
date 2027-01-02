package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/richardjenniss/orchestration-server/internal/agent"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/svc"
)

type serviceView struct {
	ID       string       `json:"id"`
	Kind     string       `json:"kind"`
	Name     string       `json:"name"`
	Host     string       `json:"host"`
	FQDN     string       `json:"fqdn"`
	URL      string       `json:"url,omitempty"`
	Address  string       `json:"address"`
	MAC      string       `json:"mac"`
	VLAN     int          `json:"vlan"`
	Cores    int          `json:"cores"`
	MemoryMB int          `json:"memoryMb"`
	DiskGB   int          `json:"diskGb"`
	Storage  string       `json:"storage"`
	State    string       `json:"state"`
	Error    string       `json:"error"`
	Waiting  string       `json:"waiting"` // why it does not run, or lacks its newest settings
	On       bool         `json:"on"`
	Version  string       `json:"version"`
	Created  time.Time    `json:"created"`
	Updated  time.Time    `json:"updated,omitzero"`
	Base     string       `json:"base,omitempty"`
	Rights   []groupRight `json:"rights,omitempty"`
	Wiki     *wikiService `json:"wiki,omitempty"`
	Flow     *flowView    `json:"netflow,omitempty"`
	Zabbix   *zabbixView  `json:"zabbix,omitempty"`
	MQTT     *mqttView    `json:"mqtt,omitempty"`
	Node     *nodeService `json:"nodered,omitempty"`
	Home     *homeService `json:"home,omitempty"`
	Syslog   *syslogView  `json:"syslog,omitempty"`
	LDAP     bool         `json:"ldap"` // people from the LDAP server sign in
	OwnCert  bool         `json:"ownCert"`
	// Agents is for Wazuh.
	Agents   *wazuhView `json:"agents,omitempty"`
	CertEnds time.Time  `json:"certEnds,omitzero"`
	// Restart is set when it runs with other hardware than it should have.
	Restart bool            `json:"restart"`
	Busy    *serviceWork    `json:"busy"`
	Status  *proto.CTStatus `json:"status"`
}

type servicesView struct {
	Services []serviceView `json:"services"`
	Problem  string        `json:"problem"` // why containers can't run here
	LDAP     string        `json:"ldap"`    // ID of a ready LDAP server
	SignIn   bool          `json:"signIn"`  // this server itself asks it
	GLPI     bool          `json:"glpi"`    // a GLPI server is set up already
	// Suggestions for a new one.
	Address  string                    `json:"address"`
	Hosts    map[string]string         `json:"hosts"`
	Sizes    map[string]map[string]int `json:"sizes"`
	MemoryMB uint64                    `json:"memoryMb"` // of the server
	FreeMB   uint64                    `json:"freeMb"`
	LeftOut  []svc.Exception           `json:"leftOut"`
	Profiles map[string][]string       `json:"profiles"` // by kind
	Rights   map[string][]groupRight   `json:"rights"`
}

// serviceBrief is what the list of machines shows of a service.
type serviceBrief struct {
	ID     string          `json:"id"`
	Kind   string          `json:"kind"`
	Name   string          `json:"name"`
	State  string          `json:"state"`
	On     bool            `json:"on"`
	URL    string          `json:"url"`
	Status *proto.CTStatus `json:"status"`
	Busy   *serviceWork    `json:"busy"`
}

func (s *Server) serviceStatus() (l []proto.CTStatus) {
	if h, err := s.svc.containers(); err == nil {
		l = h.Status()
	}
	return l
}

func (x *serviceHub) working(id string) *serviceWork {
	x.mu.Lock()
	defer x.mu.Unlock()
	if b := x.busy[id]; b != nil {
		y := *b
		return &y
	}
	return nil
}

func (s *Server) serviceBriefs(st *State) []serviceBrief {
	out := []serviceBrief{}
	if len(st.Services) == 0 {
		return out
	}
	status := s.serviceStatus()
	for _, v := range st.Services {
		x := serviceBrief{ID: v.ID, Kind: v.Kind, Name: v.name(), State: v.State, On: v.On, Busy: s.svc.working(v.ID)}
		if v.kind().HTTPS {
			x.URL = "https://" + st.fqdn(v)
		}
		for _, c := range status {
			if c.ID == v.ID {
				x.Status = &c
			}
		}
		out = append(out, x)
	}
	return out
}

func (s *Server) servicesView() servicesView {
	st := s.store.Get()
	mi := memInfo()
	out := servicesView{Services: []serviceView{}, SignIn: st.LDAPSignIn, GLPI: st.GLPI != nil, Address: st.freeAddress(), Hosts: map[string]string{}, Sizes: map[string]map[string]int{},
		MemoryMB: mi["MemTotal"] >> 20, FreeMB: mi["MemAvailable"] >> 20, LeftOut: svc.LeftOut, Profiles: map[string][]string{}, Rights: map[string][]groupRight{}}
	if err := agent.CanRun(); err != nil && !s.cfg.Dev {
		out.Problem = err.Error()
	}
	if l := st.ldap(); l != nil {
		out.LDAP = l.ID
	}
	for k, x := range serviceKinds {
		out.Hosts[k], out.Sizes[k] = x.Host, map[string]int{"cores": x.Cores, "memoryMb": x.MemoryMB, "diskGb": x.DiskGB}
		if len(x.Profiles) > 0 {
			out.Profiles[k], out.Rights[k] = x.Profiles, x.Rights
		}
	}
	status := s.serviceStatus()
	for _, v := range st.Services {
		x := serviceView{ID: v.ID, Kind: v.Kind, Name: v.name(), Host: v.Host, FQDN: st.fqdn(v), Address: v.Address, MAC: v.MAC, VLAN: v.VLAN, Cores: v.Cores, MemoryMB: v.MemoryMB, DiskGB: v.DiskGB, Storage: v.Storage,
			State: v.State, Error: v.Error, On: v.On, Version: v.Version, Created: v.Created, Updated: v.Updated, OwnCert: v.OwnCert, LDAP: v.Kind != svcLDAP && out.LDAP != "", CertEnds: svc.Pair{Cert: v.Cert}.Ends()}
		if v.kind().HTTPS {
			x.URL = "https://" + x.FQDN
		}
		if v.LDAP != nil {
			x.Base = v.LDAP.Base
		}
		if r := v.rights(); r != nil {
			x.Rights = *r
		}
		if v.Wazuh != nil {
			x.Agents = st.wazuhView(v)
		}
		x.Wiki, x.Node, x.Home = v.Wiki, v.Node, v.Home
		if v.Flow != nil {
			x.Flow = st.flowView(v)
		}
		if v.Syslog != nil {
			x.Syslog = s.syslogView(st, v)
		}
		if v.Zabbix != nil {
			x.Zabbix = s.zabbixView(st, v)
		}
		if v.MQTT != nil {
			x.MQTT = st.mqttView(v)
		}
		for _, c := range status {
			if c.ID == v.ID {
				x.Status = &c
				if n := c.Config; n != nil && c.State == proto.CTRunning {
					x.Restart = n.Cores != v.Cores || n.MemoryMB != v.MemoryMB || len(n.NICs) != 1 || n.NICs[0].VLAN != v.VLAN
				}
			}
		}
		x.Busy = s.svc.working(v.ID)
		s.svc.mu.Lock()
		x.Waiting = s.svc.again[v.ID].why
		s.svc.mu.Unlock()
		out.Services = append(out.Services, x)
	}
	return out
}

func newService(kind string) *Service {
	k := serviceKinds[kind]
	v := &Service{ID: "s" + randomHex(4), Kind: kind, MAC: newMAC(), Cores: k.Cores, MemoryMB: k.MemoryMB, DiskGB: k.DiskGB, State: svcDeploying, On: true, Created: time.Now(), Linux: sealedLogin{User: svc.LocalUser}, App: sealedLogin{User: svc.LocalUser}}
	switch kind {
	case svcLDAP:
		v.LDAP = &ldapService{}
	case svcGLPI:
		v.GLPI = &glpiService{Rights: slices.Clone(k.Rights)}
	case svcWazuh:
		v.App.User = wazuhAdmin
		v.Wazuh = &wazuhService{Rights: slices.Clone(k.Rights), Services: true}
	case svcWiki:
		v.Wiki = &wikiService{Title: "Intranet", Rights: slices.Clone(k.Rights)}
	case svcFlow:
		v.Flow = &flowService{Days: 30, GB: 20, Rights: slices.Clone(k.Rights)}
	case svcSyslog:
		v.Syslog = &syslogService{Days: 90, GB: 40, Silent: 24, Nets: []string{}}
	case svcZabbix:
		v.Zabbix = newZabbix()
	case svcHome:
		v.Home = &homeService{Rights: slices.Clone(k.Rights)}
	case svcNodeRED:
		v.Node = &nodeService{Rights: slices.Clone(k.Rights)}
	case svcMQTT:
		v.MQTT = &mqttService{Plain: true, Devices: []mqttDevice{}}
	}
	return v
}

// addService checks a new service and saves it. Its passwords are made here.
func (s *Server) addService(v *Service, host, address string) error {
	if err := agent.CanRun(); err != nil && !s.cfg.Dev {
		return err
	}
	if err := v.checkSize(); err != nil {
		return err
	}
	if total := memInfo()["MemTotal"] >> 20; total > 0 && uint64(v.MemoryMB) > total*9/10 {
		return fmt.Errorf("this server has only %d MB of memory", total)
	}
	if err := s.roomBeside(v.MemoryMB, 0); err != nil {
		return err
	}
	if err := s.diskPlace(v.Storage); err != nil {
		return err
	}
	return s.store.Update(func(st *State) error {
		if x := st.serviceOf(v.Kind); x != nil {
			return fmt.Errorf("there is one %s on this server already", x.name())
		}
		v.Host = strings.ToLower(strings.TrimSpace(host))
		if err := st.checkHost(v, v.Host); err != nil {
			return err
		}
		a, err := st.serviceAddress(v, address)
		if err != nil {
			return err
		}
		v.Address, v.File = a, path.Join("containers", serviceBackups, v.Host+"-"+v.ID+".qcow2")
		if v.LDAP != nil {
			if v.LDAP.Base == "" {
				v.LDAP.Base = svc.BaseOf(st.Settings.Domain)
			}
			v.App.User = "cn=admin," + v.LDAP.Base
		}
		if err := st.fillSecrets(v); err != nil {
			return err
		}
		if err := st.certify(v, time.Now()); err != nil {
			return err
		}
		st.logsMoved("", "", v.Address)
		st.Services = append(st.Services, v)
		return nil
	})
}

// diskPlace tells whether the disk of a container can be on a storage.
func (s *Server) diskPlace(id string) error {
	x := s.store.Get().storage(id)
	if x == nil || !x.forFiles() {
		return errors.New("choose a storage of this server for the disk. Add one under Storage first, for example a USB drive")
	}
	if l := s.storage.Live(id); !l.Online {
		return fmt.Errorf("storage %q is not available: %s", x.Name, l.Error)
	}
	if isFAT(filepath.Join(s.cfg.StorageDir, id)) {
		return errors.New("this drive has the FAT32 format, which can't hold files of 4 GB or more. Choose another one")
	}
	return nil
}

func (s *Server) serviceRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	bad := func(w http.ResponseWriter, err error) { httpError(w, http.StatusBadRequest, err) }
	find := func(w http.ResponseWriter, r *http.Request) *Service {
		v := s.store.Get().service(r.PathValue("id"))
		if v == nil {
			httpError(w, http.StatusNotFound, errNoService)
		}
		return v
	}
	answer := func(w http.ResponseWriter, task string, err error) {
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]string{"task": task})
	}
	mux.HandleFunc("GET /api/services", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, s.servicesView()) })

	mux.HandleFunc("POST /api/services", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Kind, Host, Address, Storage string
			Cores, MemoryMB, DiskGB      int
			Password                     string // of the program's local login. Empty: a random one
			Archive                      *fileRef
			Rights                       []groupRight
			Services                     *bool // Wazuh: the other services get its agent
			Wiki                         *wikiService
			NetFlow                      *flowService
			Syslog                       *syslogService
			Zabbix                       *zabbixService
			MQTT                         *struct{ Plain bool }
			NodeRED                      *struct{ Open bool }
			Home                         *struct{ Release string }
			First                        *struct{ User, First, Last, Mail, Password string }
		}
		if !readJSON(w, r, &in) {
			return
		}
		if serviceKinds[in.Kind].Name == "" {
			bad(w, errors.New("unknown service"))
			return
		}
		v := newService(in.Kind)
		v.Cores, v.MemoryMB, v.DiskGB, v.Storage, v.Archive = cmp.Or(in.Cores, v.Cores), cmp.Or(in.MemoryMB, v.MemoryMB), cmp.Or(in.DiskGB, v.DiskGB), in.Storage, in.Archive
		var err error
		if in.Password != "" {
			err = checkAppPassword(in.Kind, in.Password)
		}
		if err == nil && len(in.Rights) > 0 && v.rights() != nil {
			*v.rights(), err = in.Rights, checkRights(v.Kind, in.Rights)
		}
		if in.Services != nil && v.Wazuh != nil {
			v.Wazuh.Services = *in.Services
		}
		if err == nil && in.Wiki != nil && v.Wiki != nil {
			v.Wiki.Title, v.Wiki.Open = in.Wiki.Title, in.Wiki.Open
			err = v.Wiki.check()
		}
		if err == nil && in.NetFlow != nil && v.Flow != nil {
			v.Flow.Days, v.Flow.GB = in.NetFlow.Days, in.NetFlow.GB
			err = v.Flow.check(v.DiskGB)
		}
		if err == nil && in.Syslog != nil && v.Syslog != nil {
			v.Syslog = v.Syslog.with(in.Syslog)
			err = v.Syslog.check(v.DiskGB)
		}
		if err == nil && in.Zabbix != nil && v.Zabbix != nil {
			v.Zabbix = v.Zabbix.with(in.Zabbix)
			err = v.Zabbix.check()
		}
		if in.MQTT != nil && v.MQTT != nil {
			v.MQTT.Plain = in.MQTT.Plain
		}
		if in.NodeRED != nil && v.Node != nil {
			v.Node.Open = in.NodeRED.Open
		}
		if err == nil && in.Home != nil && v.Home != nil {
			v.Home.Release = in.Home.Release
			err = v.Home.check()
		}
		if err == nil && in.Archive != nil {
			if err = checkFilePath(in.Archive.File); err == nil && s.store.Get().storage(in.Archive.Storage) == nil {
				err = errNoFile
			}
		}
		if err == nil && in.Kind == svcLDAP {
			if in.First == nil {
				err = errors.New("enter your own account, which signs in from then on")
			} else {
				p := svc.Person{User: in.First.User, First: in.First.First, Last: in.First.Last, Mail: in.First.Mail}
				if err = p.Check(); err == nil {
					err = svc.CheckPassword(in.First.Password)
				}
				v.First = &firstPerson{Person: p}
			}
		}
		if err == nil {
			var a string
			if a, err = s.store.Get().serviceAddress(v, in.Address); err == nil {
				err = s.addressFree(r.Context(), a, v.MAC)
			}
		}
		if err != nil {
			bad(w, err)
			return
		}
		if err := s.store.Update(func(st *State) (err error) {
			if in.Password != "" {
				v.App.Password, err = st.seal(in.Password)
			}
			if err == nil && v.First != nil {
				v.First.Password, err = st.seal(in.First.Password)
			}
			return err
		}); err != nil {
			bad(w, err)
			return
		}
		if err := s.addService(v, in.Host, in.Address); err != nil {
			bad(w, err)
			return
		}
		s.changed()
		task, err := s.deployService(r.Context(), v.ID)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]string{"id": v.ID, "task": task})
	})

	mux.HandleFunc("PUT /api/services/{id}", func(w http.ResponseWriter, r *http.Request) {
		v := find(w, r)
		var in struct {
			Host, Address   string
			Cores, MemoryMB int
			Rights          []groupRight
			Services        *bool
			Wiki            *wikiService
			NetFlow         *flowService
			Syslog          *syslogService
			Zabbix          *zabbixService
			MQTT            *struct{ Plain bool }
			NodeRED         *struct{ Open bool }
			Home            *struct{ Release string }
		}
		if v == nil || !readJSON(w, r, &in) {
			return
		}
		if a, err := s.store.Get().serviceAddress(v, in.Address); err == nil && a != v.Address {
			if err := s.addressFree(r.Context(), a, v.MAC); err != nil {
				bad(w, err)
				return
			}
		}
		if err := s.roomBeside(in.MemoryMB, v.MemoryMB); err != nil && in.MemoryMB > v.MemoryMB {
			bad(w, err)
			return
		}
		if s.save(w, func(st *State) error {
			v := st.service(v.ID)
			if v == nil {
				return errNoService
			}
			if v.State != svcReady {
				return errors.New("wait until the deployment is over")
			}
			in.Host = strings.ToLower(strings.TrimSpace(in.Host))
			if err := errors.Join(st.checkHost(v, in.Host), checkRights(v.Kind, in.Rights)); err != nil {
				return err
			}
			a, err := st.serviceAddress(v, in.Address)
			if err != nil {
				return err
			}
			if v.OwnCert && in.Host != v.Host {
				return errors.New("its own certificate is for the name it has now. Remove the certificate first")
			}
			if a != v.Address {
				st.logsMoved(v.Address, v.Host, a)
			}
			v.Host, v.Address, v.Cores, v.MemoryMB = in.Host, a, in.Cores, in.MemoryMB
			if r := v.rights(); r != nil {
				*r = in.Rights
			}
			if in.Services != nil && v.Wazuh != nil {
				v.Wazuh.Services = *in.Services
			}
			if v.Wiki != nil && in.Wiki != nil {
				v.Wiki.Title, v.Wiki.Open = in.Wiki.Title, in.Wiki.Open
				if err := v.Wiki.check(); err != nil {
					return err
				}
			}
			if v.Flow != nil && in.NetFlow != nil {
				v.Flow.Days, v.Flow.GB = in.NetFlow.Days, in.NetFlow.GB
				if err := v.Flow.check(v.DiskGB); err != nil {
					return err
				}
			}
			if v.Syslog != nil && in.Syslog != nil {
				v.Syslog = v.Syslog.with(in.Syslog)
				if err := v.Syslog.check(v.DiskGB); err != nil {
					return err
				}
			}
			if v.Zabbix != nil && in.Zabbix != nil {
				v.Zabbix = v.Zabbix.with(in.Zabbix)
				if err := v.Zabbix.check(); err != nil {
					return err
				}
			}
			if v.MQTT != nil && in.MQTT != nil {
				q := *v.MQTT
				q.Plain = in.MQTT.Plain
				v.MQTT = &q
			}
			if v.Node != nil && in.NodeRED != nil {
				v.Node.Open = in.NodeRED.Open
			}
			if v.Home != nil && in.Home != nil {
				v.Home.Release = in.Home.Release
				if err := v.Home.check(); err != nil {
					return err
				}
			}
			if err := v.checkSize(); err != nil {
				return err
			}
			return st.certify(v, time.Now())
		}) {
			s.events.add(about(r.Context(), aboutService(v.ID)), 0, "Settings of "+v.name()+" saved", nil)
			s.svc.forget(v.ID)
			writeJSON(w, ok)
		}
	})

	mux.HandleFunc("DELETE /api/services/{id}", func(w http.ResponseWriter, r *http.Request) {
		v := find(w, r)
		if v == nil {
			return
		}
		task, err := s.deleteService(r.Context(), v, r.URL.Query().Get("agents") == "1")
		answer(w, task, err)
	})

	mux.HandleFunc("POST /api/services/{id}/{action}", func(w http.ResponseWriter, r *http.Request) {
		v := find(w, r)
		var in struct {
			Archive *fileRef
			Storage string // of a backup
		}
		if v == nil || r.ContentLength != 0 && !readJSON(w, r, &in) {
			return
		}
		on := func(yes bool) error {
			return s.store.Update(func(st *State) error {
				v := st.service(v.ID)
				if v == nil {
					return errNoService
				}
				if v.State != svcReady {
					return errors.New("the deployment is not finished")
				}
				v.On = yes
				return nil
			})
		}
		var task string
		var err error
		switch r.PathValue("action") {
		case "start":
			if err = on(true); err == nil {
				s.svc.forget(v.ID)
				task, err = s.serviceTask(r.Context(), v.ID, "Start "+v.name(), false, func(ctx context.Context, t *work) error { return s.svc.tried(v.ID, s.startService(ctx, v.ID)) })
			}
		case "stop":
			if err = on(false); err == nil {
				task, err = s.serviceTask(r.Context(), v.ID, "Stop "+v.name(), false, func(ctx context.Context, t *work) error { return s.stopService(ctx, v.ID) })
			}
		case "restart":
			if err = on(true); err == nil {
				task, err = s.serviceTask(r.Context(), v.ID, "Restart "+v.name(), false, func(ctx context.Context, t *work) error {
					if err := s.stopService(ctx, v.ID); err != nil {
						return err
					}
					return s.svc.tried(v.ID, s.startService(ctx, v.ID))
				})
			}
		case "retry":
			if v.State != svcFailed {
				err = errors.New("the deployment did not fail")
				break
			}
			if v.Kind == svcLDAP && v.First == nil {
				err = errors.New("delete this service and deploy it again")
				break
			}
			if err = s.store.Update(func(st *State) error {
				v := st.service(v.ID)
				if v == nil {
					return errNoService
				}
				v.State, v.Error, v.On, v.Applied, v.Version = svcDeploying, "", true, nil, ""
				return errors.Join(st.fillSecrets(v), st.certify(v, time.Now()))
			}); err == nil {
				task, err = s.deployService(r.Context(), v.ID)
			}
		case "update":
			task, err = s.updateService(r.Context(), v.ID, in.Archive, in.Storage)
		case "backup":
			if v.State != svcReady {
				err = errors.New("the deployment is not finished")
				break
			}
			task, err = s.serviceTask(r.Context(), v.ID, "Back up "+v.name(), true, func(ctx context.Context, t *work) error {
				_, err := s.backupService(ctx, v.ID, in.Storage, nil)
				return err
			})
		case "copy":
			task, err = s.copyWiki(r.Context(), v)
		default:
			http.NotFound(w, r)
			return
		}
		answer(w, task, err)
	})

	// ---- notes, logins and the certificate ----

	mux.HandleFunc("POST /api/services/{id}/notes", func(w http.ResponseWriter, r *http.Request) {
		v := find(w, r)
		var in struct{ Password string }
		if v == nil || !readJSON(w, r, &in) || !s.confirm(w, r, in.Password) {
			return
		}
		st := s.store.Get()
		out := map[string]any{}
		var err error
		open := func(b []byte) string { p, e := st.unseal(b); err = errors.Join(err, e); return p }
		out["linux"] = map[string]string{"user": v.Linux.User, "password": open(v.Linux.Password)}
		out["app"] = map[string]string{"user": v.App.User, "password": open(v.App.Password)}
		out["text"] = open(v.Notes)
		s.events.add(about(r.Context(), aboutService(v.ID)), 0, "Show the saved logins and notes of "+v.name(), err)
		if err != nil {
			httpError(w, http.StatusConflict, errSealed)
			return
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("PUT /api/services/{id}/notes", func(w http.ResponseWriter, r *http.Request) {
		v := find(w, r)
		var in struct{ Text string }
		if v == nil || !readJSON(w, r, &in) {
			return
		}
		if len(in.Text) > 20000 {
			bad(w, errors.New("the notes are too long"))
			return
		}
		if s.save(w, func(st *State) (err error) {
			v := st.service(v.ID)
			if v == nil {
				return errNoService
			}
			v.Notes, err = st.seal(in.Text)
			return err
		}) {
			s.events.add(about(r.Context(), aboutService(v.ID)), 0, "Notes of "+v.name()+" saved", nil)
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("PUT /api/services/{id}/password", func(w http.ResponseWriter, r *http.Request) {
		v := find(w, r)
		var in struct {
			Which    string // linux or app
			Password string // empty: a random one
		}
		if v == nil || !readJSON(w, r, &in) {
			return
		}
		task, err := s.changeLogin(r.Context(), v, in.Which, in.Password)
		answer(w, task, err)
	})
	mux.HandleFunc("PUT /api/services/{id}/certificate", func(w http.ResponseWriter, r *http.Request) {
		v := find(w, r)
		var in struct{ Cert, Key string } // both empty: one of ours again
		if v == nil || !readJSON(w, r, &in) {
			return
		}
		if s.save(w, func(st *State) (err error) {
			v := st.service(v.ID)
			if v == nil {
				return errNoService
			}
			if strings.TrimSpace(in.Cert) == "" && strings.TrimSpace(in.Key) == "" {
				v.Cert, v.CertKey, v.OwnCert = "", nil, false
				return st.certify(v, time.Now())
			}
			if !v.kind().HTTPS {
				return errors.New("only a service with a web page can have its own certificate")
			}
			if err := (svc.Pair{Cert: in.Cert, Key: in.Key}).Check(time.Now(), st.fqdn(v)); err != nil {
				return err
			}
			v.Cert, v.OwnCert = in.Cert, true
			v.CertKey, err = st.seal(in.Key)
			return err
		}) {
			s.store.Update(func(st *State) error { // the GLPI page checks the certificate, too
				if v := st.service(v.ID); v != nil && v.Kind == svcGLPI {
					v.Applied = without(v.Applied, "app")
				}
				return nil
			})
			s.events.add(about(r.Context(), aboutService(v.ID)), 0, "Certificate of "+v.name()+" changed", nil)
			s.svc.forget(v.ID)
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("GET /api/services/ca", func(w http.ResponseWriter, r *http.Request) {
		c := s.store.Get().ServiceCA
		if c == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-x509-ca-cert")
		w.Header().Set("Content-Disposition", `attachment; filename="orchestration-services-ca.crt"`)
		w.Write([]byte(c.Cert))
	})
	mux.HandleFunc("GET /api/services/{id}/copy", func(w http.ResponseWriter, r *http.Request) {
		if v := find(w, r); v != nil {
			s.sendWikiCopy(w, r, v)
		}
	})
	mux.HandleFunc("GET /api/services/{id}/terminal", func(w http.ResponseWriter, r *http.Request) {
		v := find(w, r)
		if v == nil {
			return
		}
		h, err := s.svc.containers()
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		c, err := h.Shell(v.ID)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		defer c.Close()
		s.events.add(about(r.Context(), aboutService(v.ID)), 0, "Terminal of "+v.name()+" opened", nil)
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"binary"}})
		if err != nil {
			return
		}
		ws.SetReadLimit(-1)
		b := websocket.NetConn(s.ctx, ws, websocket.MessageBinary)
		defer b.Close()
		proto.Pipe(b, c)
	})

	// ---- backups ----

	mux.HandleFunc("GET /api/service-backups", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, s.listServiceBackups()) })
	mux.HandleFunc("POST /api/service-backups/restore", func(w http.ResponseWriter, r *http.Request) {
		var in serviceRestore
		if !readJSON(w, r, &in) {
			return
		}
		id, task, err := s.restoreService(r.Context(), in)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]string{"id": id, "task": task})
	})
	mux.HandleFunc("POST /api/service-backups/delete", func(w http.ResponseWriter, r *http.Request) {
		var in serviceRestore
		if !readJSON(w, r, &in) {
			return
		}
		if !slices.ContainsFunc(s.listServiceBackups(), func(b serviceBackupView) bool { return b.Storage == in.Storage && b.File == in.File }) {
			bad(w, errors.New("that backup is not there any more"))
			return
		}
		err := s.removeFile(in.Storage, in.File)
		if err == nil {
			s.removeFile(in.Storage, in.File+".json")
		}
		s.events.add(r.Context(), 0, "Delete the backup "+in.File, err)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, ok)
	})
}

// changeLogin gives a local login another password, in the container and in the
// notes together. When the container refuses it, the notes keep the old one.
func (s *Server) changeLogin(from context.Context, v *Service, which, password string) (string, error) {
	part, what := "access", "the Linux login"
	if which == "app" {
		part, what = "app", "the local login of "+v.name()
	} else if which != "linux" {
		return "", errors.New("unknown login")
	}
	if password == "" {
		password = newPassword()
		if which == "app" {
			password = newAppPassword(v.Kind)
		}
	} else if err := svc.CheckPassword(password); err != nil {
		return "", err
	} else if which == "app" {
		if err := checkAppPassword(v.Kind, password); err != nil {
			return "", err
		}
	}
	if v.State != svcReady || !s.svc.running(v.ID) {
		return "", errors.New("start the service first, because the password is changed inside of it")
	}
	return s.serviceTask(from, v.ID, "Change the password of "+what, false, func(ctx context.Context, t *work) error {
		t.hide(password)
		var old []byte
		set := func(f func(st *State, l *sealedLogin) error) error {
			return s.store.Update(func(st *State) error {
				x := st.service(v.ID)
				if x == nil {
					return errNoService
				}
				if which == "app" {
					return f(st, &x.App)
				}
				return f(st, &x.Linux)
			})
		}
		if err := set(func(st *State, l *sealedLogin) (err error) {
			old = l.Password
			l.Password, err = st.seal(password)
			return err
		}); err != nil {
			return err
		}
		err := s.applyPart(ctx, v.ID, part)
		if err != nil {
			set(func(_ *State, l *sealedLogin) error { l.Password = old; return nil })
		}
		return err
	})
}

// deleteService removes a service with all of its data.
// agents also removes the agents of Wazuh from the other machines.
func (s *Server) deleteService(from context.Context, v *Service, agents bool) (string, error) {
	return s.serviceTask(from, v.ID, "Delete "+v.name(), false, func(ctx context.Context, t *work) error {
		if h, err := s.svc.containers(); err == nil && h.Running(v.ID) {
			if err := h.Stop(ctx, v.ID, v.State != svcReady); err != nil {
				return err
			}
			if err := s.stopService(ctx, v.ID); err != nil {
				return err
			}
		}
		s.releaseFor(v.ID)
		if s.store.Get().storage(v.Storage) != nil {
			if err := s.dropDisk(v); err != nil {
				return err
			}
		}
		if v.Kind != svcLDAP {
			if d, err := s.store.Get().directory(); err == nil && s.svc.running(s.store.Get().serviceOf(svcLDAP).ID) {
				if err := d.DeleteService(v.Kind); err != nil {
					t.note("Its account in the LDAP server could not be removed: " + err.Error())
				}
			}
		}
		err := s.store.Update(func(st *State) error {
			st.Services = slices.DeleteFunc(st.Services, func(x *Service) bool { return x.ID == v.ID })
			if st.GLPI != nil && st.GLPI.Service == v.ID {
				st.GLPI = nil
			}
			st.logsMoved(v.Address, v.Host, "")
			if v.Kind == svcLDAP {
				st.LDAPSignIn = false
			}
			return nil
		})
		if v.Kind == svcLDAP {
			s.auth.drop("")
		}
		if v.Wazuh != nil && err == nil {
			s.forgetWazuh(ctx, v, agents, t)
		}
		s.svc.forget(v.ID)
		s.changed()
		return err
	})
}

var certRE = regexp.MustCompile(`(?s)-----BEGIN CERTIFICATE-----.*?-----END CERTIFICATE-----`)

// fingerprintOf is that of the first certificate, like glpi.Login.Fingerprint.
func fingerprintOf(cert string) string {
	b, _ := pem.Decode([]byte(certRE.FindString(cert)))
	if b == nil {
		return ""
	}
	h := sha256.Sum256(b.Bytes)
	return hex.EncodeToString(h[:])
}
