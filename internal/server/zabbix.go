package server

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/svc"
	"github.com/richardjenniss/orchestration-server/internal/zabbix"
)

// Zabbix, the service of this server that keeps measurements for years.
// data/zabbix.sh installs it, and setUpZabbix does the rest through its API.
// zabbixsync.go tells it which machines there are and hears its alarms,
// zabbixdata.go gives it values and reads them back.

const (
	zabbixAgo   = 10 * time.Minute // that it may be away before people are told
	zabbixLocal = "Orchestration local logins"
	zabbixSees  = "Orchestration viewers"
)

var (
	zabbixProfiles = []string{"Viewer", "Administrator"}
	zabbixRights   = []groupRight{{svc.ReadOnly, "Viewer"}, {"technicians", "Viewer"}, {svc.Administrators, "Administrator"}}
)

// severities of Zabbix that can raise an alarm here, by their number.
var severities = map[int]string{2: "Warning", 3: "Average", 4: "High", 5: "Disaster"}

type zabbixService struct {
	Password []byte       `json:"apiPassword,omitempty"` // of this server's account
	Days     int          `json:"days"`                  // that every value is kept
	Years    int          `json:"years"`                 // and the lowest, average and highest of each hour
	Rights   []groupRight `json:"rights"`
	Machines bool         `json:"machines"` // also record the clients and this server
	Severity int          `json:"severity"` // from which on a problem raises an alarm here. 0: never
	Tickets  bool         `json:"tickets"`  // and opens a ticket in GLPI
	Ports    bool         `json:"ports"`    // a port that loses its link is a problem
	// Templates are what somebody chose for a network device: the name of a
	// template, or zabbixOff. Found is what fits by itself.
	Templates map[string]string `json:"templates,omitempty"`
	Found     map[string]string `json:"found,omitempty"`
	// Hosts is what was written to Zabbix last, by the source of the values.
	Hosts map[string]zabbixHost `json:"hosts,omitempty"`
	// Open are the tickets for problems that are not over. 0 is still to be opened.
	Open map[string]int `json:"open,omitempty"`
}

type zabbixHost struct {
	Digest   string `json:"digest"`
	Template string `json:"template,omitempty"`
}

const zabbixOff = "off"

func newZabbix() *zabbixService {
	return &zabbixService{Days: 31, Years: 5, Rights: slices.Clone(zabbixRights), Machines: true, Severity: 3}
}

func (z *zabbixService) check() error {
	switch {
	case z == nil:
		return errors.New("the settings of Zabbix are missing")
	case z.Days < 2 || z.Days > 366:
		return errors.New("all values can be kept from 2 to 366 days")
	case z.Years < 1 || z.Years > 20:
		return errors.New("the hourly values can be kept from 1 to 20 years")
	case z.Severity != 0 && severities[z.Severity] == "":
		return errors.New("choose from which severity on a problem raises an alarm")
	}
	return nil
}

// with returns a copy with other settings, but the same secrets and memory.
func (z *zabbixService) with(in *zabbixService) *zabbixService {
	n := *z
	n.Days, n.Years, n.Machines, n.Severity, n.Tickets, n.Ports = in.Days, in.Years, in.Machines, in.Severity, in.Tickets, in.Ports
	return &n
}

func (s *State) zabbix() *Service { return s.ready(svcZabbix) }

// editZabbix changes a copy, because others may read the state meanwhile.
func (s *Server) editZabbix(f func(z *zabbixService) error) error {
	return s.store.Update(func(st *State) error {
		v := st.serviceOf(svcZabbix)
		if v == nil || v.Zabbix == nil {
			return errNoService
		}
		z := *v.Zabbix
		if err := f(&z); err != nil {
			return err
		}
		v.Zabbix = &z
		return nil
	})
}

// zabbixClient signs in with the account of this server. admin takes the local login.
func (s *State) zabbixClient(v *Service, admin bool) (*zabbix.Client, error) {
	user, sealed := apiUser, v.Zabbix.Password
	if admin {
		user, sealed = v.App.User, v.App.Password
	}
	pw, err := s.unseal(sealed)
	if err != nil {
		return nil, err
	}
	return &zabbix.Client{URL: "https://" + s.fqdn(v), User: user, Password: pw, HTTP: s.serviceHTTP(v)}, nil
}

