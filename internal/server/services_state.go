package server

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/svc"
)

// Services of this server: programs that it deploys into Linux containers on
// its own machine, such as the LDAP server, GLPI and MediaWiki. A service is described
// here. services_run.go starts and stops its container, services_deploy.go puts
// the program into it, services_backup.go copies it.

// Kinds of services.
const (
	svcLDAP    = "ldap"
	svcGLPI    = "glpi"
	svcWiki    = "wiki"
	svcWazuh   = "wazuh"
	svcFlow    = "netflow"
	svcMQTT    = "mqtt"
	svcNodeRED = "nodered"
	svcHome    = "home"
	svcZabbix  = "zabbix"
	svcSyslog  = "syslog"
)

// serviceKind is what the common parts need to know about a kind.
type serviceKind struct {
	Name     string // of the program
	Host     string // suggested
	Ports    string // open for everybody, besides SSH
	Keep     string // packages that the hardening would remove
	Cores    int
	MemoryMB int
	DiskGB   int
	HTTPS    bool // has a web page
	LDAP     bool // uses the LDAP server for its own users
	System   serviceSystem
	LeastMB  int  // of memory, when it is less than usual
	Closed   bool // no SSH and no Wazuh agent: only this server gets in, and its log goes to the syslog server
	// Profiles are what a group of the LDAP server can be given in the program,
	// and Rights is where a new one starts.
	Profiles []string
	Rights   []groupRight
}

var serviceKinds = map[string]serviceKind{
	svcLDAP: {Name: "LDAP server", Host: "ldap", Ports: "636", Keep: "slapd ldap-utils", Cores: 1, MemoryMB: 1024, DiskGB: 10, System: debian},
	svcGLPI: {Name: "GLPI", Host: "glpi", Ports: "80 443", Keep: "rsync apache2", Cores: 2, MemoryMB: 3072, DiskGB: 40, HTTPS: true, LDAP: true, System: debian, Profiles: glpiProfiles, Rights: glpiRights},
	svcWiki: {Name: "MediaWiki", Host: "wiki", Ports: "80 443", Keep: "rsync apache2", Cores: 2, MemoryMB: 2048, DiskGB: 40, HTTPS: true, LDAP: true, System: debian, Profiles: wikiProfiles, Rights: wikiRights},
	svcFlow: {Name: "NetFlow server", Host: "netflow", Ports: "80 443 udp/" + flowPort, Keep: "rsync apache2", Cores: 2, MemoryMB: 2048, DiskGB: 40, HTTPS: true, LDAP: true, System: debian, Profiles: flowProfiles, Rights: flowRights},
	// It has no people of its own, only accounts of devices, see mqttDevice.
	svcMQTT:    {Name: "MQTT broker", Host: "mqtt", Ports: mqttTLS, Keep: "", Cores: 1, MemoryMB: 512, DiskGB: 10, LDAP: true, System: debian},
	svcNodeRED: {Name: "Node-RED", Host: "node-red", Ports: "80 443", Keep: "rsync apache2", Cores: 2, MemoryMB: 1024, DiskGB: 20, HTTPS: true, LDAP: true, System: debian, Profiles: nodeProfiles, Rights: nodeRights},
	// Port 5353 is for finding devices in the network.
	svcHome:   {Name: "Home Assistant", Host: "home", Ports: "80 443 udp/5353", Keep: "rsync apache2", Cores: 2, MemoryMB: 2048, DiskGB: 40, HTTPS: true, LDAP: true, System: debian, Profiles: homeProfiles, Rights: homeRights},
	svcZabbix: {Name: "Zabbix", Host: "zabbix", Ports: "80 443", Keep: "rsync apache2", Cores: 2, MemoryMB: 4096, DiskGB: 80, HTTPS: true, LDAP: true, System: debian, Profiles: zabbixProfiles, Rights: zabbixRights},
	// It has no people of its own. What it holds is shown by this server.
	svcSyslog: {Name: "Syslog server", Host: "syslog", Cores: 1, MemoryMB: 1024, DiskGB: 60, LDAP: true, System: debian},
	// See bootservices.go.
	svcDHCP: {Name: "DHCP server", Host: "dhcp", Ports: "udp/67", Keep: "kea-dhcp4-server", Cores: 1, MemoryMB: 256, LeastMB: 256, DiskGB: 5, Closed: true, System: debian},
	svcDNS:  {Name: "DNS server", Host: "dns", Ports: "53 udp/53", Keep: "bind9", Cores: 1, MemoryMB: 256, LeastMB: 256, DiskGB: 5, Closed: true, System: debian},
	svcTFTP: {Name: "TFTP server", Host: "tftp", Ports: "udp/69", Keep: "tftpd-hpa", Cores: 1, MemoryMB: 256, LeastMB: 256, DiskGB: 5, Closed: true, System: debian},
	// For up to 25 agents, as its guide says. It supports no Debian.
	svcWazuh: {Name: "Wazuh", Host: "wazuh", Ports: "443 1517", Keep: "rsync", Cores: 4, MemoryMB: 8192, DiskGB: 120, HTTPS: true, LDAP: true, System: ubuntu, Profiles: wazuhProfiles, Rights: wazuhRights},
}

