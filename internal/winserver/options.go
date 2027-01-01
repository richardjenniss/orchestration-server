// Package winserver describes what a Windows Server gets on top of Windows:
// roles and features, a domain, and the settings of the common roles. It turns
// that into PowerShell scripts, which the agent runs in the new server.
package winserver

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Options is what the administrator chooses in the wizard. Passwords are not
// part of it. Secrets names those that are asked for when a server is made.
type Options struct {
	Address  string   `json:"address"`  // fixed address on the orchestration network, or empty for DHCP
	Tools    bool     `json:"tools"`    // also install the management tools of each role
	Features []string `json:"features"` // ticked by hand, by their names in PowerShell

	// These roles have settings. Nil means not chosen.
	AD     *AD     `json:"ad,omitempty"`
	CA     *CA     `json:"ca,omitempty"`
	NPS    *NPS    `json:"nps,omitempty"`
	DHCP   *DHCP   `json:"dhcp,omitempty"`
	DNS    *DNS    `json:"dns,omitempty"`
	Files  *Files  `json:"files,omitempty"`
	IIS    *IIS    `json:"iis,omitempty"`
	Print  *Print  `json:"print,omitempty"`
	HyperV *HyperV `json:"hyperv,omitempty"`
	WSUS   *WSUS   `json:"wsus,omitempty"`
	RDS    *RDS    `json:"rds,omitempty"`
}

// AD makes the server the first of a new domain, one more controller of an
// existing one, or a member. "present" is for a server that is in the domain
// already and gets more roles.
type AD struct {
	Mode    string `json:"mode"` // forest, replica, join or present
	Domain  string `json:"domain"`
	NetBIOS string `json:"netbios"` // forest
	DNS     string `json:"dns"`     // replica and join: a server that knows the domain
	User    string `json:"user"`    // all but forest
	OU      string `json:"ou"`      // join
}

type CA struct {
	Enterprise bool   `json:"enterprise"` // known to the domain, otherwise on its own
	Name       string `json:"name"`
	Years      int    `json:"years"`
	KeyBits    int    `json:"keyBits"`
	Web        bool   `json:"web"`
}

type NPS struct {
	Clients  []Radius `json:"clients"`
	Register bool     `json:"register"` // lets it read the accounts of the domain
}

type Radius struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

// DHCP hands out addresses on another network than the orchestration server's.
type DHCP struct {
	Address string `json:"address"` // of this server on that network, such as 192.168.50.1/24
	Name    string `json:"name"`
	Start   string `json:"start"`
	End     string `json:"end"`
	Router  string `json:"router"`
	DNS     string `json:"dns"`
	Domain  string `json:"domain"`
	Hours   int    `json:"hours"`
}

type DNS struct {
	Forwarders []string `json:"forwarders"` // none means the orchestration server
	Zones      []string `json:"zones"`
}

type Files struct {
	Shares []Share `json:"shares"`
	Quotas bool    `json:"quotas"` // File Server Resource Manager
	Dedup  bool    `json:"dedup"`
}

type Share struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Change  string `json:"change"` // who may change files. Empty for everybody who can sign in
	Read    string `json:"read"`   // who may only read
	Encrypt bool   `json:"encrypt"`
}

