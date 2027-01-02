package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"html"
	"maps"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/glpi"
	"github.com/richardjenniss/orchestration-server/internal/netscan"
	"github.com/richardjenniss/orchestration-server/internal/zabbix"
)

// What Zabbix watches, and what it reports. Each network device of this server with
// SNMP is a host in Zabbix, which asks the device itself. Hosts of this server carry the
// tag "orchestration" with their source. Everything else in Zabbix is left alone.

const (
	zabbixTag     = "orchestration"
	zabbixGeneric = "Network Generic Device by SNMP"
	deviceAgain   = 5 * time.Minute // until a device that didn't answer is asked again
)

// zabbixLive is a host as it is in Zabbix.
type zabbixLive struct {
	ID        string
	Name      string
	On        bool
	State     int64 // of SNMP: 1 works, 2 doesn't, 0 nothing known yet
	Error     string
	Items     int64
	Templates []zabbix.Row
	Tags      []zabbix.Row
}

type deviceAnswer struct {
	with netscan.Access
	at   time.Time
	err  string
	best string
}

type zabbixProblem struct {
	Trigger  string    `json:"trigger"`
	Host     string    `json:"host"`
	Name     string    `json:"name"`
	Severity int64     `json:"severity"`
	Since    time.Time `json:"since"`
	source   string
}

// openZabbix returns nil without an error when there is none.
func (s *Server) openZabbix() (*zabbix.Client, *Service, error) {
	st := s.store.Get()
	v := st.zabbix()
	if v == nil {
		return nil, nil, nil
	}
	if !s.svc.running(v.ID) {
		return nil, v, errors.New("Zabbix is not running")
	}
	z := &s.zabbix
	z.mu.Lock()
	defer z.mu.Unlock()
	with := digest(v.ID, v.Address, st.fqdn(v), v.Cert, v.Zabbix.Password, st.ServiceKey)
	if z.client == nil || z.with != with {
		open := z.openWith
		if open == nil {
			open = func(st *State, v *Service) (*zabbix.Client, error) { return st.zabbixClient(v, false) }
		}
		c, err := open(st, v)
		if err != nil {
			return nil, v, err
		}
		z.client, z.with, z.hosts, z.items, z.groups, z.names = c, with, nil, nil, nil, nil
	}
	return z.client, v, nil
}

func (s *Server) watchZabbix() {
	s.loadQueue()
	t := time.NewTicker(zabbixEvery)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			s.saveQueue(true)
			return
		case <-t.C:
		}
		s.zabbixRound(s.ctx, time.Now())
	}
}

// zabbixRound does everything once: machines, values, alarms.
func (s *Server) zabbixRound(ctx context.Context, now time.Time) {
	z := &s.zabbix
	z.round.Lock()
	defer z.round.Unlock()
	st := s.store.Get()
	v := st.zabbix()
	if v == nil {
		if st.serviceOf(svcZabbix) == nil {
			z.mu.Lock()
			z.queue, z.last, z.client, z.err, z.problems = zabbixQueue{}, nil, nil, "", nil
			z.mu.Unlock()
			s.saveQueue(false)
			s.endZabbixAlerts(st, nil)
		}
		return
	}
	l := s.readings.latest()
	if v.Zabbix.Machines {
		l = append(l, s.machineReadings(st, now)...)
	}
	z.enqueue(l)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	err := func() error {
		if s.svc.working(v.ID) != nil {
			return errors.New("Zabbix is being worked on")
		}
		c, v, err := s.openZabbix()
		if c == nil {
			return cmp.Or(err, errNoService)
		}
		if err := s.syncHosts(ctx, c, v); err != nil {
			return err
		}
		if err := s.pushValues(ctx, c); err != nil {
			return err
		}
		return s.zabbixAlarms(ctx, c, v)
	}()
	z.mu.Lock()
	if err == nil {
		z.err, z.since, z.ok = "", time.Time{}, now
	} else {
		if z.err == "" {
			z.since = now
		}
		z.err = err.Error()
		z.hosts = nil // whatever happened, look again
	}
	since := z.since
	z.mu.Unlock()
	switch {
	case err == nil:
		s.alertOver(AlertZabbix, "self")
	case v.On && now.Sub(since) >= zabbixAgo && v.Zabbix.Severity > 0:
		s.alert(AlertZabbix, "self", 0, "Zabbix does not work", "This server can't reach its Zabbix for "+durationText(zabbixAgo)+" now, so nobody hears of the problems that it finds. The reason is: "+err.Error()+".\n\nValues are kept here meanwhile, and stored when it works again.")
	}
	s.saveQueue(false)
}