// States of a service.
const (
	svcDeploying = "deploying"
	svcReady     = "ready"
	svcFailed    = "failed" // the deployment did
)

// Service is a program in a container on this server. What is secret in it is
// encrypted with State.ServiceKey.
type Service struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Host    string `json:"host"` // its name in our DNS domain
	Address string `json:"address"`
	MAC     string `json:"mac"`
	// VLAN stays 0 as long as this server has no address in any VLAN: it has to
	// reach its services, and they use its DNS.
	VLAN int `json:"vlan,omitempty"`

	Cores    int    `json:"cores"`
	MemoryMB int    `json:"memoryMb"`
	DiskGB   int    `json:"diskGb"`
	Storage  string `json:"storage"`
	File     string `json:"file"` // its disk, on the storage
	Template string `json:"template"`

	State   string    `json:"state"`
	Error   string    `json:"error,omitempty"`
	On      bool      `json:"on"` // it is meant to run
	Version string    `json:"version,omitempty"`
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated,omitzero"`

	Linux sealedLogin `json:"linux"`
	App   sealedLogin `json:"app"`
	Notes []byte      `json:"notesSecret,omitempty"`

	Cert    string `json:"cert,omitempty"`
	CertKey []byte `json:"certKey,omitempty"`
	OwnCert bool   `json:"ownCert,omitempty"` // somebody brought it along

	// Bind is the password of its account in the LDAP server.
	Bind []byte `json:"bindPassword,omitempty"`

	LDAP   *ldapService   `json:"ldap,omitempty"`
	GLPI   *glpiService   `json:"glpi,omitempty"`
	Wiki   *wikiService   `json:"wiki,omitempty"`
	Wazuh  *wazuhService  `json:"wazuh,omitempty"`
	Flow   *flowService   `json:"netflow,omitempty"`
	Zabbix *zabbixService `json:"zabbix,omitempty"`
	MQTT   *mqttService   `json:"mqtt,omitempty"`
	Node   *nodeService   `json:"nodered,omitempty"`

	Home *homeService `json:"home,omitempty"`

	Syslog *syslogService `json:"syslog,omitempty"`

	// For the deployment, until it is over.
	First   *firstPerson `json:"first,omitempty"`
	Archive *fileRef     `json:"archive,omitempty"`

	// Applied says which settings are in the container, see settle.
	Applied map[string]string `json:"applied,omitempty"`
}

type sealedLogin struct {
	User     string `json:"user"`
	Password []byte `json:"password,omitempty"`
}

type ldapService struct {
	Base string `json:"base"`
}

type glpiService struct {
	Password []byte       `json:"apiPassword,omitempty"` // of this server's account
	Token    []byte       `json:"apiToken,omitempty"`
	Rights   []groupRight `json:"rights"`
}

type wikiService struct {
	Title  string       `json:"title"`
	Open   bool         `json:"open"` // everybody in the network reads, without an account
	Rights []groupRight `json:"rights"`
	Copied time.Time    `json:"copied,omitzero"` // the readable copy that is in the container
}

