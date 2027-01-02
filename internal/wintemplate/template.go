// Package wintemplate keeps the settings of a Windows Server, so that another
// server can be set up like it, and compares two servers. A script reads the
// settings and a second one puts them on a new server. Both run in the agent.
//
// A template has no passwords, no private keys and no data. What could not be
// read, or is left out on purpose, is in its notes.
package wintemplate

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Template is what was read from a server.
type Template struct {
	Source Source
	Items  []*Item // in the order in which a new server gets them
	Notes  []string
}

// Source is the server that was read.
type Source struct {
	Host      string       `json:"host"`
	OS        string       `json:"os"`
	Build     string       `json:"build"`
	Domain    string       `json:"domain"`  // DNS name, empty without a domain
	NetBIOS   string       `json:"netbios"` // short name of that domain
	DC        bool         `json:"dc"`      // it is a domain controller
	Address   string       `json:"address"` // on the network of the orchestration server
	Addresses list[string] `json:"addresses"`
	Read      time.Time    `json:"read"`
}

// Item is one thing that a new server can get, such as a share.
type Item struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	v    thing
}

// Key names an item within its template.
func (i *Item) Key() string { return i.Kind + "/" + strings.ToLower(i.Name) }

// Fact is one property of an item, in words.
type Fact struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// thing is the content of an item. Each kind has a type of its own.
type thing interface {
	check() error
	facts() []Fact
	rewrite(m *Mapping) // for a server with another domain or other drives
}

// Part is a group of kinds, as the web interface shows them.
type Part struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

var Parts = []Part{{"hardware", "Hardware"}, {"windows", "Windows"}, {"features", "Roles and features"}, {"domain", "Active Directory"}, {"accounts", "Accounts on this server"}, {"shares", "Shared folders"}, {"dns", "DNS"}, {"dhcp", "DHCP"},
	{"web", "Websites"}, {"tasks", "Scheduled tasks"}, {"firewall", "Firewall rules"}, {"print", "Printers"}, {"radius", "RADIUS clients"}, {"programs", "Programs"}}

type kind struct {
	id, part, name string
	make           func() thing
	needs          string // the feature without which it makes no sense
}

// kinds are in the order in which a new server gets them: what others refer to comes first.
var kinds = []kind{
	{"feature", "features", "", func() thing { return &feature{} }, ""},
	{"setting", "windows", "", func() thing { return &setting{} }, ""},
	{"domain-passwords", "domain", "Rules for passwords", func() thing { return &passwordRules{} }, ""},
	{"ou", "domain", "Organizational unit", func() thing { return &orgUnit{} }, ""},
	{"ad-group", "domain", "Group", func() thing { return &adGroup{} }, ""},
	{"ad-user", "domain", "User", func() thing { return &adUser{} }, ""},
	{"gpo", "domain", "Group policy", func() thing { return &policy{} }, ""},
	{"user", "accounts", "User", func() thing { return &localUser{} }, ""},
	{"group", "accounts", "Group", func() thing { return &localGroup{} }, ""},
	{"share", "shares", "Share", func() thing { return &share{} }, "FS-FileServer"},
	{"dns-server", "dns", "", func() thing { return &dnsServer{} }, "DNS"},
	{"zone", "dns", "Zone", func() thing { return &zone{} }, "DNS"},
	{"dhcp-option", "dhcp", "Kind of option", func() thing { return &optionKind{} }, "DHCP"},
	{"dhcp-server", "dhcp", "", func() thing { return &dhcpServer{} }, "DHCP"},
	{"scope", "dhcp", "Range", func() thing { return &scope{} }, "DHCP"},
	{"pool", "web", "Application pool", func() thing { return &appPool{} }, "Web-Server"},
	{"site", "web", "Website", func() thing { return &site{} }, "Web-Server"},
	{"task", "tasks", "Task", func() thing { return &task{} }, ""},
	{"rule", "firewall", "Rule", func() thing { return &rule{} }, ""},
	{"printer", "print", "Printer", func() thing { return &printer{} }, "Print-Server"},
	{"radius", "radius", "RADIUS client", func() thing { return &radius{} }, "NPAS"},
	{"program", "programs", "", func() thing { return &program{} }, ""},
	{"hardware", "hardware", "", func() thing { return &hardware{} }, ""},
}