// readHosts gets the hosts of this server from Zabbix.
func (z *zabbixHub) readHosts(ctx context.Context, c *zabbix.Client) (map[string]zabbixLive, error) {
	l, err := c.List(ctx, "host.get", zabbix.P{"output": []string{"hostid", "host", "name", "status"}, "tags": []zabbix.P{{"tag": zabbixTag, "operator": 4}},
		"selectTags": []string{"tag", "value"}, "selectInterfaces": []string{"available", "error", "main"}, "selectParentTemplates": []string{"templateid", "name"}, "selectItems": "count"})
	if err != nil {
		return nil, err
	}
	out := map[string]zabbixLive{}
	for _, h := range l {
		x := zabbixLive{ID: h.Str("hostid"), Name: h.Str("name"), On: h.Str("status") == "0", Items: h.Int("items"), Templates: h.Rows("parentTemplates"), Tags: h.Rows("tags")}
		for _, i := range h.Rows("interfaces") {
			x.State, x.Error = i.Int("available"), i.Str("error")
		}
		for _, t := range x.Tags {
			if t.Str("tag") == zabbixTag && h.Str("host") == zabbixHostName(t.Str("value")) {
				out[t.Str("value")] = x
			}
		}
	}
	z.mu.Lock()
	z.hosts = out
	z.mu.Unlock()
	return out, nil
}

func (z *zabbixHub) group(ctx context.Context, c *zabbix.Client, name string) (string, error) {
	z.mu.Lock()
	id := z.groups[name]
	z.mu.Unlock()
	if id != "" {
		return id, nil
	}
	id, err := ensure(ctx, c, "hostgroup", "groupid", name, nil)
	if err != nil {
		return "", err
	}
	// Who may only look has to be told of each new group.
	sees, err := ensure(ctx, c, "usergroup", "usrgrpid", zabbixSees, nil)
	if err == nil {
		err = viewersSee(ctx, c, sees)
	}
	if err != nil {
		return "", err
	}
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.groups == nil {
		z.groups = map[string]string{}
	}
	z.groups[name] = id
	return id, nil
}

// named runs f with a name that people see. Zabbix wants each one only once.
func named(source, name string, f func(name string) error) error {
	name = clip(strings.Join(strings.Fields(name), " "), 100)
	if name == "" {
		name = source
	}
	err := f(name)
	var e *zabbix.Error
	if errors.As(err, &e) && strings.Contains(e.Data, "same visible name") {
		return f(name + " [" + source + "]")
	}
	return err
}

// zabbixMachine makes sure that there is a host for values that come from here.
func (s *Server) zabbixMachine(ctx context.Context, c *zabbix.Client, source, name string) (string, error) {
	z := &s.zabbix
	z.mu.Lock()
	h, ok := z.hosts[source]
	z.mu.Unlock()
	save := func(h zabbixLive) {
		z.mu.Lock()
		defer z.mu.Unlock()
		if z.hosts != nil {
			z.hosts[source] = h
		}
	}
	if !ok {
		group, err := z.group(ctx, c, zabbixGroup(source))
		if err != nil {
			return "", err
		}
		h = zabbixLive{On: true}
		err = named(source, name, func(n string) (err error) {
			h.Name = n
			h.ID, err = c.Create(ctx, "host.create", "hostids", zabbix.P{"host": zabbixHostName(source), "name": n, "groups": []zabbix.P{{"groupid": group}}, "tags": []zabbix.P{{"tag": zabbixTag, "value": source}}})
			return err
		})
		if err == nil {
			save(h)
		}
		return h.ID, err
	}
	if h.Name != clip(name, 100) && h.Name != clip(name, 100)+" ["+source+"]" || !h.On {
		err := named(source, name, func(n string) error {
			h.Name, h.On = n, true
			return c.Call(ctx, "host.update", zabbix.P{"hostid": h.ID, "name": n, "status": 0}, nil)
		})
		if err != nil {
			return "", err
		}
		save(h)
	}
	return h.ID, nil
}

// ---- network devices ----