// groupRight gives the members of an LDAP group a profile in the program.
type groupRight struct {
	Group   string `json:"group"`
	Profile string `json:"profile"`
}

// glpiRights are in the order of their weight: the last one that fits
// somebody is what that person starts with.
var glpiRights = []groupRight{{svc.Users, "Self-Service"}, {svc.ReadOnly, "Read-Only"}, {"technicians", "Technician"}, {svc.Administrators, "Super-Admin"}}

var glpiProfiles = []string{"Self-Service", "Observer", "Hotliner", "Technician", "Supervisor", "Read-Only", "Admin", "Super-Admin"}

// In the wiki somebody in several groups gets the most of them.
var (
	wikiRights   = []groupRight{{svc.ReadOnly, "Reader"}, {svc.Users, "Editor"}, {"technicians", "Editor"}, {svc.Administrators, "Administrator"}}
	wikiProfiles = []string{"Reader", "Editor", "Administrator"}
)

const apiUser = "orchestration-server"

func (v *Service) kind() serviceKind { return serviceKinds[v.Kind] }
func (v *Service) name() string      { return v.kind().Name }

// ports are those that its firewall opens for everybody, besides SSH. See openPorts.
func (v *Service) ports() string {
	p := v.kind().Ports
	if v.MQTT != nil && v.MQTT.Plain {
		p += " " + mqttPlain
	}
	return p
}

// rights is where a service keeps what each LDAP group may do in it, or nil.
func (v *Service) rights() *[]groupRight {
	switch {
	case v.Kind == svcGLPI && v.GLPI != nil:
		return &v.GLPI.Rights
	case v.Kind == svcWiki && v.Wiki != nil:
		return &v.Wiki.Rights
	case v.Kind == svcWazuh && v.Wazuh != nil:
		return &v.Wazuh.Rights
	case v.Kind == svcFlow && v.Flow != nil:
		return &v.Flow.Rights
	case v.Kind == svcZabbix && v.Zabbix != nil:
		return &v.Zabbix.Rights
	case v.Kind == svcNodeRED && v.Node != nil:
		return &v.Node.Rights
	case v.Kind == svcHome && v.Home != nil:
		return &v.Home.Rights
	}
	return nil
}

func (s *State) service(id string) *Service {
	for _, v := range s.Services {
		if v.ID == id {
			return v
		}
	}
	return nil
}

func (s *State) serviceOf(kind string) *Service {
	for _, v := range s.Services {
		if v.Kind == kind {
			return v
		}
	}
	return nil
}

// fqdn is the name that people type, and that is in its certificate.
func (s *State) fqdn(v *Service) string { return v.Host + "." + s.Settings.Domain }

// ready is a service that others can count on.
func (s *State) ready(kind string) *Service {
	if v := s.serviceOf(kind); v != nil && v.State == svcReady {
		return v
	}
	return nil
}

// ldap is the LDAP server when it is ready for others.
func (s *State) ldap() *Service {
	return s.ready(svcLDAP)
}

// ---- secrets ----

func (s *State) seal(plain string) ([]byte, error) {
	if len(s.ServiceKey) == 0 {
		s.ServiceKey = make([]byte, 32)
		rand.Read(s.ServiceKey)
	}
	a, err := tpmCipher(s.ServiceKey)
	if err != nil {
		return nil, err
	}
	n := make([]byte, a.NonceSize())
	rand.Read(n)
	return a.Seal(n, n, []byte(plain), nil), nil
}

var errSealed = errors.New("a saved password can't be read, because the settings came from a backup without a password")

func (s *State) unseal(b []byte) (string, error) {
	if len(b) == 0 {
		return "", nil
	}
	a, err := tpmCipher(s.ServiceKey)
	if err != nil || len(b) < a.NonceSize() {
		return "", errSealed
	}
	p, err := a.Open(nil, b[:a.NonceSize()], b[a.NonceSize():], nil)
	if err != nil {
		return "", errSealed
	}
	return string(p), nil
}