func kindOf(id string) (kind, int) {
	i := slices.IndexFunc(kinds, func(k kind) bool { return k.id == id })
	if i < 0 {
		return kind{}, -1
	}
	return kinds[i], i
}

// list also reads a single value, because PowerShell writes a list of one that way.
type list[T any] []T

func (l *list[T]) UnmarshalJSON(b []byte) error {
	*l = nil
	if b = bytes.TrimSpace(b); string(b) == "null" {
		return nil
	}
	if len(b) > 0 && b[0] == '[' {
		return json.Unmarshal(b, (*[]T)(l))
	}
	var x T
	if err := json.Unmarshal(b, &x); err != nil {
		return err
	}
	*l = list[T]{x}
	return nil
}

func (l list[T]) MarshalJSON() ([]byte, error) {
	if l == nil {
		return []byte("[]"), nil
	}
	return json.Marshal([]T(l))
}

const (
	maxItems = 20000
	maxLine  = 8 << 20
	maxSize  = 64 << 20
)

// line is one line of the text that the scripts write and read.
type line struct {
	Kind string          `json:"kind"`
	Name string          `json:"name"`
	Data json.RawMessage `json:"data"`
}

// Parse reads what the script wrote, one JSON object in each line.
func Parse(r io.Reader) (*Template, error) {
	t := &Template{}
	sc := bufio.NewScanner(io.LimitReader(r, maxSize))
	sc.Buffer(make([]byte, 64<<10), maxLine)
	seen, whole := map[string]bool{}, false
	for sc.Scan() {
		b := bytes.TrimSpace(bytes.TrimPrefix(sc.Bytes(), []byte("\ufeff")))
		if len(b) == 0 {
			continue
		}
		var l line
		if err := json.Unmarshal(b, &l); err != nil {
			return nil, errors.New("the settings of the server are damaged")
		}
		switch l.Kind {
		case "source":
			if err := json.Unmarshal(l.Data, &t.Source); err != nil {
				return nil, errors.New("the settings of the server are damaged")
			}
		case "note":
			if len(t.Notes) < 200 {
				t.Notes = append(t.Notes, clean(l.Name, 1000))
			}
		case "end":
			whole = true
		default:
			k, n := kindOf(l.Kind)
			if n < 0 {
				return nil, fmt.Errorf("this server does not know settings of the kind %q", clean(l.Kind, 40))
			}
			i := &Item{Kind: l.Kind, Name: clean(l.Name, 260), v: k.make()}
			err := json.Unmarshal(l.Data, i.v)
			if err == nil && i.Name == "" {
				err = errors.New("it has no name")
			}
			if err == nil {
				err = i.v.check()
			}
			if err != nil { // one odd thing must not stop the rest
				t.Notes = append(t.Notes, fmt.Sprintf("%s was left out: %v.", i.Title(), err))
				continue
			}
			if seen[i.Key()] {
				t.Notes = append(t.Notes, fmt.Sprintf("%s exists twice. Only the first one is in the template.", i.Title()))
				continue
			}
			seen[i.Key()] = true
			if t.Items = append(t.Items, i); len(t.Items) > maxItems {
				return nil, errors.New("this server has too many settings for a template")
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, errors.New("the settings of the server are too large for a template")
	}
	if !whole || t.Source.Host == "" {
		return nil, errors.New("the settings of the server are not complete")
	}
	slices.SortStableFunc(t.Items, func(a, b *Item) int {
		_, x := kindOf(a.Kind)
		_, y := kindOf(b.Kind)
		return x - y
	})
	return t, nil
}

func clean(s string, max int) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "")))
	if r := []rune(s); len(r) > max {
		s = string(r[:max])
	}
	return s
}

// Write is the reverse of Parse, with only the items that keep returns true for.
func (t *Template) Write(w io.Writer, keep func(*Item) bool) error {
	e := json.NewEncoder(w)
	type out struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
		Data any    `json:"data"`
	}
	if err := e.Encode(out{"source", "", t.Source}); err != nil {
		return err
	}
	for _, n := range t.Notes {
		if err := e.Encode(out{"note", n, nil}); err != nil {
			return err
		}
	}
	for _, i := range t.Items {
		if keep == nil || keep(i) {
			if err := e.Encode(out{i.Kind, i.Name, i.v}); err != nil {
				return err
			}
		}
	}
	return e.Encode(out{Kind: "end"})
}