// byMaker are the templates by the number of the maker in the device's answer,
// see https://www.iana.org/assignments/enterprise-numbers.
var byMaker = []struct{ oid, descr, template string }{
	{"9.", "NX-OS", "Cisco Nexus 9000 Series by SNMP"}, {"9.", "Adaptive Security", "Cisco ASAv by SNMP"}, {"9.", "", "Cisco IOS by SNMP"},
	{"14988.", "", "Mikrotik by SNMP"}, {"318.", "", "APC UPS by SNMP"}, {"2636.", "", "Juniper by SNMP"}, {"12356.", "", "FortiGate by SNMP"}, {"11863.", "", "TP-LINK by SNMP"},
	{"4526.", "", "Netgear Fastpath by SNMP"}, {"171.", "", "D-Link DES_DGS Switch by SNMP"}, {"1916.", "", "Extreme EXOS by SNMP"}, {"30065.", "", "Arista by SNMP"}, {"2011.", "", "Huawei VRP by SNMP"},
	{"25506.", "", "HP Comware HH3C by SNMP"}, {"11.2.3.7.11.", "", "HP Enterprise Switch by SNMP"}, {"674.10892.5", "", "Dell iDRAC by SNMP"}, {"232.9.4.", "", "HP iLO by SNMP"}, {"311.", "", "Windows by SNMP"},
	{"", "OPNsense", "OPNsense by SNMP"}, {"", "pfSense", "PFSense by SNMP"}, {"", "TrueNAS", "TrueNAS CORE by SNMP"}, {"8072.3.2.10", "", "Linux by SNMP"}, {"3808.", "", "Generic by SNMP"},
}

// templateFor picks what fits a device out of those that Zabbix has.
func templateFor(descr, oid string, have []string) string {
	if n, ok := strings.CutPrefix(descr, "RouterOS "); ok { // it has templates for many of their models
		for _, t := range have {
			if strings.EqualFold(t, "MikroTik "+strings.Fields(n + " ?")[0]+" by SNMP") {
				return t
			}
		}
	}
	oid = strings.TrimPrefix(strings.TrimPrefix(oid, "."), "1.3.6.1.4.1.")
	for _, m := range byMaker {
		if (m.oid == "" || strings.HasPrefix(oid+".", m.oid)) && strings.Contains(strings.ToLower(descr), strings.ToLower(m.descr)) && slices.Contains(have, m.template) {
			return m.template
		}
	}
	return zabbixGeneric
}

// snmpInterface is how Zabbix reaches a device. The passwords are in macros that
// Zabbix never shows again.
func snmpInterface(a netscan.Access) (face zabbix.P, macros map[string]string) {
	face = zabbix.P{"type": 2, "main": 1, "useip": 1, "ip": a.Address, "dns": "", "port": strconv.Itoa(a.Port)}
	if _, err := netip.ParseAddr(a.Address); err != nil {
		face["useip"], face["ip"], face["dns"] = 0, "", a.Address
	}
	macros = map[string]string{}
	switch a.Version {
	case "3":
		d := zabbix.P{"version": 3, "bulk": 1, "securityname": a.User, "securitylevel": 0}
		if a.AuthProto != "" {
			d["securitylevel"], d["authpassphrase"] = 1, "{$SNMP_AUTH}"
			d["authprotocol"] = map[string]int{"MD5": 0, "SHA": 1, "SHA-256": 3, "SHA-512": 5}[a.AuthProto]
			macros["{$SNMP_AUTH}"] = a.AuthKey
		}
		if a.PrivProto != "" {
			d["securitylevel"], d["privpassphrase"] = 2, "{$SNMP_PRIV}"
			d["privprotocol"] = map[string]int{"DES": 0, "AES-128": 1, "AES-256 (Blumenthal)": 3, "AES-256": 5}[a.PrivProto]
			macros["{$SNMP_PRIV}"] = a.PrivKey
		}
		face["details"] = d
	default:
		version := 2
		if a.Version == "1" {
			version = 1
		}
		face["details"] = zabbix.P{"version": version, "bulk": 1, "community": "{$SNMP_COMMUNITY}"}
		macros["{$SNMP_COMMUNITY}"] = a.Community
	}
	return face, macros
}

func netSource(d *NetDevice) string { return "net:" + d.ID }

// templates are the names of those for devices with SNMP.
func (z *zabbixHub) templates(ctx context.Context, c *zabbix.Client) ([]string, error) {
	z.mu.Lock()
	l := z.names
	z.mu.Unlock()
	if len(l) > 0 {
		return l, nil
	}
	rows, err := c.List(ctx, "template.get", zabbix.P{"output": []string{"name"}, "search": zabbix.P{"name": "SNMP"}})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		l = append(l, r.Str("name"))
	}
	slices.Sort(l)
	z.mu.Lock()
	z.names = l
	z.mu.Unlock()
	return l, nil
}