// serviceSecrets are all secrets of a service, to keep them out of the task list.
func (s *State) serviceSecrets(v *Service) (out []string) {
	l := [][]byte{v.Linux.Password, v.App.Password, v.Bind, v.CertKey}
	if v.First != nil {
		l = append(l, v.First.Password)
	}
	if v.GLPI != nil {
		l = append(l, v.GLPI.Password, v.GLPI.Token)
	}
	if v.Zabbix != nil {
		l = append(l, v.Zabbix.Password)
	}
	if v.MQTT != nil {
		l = slices.AppendSeq(l, maps.Values(v.MQTT.Keys))
		for _, d := range v.MQTT.Devices {
			l = append(l, d.Password)
		}
	}
	for _, b := range l {
		if p, err := s.unseal(b); err == nil && p != "" {
			out = append(out, p)
		}
	}
	return out
}

// fillSecrets makes what a service lacks. After a restore of settings without
// a password that is all of it, and settle puts it into the container.
func (s *State) fillSecrets(v *Service) error {
	need := func(b *[]byte, fresh func() string) error {
		if len(*b) > 0 {
			if _, err := s.unseal(*b); err == nil {
				return nil
			}
		}
		x, err := s.seal(fresh())
		*b = x
		return err
	}
	err := errors.Join(need(&v.Linux.Password, newPassword), need(&v.App.Password, func() string { return newAppPassword(v.Kind) }))
	if v.Kind != svcLDAP {
		err = errors.Join(err, need(&v.Bind, newPassword))
	}
	if v.GLPI != nil {
		err = errors.Join(err, need(&v.GLPI.Password, newPassword), need(&v.GLPI.Token, func() string { return randomHex(20) }))
	}
	if v.Zabbix != nil {
		err = errors.Join(err, need(&v.Zabbix.Password, newPassword))
	}
	if v.MQTT != nil {
		q := *v.MQTT
		q.Keys = map[string][]byte{}
		for _, u := range mqttPrograms {
			k := v.MQTT.Keys[u]
			err = errors.Join(err, need(&k, newPassword))
			q.Keys[u] = k
		}
		v.MQTT = &q
	}
	if _, kerr := s.unseal(v.CertKey); kerr != nil {
		v.Cert, v.CertKey, v.OwnCert = "", nil, false
	}
	if _, kerr := s.unseal(v.Notes); kerr != nil {
		v.Notes = nil
	}
	return err
}

// newAppPassword is one for the program of a service, which may have rules of its own.
func newAppPassword(kind string) string {
	for {
		if p := newPassword(); checkAppPassword(kind, p) == nil {
			return p
		}
	}
}

// newPassword is easy to read and to type: no l, I, 1, O and 0.
func newPassword() string {
	const abc = "abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	for {
		var b strings.Builder
		for i := range 20 {
			if i > 0 && i%5 == 0 {
				b.WriteByte('-')
			}
			n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(abc))))
			b.WriteByte(abc[n.Int64()])
		}
		if p := b.String(); svc.CheckPassword(strings.ReplaceAll(p, "-", "")) == nil {
			return p
		}
	}
}

// certify gives a service a certificate of ours when it has none for its name,
// or when that runs out soon.
func (s *State) certify(v *Service, now time.Time) error {
	key, err := s.unseal(v.CertKey)
	if err == nil && key != "" {
		p := svc.Pair{Cert: v.Cert, Key: key}
		if v.OwnCert || p.Check(now, s.fqdn(v)) == nil && p.Check(now, v.Address) == nil && p.Ends().Sub(now) > 60*24*time.Hour && p.Ends().Sub(now) < 900*24*time.Hour {
			return nil
		}
	}
	ca, err := s.authority()
	if err != nil {
		return err
	}
	p, err := ca.Issue(now, v.Address, s.fqdn(v), v.Host)
	if err != nil {
		return err
	}
	v.Cert, v.OwnCert = p.Cert, false
	v.CertKey, err = s.seal(p.Key)
	return err
}