// serviceHTTP speaks to the web page of a service. It goes to the address, so
// that it also works when this server asks another DNS server.
func (s *State) serviceHTTP(v *Service) *http.Client {
	pool := x509.NewCertPool()
	if v.OwnCert {
		if p, err := x509.SystemCertPool(); err == nil {
			pool = p
		}
		pool.AppendCertsFromPEM([]byte(v.Cert))
	} else if s.ServiceCA != nil {
		pool.AppendCertsFromPEM([]byte(s.ServiceCA.Cert))
	}
	return &http.Client{Timeout: 2 * time.Minute, Transport: &http.Transport{MaxIdleConnsPerHost: 4, IdleConnTimeout: 90 * time.Second,
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: s.fqdn(v), MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, net.JoinHostPort(v.Address, "443"))
		}}}
}

// zabbixVars are for zabbix-setup.sh.
func (s *State) zabbixVars(v *Service) (svc.Vars, error) {
	pw, err := s.unseal(v.App.Password)
	api, aerr := s.unseal(v.Zabbix.Password)
	return svc.Vars{"USER": v.App.User, "PASSWORD": pw, "API_USER": apiUser, "API_PASSWORD": api}, errors.Join(err, aerr)
}

// ensure finds an object by its name, or makes it, and returns its ID.
func ensure(ctx context.Context, c *zabbix.Client, kind, id, name string, more zabbix.P) (string, error) {
	l, err := c.List(ctx, kind+".get", zabbix.P{"output": []string{id, "name"}, "filter": zabbix.P{"name": []string{name}}})
	if err != nil {
		return "", err
	}
	if len(l) > 0 {
		return l[0].Str(id), nil
	}
	p := zabbix.P{"name": name}
	for k, v := range more {
		p[k] = v
	}
	return c.Create(ctx, kind+".create", id+"s", p)
}