// fitting finds the template for a device by asking it once. It is empty
// until the device has answered.
func (s *Server) fitting(ctx context.Context, c *zabbix.Client, d *NetDevice, now time.Time) (string, error) {
	z := &s.zabbix
	z.mu.Lock()
	a := z.asked[d.ID]
	z.mu.Unlock()
	if a.with == d.Access && (a.best != "" || now.Sub(a.at) < deviceAgain) {
		return a.best, nil
	}
	names, err := z.templates(ctx, c)
	if err != nil {
		return "", err
	}
	a = deviceAnswer{with: d.Access, at: now}
	if descr, oid, err := netscan.Describe(ctx, d.Access); err != nil {
		a.err = err.Error()
	} else {
		a.best = templateFor(descr, oid, names)
	}
	z.mu.Lock()
	if z.asked == nil {
		z.asked = map[string]deviceAnswer{}
	}
	z.asked[d.ID] = a
	z.mu.Unlock()
	return a.best, ctx.Err()
}

// syncHosts brings the network devices into Zabbix, and turns off what is not here any more.
func (s *Server) syncHosts(ctx context.Context, c *zabbix.Client, v *Service) error {
	live, err := s.zabbix.readHosts(ctx, c)
	if err != nil {
		return err
	}
	st, now := s.store.Get(), time.Now()
	wanted := map[string]bool{}
	var problems []error
	for _, d := range st.NetDevices {
		source, set := netSource(d), v.Zabbix
		if set.Templates[d.ID] == zabbixOff {
			continue
		}
		wanted[source] = true
		template := cmp.Or(set.Templates[d.ID], set.Found[d.ID])
		if template == "" {
			if template, err = s.fitting(ctx, c, d, now); err != nil {
				return err
			}
			if template == "" {
				continue
			}
			if err := s.editZabbix(func(z *zabbixService) error {
				z.Found = maps.Clone(z.Found)
				if z.Found == nil {
					z.Found = map[string]string{}
				}
				z.Found[d.ID] = template
				return nil
			}); err != nil {
				return err
			}
		}
		if err := s.syncDevice(ctx, c, st, v, d, live, template); err != nil {
			var e *zabbix.Error
			if !errors.As(err, &e) {
				return err
			}
			problems = append(problems, fmt.Errorf("%s: %w", cmp.Or(d.Name, d.Address), err)) // the others still get their turn
		}
	}
	for source, h := range live {
		kind, id, _ := strings.Cut(source, ":")
		gone := kind == "net" && !wanted[source]
		if kind == "client" {
			n, _ := strconv.Atoi(id)
			gone = st.client(n) == nil
		}
		if gone && h.On {
			if err := c.Call(ctx, "host.update", zabbix.P{"hostid": h.ID, "status": 1}, nil); err != nil {
				return err
			}
			s.zabbix.mu.Lock()
			h.On = false
			if s.zabbix.hosts != nil {
				s.zabbix.hosts[source] = h
			}
			s.zabbix.mu.Unlock()
			s.editZabbix(func(z *zabbixService) error {
				z.Hosts = maps.Clone(z.Hosts)
				delete(z.Hosts, source)
				return nil
			})
		}
	}
	return errors.Join(problems...)
}