type IIS struct {
	Name        string `json:"name"` // of a site. Empty for only the default one
	Path        string `json:"path"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	StopDefault bool   `json:"stopDefault"`
	ASP         bool   `json:"asp"`
}

type Print struct {
	Printers []Printer `json:"printers"`
}

// Printer is a network printer that understands IPP.
type Printer struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

type HyperV struct {
	Path   string `json:"path"`
	Switch string `json:"switch"` // name of a virtual switch on the main adapter, or empty
}

type WSUS struct {
	Path      string   `json:"path"`
	Languages []string `json:"languages"` // such as en or de
	At        string   `json:"at"`        // daily time of the synchronization, or empty
}

type RDS struct {
	Mode  string `json:"mode"`  // user or device
	Users string `json:"users"` // who may sign in, besides administrators
}

// Secret is a password that is asked for when a server is made.
type Secret struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Hint  string `json:"hint"`
	Min   int    `json:"min"`
}

// IDs of secrets.
const (
	SecretDSRM  = "dsrm"
	SecretJoin  = "join"
	SecretAdmin = "admin" // the server's own, which the answer file has
	radius      = "radius:"
)

// Controller says whether the server becomes a domain controller.
func (o *Options) Controller() bool {
	return o.AD != nil && (o.AD.Mode == "forest" || o.AD.Mode == "replica")
}

func (o *Options) Secrets() []Secret {
	l := []Secret{}
	if a := o.AD; a != nil {
		if o.Controller() {
			l = append(l, Secret{SecretDSRM, "Recovery password of Active Directory", "For repairs of this domain controller (Directory Services Restore Mode). Write it down.", 8})
		}
		if a.Mode != "forest" && a.User != "" {
			l = append(l, Secret{SecretJoin, "Password of " + a.User, "Only kept until the server has its roles.", 1})
		}
	}
	if o.NPS != nil {
		for _, c := range o.NPS.Clients {
			l = append(l, Secret{radius + c.Name, "RADIUS secret of " + c.Name, "The same one that is set in the device at " + c.Address + ".", 8})
		}
	}
	return l
}

// CheckSecrets makes sure that every password is there, and returns only the known ones.
func (o *Options) CheckSecrets(in map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for _, s := range o.Secrets() {
		v := in[s.ID]
		if len([]rune(v)) < s.Min || len(v) > 128 || strings.ContainsFunc(v, unicode.IsControl) {
			if v == "" || s.Min < 2 {
				return nil, fmt.Errorf("enter this: %s", s.Label)
			}
			return nil, fmt.Errorf("%s needs at least %d characters", s.Label, s.Min)
		}
		if s.ID == SecretDSRM && !StrongPassword(v) {
			return nil, fmt.Errorf("%s needs three of these: capitals, small letters, digits, and other characters", s.Label)
		}
		out[s.ID] = v
	}
	return out, nil
}

// StrongPassword is the rule of a server and of a new domain.
func StrongPassword(p string) bool {
	n := 0
	for _, f := range []func(rune) bool{unicode.IsUpper, unicode.IsLower, unicode.IsDigit, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }} {
		if strings.ContainsFunc(p, f) {
			n++
		}
	}
	return n >= 3 && len([]rune(p)) >= 8
}

// Empty says whether there is nothing to do after the installation.
func (o *Options) Empty() bool {
	return o == nil || o.Address == "" && len(o.All()) == 0 && o.AD == nil
}

// HasRoles says whether a role has settings of its own.
func (o *Options) HasRoles() bool {
	return o.CA != nil || o.NPS != nil || o.DHCP != nil || o.DNS != nil || o.Files != nil || o.IIS != nil || o.Print != nil ||
		o.HyperV != nil || o.WSUS != nil || o.RDS != nil || o.AD != nil && o.AD.Mode == "forest"
}

// All is every feature to install: the ticked ones, and those behind the roles.
func (o *Options) All() []string {
	l := slices.Clone(o.Features)
	add := func(on bool, names ...string) {
		for _, n := range names {
			if on && !slices.Contains(l, n) {
				l = append(l, n)
			}
		}
	}
	add(o.Controller(), "AD-Domain-Services", "DNS")
	add(o.CA != nil, "ADCS-Cert-Authority")
	add(o.CA != nil && o.CA.Web, "ADCS-Web-Enrollment")
	add(o.NPS != nil, "NPAS")
	add(o.DHCP != nil, "DHCP")
	add(o.DNS != nil, "DNS")
	add(o.Files != nil, "FS-FileServer")
	add(o.Files != nil && o.Files.Quotas, "FS-Resource-Manager")
	add(o.Files != nil && o.Files.Dedup, "FS-Data-Deduplication")
	add(o.IIS != nil, "Web-Server")
	add(o.IIS != nil && o.IIS.ASP, "Web-Asp-Net45")
	add(o.Print != nil, "Print-Server")
	add(o.HyperV != nil, "Hyper-V")
	add(o.WSUS != nil, "UpdateServices")
	add(o.RDS != nil, "RDS-RD-Server", "RDS-Licensing")
	return l
}

var (
	domainRE  = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?\.)+[A-Za-z]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	zoneRE    = regexp.MustCompile(`^([A-Za-z0-9_]([A-Za-z0-9_-]{0,61}[A-Za-z0-9])?\.)+[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	netbiosRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,13}[A-Za-z0-9])?$`)
	pathRE    = regexp.MustCompile(`^[A-Za-z]:\\[^<>:"/|?*\x00-\x1f]*$`)
	timeRE    = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
	langRE    = regexp.MustCompile(`^[a-z]{2}(-[a-z]{2,4})?$`)
	hostRE    = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,250}[A-Za-z0-9])?$`)
	shareRE   = regexp.MustCompile(`^[^"\\/\[\]:|<>+=;,*?\x00-\x1f]{1,80}$`)
)