// setUpZabbix brings accounts, sign-in and storage times into Zabbix.
// zabbix-setup.sh has set the passwords before.
func (s *Server) setUpZabbix(ctx context.Context, st *State, v *Service) error {
	c, err := st.zabbixClient(v, true)
	if err != nil {
		return err
	}
	// The web server and the database may just have started.
	var roles []zabbix.Row
	var last error
	if err := s.wait(ctx, 2*time.Minute, errors.New("Zabbix does not answer"), func() (bool, error) {
		roles, last = c.List(ctx, "role.get", zabbix.P{"output": []string{"roleid", "type", "readonly"}})
		return last == nil, nil
	}); err != nil {
		return cmp.Or(last, err)
	}
	defer c.Close(context.WithoutCancel(ctx))

	role := func(kind int64) string {
		for _, r := range roles {
			if r.Int("type") == kind {
				return r.Str("roleid")
			}
		}
		return ""
	}
	const user, super = 1, 3
	local, err := ensure(ctx, c, "usergroup", "usrgrpid", zabbixLocal, zabbix.P{"gui_access": 1})
	if err != nil {
		return err
	}
	sees, err := ensure(ctx, c, "usergroup", "usrgrpid", zabbixSees, nil)
	if err != nil {
		return err
	}
	if err := viewersSee(ctx, c, sees); err != nil {
		return err
	}
	off, err := c.List(ctx, "usergroup.get", zabbix.P{"output": []string{"usrgrpid"}, "filter": zabbix.P{"users_status": 1}})
	if err != nil {
		return err
	}
	if len(off) == 0 {
		return errors.New("Zabbix has no group for accounts that are turned off")
	}

	// The accounts.
	people, err := c.List(ctx, "user.get", zabbix.P{"output": []string{"userid", "username"}, "selectUsrgrps": []string{"usrgrpid"}})
	if err != nil {
		return err
	}
	have := false
	for _, p := range people {
		n := p.Str("username")
		if n != v.App.User && n != apiUser {
			continue
		}
		have = have || n == apiUser
		groups := []zabbix.P{{"usrgrpid": local}}
		for _, g := range p.Rows("usrgrps") {
			if id := g.Str("usrgrpid"); id != local {
				groups = append(groups, zabbix.P{"usrgrpid": id})
			}
		}
		if err := c.Call(ctx, "user.update", zabbix.P{"userid": p.Str("userid"), "usrgrps": groups}, nil); err != nil {
			return err
		}
	}
	if !have {
		pw, err := st.unseal(v.Zabbix.Password)
		if err != nil {
			return err
		}
		if _, err := c.Create(ctx, "user.create", "userids", zabbix.P{"username": apiUser, "passwd": pw, "roleid": role(super), "usrgrps": []zabbix.P{{"usrgrpid": local}}}); err != nil {
			return err
		}
	}

	// The sign-in.
	dirs, err := c.List(ctx, "userdirectory.get", zabbix.P{"output": []string{"userdirectoryid", "name"}, "filter": zabbix.P{"idp_type": 1}})
	if err != nil {
		return err
	}
	dir := ""
	for _, d := range dirs {
		if d.Str("name") == "orchestration" {
			dir = d.Str("userdirectoryid")
		}
	}
	auth := zabbix.P{"passwd_min_length": svc.MinPassword}
	if l := st.ldap(); l != nil {
		pw, err := st.unseal(v.Bind)
		if err != nil {
			return err
		}
		groups := []zabbix.P{}
		for _, r := range v.Zabbix.Rights {
			g := zabbix.P{"name": r.Group, "roleid": role(user), "user_groups": []zabbix.P{{"usrgrpid": sees}}}
			if r.Profile == "Administrator" {
				g["roleid"] = role(super)
			}
			groups = append(groups, g)
		}
		base := l.LDAP.Base
		in := zabbix.P{"name": "orchestration", "host": "ldaps://" + st.fqdn(l), "port": 636, "base_dn": "ou=people," + base, "bind_dn": (&svc.Directory{Base: base}).Service(v.Kind), "bind_password": pw,
			"search_attribute": "uid", "search_filter": "(&(objectClass=posixAccount)(%{attr}=%{user}))", "start_tls": 0, "provision_status": 1, "group_basedn": "ou=groups," + base, "group_name": "cn", "group_member": "member",
			"user_ref_attr": "uid", "group_filter": "(%{groupattr}=uid=%{ref},ou=people," + base + ")", "user_username": "givenName", "user_lastname": "sn", "provision_groups": groups}
		if len(groups) == 0 { // nobody from LDAP gets in
			in["provision_status"] = 0
			for _, k := range []string{"group_basedn", "group_name", "group_member", "user_ref_attr", "group_filter", "user_username", "user_lastname", "provision_groups"} {
				delete(in, k)
			}
		}
		if dir == "" {
			in["idp_type"] = 1
			if dir, err = c.Create(ctx, "userdirectory.create", "userdirectoryids", in); err != nil {
				return err
			}
		} else {
			in["userdirectoryid"] = dir
			if err := c.Call(ctx, "userdirectory.update", in, nil); err != nil {
				return err
			}
		}
		auth["authentication_type"], auth["ldap_auth_enabled"], auth["ldap_userdirectoryid"], auth["ldap_jit_status"] = 1, 1, dir, 1
		auth["disabled_usrgrpid"], auth["jit_provision_interval"] = off[0].Str("usrgrpid"), "1h"
		if len(groups) == 0 {
			auth["authentication_type"], auth["ldap_jit_status"] = 0, 0
		}
		if err := c.Call(ctx, "authentication.update", auth, nil); err != nil {
			return err
		}
	} else {
		auth["authentication_type"], auth["ldap_auth_enabled"], auth["ldap_jit_status"] = 0, 0, 0
		if err := c.Call(ctx, "authentication.update", auth, nil); err != nil {
			return err
		}
	}

	// Storage times count for everything in it, whatever a template says.
	if err := c.Call(ctx, "housekeeping.update", zabbix.P{"hk_history_mode": 1, "hk_history_global": 1, "hk_history": fmt.Sprintf("%dd", v.Zabbix.Days),
		"hk_trends_mode": 1, "hk_trends_global": 1, "hk_trends": fmt.Sprintf("%dd", v.Zabbix.Years*365), "hk_events_mode": 1, "hk_events_trigger": fmt.Sprintf("%dd", v.Zabbix.Years*365)}, nil); err != nil {
		return err
	}
	if err := c.Call(ctx, "settings.update", zabbix.P{"url": "https://" + st.fqdn(v)}, nil); err != nil {
		return err
	}
	return zabbixItself(ctx, c)
}