// Pack is how a template is saved.
func (t *Template) Pack() ([]byte, error) {
	var b bytes.Buffer
	z, _ := gzip.NewWriterLevel(&b, gzip.BestCompression)
	if err := errors.Join(t.Write(z, nil), z.Close()); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func Unpack(b []byte) (*Template, error) {
	z, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, errors.New("the template is damaged")
	}
	return Parse(z)
}

// Title names an item for people.
func (i *Item) Title() string {
	k, _ := kindOf(i.Kind)
	if x, ok := i.v.(interface{ title(string) string }); ok {
		return x.title(i.Name)
	}
	return strings.TrimSpace(k.name + " " + i.Name)
}

func (i *Item) Part() string { k, _ := kindOf(i.Kind); return k.part }

// Facts are the properties that have a value.
func (i *Item) Facts() []Fact {
	return slices.DeleteFunc(append([]Fact{}, i.v.facts()...), func(f Fact) bool { return f.Value == "" })
}

// Warning says why an item should be looked at before it is used, or is empty.
func (i *Item) Warning() string {
	if x, ok := i.v.(interface{ warning(string) string }); ok {
		return x.warning(i.Name)
	}
	return ""
}

// Careful says whether an item should stay out of a template until somebody has
// looked at it.
func (i *Item) Careful() bool {
	if x, ok := i.v.(*printer); ok {
		return x.Address == ""
	}
	return (i.Kind == "feature" || i.Kind == "task" || i.Kind == "setting") && i.Warning() != ""
}

// Replays says whether a new server gets this by itself. Programs and the hardware
// are only listed.
func (i *Item) Replays() bool { return i.Kind != "program" && i.Kind != hardwareKind }

// Mapping is what is different on the new server.
type Mapping struct {
	NetBIOS   [2]string         // short name of the domain, old and new
	Domain    [2]string         // and its DNS name
	Drives    map[string]string // such as "D": "C"
	Addresses map[string]string // of the server itself
}

// Path moves a path to another drive.
func (m *Mapping) Path(p string) string {
	if len(p) > 1 && p[1] == ':' {
		if to := m.Drives[strings.ToUpper(p[:1])]; to != "" {
			return to + p[1:]
		}
	}
	return p
}

func (m *Mapping) paths(l ...*string) {
	for _, p := range l {
		*p = m.Path(*p)
	}
}