func (s *Server) syncDevice(ctx context.Context, c *zabbix.Client, st *State, v *Service, d *NetDevice, live map[string]zabbixLive, template string) error {
	source, name := netSource(d), cmp.Or(d.Name, d.Address)
	// The key keeps others from guessing a password by its digest.
	want := zabbixHost{Digest: digest(name, d.Access, template, v.Zabbix.Ports, st.ServiceKey), Template: template}
	h, there := live[source]
	old := v.Zabbix.Hosts[source]
	if there && h.On && old == want {
		return nil
	}
	l, err := c.List(ctx, "template.get", zabbix.P{"output": []string{"templateid"}, "filter": zabbix.P{"name": []string{template}}})
	if err != nil {
		return err
	}
	if len(l) == 0 {
		return &zabbix.Error{Data: fmt.Sprintf("there is no template %q any more. Choose another one", template)}
	}
	id := l[0].Str("templateid")
	face, secrets := snmpInterface(d.Access)
	ports := "0"
	if v.Zabbix.Ports {
		ports = "1"
	}
	macros := []zabbix.P{{"macro": "{$IFCONTROL}", "value": ports, "description": "1: a port that loses its link is a problem"}}
	for _, k := range sortedKeys(secrets) {
		macros = append(macros, zabbix.P{"macro": k, "value": secrets[k], "type": 1})
	}
	if !there {
		group, err := s.zabbix.group(ctx, c, zabbixGroup(source))
		if err != nil {
			return err
		}
		if err := named(source, name, func(n string) error {
			_, err := c.Create(ctx, "host.create", "hostids", zabbix.P{"host": zabbixHostName(source), "name": n, "groups": []zabbix.P{{"groupid": group}}, "tags": []zabbix.P{{"tag": zabbixTag, "value": source}},
				"interfaces": []zabbix.P{face}, "macros": macros, "templates": []zabbix.P{{"templateid": id}}, "inventory_mode": 1})
			return err
		}); err != nil {
			return err
		}
	} else {
		// What somebody added in Zabbix stays: other macros and templates.
		more, err := c.List(ctx, "usermacro.get", zabbix.P{"output": []string{"hostmacroid", "macro"}, "hostids": h.ID})
		if err != nil {
			return err
		}
		for _, x := range more {
			if k := x.Str("macro"); k != "{$IFCONTROL}" && !strings.HasPrefix(k, "{$SNMP_") {
				macros = append(macros, zabbix.P{"hostmacroid": x.Str("hostmacroid")})
			}
		}
		templates, drop := []zabbix.P{{"templateid": id}}, []zabbix.P{}
		for _, t := range h.Templates {
			switch x := t.Str("templateid"); {
			case x == id:
			case t.Str("name") == old.Template || old.Template == "" && slices.Contains(s.zabbixNames(), t.Str("name")):
				drop = append(drop, zabbix.P{"templateid": x})
			default:
				templates = append(templates, zabbix.P{"templateid": x})
			}
		}
		faces, err := c.List(ctx, "hostinterface.get", zabbix.P{"output": []string{"interfaceid"}, "hostids": h.ID, "filter": zabbix.P{"type": 2, "main": 1}})
		if err != nil {
			return err
		}
		if len(faces) > 0 {
			face["interfaceid"] = faces[0].Str("interfaceid")
			delete(face, "type")
			err = c.Call(ctx, "hostinterface.update", face, nil)
		} else {
			face["hostid"] = h.ID
			err = c.Call(ctx, "hostinterface.create", face, nil)
		}
		if err != nil {
			return err
		}
		if err := named(source, name, func(n string) error {
			return c.Call(ctx, "host.update", zabbix.P{"hostid": h.ID, "name": n, "status": 0, "macros": macros, "templates": templates, "templates_clear": drop}, nil)
		}); err != nil {
			return err
		}
	}
	return s.editZabbix(func(z *zabbixService) error {
		z.Hosts = maps.Clone(z.Hosts)
		if z.Hosts == nil {
			z.Hosts = map[string]zabbixHost{}
		}
		z.Hosts[source] = want
		return nil
	})
}

func (s *Server) zabbixNames() []string {
	s.zabbix.mu.Lock()
	defer s.zabbix.mu.Unlock()
	return s.zabbix.names
}

// ---- alarms ----

var hostClientRE = regexp.MustCompile(`^client:([0-9]+)$`)

// zabbixAlarms raises an alarm here for each problem in Zabbix that is severe
// enough, and ends it when the problem is over.
func (s *Server) zabbixAlarms(ctx context.Context, c *zabbix.Client, v *Service) error {
	l, err := c.List(ctx, "problem.get", zabbix.P{"output": []string{"objectid", "name", "clock", "severity"}, "source": 0, "object": 0, "suppressed": false, "severities": []int{2, 3, 4, 5}})
	if err != nil {
		return err
	}
	byTrigger := map[string]zabbix.Row{}
	for _, p := range l {
		if old := byTrigger[p.Str("objectid")]; old == nil || p.Int("clock") < old.Int("clock") {
			byTrigger[p.Str("objectid")] = p
		}
	}
	found := []zabbixProblem{}
	if len(byTrigger) > 0 {
		// Only what Zabbix itself shows: not of hosts that are off, and not what another problem explains.
		rows, err := c.List(ctx, "trigger.get", zabbix.P{"output": []string{"triggerid"}, "triggerids": sortedKeys(byTrigger), "monitored": true, "skipDependent": true, "selectHosts": []string{"host", "name"}})
		if err != nil {
			return err
		}
		for _, t := range rows {
			p := byTrigger[t.Str("triggerid")]
			x := zabbixProblem{Trigger: t.Str("triggerid"), Name: p.Str("name"), Severity: p.Int("severity"), Since: time.Unix(p.Int("clock"), 0)}
			if h := t.Rows("hosts"); len(h) > 0 {
				x.Host = h[0].Str("name")
				if n, ok := strings.CutPrefix(h[0].Str("host"), "orch-client-"); ok {
					x.source = "client:" + n
				}
			}
			found = append(found, x)
		}
	}
	slices.SortFunc(found, func(a, b zabbixProblem) int {
		return cmp.Or(int(b.Severity-a.Severity), b.Since.Compare(a.Since), strings.Compare(a.Trigger, b.Trigger))
	})
	s.zabbix.mu.Lock()
	s.zabbix.problems = found
	s.zabbix.mu.Unlock()

	open := map[string]bool{}
	st := s.store.Get()
	for _, p := range found {
		if v.Zabbix.Severity == 0 || p.Severity < int64(v.Zabbix.Severity) {
			continue
		}
		open[p.Trigger] = true
		_, known := st.Alerts[AlertZabbix+":"+p.Trigger]
		client := 0
		if m := hostClientRE.FindStringSubmatch(p.source); m != nil {
			client, _ = strconv.Atoi(m[1])
		}
		subject := p.Name
		if p.Host != "" {
			subject = p.Host + ": " + p.Name
		}
		s.alert(AlertZabbix, p.Trigger, client, subject, fmt.Sprintf("Zabbix has found a problem.\n\n%s\n\nSeverity: %s\nSince: %s\n\nhttps://%s/zabbix.php?action=problem.view", subject, severities[int(p.Severity)], p.Since.In(st.zone()).Format("2006-01-02 15:04"), st.fqdn(v)))
		if !known && v.Zabbix.Tickets {
			s.editZabbix(func(z *zabbixService) error {
				z.Open = maps.Clone(z.Open)
				if z.Open == nil {
					z.Open = map[string]int{}
				}
				z.Open[p.Trigger] = 0
				return nil
			})
		}
	}
	s.endZabbixAlerts(st, open)
	s.zabbixTickets(ctx, found, open)
	return nil
}