// authority signs the certificates of the services. It is made when it is
// needed first.
func (s *State) authority() (svc.Pair, error) {
	if s.ServiceCA != nil {
		if key, err := s.unseal(s.ServiceCA.Key); err == nil && key != "" {
			return svc.Pair{Cert: s.ServiceCA.Cert, Key: key}, nil
		}
	}
	p, err := svc.NewCA()
	if err != nil {
		return p, err
	}
	key, err := s.seal(p.Key)
	s.ServiceCA = &serviceCA{p.Cert, key}
	return p, err
}

type serviceCA struct {
	Cert string `json:"cert"`
	Key  []byte `json:"certKey,omitempty"`
}

// ---- checks ----

var serviceIDRE = regexp.MustCompile(`^s[0-9a-f]{8}$`)

func (s *State) checkHost(v *Service, host string) error {
	if !nameRE.MatchString(host) {
		return errors.New("the name can contain small letters, digits and dashes")
	}
	if host == "server" || slices.ContainsFunc(s.Clients, func(c *Client) bool { return c.Name == host }) {
		return fmt.Errorf("the name %s is used by a client or this server already", host)
	}
	if x := s.serviceNamed(host); x != nil && x.ID != v.ID {
		return fmt.Errorf("the name %s is used by %s already", host, x.name())
	}
	return nil
}

func (s *State) serviceNamed(host string) *Service {
	i := slices.IndexFunc(s.Services, func(x *Service) bool { return x.Host == host })
	if i < 0 {
		return nil
	}
	return s.Services[i]
}

// serviceAddress checks the address for a service.
func (s *State) serviceAddress(v *Service, address string) (string, error) {
	return s.fixedAddress(&Client{MACs: []string{v.MAC}}, true, address)
}

// freeAddress suggests an address for a new service.
func (s *State) freeAddress() string {
	p, err := netip.ParsePrefix(s.Settings.Address)
	if err != nil {
		return ""
	}
	a := p.Masked().Addr()
	for range 20 {
		a = a.Next()
	}
	for range 2000 {
		if x, err := s.serviceAddress(&Service{}, a.String()); err == nil {
			return x
		}
		a = a.Next()
		if !p.Contains(a) {
			a = p.Masked().Addr().Next()
		}
	}
	return ""
}

func (v *Service) checkSize() error {
	switch {
	case v.Cores < 1 || v.Cores > 64:
		return errors.New("the number of processor cores must be between 1 and 64")
	case v.MemoryMB < cmp.Or(v.kind().LeastMB, 512) || v.MemoryMB > 256<<10:
		return fmt.Errorf("the memory must be between %d MB and 256 GB", cmp.Or(v.kind().LeastMB, 512))
	case v.DiskGB < 5 || v.DiskGB > 4000:
		return errors.New("the disk must be between 5 and 4000 GB")
	}
	return nil
}

func checkRights(kind string, l []groupRight) error {
	if len(l) > 100 {
		return errors.New("there are too many groups")
	}
	for i, r := range l {
		if !svc.GroupName(r.Group) || slices.ContainsFunc(l[:i], func(x groupRight) bool { return x.Group == r.Group }) {
			return errors.New("the list of groups has one twice, or a name that is not valid")
		}
		if k := serviceKinds[kind]; !slices.Contains(k.Profiles, r.Profile) {
			return fmt.Errorf("%s has no profile %q", k.Name, r.Profile)
		}
	}
	return nil
}

func (w *wikiService) check() error {
	w.Title = strings.TrimSpace(w.Title)
	if w.Title == "" || len(w.Title) > 60 || strings.ContainsFunc(w.Title, func(r rune) bool { return r < 32 || strings.ContainsRune("<>[]{}|#", r) }) {
		return errors.New("the title of the wiki can have up to 60 characters, and none of < > [ ] { } | #")
	}
	return nil
}