// viewersSee lets the viewers see every group of machines.
func viewersSee(ctx context.Context, c *zabbix.Client, sees string) error {
	groups, err := c.List(ctx, "hostgroup.get", zabbix.P{"output": []string{"groupid"}})
	if err != nil {
		return err
	}
	rights := []zabbix.P{}
	for _, g := range groups {
		rights = append(rights, zabbix.P{"id": g.Str("groupid"), "permission": 2})
	}
	return c.Call(ctx, "usergroup.update", zabbix.P{"usrgrpid": sees, "hostgroup_rights": rights}, nil)
}

// zabbixItself leaves what a new Zabbix watches by itself as it is, except for the
// agent that its container doesn't have.
func zabbixItself(ctx context.Context, c *zabbix.Client) error {
	l, err := c.List(ctx, "host.get", zabbix.P{"output": []string{"hostid"}, "filter": zabbix.P{"host": []string{"Zabbix server"}}, "selectParentTemplates": []string{"templateid", "name"}})
	if err != nil || len(l) == 0 {
		return err
	}
	for _, t := range l[0].Rows("parentTemplates") {
		if t.Str("name") == "Linux by Zabbix agent" {
			return c.Call(ctx, "host.update", zabbix.P{"hostid": l[0].Str("hostid"), "templates_clear": []zabbix.P{{"templateid": t.Str("templateid")}}}, nil)
		}
	}
	return nil
}

// pingZabbix tells whether the page opens with this server's account, and the
// program behind it runs.
func (s *Server) pingZabbix(ctx context.Context, st *State, v *Service) error {
	c, err := st.zabbixClient(v, false)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := c.List(ctx, "host.get", zabbix.P{"output": []string{"hostid"}, "limit": 1}); err != nil {
		return err
	}
	c.Close(ctx)
	return s.inService(ctx, v, nil, "zabbix-try")
}

// tryZabbix stores a value as a test and reads it back.
func (s *Server) tryZabbix(ctx context.Context, id string) error {
	if err := s.ping(ctx, id); err != nil {
		return err
	}
	st := s.store.Get()
	v := st.service(id)
	if v == nil {
		return errNoService
	}
	c, err := st.zabbixClient(v, false)
	if err != nil {
		return err
	}
	defer c.Close(context.WithoutCancel(ctx))
	group, err := ensure(ctx, c, "hostgroup", "groupid", zabbixGroups["server"], nil)
	if err != nil {
		return err
	}
	const name = "orch-test"
	drop := func(ctx context.Context) error {
		l, err := c.List(ctx, "host.get", zabbix.P{"output": []string{"hostid"}, "filter": zabbix.P{"host": []string{name}}})
		if err != nil || len(l) == 0 {
			return err
		}
		return c.Call(ctx, "host.delete", []string{l[0].Str("hostid")}, nil)
	}
	if err := drop(ctx); err != nil {
		return err
	}
	defer drop(context.WithoutCancel(ctx))
	host, err := c.Create(ctx, "host.create", "hostids", zabbix.P{"host": name, "name": "Test of the deployment", "groups": []zabbix.P{{"groupid": group}}})
	if err != nil {
		return err
	}
	item, err := c.Create(ctx, "item.create", "itemids", zabbix.P{"hostid": host, "name": "Test", "key_": "orch.test", "type": 2, "value_type": 0})
	if err != nil {
		return err
	}
	return s.wait(ctx, 3*time.Minute, errors.New("a test value could not be stored in Zabbix and read back"), func() (bool, error) {
		at := time.Now()
		if _, err := c.Push(ctx, []zabbix.Value{{Host: name, Key: "orch.test", Value: 42.5, Clock: at.Unix()}}); err != nil {
			return false, nil
		}
		l, err := c.List(ctx, "history.get", zabbix.P{"output": "extend", "history": 0, "itemids": item, "limit": 1})
		return err == nil && len(l) == 1 && strings.HasPrefix(l[0].Str("value"), "42.5"), nil
	})
}
