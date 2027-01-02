package wintemplate

import (
	"cmp"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/richardjenniss/orchestration-server/internal/winserver"
)

func sorted(l []string) []string { l = slices.Clone(l); slices.Sort(l); return l }

func yes(b bool) string {
	if b {
		return "Yes"
	}
	return "No"
}

func number(n int) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(n)
}

var (
	folderRE  = regexp.MustCompile(`^([A-Za-z]:\\|%[A-Za-z0-9_()]+%\\?)[^<>"|?*\x00-\x1f]*$`)
	accountRE = regexp.MustCompile(`^[^"/\[\]:;|=,+*?<>\x00-\x1f]{1,300}$`)
	secretRE  = regexp.MustCompile(`(?i)(pass(word|wort|wd|phrase)?|pwd|secret|token|api-?_?key|credential)s?["']?\s*[=: ]\s*\S`)
)

func checkFolder(p string) error {
	if len(p) > 500 || !folderRE.MatchString(p) || strings.Contains(p, `\..`) {
		return fmt.Errorf("the folder %q is not on a drive of the server", clean(p, 80))
	}
	return nil
}

func checkAccounts(l ...string) error {
	for _, a := range l {
		if !accountRE.MatchString(a) {
			return fmt.Errorf("the account %q is not valid", clean(a, 80))
		}
	}
	return nil
}

func checkIP(l ...string) error {
	for _, a := range l {
		if x, err := netip.ParseAddr(a); err != nil || !x.Is4() {
			return fmt.Errorf("%q is not an IPv4 address", clean(a, 60))
		}
	}
	return nil
}

// oneLine refuses texts that could only be there by mistake.
func oneLine(l ...string) error {
	for _, s := range l {
		if len(s) > 4000 || strings.ContainsFunc(s, unicode.IsControl) {
			return errors.New("one of its texts is not valid")
		}
	}
	return nil
}

// still is embedded by kinds that are the same on every server.
type still struct{}

func (still) rewrite(*Mapping) {}

// ---- Windows itself ----

type feature struct{ still }

func (*feature) check() error  { return nil }
func (*feature) facts() []Fact { return nil }
func (*feature) title(n string) string {
	for _, f := range winserver.Features() {
		if f.Name == n {
			return f.Title
		}
	}
	return n
}

func (*feature) warning(n string) string {
	switch {
	case !winserver.Known(n):
		return "Windows Server 2025 does not have it."
	case strings.HasPrefix(n, "FS-SMB1"):
		return "An old and unsafe protocol for shares."
	case n == "AD-Domain-Services":
		return "" // installed when the server becomes a domain controller
	}
	return ""
}

// setting is a single value, by its name in settingNames.
type setting struct {
	still
	Value string `json:"value"`
}

var settingNames = map[string]string{"timezone": "Time zone", "remote-desktop": "Remote Desktop", "firewall-Domain": "Firewall in the domain network", "firewall-Private": "Firewall in private networks", "firewall-Public": "Firewall in public networks"}

func (s *setting) check() error { return oneLine(s.Value) }
func (s *setting) facts() []Fact {
	return []Fact{{"Value", s.Value}}
}
func (*setting) title(n string) string { return cmp.Or(settingNames[n], n) }
func (s *setting) warning(n string) string {
	if strings.HasPrefix(n, "firewall-") && s.Value == "off" {
		return "This turns the firewall off."
	}
	return ""
}

type program struct {
	still
	Version   string `json:"version"`
	Publisher string `json:"publisher"`
}

func (p *program) check() error { return oneLine(p.Version, p.Publisher) }
func (p *program) facts() []Fact {
	return []Fact{{"Version", p.Version}, {"Made by", p.Publisher}}
}

// hardware is a part of the server that the settings were read from. It is for the
// inventory, and no other server gets it.
type hardware struct {
	still
	Maker   string `json:"maker"`
	Model   string `json:"model"`
	Serial  string `json:"serial"`
	Version string `json:"version"`
	Date    string `json:"date"`
	Size    string `json:"size"`
	Detail  string `json:"detail"`
}

const hardwareKind = "hardware"