// ValidDomain checks the name of a Windows domain.
func ValidDomain(d string) bool { return len(d) <= 64 && domainRE.MatchString(d) }

func name(what, v string, max int) error {
	if v == "" {
		return errors.New(what + " is missing")
	}
	if len([]rune(v)) > max || strings.ContainsFunc(v, unicode.IsControl) {
		return fmt.Errorf("%s can have up to %d characters, in one line", what, max)
	}
	return nil
}

func ip4(what, v string) error {
	if a, err := netip.ParseAddr(v); err != nil || !a.Is4() || a.IsUnspecified() || a.IsMulticast() {
		return fmt.Errorf("%s is not an address such as 10.77.0.5", what)
	}
	return nil
}

func folder(what, v string) error {
	if !pathRE.MatchString(v) || len(v) > 200 || strings.Contains(v, `\..`) {
		return fmt.Errorf("%s must be a folder such as D:\\Data", what)
	}
	return nil
}

func unique[T any](what string, l []T, key func(T) string) error {
	seen := map[string]bool{}
	for _, x := range l {
		k := strings.ToLower(key(x))
		if seen[k] {
			return fmt.Errorf("there are two %s with the name %s", what, key(x))
		}
		seen[k] = true
	}
	return nil
}

func trim(l ...*string) {
	for _, s := range l {
		*s = strings.TrimSpace(*s)
	}
}

// Validate checks the options and tidies them up.
func (o *Options) Validate() error {
	trim(&o.Address)
	if o.Address != "" {
		if err := ip4("the address of the server", o.Address); err != nil {
			return err
		}
	}
	if o.Features == nil {
		o.Features = []string{}
	}
	for _, f := range o.Features {
		if !Known(f) {
			return fmt.Errorf("the feature %q is not known", f)
		}
	}
	for _, f := range []func() error{o.checkAD, o.checkCA, o.checkNPS, o.checkDHCP, o.checkDNS, o.checkFiles, o.checkIIS, o.checkPrint, o.checkHyperV, o.checkWSUS, o.checkRDS} {
		if err := f(); err != nil {
			return err
		}
	}
	return nil
}

func (o *Options) checkAD() error {
	a := o.AD
	if a == nil {
		return nil
	}
	trim(&a.Domain, &a.NetBIOS, &a.DNS, &a.User, &a.OU)
	if !ValidDomain(a.Domain) {
		return errors.New("the domain needs a name with a dot, such as ad.example.com")
	}
	a.Domain = strings.ToLower(a.Domain)
	switch a.Mode {
	case "forest":
		a.DNS, a.User, a.OU = "", "", ""
		a.NetBIOS = strings.ToUpper(a.NetBIOS)
		if !netbiosRE.MatchString(a.NetBIOS) {
			return errors.New("the short name of the domain has up to 15 letters, digits and dashes")
		}
	case "replica", "join":
		a.NetBIOS = ""
		if err := ip4("the DNS server of the domain", a.DNS); err != nil {
			return err
		}
		if err := name("the account for the domain", a.User, 256); err != nil {
			return err
		}
		if !strings.ContainsAny(a.User, `\@`) {
			a.User += "@" + a.Domain
		}
		if a.Mode == "replica" {
			a.OU = ""
		} else if a.OU != "" && !strings.Contains(a.OU, "=") || len(a.OU) > 500 {
			return errors.New(`the organizational unit must look like "OU=Servers,DC=ad,DC=example,DC=com"`)
		}
	case "present":
		*a = AD{Mode: a.Mode, Domain: a.Domain, User: a.User}
		if a.User == "" && (o.DHCP != nil || o.CA != nil && o.CA.Enterprise || o.NPS != nil && o.NPS.Register) {
			return errors.New("these roles are entered in the domain. Choose an account under Active Directory that may do that")
		}
		if len(a.User) > 256 || strings.ContainsFunc(a.User, unicode.IsControl) {
			return errors.New("the account for the domain is not valid")
		}
		if a.User != "" && !strings.ContainsAny(a.User, `\@`) {
			a.User += "@" + a.Domain
		}
	default:
		return errors.New("choose a new domain, an extra domain controller, or a member of a domain")
	}
	if o.Controller() && o.Address == "" {
		return errors.New("a domain controller needs a fixed address. Enter one under Network")
	}
	return nil
}