// checkServices is for a backup of the settings.
func (s *State) checkServices() error {
	bad := errors.New("its list of server services is damaged")
	seen := map[string]bool{}
	for _, v := range s.Services {
		if v == nil || !serviceIDRE.MatchString(v.ID) || serviceKinds[v.Kind].Name == "" || seen[v.ID] || seen[v.Kind] || !nameRE.MatchString(v.Host) || !macRE.MatchString(v.MAC) ||
			checkFilePath(v.File) != nil || !templateIDRE.MatchString(v.Template) || v.checkSize() != nil || v.Linux.User != svc.LocalUser {
			return bad
		}
		if _, err := parseV4("the address of a service", v.Address); err != nil {
			return err
		}
		if v.Kind == svcLDAP && (v.LDAP == nil || !baseRE.MatchString(v.LDAP.Base)) || len(v.kind().Profiles) > 0 && (v.rights() == nil || checkRights(v.Kind, *v.rights()) != nil) || v.Kind == svcWiki && v.Wiki.check() != nil || v.Kind == svcWazuh && v.Wazuh.check() != nil || v.Kind == svcFlow && v.Flow.check(v.DiskGB) != nil || v.Kind == svcMQTT && v.MQTT.check() != nil || v.Kind == svcHome && v.Home.check() != nil || v.Kind == svcZabbix && v.Zabbix.check() != nil || v.Kind == svcSyslog && v.Syslog.check(v.DiskGB) != nil {
			return bad
		}
		seen[v.ID], seen[v.Kind] = true, true
	}
	return nil
}

var baseRE = regexp.MustCompile(`^dc=[a-z0-9-]+(,dc=[a-z0-9-]+)*$`)

// servicesFit refuses network settings that no longer go with the services.
func (s *State) servicesFit() error {
	for _, v := range s.Services {
		if _, err := s.serviceAddress(v, v.Address); err != nil {
			return fmt.Errorf("%s runs on this server with the address %s, and that does not fit: %w", v.name(), v.Address, err)
		}
	}
	return nil
}

// serviceFile names the service that needs a file on a storage. With an empty
// path it is any file.
func (s *State) serviceFile(storage, p string) string {
	for _, v := range s.Services {
		if v.Storage == storage && (p == "" || v.File == p || v.Wazuh != nil && slices.ContainsFunc(v.Wazuh.Agents, func(a wazuhPacked) bool { return a.File == p })) {
			return v.name()
		}
	}
	return ""
}

// forgetServices is for a restored backup of the settings. What was in the
// middle of something has to begin again, and everything is put into the
// containers once more.
func (s *State) forgetServices(now *State) {
	if len(s.ServiceKey) == 0 {
		s.ServiceKey = now.ServiceKey
	}
	for _, v := range s.Services {
		if v.State == svcDeploying {
			v.State, v.Error = svcFailed, "the settings of this server were restored from a backup in the meantime"
		}
		v.Applied = nil
		if v.Zabbix != nil { // what is in Zabbix may be newer
			z := *v.Zabbix
			z.Hosts = nil
			v.Zabbix = &z
		}
		s.fillSecrets(v)
	}
}

// withoutSecrets is for a backup without a password.
func (s *State) withoutServiceSecrets() {
	s.ServiceKey = nil
	if s.ServiceCA != nil {
		s.ServiceCA = &serviceCA{Cert: s.ServiceCA.Cert}
	}
	l := make([]*Service, len(s.Services))
	for i, v := range s.Services {
		x := *v
		x.Linux.Password, x.App.Password, x.Notes, x.CertKey, x.Bind, x.First, x.Applied = nil, nil, nil, nil, nil, nil, nil
		if v.GLPI != nil {
			g := *v.GLPI
			g.Password, g.Token = nil, nil
			x.GLPI = &g
		}
		if v.Zabbix != nil {
			z := *v.Zabbix
			z.Password, z.Hosts = nil, nil
			x.Zabbix = &z
		}
		if v.MQTT != nil {
			x.MQTT = v.MQTT.withoutSecrets()
		}
		l[i] = &x
	}
	s.Services = l
}

// digest is short for a group of settings, to see whether they changed.
func digest(v ...any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

func prefixBits(cidr string) string {
	p, _ := netip.ParsePrefix(cidr)
	return strconv.Itoa(p.Bits())
}