func (h *hardware) check() error {
	return oneLine(h.Maker, h.Model, h.Serial, h.Version, h.Date, h.Size, h.Detail)
}
func (h *hardware) facts() []Fact {
	return []Fact{{"Made by", h.Maker}, {"Model", h.Model}, {"Serial number", h.Serial}, {"Version", h.Version}, {"Date", h.Date}, {"Size", h.Size}, {"Details", h.Detail}}
}

// ---- accounts ----

type localUser struct {
	still
	FullName    string `json:"fullName"`
	Description string `json:"description"`
	Enabled     bool   `json:"enabled"`
	NeverEnds   bool   `json:"neverExpires"` // its password
}

func (u *localUser) check() error { return oneLine(u.FullName, u.Description) }
func (u *localUser) facts() []Fact {
	return []Fact{{"Full name", u.FullName}, {"Description", u.Description}, {"Turned on", yes(u.Enabled)}, {"Password never expires", yes(u.NeverEnds)}}
}

type localGroup struct {
	Description string       `json:"description"`
	Members     list[string] `json:"members"`
	Builtin     bool         `json:"builtin"` // its name is a SID, and only the members count
}

func (g *localGroup) check() error {
	return errors.Join(oneLine(g.Description), checkAccounts(g.Members...))
}
func (g *localGroup) facts() []Fact {
	return []Fact{{"Description", g.Description}, {"Members", whoAll(g.Members)}}
}
func (g *localGroup) rewrite(m *Mapping)  { each(g.Members, m.Account) }
func (*localGroup) title(n string) string { return "Group " + who(n) }

func each(l []string, f func(string) string) {
	for i := range l {
		l[i] = f(l[i])
	}
}

// ---- Active Directory ----

// passwordRules are those of the domain. Times are in days and minutes.
type passwordRules struct {
	still
	Length     int  `json:"length"`
	History    int  `json:"history"`
	MaxDays    int  `json:"maxDays"`
	MinDays    int  `json:"minDays"`
	Complex    bool `json:"complex"`
	Lockout    int  `json:"lockout"` // wrong passwords until an account is locked, 0 for never
	LockedMin  int  `json:"lockedMinutes"`
	ObserveMin int  `json:"observeMinutes"`
}

func (*passwordRules) check() error { return nil }
func (p *passwordRules) facts() []Fact {
	return []Fact{{"Shortest password", strconv.Itoa(p.Length)}, {"Remembered passwords", strconv.Itoa(p.History)}, {"Valid for days", strconv.Itoa(p.MaxDays)}, {"Can be changed after days", strconv.Itoa(p.MinDays)},
		{"Needs several kinds of characters", yes(p.Complex)}, {"Wrong passwords until the lockout", strconv.Itoa(p.Lockout)}, {"Lockout in minutes", strconv.Itoa(p.LockedMin)}, {"Wrong passwords are counted for minutes", strconv.Itoa(p.ObserveMin)}}
}
func (*passwordRules) title(string) string { return "Rules for passwords" }

// Places in the directory are without the domain: "OU=Office,OU=Berlin".

type orgUnit struct {
	still
	Description string `json:"description"`
	Protected   bool   `json:"protected"`
}

func (o *orgUnit) check() error { return oneLine(o.Description) }
func (o *orgUnit) facts() []Fact {
	return []Fact{{"Description", o.Description}, {"Protected from deletion", yes(o.Protected)}}
}
func (*orgUnit) title(n string) string { return "Organizational unit " + place(n) }