// Account changes the domain in a name such as OLD\anna.
func (m *Mapping) Account(a string) string {
	if d, n, ok := strings.Cut(a, `\`); ok && m.NetBIOS[0] != "" && strings.EqualFold(d, m.NetBIOS[0]) {
		return cmp.Or(m.NetBIOS[1], d) + `\` + n
	}
	return a
}

// Name changes the domain in a DNS name.
func (m *Mapping) Name(n string) string {
	if m.Domain[0] == "" {
		return n
	}
	bare := strings.TrimSuffix(n, ".")
	l := len(bare) - len(m.Domain[0])
	if l < 0 || !strings.EqualFold(bare[l:], m.Domain[0]) || l > 0 && bare[l-1] != '.' {
		return n
	}
	return bare[:l] + m.Domain[1] + n[len(bare):]
}

// Map returns the template for another server.
func (t *Template) Map(m *Mapping) *Template {
	b, err := t.Pack()
	if err != nil {
		return t
	}
	out, err := Unpack(b) // a copy
	if err != nil {
		return t
	}
	for _, i := range out.Items {
		i.v.rewrite(m)
		if i.Kind == "zone" {
			i.Name = m.Name(i.Name)
		}
	}
	return out
}

// Drives lists the drives other than the one of Windows that folders are on.
func (t *Template) Drives(keep func(*Item) bool) []string {
	seen := map[string]bool{}
	m := &Mapping{Drives: map[string]string{}}
	for c := 'A'; c <= 'Z'; c++ {
		m.Drives[string(c)] = string(c)
	}
	for _, i := range t.Items {
		if keep != nil && !keep(i) {
			continue
		}
		if x, ok := i.v.(interface{ folders() []string }); ok {
			for _, p := range x.folders() {
				if len(p) > 1 && p[1] == ':' {
					seen[strings.ToUpper(p[:1])] = true
				}
			}
		}
	}
	delete(seen, "C")
	out := []string{}
	for d := range seen {
		out = append(out, d)
	}
	slices.Sort(out)
	return out
}

// Needs lists the features for the chosen items, the ticked ones included.
func (t *Template) Needs(keep func(*Item) bool) []string {
	var out []string
	add := func(n string) {
		if n != "" && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	for _, i := range t.Items {
		if keep(i) {
			k, _ := kindOf(i.Kind)
			if add(k.needs); i.Kind == "feature" {
				add(i.Name)
			}
		}
	}
	return out
}

// Radius lists the chosen RADIUS clients by name and address.
func (t *Template) Radius(keep func(*Item) bool) (out [][2]string) {
	for _, i := range t.Items {
		if x, ok := i.v.(*radius); ok && keep(i) {
			out = append(out, [2]string{i.Name, x.Address})
		}
	}
	return
}

// Printers lists the chosen network printers by name and address.
func (t *Template) Printers(keep func(*Item) bool) (out [][2]string) {
	for _, i := range t.Items {
		if x, ok := i.v.(*printer); ok && x.Address != "" && keep(i) {
			out = append(out, [2]string{i.Name, x.Address})
		}
	}
	return
}

// Networks lists the networks of the chosen DHCP ranges, as CIDR.
func (t *Template) Networks(keep func(*Item) bool) map[string]string {
	out := map[string]string{}
	for _, i := range t.Items {
		if x, ok := i.v.(*scope); ok && keep(i) {
			out[i.Name] = x.network().String()
		}
	}
	return out
}

// Has says whether something of this kind is chosen.
func (t *Template) Has(part string, keep func(*Item) bool) bool {
	return slices.ContainsFunc(t.Items, func(i *Item) bool { return i.Part() == part && keep(i) })
}

// ---- comparing ----

// What can be said about an item of one server and the same of another.
const (
	Missing = "missing" // only in the template
	Extra   = "extra"   // only on the server
	Differs = "differs"
)

// Change is one property that is not the same.
type Change struct {
	Name string `json:"name"`
	Want string `json:"want"` // in the template
	Have string `json:"have"` // on the server
}

type Diff struct {
	Part    string   `json:"part"`
	Key     string   `json:"key"`
	Title   string   `json:"title"`
	State   string   `json:"state"`
	Changes []Change `json:"changes,omitempty"`
}

// Compare lists what is different on a server. Items for which keep is false are not looked at.
func Compare(want, have *Template, keep func(*Item) bool) []Diff {
	out, now := []Diff{}, map[string]*Item{}
	// Each server has hardware of its own, so that is no difference.
	other := func(i *Item) bool { return i.Kind == hardwareKind }
	for _, i := range have.Items {
		now[i.Key()] = i
	}
	seen := map[string]bool{}
	for _, i := range want.Items {
		seen[i.Key()] = true
		if other(i) || keep != nil && !keep(i) {
			continue
		}
		d := Diff{Part: i.Part(), Key: i.Key(), Title: i.Title()}
		x := now[i.Key()]
		if x == nil {
			d.State = Missing
			out = append(out, d)
			continue
		}
		if d.Changes = changes(i.Facts(), x.Facts()); len(d.Changes) > 0 {
			d.State = Differs
			out = append(out, d)
		}
	}
	for _, i := range have.Items {
		if !seen[i.Key()] && !other(i) {
			out = append(out, Diff{Part: i.Part(), Key: i.Key(), Title: i.Title(), State: Extra})
		}
	}
	slices.SortStableFunc(out, func(a, b Diff) int { return partIndex(a.Part) - partIndex(b.Part) })
	return out
}

func partIndex(id string) int {
	return slices.IndexFunc(Parts, func(p Part) bool { return p.ID == id })
}

func changes(want, have []Fact) []Change {
	var out []Change
	value := func(l []Fact, n string) (string, bool) {
		for _, f := range l {
			if f.Name == n {
				return f.Value, true
			}
		}
		return "", false
	}
	for _, f := range want {
		if v, _ := value(have, f.Name); !strings.EqualFold(v, f.Value) {
			out = append(out, Change{f.Name, f.Value, v})
		}
	}
	for _, f := range have {
		if _, ok := value(want, f.Name); !ok {
			out = append(out, Change{f.Name, "", f.Value})
		}
	}
	return out
}