// endZabbixAlerts ends all alarms of Zabbix except for those in open.
func (s *Server) endZabbixAlerts(st *State, open map[string]bool) {
	for k := range st.Alerts {
		if x, ok := strings.CutPrefix(k, AlertZabbix+":"); ok && !open[x] && (x != "self" || open == nil) {
			s.alertOver(AlertZabbix, x)
		}
	}
}

// zabbixTickets opens a ticket in GLPI for each new alarm, and notes there when it is over.
// While GLPI doesn't answer, the next round tries again.
func (s *Server) zabbixTickets(ctx context.Context, found []zabbixProblem, open map[string]bool) {
	st := s.store.Get()
	v := st.zabbix()
	if v == nil || len(v.Zabbix.Open) == 0 || st.GLPI == nil {
		return
	}
	var todo []string
	for _, k := range sortedKeys(v.Zabbix.Open) {
		if n := v.Zabbix.Open[k]; n == 0 && open[k] || !open[k] {
			todo = append(todo, k)
		}
	}
	if len(todo) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	done := map[string]int{}
	err := s.withGLPI(ctx, func(c *glpi.Client) error {
		for _, k := range todo {
			n := v.Zabbix.Open[k]
			if !open[k] {
				if n > 0 {
					if err := c.Followup(ctx, n, "<p>Zabbix reports that the problem is over, "+time.Now().In(st.zone()).Format("2006-01-02 15:04")+".</p>"); err != nil {
						return err
					}
				}
				done[k] = -1
				continue
			}
			i := slices.IndexFunc(found, func(p zabbixProblem) bool { return p.Trigger == k })
			if i < 0 {
				continue
			}
			p := found[i]
			title := p.Name
			if p.Host != "" {
				title = p.Host + ": " + p.Name
			}
			text := fmt.Sprintf("<p>%s</p><p>Severity: %s<br>Since: %s</p><p>Opened by the orchestration server, because of a problem in <a href=\"https://%s\">Zabbix</a>.</p>", html.EscapeString(title), severities[int(p.Severity)], p.Since.In(st.zone()).Format("2006-01-02 15:04"), st.fqdn(v))
			n, url, err := c.OpenTicket(ctx, clip(title, 200), text, min(int(p.Severity), 5))
			if err != nil {
				return err
			}
			s.events.add(ctx, 0, fmt.Sprintf("Ticket %d opened in GLPI: %s (%s)", n, title, url), nil)
			done[k] = n
		}
		return nil
	})
	if len(done) > 0 {
		s.editZabbix(func(z *zabbixService) error {
			z.Open = maps.Clone(z.Open)
			for k, n := range done {
				if n < 0 {
					delete(z.Open, k)
				} else {
					z.Open[k] = n
				}
			}
			return nil
		})
	}
	s.zabbix.mu.Lock()
	before := s.zabbix.ticketErr
	s.zabbix.ticketErr = errText(err)
	s.zabbix.mu.Unlock()
	if err != nil && before == "" {
		s.events.add(ctx, 0, "Open a ticket in GLPI for a problem in Zabbix", err)
	}
}