func (o *Options) checkCA() error {
	c := o.CA
	if c == nil {
		return nil
	}
	trim(&c.Name)
	if err := name("the name of the certificate authority", c.Name, 64); err != nil {
		return err
	}
	if c.Years < 1 || c.Years > 50 {
		return errors.New("the certificate of the authority can be valid for 1 to 50 years")
	}
	if c.KeyBits != 2048 && c.KeyBits != 4096 {
		return errors.New("the key of the authority has 2048 or 4096 bits")
	}
	if c.Enterprise && o.AD == nil {
		return errors.New("a certificate authority for a domain needs a domain. Choose one under Active Directory, or a stand-alone authority")
	}
	return nil
}

func (o *Options) checkNPS() error {
	n := o.NPS
	if n == nil {
		return nil
	}
	if n.Clients == nil {
		n.Clients = []Radius{}
	}
	if len(n.Clients) > 50 {
		return errors.New("at most 50 RADIUS clients are supported here. Add more in Windows")
	}
	for i := range n.Clients {
		c := &n.Clients[i]
		trim(&c.Name, &c.Address)
		if err := name("the name of a RADIUS client", c.Name, 60); err != nil {
			return err
		}
		if a, err := netip.ParsePrefix(c.Address); err != nil || !a.Addr().Is4() {
			if err := ip4("the address of "+c.Name, c.Address); err != nil {
				return err
			}
		}
	}
	if o.AD == nil && n.Register {
		return errors.New("the network policy server can only use accounts of a domain. Choose one under Active Directory, or clear these settings")
	}
	return unique("RADIUS clients", n.Clients, func(c Radius) string { return c.Name })
}

func (o *Options) checkDHCP() error {
	d := o.DHCP
	if d == nil {
		return nil
	}
	trim(&d.Address, &d.Name, &d.Start, &d.End, &d.Router, &d.DNS, &d.Domain)
	p, err := netip.ParsePrefix(d.Address)
	if err != nil || !p.Addr().Is4() || p.Bits() < 8 || p.Bits() > 30 || p.Masked().Addr() == p.Addr() {
		return errors.New("the server's address on the DHCP network must look like 192.168.50.1/24")
	}
	if err := name("the name of the address range", d.Name, 100); err != nil {
		return err
	}
	for _, x := range []struct {
		what, v string
		need    bool
	}{{"the first address of the range", d.Start, true}, {"the last address of the range", d.End, true}, {"the router for the DHCP clients", d.Router, false}} {
		if x.v == "" && !x.need {
			continue
		}
		if err := ip4(x.what, x.v); err != nil {
			return err
		}
		if !p.Contains(netip.MustParseAddr(x.v)) {
			return fmt.Errorf("%s is not in the network %s", x.what, p.Masked())
		}
	}
	a, b := netip.MustParseAddr(d.Start), netip.MustParseAddr(d.End)
	if b.Less(a) {
		return errors.New("the last address of the range comes before the first one")
	}
	if !p.Addr().Less(a) && !b.Less(p.Addr()) {
		return errors.New("the server's own address is inside the range that it hands out")
	}
	if d.DNS != "" {
		if err := ip4("the DNS server for the DHCP clients", d.DNS); err != nil {
			return err
		}
	}
	if d.Domain != "" && !domainRE.MatchString(d.Domain) {
		return errors.New("the DNS domain for the DHCP clients is not valid")
	}
	if d.Hours < 1 || d.Hours > 9999 {
		return errors.New("addresses can be lent for 1 to 9999 hours")
	}
	return nil
}

func (o *Options) checkDNS() error {
	d := o.DNS
	if d == nil {
		return nil
	}
	d.Forwarders, d.Zones = words(d.Forwarders), words(d.Zones)
	if len(d.Forwarders) > 5 || len(d.Zones) > 50 {
		return errors.New("at most 5 forwarders and 50 zones are supported here")
	}
	for _, f := range d.Forwarders {
		if err := ip4("the forwarder "+f, f); err != nil {
			return err
		}
	}
	for _, z := range d.Zones {
		if !zoneRE.MatchString(z) {
			return fmt.Errorf("%s is not a name for a DNS zone", z)
		}
	}
	return unique("zones", d.Zones, func(s string) string { return s })
}