// place turns OU=Office,OU=Berlin into Berlin/Office.
func place(dn string) string {
	var l []string
	for _, p := range splitDN(dn) {
		_, v, _ := strings.Cut(p, "=")
		l = append([]string{strings.ReplaceAll(v, `\`, "")}, l...)
	}
	return strings.Join(l, "/")
}

func splitDN(dn string) (out []string) {
	start := 0
	for i := 0; i < len(dn); i++ {
		if dn[i] == '\\' {
			i++
		} else if dn[i] == ',' {
			out, start = append(out, dn[start:i]), i+1
		}
	}
	if start < len(dn) {
		out = append(out, dn[start:])
	}
	return
}

type adGroup struct {
	still
	Title       string       `json:"title"` // its name in the directory, which can differ from that for sign-ins
	Path        string       `json:"path"`
	Scope       string       `json:"scope"`
	Category    string       `json:"category"`
	Description string       `json:"description"`
	Members     list[string] `json:"members"` // their names for sign-ins
}

func (g *adGroup) check() error {
	if !slices.Contains([]string{"Global", "DomainLocal", "Universal"}, g.Scope) || g.Category != "Security" && g.Category != "Distribution" {
		return errors.New("its type is not known")
	}
	return errors.Join(oneLine(g.Title, g.Path, g.Description), oneLine(g.Members...))
}
func (g *adGroup) facts() []Fact {
	return []Fact{{"Place", place(g.Path)}, {"Scope", g.Scope}, {"Type", g.Category}, {"Description", g.Description}, {"Members", strings.Join(sorted(g.Members), ", ")}}
}

type adUser struct {
	Title       string            `json:"title"`
	Path        string            `json:"path"`
	UPN         string            `json:"upn"`
	Enabled     bool              `json:"enabled"`
	NeverEnds   bool              `json:"neverExpires"`
	Attributes  map[string]string `json:"attributes"` // such as givenName and mail, by their names in the directory
	Description string            `json:"description"`
}

var userFields = []Fact{{"givenName", "First name"}, {"sn", "Last name"}, {"displayName", "Shown name"}, {"mail", "Email"}, {"telephoneNumber", "Phone"}, {"title", "Job title"}, {"department", "Department"}, {"company", "Company"},
	{"physicalDeliveryOfficeName", "Office"}, {"homeDirectory", "Home folder"}, {"homeDrive", "Home drive"}, {"scriptPath", "Sign-in script"}, {"profilePath", "Profile"}}

func (u *adUser) check() error {
	for k, v := range u.Attributes {
		if !slices.ContainsFunc(userFields, func(f Fact) bool { return f.Name == k }) {
			return errors.New("one of its fields is not known")
		}
		if err := oneLine(v); err != nil {
			return err
		}
	}
	return oneLine(u.Title, u.Path, u.UPN, u.Description)
}
func (u *adUser) facts() []Fact {
	l := []Fact{{"Place", place(u.Path)}, {"Sign-in name", u.UPN}, {"Turned on", yes(u.Enabled)}, {"Password never expires", yes(u.NeverEnds)}, {"Description", u.Description}}
	for _, f := range userFields {
		l = append(l, Fact{f.Value, u.Attributes[f.Name]})
	}
	return l
}
func (u *adUser) rewrite(m *Mapping) {
	if n, d, ok := strings.Cut(u.UPN, "@"); ok {
		u.UPN = n + "@" + m.Name(d)
	}
}

// policy is a group policy with its backup, as a ZIP file.
type policy struct {
	still
	Backup string       `json:"backup"` // base64
	Hash   string       `json:"hash"`   // of its settings
	Status string       `json:"status"`
	Links  list[gpLink] `json:"links"`
}

type gpLink struct {
	Target   string `json:"target"` // a place, or empty for the whole domain
	Enabled  bool   `json:"enabled"`
	Enforced bool   `json:"enforced"`
}

func (p *policy) check() error {
	if p.Backup == "" {
		return errors.New("its settings could not be read")
	}
	return oneLine(p.Hash, p.Status)
}
func (p *policy) facts() []Fact {
	var l []string
	for _, x := range p.Links {
		t := cmp.Or(place(x.Target), "the whole domain")
		if !x.Enabled {
			t += " (off)"
		}
		if x.Enforced {
			t += " (enforced)"
		}
		l = append(l, t)
	}
	return []Fact{{"Applies to", strings.Join(sorted(l), ", ")}, {"State", p.Status}, {"Checksum of its settings", clean(p.Hash, 16)}}
}

// ---- shares ----

type share struct {
	Path        string       `json:"path"`
	Description string       `json:"description"`
	Access      list[access] `json:"access"`
	Encrypt     bool         `json:"encrypt"`
	Hidden      bool         `json:"accessBased"` // people see only what they may open
	Caching     string       `json:"caching"`
	Inherit     bool         `json:"inherit"` // the folder takes over the rights of the one above it
	Rights      list[right]  `json:"rights"`  // of the folder itself
}

type access struct {
	Account string `json:"account"`
	Right   string `json:"right"`
	Deny    bool   `json:"deny"`
}

type right struct {
	Account string `json:"account"`
	Rights  string `json:"rights"` // as .NET names them: Modify, Synchronize
	Applies string `json:"applies"`
	Spread  string `json:"spread"`
	Deny    bool   `json:"deny"`
}

var rightNames = map[string]string{"FullControl": "full control", "Full": "full control", "Modify": "change", "Change": "change", "ReadAndExecute": "read", "Read": "read", "Write": "write"}

func rightName(r string) string {
	r = strings.TrimSuffix(strings.TrimSuffix(r, "Synchronize"), ", ")
	return cmp.Or(rightNames[r], r)
}

func (s *share) check() error {
	if err := checkFolder(s.Path); err != nil {
		return err
	}
	for _, a := range s.Access {
		if err := errors.Join(checkAccounts(a.Account), oneLine(a.Right)); err != nil {
			return err
		}
	}
	for _, r := range s.Rights {
		if err := errors.Join(checkAccounts(r.Account), oneLine(r.Rights, r.Applies, r.Spread)); err != nil {
			return err
		}
	}
	return oneLine(s.Description, s.Caching)
}
func (s *share) facts() []Fact {
	var a, r []string
	word := func(n, right string, deny bool) string {
		if deny {
			return who(n) + ": no " + rightName(right)
		}
		return who(n) + ": " + rightName(right)
	}
	for _, x := range s.Access {
		a = append(a, word(x.Account, x.Right, x.Deny))
	}
	for _, x := range s.Rights {
		t := word(x.Account, x.Rights, x.Deny)
		if x.Applies != "ContainerInherit, ObjectInherit" || x.Spread != "None" {
			t += " (" + map[string]string{"None": "only this folder", "ContainerInherit": "folders", "ObjectInherit": "files", "ContainerInherit, ObjectInherit": "folders and files"}[x.Applies]
			if strings.Contains(x.Spread, "InheritOnly") {
				t += " in it"
			}
			t += ")"
		}
		r = append(r, t)
	}
	return []Fact{{"Folder", s.Path}, {"Description", s.Description}, {"Access over the network", strings.Join(sorted(a), "; ")}, {"Rights of the folder", strings.Join(sorted(r), "; ")}, {"Takes over rights from above", yes(s.Inherit)},
		{"Encrypted", yes(s.Encrypt)}, {"Hides what people can't open", yes(s.Hidden)}, {"Offline files", s.Caching}}
}
func (s *share) rewrite(m *Mapping) {
	m.paths(&s.Path)
	for i := range s.Access {
		s.Access[i].Account = m.Account(s.Access[i].Account)
	}
	for i := range s.Rights {
		s.Rights[i].Account = m.Account(s.Rights[i].Account)
	}
}
func (s *share) folders() []string { return []string{s.Path} }

// ---- DNS ----

type dnsServer struct {
	still
	Forwarders list[string] `json:"forwarders"`
	RootHints  bool         `json:"rootHints"`
}

func (d *dnsServer) check() error { return nil } // also IPv6
func (d *dnsServer) facts() []Fact {
	return []Fact{{"Forwards to", strings.Join(d.Forwarders, ", ")}, {"Asks the root servers when those don't answer", yes(d.RootHints)}}
}
func (*dnsServer) title(string) string { return "Forwarding of other questions" }

type zone struct {
	Type    string       `json:"type"` // Primary, Secondary, Stub or Forwarder
	InAD    bool         `json:"ad"`   // saved in Active Directory
	Update  string       `json:"update"`
	Masters list[string] `json:"masters"`
	Records list[record] `json:"records"`
}

type record struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Data string `json:"data"`
	TTL  int    `json:"ttl"` // seconds
}

func (z *zone) check() error {
	if !slices.Contains([]string{"Primary", "Secondary", "Stub", "Forwarder"}, z.Type) {
		return errors.New("its type is not known")
	}
	for _, r := range z.Records {
		if err := oneLine(r.Name, r.Type, r.Data); err != nil {
			return err
		}
	}
	return errors.Join(oneLine(z.Update), oneLine(z.Masters...))
}
func (z *zone) facts() []Fact {
	l := []Fact{{"Type", z.Type}, {"In Active Directory", yes(z.InAD)}, {"Changes by clients", z.Update}, {"Comes from", strings.Join(z.Masters, ", ")}}
	by := map[string][]string{}
	var names []string
	for _, r := range z.Records {
		k := strings.ToLower(r.Name) + ", " + r.Type
		if by[k] == nil {
			names = append(names, k)
		}
		by[k] = append(by[k], r.Data)
	}
	slices.Sort(names)
	for _, k := range names {
		l = append(l, Fact{k, strings.Join(sorted(by[k]), ", ")})
	}
	return l
}
func (z *zone) rewrite(m *Mapping) {
	for i := range z.Records {
		r := &z.Records[i]
		switch r.Type {
		case "A":
			r.Data = cmp.Or(m.Addresses[r.Data], r.Data)
		case "CNAME", "NS", "PTR", "MX", "SRV": // the name is at the end
			at := strings.LastIndexByte(r.Data, ' ') + 1
			r.Data = r.Data[:at] + m.Name(r.Data[at:])
		}
	}
}

// ---- DHCP ----

type option struct {
	ID    int          `json:"id"`
	Value list[string] `json:"value"`
}

var optionNames = map[int]string{3: "Router", 4: "Time server", 6: "DNS servers", 15: "DNS domain", 42: "NTP servers", 43: "Vendor information", 44: "WINS servers", 46: "NetBIOS node type", 51: "Lease in seconds", 60: "Class", 66: "Boot server", 67: "Boot file", 119: "Domain search list"}

func optionFacts(l []option) (out []Fact) {
	for _, o := range l {
		n := optionNames[o.ID]
		if n == "" {
			n = fmt.Sprintf("Option %d", o.ID)
		}
		out = append(out, Fact{n, strings.Join(o.Value, ", ")})
	}
	return
}

// checkOptions drops option 51, which is the lease time that the range has anyway.
func checkOptions(l *list[option]) error {
	*l = slices.DeleteFunc(*l, func(o option) bool { return o.ID == 51 })
	for _, o := range *l {
		if o.ID < 1 || o.ID > 254 {
			return fmt.Errorf("the option %d is not valid", o.ID)
		}
		if err := oneLine(o.Value...); err != nil {
			return err
		}
	}
	return nil
}

func (m *Mapping) options(l []option) {
	for i := range l {
		each(l[i].Value, func(v string) string { return cmp.Or(m.Addresses[v], m.Name(v)) })
	}
}

type dhcpServer struct {
	Options list[option] `json:"options"`
}

func (d *dhcpServer) check() error       { return checkOptions(&d.Options) }
func (d *dhcpServer) facts() []Fact      { return optionFacts(d.Options) }
func (d *dhcpServer) rewrite(m *Mapping) { m.options(d.Options) }
func (*dhcpServer) title(string) string  { return "Options for all ranges" }

// optionKind is a kind of option that was added by hand. Its name is the number.
type optionKind struct {
	still
	Label       string `json:"label"`
	Type        string `json:"type"`
	Multi       bool   `json:"multi"`
	Description string `json:"description"`
}

func (o *optionKind) check() error { return oneLine(o.Label, o.Type, o.Description) }
func (o *optionKind) facts() []Fact {
	return []Fact{{"Name", o.Label}, {"Type", o.Type}, {"Several values", yes(o.Multi)}, {"Description", o.Description}}
}

// scope is a range of addresses. Its name is the address of the network.
type scope struct {
	Label        string            `json:"label"`
	Description  string            `json:"description"`
	Mask         string            `json:"mask"`
	Start        string            `json:"start"`
	End          string            `json:"end"`
	LeaseSeconds int64             `json:"lease"` // 0 for unlimited
	Active       bool              `json:"active"`
	Super        string            `json:"super"`
	Options      list[option]      `json:"options"`
	Excluded     list[[2]string]   `json:"excluded"`
	Reserved     list[reservation] `json:"reserved"`
}

type reservation struct {
	IP          string       `json:"ip"`
	Client      string       `json:"client"` // usually the MAC
	Name        string       `json:"name"`
	Description string       `json:"description"`
	Type        string       `json:"type"`
	Options     list[option] `json:"options"`
}

func (s *scope) network() netip.Prefix {
	m, _ := netip.ParseAddr(s.Mask)
	a, _ := netip.ParseAddr(s.Start)
	bits := 0
	if m.Is4() {
		for _, b := range m.As4() {
			for ; b != 0; b <<= 1 {
				bits++
			}
		}
	}
	return netip.PrefixFrom(a, bits).Masked()
}

func (s *scope) check() error {
	if err := checkIP(s.Mask, s.Start, s.End); err != nil {
		return err
	}
	for _, x := range s.Excluded {
		if err := checkIP(x[0], x[1]); err != nil {
			return err
		}
	}
	for i := range s.Reserved {
		r := &s.Reserved[i]
		if err := errors.Join(checkIP(r.IP), oneLine(r.Client, r.Name, r.Description, r.Type), checkOptions(&r.Options)); err != nil {
			return err
		}
	}
	return errors.Join(oneLine(s.Label, s.Description, s.Super), checkOptions(&s.Options))
}

func leaseText(s int64) string {
	switch {
	case s <= 0:
		return "forever"
	case s%86400 == 0:
		return fmt.Sprintf("%d days", s/86400)
	case s%3600 == 0:
		return fmt.Sprintf("%d hours", s/3600)
	}
	return fmt.Sprintf("%d minutes", s/60)
}

func (s *scope) facts() []Fact {
	l := []Fact{{"Name", s.Label}, {"Description", s.Description}, {"Addresses", s.Start + " to " + s.End}, {"Mask", s.Mask}, {"Lent for", leaseText(s.LeaseSeconds)}, {"Turned on", yes(s.Active)}, {"Superscope", s.Super}}
	var ex []string
	for _, x := range s.Excluded {
		if x[0] == x[1] {
			ex = append(ex, x[0])
		} else {
			ex = append(ex, x[0]+" to "+x[1])
		}
	}
	l = append(append(l, Fact{"Left out", strings.Join(ex, ", ")}), optionFacts(s.Options)...)
	for _, r := range s.Reserved {
		v := strings.TrimSpace(r.Client + " " + r.Name)
		for _, f := range optionFacts(r.Options) {
			v += ", " + f.Name + " " + f.Value
		}
		l = append(l, Fact{"Reserved " + r.IP, v})
	}
	return l
}
func (s *scope) rewrite(m *Mapping) {
	m.options(s.Options)
	for i := range s.Reserved {
		m.options(s.Reserved[i].Options)
	}
}

// ---- websites ----

type appPool struct {
	Runtime  string `json:"runtime"` // version of .NET, empty for none
	Pipeline string `json:"pipeline"`
	Identity string `json:"identity"`
	User     string `json:"user"` // of SpecificUser. Its password is not in the template
	Bits32   bool   `json:"bits32"`
	Start    string `json:"start"`
	IdleMin  int    `json:"idleMinutes"`
	Auto     bool   `json:"autoStart"`
}

func (p *appPool) check() error { return oneLine(p.Runtime, p.Pipeline, p.Identity, p.User, p.Start) }
func (p *appPool) facts() []Fact {
	return []Fact{{".NET", cmp.Or(p.Runtime, "none")}, {"Pipeline", p.Pipeline}, {"Runs as", cmp.Or(who(p.User), p.Identity)}, {"32-bit programs", yes(p.Bits32)}, {"Start", p.Start}, {"Ends when idle for minutes", strconv.Itoa(p.IdleMin)}, {"Starts by itself", yes(p.Auto)}}
}
func (p *appPool) rewrite(m *Mapping) { p.User = m.Account(p.User) }
func (p *appPool) warning(string) string {
	if p.Identity == "SpecificUser" {
		return "It runs as " + who(p.User) + ", whose password is not in the template. Until you enter it in IIS, it runs with the pool's own account."
	}
	return ""
}

type site struct {
	Path      string        `json:"path"`
	Pool      string        `json:"pool"`
	Auto      bool          `json:"autoStart"`
	Bindings  list[binding] `json:"bindings"`
	Apps      list[app]     `json:"apps"`
	Folders   list[app]     `json:"folders"` // virtual directories. Pool is empty
	Anonymous *bool         `json:"anonymous"`
	Windows   *bool         `json:"windows"` // sign-in with the Windows account
}

type binding struct {
	Protocol string `json:"protocol"`
	Info     string `json:"info"` // *:80:www.example.com
	SSL      int    `json:"ssl"`
	Subject  string `json:"subject"` // of its certificate
}

type app struct {
	Path   string `json:"path"` // /shop
	Folder string `json:"folder"`
	Pool   string `json:"pool"`
}

func (s *site) check() error {
	for _, f := range s.folders() {
		if !strings.HasPrefix(f, `\\`) {
			if err := checkFolder(f); err != nil {
				return err
			}
		}
	}
	for _, b := range s.Bindings {
		if err := oneLine(b.Protocol, b.Info, b.Subject); err != nil {
			return err
		}
	}
	for _, a := range slices.Concat(s.Apps, s.Folders) {
		if err := oneLine(a.Path, a.Folder, a.Pool); err != nil || !strings.HasPrefix(a.Path, "/") {
			return errors.New("one of its folders is not valid")
		}
	}
	return oneLine(s.Path, s.Pool)
}
func (s *site) facts() []Fact {
	var b []string
	for _, x := range s.Bindings {
		b = append(b, x.Protocol+" "+x.Info)
	}
	l := []Fact{{"Folder", s.Path}, {"Application pool", s.Pool}, {"Starts by itself", yes(s.Auto)}, {"Addresses", strings.Join(sorted(b), ", ")}}
	for _, a := range s.Apps {
		l = append(l, Fact{"Application " + a.Path, a.Folder + " (" + a.Pool + ")"})
	}
	for _, a := range s.Folders {
		l = append(l, Fact{"Folder " + a.Path, a.Folder})
	}
	if s.Anonymous != nil {
		l = append(l, Fact{"Without signing in", yes(*s.Anonymous)})
	}
	if s.Windows != nil {
		l = append(l, Fact{"Sign-in with the Windows account", yes(*s.Windows)})
	}
	return l
}
func (s *site) rewrite(m *Mapping) {
	m.paths(&s.Path)
	for _, l := range [][]app{s.Apps, s.Folders} {
		for i := range l {
			m.paths(&l[i].Folder)
		}
	}
	for i := range s.Bindings {
		if ip, rest, ok := strings.Cut(s.Bindings[i].Info, ":"); ok {
			port, host, named := strings.Cut(rest, ":")
			if named {
				port += ":" + m.Name(host)
			}
			s.Bindings[i].Info = cmp.Or(m.Addresses[ip], ip) + ":" + port
		}
	}
}
func (s *site) folders() []string {
	l := []string{s.Path}
	for _, a := range slices.Concat(s.Apps, s.Folders) {
		l = append(l, a.Folder)
	}
	return l
}
func (s *site) warning(string) string {
	for _, b := range s.Bindings {
		if b.Protocol == "https" {
			return "It uses https. The certificate is not in the template. A certificate with the same name is used if the new server has one."
		}
	}
	return ""
}

// ---- printers and RADIUS ----

type printer struct {
	still
	Address string `json:"address"`
	Driver  string `json:"driver"`
	Share   string `json:"share"`
}

func (p *printer) check() error { return oneLine(p.Address, p.Driver, p.Share) }
func (p *printer) facts() []Fact {
	return []Fact{{"Address", p.Address}, {"Driver", p.Driver}, {"Shared as", p.Share}}
}
func (p *printer) warning(string) string {
	if p.Address == "" {
		return "It is not a network printer, so add it in Windows."
	}
	return "A new server gets it over IPP with the driver of Windows, if the printer is on."
}

type radius struct {
	still
	Address string `json:"address"`
}

func (r *radius) check() error        { return oneLine(r.Address) }
func (r *radius) facts() []Fact       { return []Fact{{"Address", r.Address}} }
func (*radius) warning(string) string { return "Its secret is asked for when you use the template." }