// ---- pages ----

type zabbixView struct {
	Days     int             `json:"days"`
	Years    int             `json:"years"`
	Machines bool            `json:"machines"`
	Severity int             `json:"severity"`
	Tickets  bool            `json:"tickets"`
	Ports    bool            `json:"ports"`
	Error    string          `json:"error"`
	Worked   time.Time       `json:"worked,omitzero"`
	Waiting  int             `json:"waiting"` // values
	Devices  []zabbixDevice  `json:"devices"`
	Sources  []zabbixSource  `json:"sources"` // everything else that it stores for this server
	Problems []zabbixProblem `json:"problems"`
	Names    []string        `json:"templates"`
}

type zabbixDevice struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Address  string `json:"address"`
	Model    string `json:"model"`
	Choice   string `json:"choice"` // empty: what fits
	Template string `json:"template"`
	Source   string `json:"source"`
	State    string `json:"state"` // off, asking, silent, new, ok or bad
	Error    string `json:"error"`
	Values   int64  `json:"values"`
}

type zabbixSource struct {
	Source string `json:"source"`
	Name   string `json:"name"`
	On     bool   `json:"on"`
	Values int64  `json:"values"`
}

func (s *Server) zabbixView(st *State, v *Service) *zabbixView {
	set := v.Zabbix
	x := &zabbixView{Days: set.Days, Years: set.Years, Machines: set.Machines, Severity: set.Severity, Tickets: set.Tickets, Ports: set.Ports, Devices: []zabbixDevice{}, Sources: []zabbixSource{}, Problems: []zabbixProblem{}, Names: []string{}}
	z := &s.zabbix
	z.mu.Lock()
	defer z.mu.Unlock()
	x.Error, x.Worked, x.Waiting = z.err, z.ok, len(z.queue.Values)
	x.Problems, x.Names = append(x.Problems, z.problems...), append(x.Names, z.names...)
	known := map[string]bool{}
	for _, d := range st.NetDevices {
		source := netSource(d)
		y := zabbixDevice{ID: d.ID, Name: cmp.Or(d.Name, d.Address), Address: d.Address, Model: d.Model, Choice: set.Templates[d.ID], Source: source}
		y.Template = cmp.Or(y.Choice, set.Found[d.ID])
		h, there := z.hosts[source]
		known[source] = true
		switch a := z.asked[d.ID]; {
		case y.Choice == zabbixOff:
			y.State, y.Template = "off", ""
		case !there && a.err != "":
			y.State, y.Error = "silent", a.err
		case !there:
			y.State = "asking"
		default:
			y.State, y.Error, y.Values = []string{"new", "ok", "bad"}[min(max(h.State, 0), 2)], h.Error, h.Items
		}
		x.Devices = append(x.Devices, y)
	}
	for _, source := range sortedKeys(z.hosts) {
		if h := z.hosts[source]; !known[source] {
			x.Sources = append(x.Sources, zabbixSource{source, h.Name, h.On, h.Items})
		}
	}
	slices.SortStableFunc(x.Sources, func(a, b zabbixSource) int { return strings.Compare(a.Name, b.Name) })
	return x
}