// words drops empty entries of a list that was typed in.
func words(l []string) []string {
	out := []string{}
	for _, x := range l {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

func (o *Options) checkFiles() error {
	f := o.Files
	if f == nil {
		return nil
	}
	if f.Shares == nil {
		f.Shares = []Share{}
	}
	if len(f.Shares) > 50 {
		return errors.New("at most 50 shares are supported here")
	}
	for i := range f.Shares {
		s := &f.Shares[i]
		trim(&s.Name, &s.Path, &s.Change, &s.Read)
		if !shareRE.MatchString(s.Name) {
			return errors.New("a share needs a name of up to 80 characters, without \\ / : * ? \" < > |")
		}
		if err := folder("the folder of the share "+s.Name, s.Path); err != nil {
			return err
		}
		if len(strings.TrimRight(s.Path, `\`)) < 4 {
			return fmt.Errorf("the share %s needs a folder of its own, not a whole drive", s.Name)
		}
		for _, w := range []string{s.Change, s.Read} {
			if len(w) > 1000 || strings.ContainsFunc(w, unicode.IsControl) {
				return fmt.Errorf("the list of people for the share %s is too long", s.Name)
			}
		}
	}
	return unique("shares", f.Shares, func(s Share) string { return s.Name })
}

func (o *Options) checkIIS() error {
	i := o.IIS
	if i == nil {
		return nil
	}
	trim(&i.Name, &i.Path, &i.Host)
	if i.Name == "" {
		i.Path, i.Host, i.Port, i.StopDefault = "", "", 0, false
		return nil
	}
	if err := name("the name of the website", i.Name, 60); err != nil {
		return err
	}
	if strings.ContainsAny(i.Name, `\/?;:@&=+$,|"<>*`) {
		return errors.New("the name of the website can only have letters, digits, spaces, dots and dashes")
	}
	if err := folder("the folder of the website", i.Path); err != nil {
		return err
	}
	if i.Host != "" && !hostRE.MatchString(i.Host) {
		return errors.New("the host name of the website is not valid")
	}
	if i.Port < 1 || i.Port > 65535 {
		return errors.New("the port of the website is a number from 1 to 65535")
	}
	if i.Port == 80 && i.Host == "" && !i.StopDefault {
		return errors.New("the default website already uses port 80. Stop it, or choose another port or a host name")
	}
	return nil
}

func (o *Options) checkPrint() error {
	p := o.Print
	if p == nil {
		return nil
	}
	if p.Printers == nil {
		p.Printers = []Printer{}
	}
	if len(p.Printers) > 50 {
		return errors.New("at most 50 printers are supported here")
	}
	for i := range p.Printers {
		x := &p.Printers[i]
		trim(&x.Name, &x.Address)
		if err := name("the name of a printer", x.Name, 80); err != nil {
			return err
		}
		if strings.ContainsAny(x.Name, `\,!`) {
			return fmt.Errorf("the name of the printer %s can't have a backslash, comma or exclamation mark", x.Name)
		}
		if !hostRE.MatchString(x.Address) {
			return fmt.Errorf("the address of the printer %s is not valid", x.Name)
		}
	}
	return unique("printers", p.Printers, func(p Printer) string { return p.Name })
}

func (o *Options) checkHyperV() error {
	h := o.HyperV
	if h == nil {
		return nil
	}
	trim(&h.Path, &h.Switch)
	if h.Path != "" {
		if err := folder("the folder for virtual machines", h.Path); err != nil {
			return err
		}
	}
	if h.Switch != "" {
		return name("the name of the virtual switch", h.Switch, 60)
	}
	return nil
}

func (o *Options) checkWSUS() error {
	w := o.WSUS
	if w == nil {
		return nil
	}
	trim(&w.Path, &w.At)
	if err := folder("the folder for updates", w.Path); err != nil {
		return err
	}
	w.Languages = words(w.Languages)
	if len(w.Languages) == 0 {
		return errors.New("choose at least one language for the updates, such as en")
	}
	for i, l := range w.Languages {
		if w.Languages[i] = strings.ToLower(l); !langRE.MatchString(w.Languages[i]) {
			return fmt.Errorf("%s is not a language code such as en or de", l)
		}
	}
	if w.At != "" && !timeRE.MatchString(w.At) {
		return errors.New("the time of the synchronization must look like 03:00")
	}
	return nil
}

func (o *Options) checkRDS() error {
	r := o.RDS
	if r == nil {
		return nil
	}
	trim(&r.Users)
	if r.Mode != "user" && r.Mode != "device" {
		return errors.New("choose Remote Desktop licenses per user or per device")
	}
	if r.Mode == "user" && o.AD == nil {
		return errors.New("Remote Desktop licenses per user need a domain. Choose licenses per device, or a domain under Active Directory")
	}
	if len(r.Users) > 1000 || strings.ContainsFunc(r.Users, unicode.IsControl) {
		return errors.New("the list of people for Remote Desktop is too long")
	}
	return nil
}