func (s *Server) zabbixRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	// open gives f the connection to Zabbix, and the host of a source.
	open := func(f func(w http.ResponseWriter, r *http.Request, c *zabbix.Client, v *Service, h zabbixLive)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			c, v, err := s.openZabbix()
			if c == nil {
				httpError(w, http.StatusConflict, cmp.Or(err, errors.New("there is no Zabbix on this server yet")))
				return
			}
			s.zabbix.mu.Lock()
			h, there := s.zabbix.hosts[r.PathValue("source")]
			s.zabbix.mu.Unlock()
			if !there {
				httpError(w, http.StatusNotFound, errors.New("Zabbix has no values of this machine yet"))
				return
			}
			f(w, r, c, v, h)
		}
	}
	mux.HandleFunc("GET /api/zabbix/{source}", open(func(w http.ResponseWriter, r *http.Request, c *zabbix.Client, _ *Service, h zabbixLive) {
		l, err := c.List(r.Context(), "item.get", zabbix.P{"output": []string{"itemid", "name", "units", "value_type", "lastvalue", "lastclock", "state", "error"}, "hostids": h.ID, "monitored": true, "selectValueMap": []string{"mappings"}, "sortfield": "name", "webitems": false})
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		out := []m{}
		for _, i := range l {
			at := i.Int("lastclock")
			if at == 0 {
				continue
			}
			kind := i.Int("value_type")
			y := m{"id": i.Str("itemid"), "name": i.Str("name"), "unit": strings.TrimPrefix(i.Str("units"), "!"), "value": clip(i.Str("lastvalue"), 200), "at": time.Unix(at, 0), "number": kind == 0 || kind == 3}
			if vm, _ := i["valuemap"].(map[string]any); vm != nil {
				for _, p := range zabbix.Row(vm).Rows("mappings") {
					if p.Str("type") == "0" && p.Str("value") == i.Str("lastvalue") {
						y["text"] = p.Str("newvalue")
					}
				}
			}
			out = append(out, y)
		}
		writeJSON(w, m{"host": h.ID, "name": h.Name, "values": out})
	}))
	mux.HandleFunc("GET /api/zabbix/{source}/{item}", open(func(w http.ResponseWriter, r *http.Request, c *zabbix.Client, v *Service, h zabbixLive) {
		hours, _ := strconv.Atoi(r.URL.Query().Get("hours"))
		if hours < 1 || hours > v.Zabbix.Years*366*24 {
			hours = 24
		}
		l, err := c.List(r.Context(), "item.get", zabbix.P{"output": []string{"itemid", "value_type"}, "hostids": h.ID, "itemids": r.PathValue("item")})
		if err == nil && (len(l) == 0 || l[0].Int("value_type") != 0 && l[0].Int("value_type") != 3) {
			err = errors.New("Zabbix has no numbers for this")
		}
		var points []Point
		if err == nil {
			now := time.Now()
			points, err = zabbixPoints(r.Context(), c, l[0].Str("itemid"), l[0].Int("value_type"), v.Zabbix.Days, now.Add(-time.Duration(hours)*time.Hour), now)
		}
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, thin(points, 600))
	}))
	mux.HandleFunc("DELETE /api/zabbix/{source}", open(func(w http.ResponseWriter, r *http.Request, c *zabbix.Client, _ *Service, h zabbixLive) {
		source := r.PathValue("source")
		if h.On {
			httpError(w, http.StatusConflict, errors.New("this machine is still recorded"))
			return
		}
		err := c.Call(r.Context(), "host.delete", []string{h.ID}, nil)
		if err == nil {
			s.zabbix.mu.Lock()
			delete(s.zabbix.hosts, source)
			s.zabbix.mu.Unlock()
		}
		s.events.add(r.Context(), 0, "Delete the values of "+h.Name+" in Zabbix", err)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, ok)
	}))
	mux.HandleFunc("PUT /api/zabbix-devices/{id}", func(w http.ResponseWriter, r *http.Request) {
		d := s.pathDevice(w, r)
		var in struct {
			Template string `json:"template"` // empty: what fits. "off": not at all
		}
		if d == nil || !readJSON(w, r, &in) {
			return
		}
		if in.Template != "" && in.Template != zabbixOff && !slices.Contains(s.zabbixNames(), in.Template) {
			httpError(w, http.StatusBadRequest, errors.New("Zabbix has no such template"))
			return
		}
		if err := s.editZabbix(func(z *zabbixService) error {
			z.Templates, z.Found = maps.Clone(z.Templates), maps.Clone(z.Found)
			if z.Templates == nil {
				z.Templates = map[string]string{}
			}
			delete(z.Found, d.ID) // it is asked again when it comes back
			if z.Templates[d.ID] = in.Template; in.Template == "" {
				delete(z.Templates, d.ID)
			}
			return nil
		}); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		s.zabbix.mu.Lock()
		delete(s.zabbix.asked, d.ID)
		s.zabbix.mu.Unlock()
		s.events.add(r.Context(), 0, "What Zabbix records of "+cmp.Or(d.Name, d.Address)+" changed", nil)
		go s.zabbixRound(s.ctx, time.Now())
		writeJSON(w, ok)
	})
	mux.HandleFunc("POST /api/zabbix-round", func(w http.ResponseWriter, r *http.Request) {
		if s.store.Get().zabbix() == nil {
			httpError(w, http.StatusConflict, errors.New("there is no Zabbix on this server yet"))
			return
		}
		s.zabbix.mu.Lock()
		for k, a := range s.zabbix.asked {
			if a.err != "" {
				delete(s.zabbix.asked, k)
			}
		}
		s.zabbix.mu.Unlock()
		s.zabbixRound(s.ctx, time.Now())
		s.zabbix.mu.Lock()
		err := s.zabbix.err
		s.zabbix.mu.Unlock()
		if err != "" {
			httpError(w, http.StatusConflict, errors.New(err))
			return
		}
		writeJSON(w, ok)
	})
}
