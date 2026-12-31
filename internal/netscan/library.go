package netscan

import (
	"bytes"
	"compress/gzip"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The socket types come from the NetBox device type library (public domain,
// https://github.com/netbox-community/devicetype-library).
const (
	treesURL = "https://api.github.com/repos/netbox-community/devicetype-library/git/trees/"
	rawURL   = "https://raw.githubusercontent.com/netbox-community/devicetype-library/master/"
)

// copyGZ is a reduced copy for servers without internet: date, and for each
// section, manufacturer and file the model, part number and interfaces. It is
// the file of the same name from github.com/richardjenniss/glpi-boot-cd, whose
// README tells how to make a newer one.
//
//go:embed library.json.gz
var copyGZ []byte

type iface struct {
	name, kind string
	mgmt       bool
}

type model struct {
	model, partNumber string
	interfaces        []iface
	file              string
}

type copied struct {
	Date  string                                             `json:"date"`
	Files map[string]map[string]map[string][]json.RawMessage `json:"files"`
}

var loadCopy = sync.OnceValues(func() (*copied, error) {
	z, err := gzip.NewReader(bytes.NewReader(copyGZ))
	if err != nil {
		return nil, err
	}
	var c copied
	return &c, json.NewDecoder(z).Decode(&c)
})

// Library looks up device types online, or in the built-in copy when GitHub
// can't be reached.
type Library struct {
	HTTP    *http.Client
	Offline bool // use the copy only

	mu    sync.Mutex
	cache map[string]string
	at    time.Time
}

// session is one lookup. It stays with the copy once it had to fall back.
type session struct {
	*Library
	ctx  context.Context
	copy *copied
}

func (l *Library) open(ctx context.Context) (*session, error) {
	s := &session{Library: l, ctx: ctx}
	l.mu.Lock()
	if time.Since(l.at) > 24*time.Hour {
		l.cache, l.at = map[string]string{}, time.Now()
	}
	l.mu.Unlock()
	if l.Offline {
		return s, s.fallBack()
	}
	return s, nil
}

func (s *session) fallBack() (err error) {
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	s.copy, err = loadCopy()
	return err
}

func (s *session) fetch(u string) (string, error) {
	s.mu.Lock()
	b, ok := s.cache[u]
	s.mu.Unlock()
	if ok {
		return b, nil
	}
	ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "device-type-lookup")
	h := s.HTTP
	if h == nil {
		h = http.DefaultClient
	}
	res, err := h.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", errors.New(res.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	s.cache[u] = string(raw)
	s.mu.Unlock()
	return string(raw), nil
}

type treeEntry struct{ Path, SHA string }

func (s *session) tree(sha string) ([]treeEntry, error) {
	b, err := s.fetch(treesURL + sha)
	if err != nil {
		return nil, err
	}
	var t struct{ Tree []treeEntry }
	err = json.Unmarshal([]byte(b), &t)
	return t.Tree, err
}

// folder lists the names in a folder of the library.
func (s *session) folder(path ...string) ([]string, error) {
	if s.copy == nil {
		l, err := s.folderOnline(path)
		if err == nil {
			return l, nil
		}
		if err := s.fallBack(); err != nil {
			return nil, err
		}
	}
	var out []string
	switch len(path) {
	case 1:
		for k := range s.copy.Files[path[0]] {
			out = append(out, k)
		}
	case 2:
		for k := range s.copy.Files[path[0]][path[1]] {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (s *session) folderOnline(path []string) (out []string, err error) {
	sha := "master"
	for _, p := range path {
		l, err := s.tree(sha)
		if err != nil {
			return nil, err
		}
		i := slices.IndexFunc(l, func(e treeEntry) bool { return strings.EqualFold(e.Path, p) })
		if i < 0 {
			return nil, nil
		}
		sha = l[i].SHA
	}
	l, err := s.tree(sha)
	for _, e := range l {
		out = append(out, e.Path)
	}
	return out, err
}

// The library lists each combo port of this switch twice, under names that RouterOS doesn't use.
var corrections = map[string][]iface{"CRS312-4C-Plus-8XG-RM.yaml": func() (l []iface) {
	for n := 1; n <= 8; n++ {
		l = append(l, iface{name: fmt.Sprintf("ether%d", n), kind: "10gbase-t"})
	}
	for n := 1; n <= 4; n++ {
		l = append(l, iface{name: fmt.Sprintf("combo%d", n), kind: "10gbase-combo"})
	}
	return append(l, iface{name: "ether9", kind: "100base-tx", mgmt: true})
}()}

func (s *session) load(section, vendor, file string) (*model, error) {
	var m *model
	if s.copy == nil {
		text, err := s.fetch(rawURL + (&url.URL{Path: section + "/" + vendor + "/" + file}).EscapedPath())
		if err == nil {
			m = parseType(text)
		} else if err := s.fallBack(); err != nil {
			return nil, err
		}
	}
	if m == nil {
		raw := s.copy.Files[section][vendor][file]
		if len(raw) != 3 {
			return nil, fmt.Errorf("%s is not in the built-in copy of the device type library", file)
		}
		m = &model{}
		var ports [][]any
		for i, v := range []any{&m.model, &m.partNumber, &ports} {
			if err := json.Unmarshal(raw[i], v); err != nil {
				return nil, err
			}
		}
		for _, p := range ports {
			if len(p) == 3 {
				x := iface{mgmt: p[2] == float64(1)}
				x.name, _ = p[0].(string)
				x.kind, _ = p[1].(string)
				m.interfaces = append(m.interfaces, x)
			}
		}
	}
	if c, ok := corrections[file]; ok {
		m.interfaces = c
	}
	m.file = section + "/" + vendor + "/" + file
	return m, nil
}

var (
	yamlTopRE  = regexp.MustCompile(`^([\w-]+):(.*)$`)
	yamlItemRE = regexp.MustCompile(`^\s*- `)
	yamlPairRE = regexp.MustCompile(`^\s+(name|type|mgmt_only):\s*(.*)$`)
	yamlNoteRE = regexp.MustCompile(`\s+#.*$`)
	yamlFileRE = regexp.MustCompile(`\.ya?ml$`)
)

// parseType reads the few fields that are needed from a library file.
func parseType(text string) *model {
	scalar := func(v string) string {
		v = strings.TrimSpace(v)
		if v != "" && (v[0] == '\'' || v[0] == '"') {
			if i := strings.IndexByte(v[1:], v[0]); i >= 0 {
				return v[1 : 1+i]
			}
			return v[1:]
		}
		return yamlNoteRE.ReplaceAllString(v, "")
	}
	m, section, item := &model{}, "", -1
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if t := yamlTopRE.FindStringSubmatch(line); t != nil {
			section, item = t[1], -1
			switch section {
			case "model":
				m.model = scalar(t[2])
			case "part_number":
				m.partNumber = scalar(t[2])
			}
			continue
		}
		if section != "interfaces" {
			continue
		}
		if yamlItemRE.MatchString(line) {
			m.interfaces = append(m.interfaces, iface{})
			item = len(m.interfaces) - 1
			line = strings.Replace(line, "- ", "  ", 1)
		}
		if t := yamlPairRE.FindStringSubmatch(line); t != nil && item >= 0 {
			v := scalar(t[2])
			switch p := &m.interfaces[item]; t[1] {
			case "name":
				p.name = v
			case "type":
				p.kind = v
			case "mgmt_only":
				p.mgmt = strings.EqualFold(v, "true")
			}
		}
	}
	return m
}

// ---- finding a model ----

var notAlnumRE = regexp.MustCompile(`[^a-z0-9]`)

func norm(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(strings.ToLower(s), "+", "p"), "plus", "p")
	return notAlnumRE.ReplaceAllString(s, "")
}

func unique(l []string) []string {
	var out []string
	for _, x := range l {
		if !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}

var (
	fortiRE   = regexp.MustCompile(`^FG[TR]_`)
	udmRE     = regexp.MustCompile(`^UDM\b`)
	udmSERE   = regexp.MustCompile(`-SE$`)
	licenceRE = regexp.MustCompile(`\w-[AELSKM]$`)
	partSepRE = regexp.MustCompile(`[\s,;/()]+`)
)

func (m *model) partNumbers() (out []string) {
	for _, p := range partSepRE.Split(m.partNumber, -1) {
		if p != "" {
			out = append(out, norm(p))
		}
	}
	return out
}

func overlaps(a, b []string) bool {
	return slices.ContainsFunc(a, func(x string) bool { return slices.Contains(b, x) })
}

func equalPorts(a, b *model) bool { return slices.Equal(a.interfaces, b.interfaces) }

// find returns the library's entry for a model, or names that come close.
func (s *session) find(section, vendor string, models, words []string) (found *model, near []string, err error) {
	vendors, err := s.folder(section)
	if err != nil {
		return nil, nil, err
	}
	i := slices.IndexFunc(vendors, func(v string) bool { return strings.EqualFold(v, vendor) })
	if i < 0 {
		return nil, nil, nil
	}
	vendor = vendors[i]
	files, err := s.folder(section, vendor)
	if err != nil {
		return nil, nil, err
	}
	files = filter(files, yamlFileRE.MatchString)
	stems := map[string]string{}
	for _, f := range files {
		stems[f] = norm(yamlFileRE.ReplaceAllString(f, ""))
	}
	var wanted []string
	for _, w := range slices.Concat(models, words) {
		wanted = append(wanted, fortiRE.ReplaceAllString(w, "FG-"))
	}
	for _, w := range slices.Clone(wanted) {
		if udmRE.MatchString(w) { // the library spells it out
			wanted = append(wanted, "UniFi-Dream-Machine"+udmSERE.ReplaceAllString(w[3:], "-Special-Edition"))
		}
	}
	for _, w := range models {
		if licenceRE.MatchString(w) { // Cisco adds a licence letter to the model: C9300-48P-E
			wanted = append(wanted, w[:len(w)-2])
		}
	}
	var keys []string
	for _, w := range wanted {
		if k := norm(w); len(k) >= 3 {
			keys = append(keys, k)
		}
	}
	keys = unique(keys)
	if len(keys) == 0 || len(files) == 0 {
		return nil, nil, nil
	}
	load := func(f string) (*model, []string, error) {
		m, err := s.load(section, vendor, f)
		return m, nil, err
	}
	with := func(test func(stem string) bool) []string {
		return filter(files, func(f string) bool { return test(stems[f]) })
	}
	for _, k := range keys {
		if l := with(func(x string) bool { return x == k }); len(l) == 1 {
			return load(l[0])
		}
	}
	for _, k := range keys {
		if l := with(func(x string) bool { return len(k) >= 6 && strings.HasSuffix(x, k) }); len(l) == 1 {
			return load(l[0])
		}
	}
	// Variants that differ only in mounting, airflow or power supply have the same ports.
	for _, k := range keys {
		if len(k) < 6 {
			continue
		}
		variant := regexp.MustCompile("^[a-z]*" + k + "(rm|in|out|pc|ac|dc|f|r|afo|afi|clf|clr|fronttoback|backtofront)$")
		var same []*model
		for _, f := range with(variant.MatchString) {
			m, err := s.load(section, vendor, f)
			if err != nil {
				return nil, nil, err
			}
			same = append(same, m)
		}
		if len(same) > 0 && !slices.ContainsFunc(same, func(m *model) bool { return !equalPorts(m, same[0]) }) {
			return same[0], nil, nil
		}
		if l := with(func(x string) bool { return strings.HasPrefix(x, k) }); vendor == "MikroTik" && len(l) == 1 {
			return load(l[0])
		}
	}

	closeness := map[string]float64{}
	for _, f := range files {
		for _, k := range keys {
			r := similarity(stems[f], k)
			if strings.Contains(stems[f], k) {
				r++
			}
			closeness[f] = max(closeness[f], r)
		}
	}
	close := slices.Clone(files)
	sort.SliceStable(close, func(i, j int) bool { return closeness[close[i]] > closeness[close[j]] })
	close = filter(close[:min(8, len(close))], func(f string) bool { return closeness[f] > 0.6 })
	for _, f := range close { // the file may carry the exact part number (HPE J9776A)
		m, err := s.load(section, vendor, f)
		if err != nil {
			return nil, nil, err
		}
		if overlaps(m.partNumbers(), keys) {
			return m, nil, nil
		}
		near = append(near, yamlFileRE.ReplaceAllString(f, ""))
	}
	if vendor == "HPE" {
		var parts []string
		for _, w := range wanted {
			if hpePartRE.MatchString(w) {
				parts = append(parts, norm(w))
			}
		}
		if len(parts) > 0 {
			m, err := s.findPart(section, vendor, files, parts)
			if m != nil || err != nil {
				return m, nil, err
			}
		}
	}
	return nil, near, nil
}

// findPart reads all files of a manufacturer, because part numbers are only
// inside them.
func (s *session) findPart(section, vendor string, files, parts []string) (*model, error) {
	if s.copy == nil { // many small files at once
		var wg sync.WaitGroup
		slots := make(chan struct{}, 12)
		for _, f := range files {
			wg.Go(func() {
				slots <- struct{}{}
				defer func() { <-slots }()
				s.fetch(rawURL + (&url.URL{Path: section + "/" + vendor + "/" + f}).EscapedPath())
			})
		}
		wg.Wait() // they are in the cache now
	}
	var all []*model
	for _, f := range files {
		m, err := s.load(section, vendor, f)
		if err != nil {
			return nil, err
		}
		if all = append(all, m); overlaps(m.partNumbers(), parts) {
			return m, nil
		}
	}
	// JL728B is a later revision of JL728A, with the same ports.
	base := func(l []string) (out []string) {
		for _, p := range l {
			if hpePartRE.MatchString(strings.ToUpper(p)) {
				out = append(out, p[:len(p)-1])
			}
		}
		return out
	}
	for _, m := range all {
		if overlaps(base(m.partNumbers()), base(parts)) {
			return m, nil
		}
	}
	return nil, nil
}

// similarity is from 0 to 1, by the length of the common parts (Ratcliff and
// Obershelp's method).
func similarity(a, b string) float64 {
	if len(a)+len(b) == 0 {
		return 1
	}
	return 2 * float64(common(a, b)) / float64(len(a)+len(b))
}

func common(a, b string) int {
	best, ai, bi := 0, 0, 0
	run := make([]int, len(b)+1) // length of the match that ends at a[i], b[j-1]
	for i := range len(a) {
		for j := len(b); j > 0; j-- {
			if a[i] != b[j-1] {
				run[j] = 0
				continue
			}
			run[j] = run[j-1] + 1
			if at := j - run[j]; run[j] > best || run[j] == best && i+1-run[j] == ai && at < bi {
				best, ai, bi = run[j], i+1-run[j], at
			}
		}
	}
	if best == 0 {
		return 0
	}
	return best + common(a[:ai], b[:bi]) + common(a[ai+best:], b[bi+best:])
}

// ---- matching the ports ----

var forms = []struct {
	re   *regexp.Regexp
	name string // empty: the end of the type itself
}{
	{regexp.MustCompile(`-combo$`), "RJ45/SFP+ combo"}, {regexp.MustCompile(`base-tx?1?$`), "RJ45"},
	{regexp.MustCompile(`-sfp$`), "SFP"}, {regexp.MustCompile(`-sfpp$`), "SFP+"}, {regexp.MustCompile(`-qsfpp$`), "QSFP+"},
	{regexp.MustCompile(`-(sfp|qsfp)dd$`), ""}, {regexp.MustCompile(`-(sfp|qsfp|osfp)\d+`), ""},
	{regexp.MustCompile(`-(gbic|xfp|x2|xenpak|cfp2?|cfp4|cpak|cxp|osfp|dsfp)$`), ""},
	{regexp.MustCompile(`base-(sx|lx|fx|sr\d?|lr\d?|er\d?)$`), "Fiber (fixed)"}, {regexp.MustCompile(`base-cx4$`), "CX4"},
	{regexp.MustCompile(`^cisco-stackwise`), "Cisco StackWise"}, {regexp.MustCompile(`^juniper-vcp$`), "Juniper VCP"},
	{regexp.MustCompile(`^extreme-summitstack`), "Extreme SummitStack"}, {regexp.MustCompile(`pon$`), "SC fiber (PON)"},
}

// socketName turns "10gbase-x-sfpp" into "SFP+". It is empty for types that
// are not a socket.
func socketName(kind string) string {
	for _, f := range forms {
		if !f.re.MatchString(kind) {
			continue
		}
		if f.name != "" {
			return f.name
		}
		s := strings.TrimSuffix(kind, "-rhs")
		s = strings.ToUpper(s[strings.LastIndexByte(s, '-')+1:])
		if b, ok := strings.CutSuffix(s, "DD"); ok {
			s = b + "-DD"
		}
		return s
	}
	return ""
}

var speedRE = regexp.MustCompile(`^([\d.]+)(g|t)?(base|fc)`)

func nominalMbit(kind string) int {
	m := speedRE.FindStringSubmatch(kind)
	if m == nil {
		return 0
	}
	n, _ := strconv.ParseFloat(m[1], 64)
	return int(n * map[string]float64{"": 1, "g": 1000, "t": 1_000_000}[m[2]])
}

var short = map[string]string{"gigabitethernet": "gi", "gigabit": "gi", "fastethernet": "fa", "ethernet": "eth", "et": "eth",
	"tengigabitethernet": "te", "tengige": "te", "ten-gigabitethernet": "te",
	"twogigabitethernet": "tw", "fivegigabitethernet": "fi", "twentyfivegige": "twe",
	"fortygigabitethernet": "fo", "fortygige": "fo", "hundredgige": "hu",
	"hundredgigabitethernet": "hu", "appgigabitethernet": "ap", "port": "", "management": "mgmt"}

var (
	spaceRE   = regexp.MustCompile(`\s+`)
	canonRE   = regexp.MustCompile(`^([a-z-]+)(.*)$`)
	portNoRE  = regexp.MustCompile(`(?i)port:? *(\d+)`)
	unit1RE   = regexp.MustCompile(`^([a-z-]*)\d+(/(?:\d+|\{module\})/\d+)$`)
	vcRE      = regexp.MustCompile(`\{vc_position:(\d+)\}`)
	braceRE   = regexp.MustCompile(`\{[^}]*\}`)
	braceNoRE = regexp.MustCompile(`\}\d`)
	mgmtRE    = regexp.MustCompile(`(?i)^(mgmt|management|oob|me\d)`)
)

// canon makes "gi1/0/1" of both "GigabitEthernet1/0/1" and "Gi1/0/1".
func canon(name string) string {
	name = spaceRE.ReplaceAllString(strings.ToLower(name), "")
	m := canonRE.FindStringSubmatch(name)
	if m == nil {
		return name
	}
	if s, ok := short[m[1]]; ok {
		return s + m[2]
	}
	return name
}

func portNumber(name string) int {
	s := ""
	if m := portNoRE.FindStringSubmatch(name); m != nil {
		s = m[1]
	} else if l := digitsRE.FindAllString(name, -1); len(l) > 0 {
		s = l[len(l)-1]
	} else {
		return -1
	}
	n, _ := strconv.Atoi(s)
	return n
}

const noUnit = -1

// matchPorts finds the library's type for the ports of one unit or module.
func matchPorts(ports []*Port, m *model, unit int, inOrder bool) map[int]string {
	type pattern struct {
		re   *regexp.Regexp
		kind string
	}
	exact, byNumber := map[string]string{}, map[int]string{}
	var patterns []pattern
	var plain []iface
	for _, i := range m.interfaces {
		n := strings.TrimPrefix(canon(vcRE.ReplaceAllString(i.name, "$1")), ".") // "port.1"
		if unit != noUnit {
			n = unit1RE.ReplaceAllString(n, fmt.Sprintf("${1}%d${2}", unit)) // names are written for stack unit 1
		}
		if strings.Contains(n, "{") {
			hole := `\d+`
			if braceNoRE.MatchString(n) {
				hole = `[a-z]`
			}
			var b strings.Builder
			at := 0
			for _, x := range braceRE.FindAllStringIndex(n, -1) {
				b.WriteString(regexp.QuoteMeta(n[at:x[0]]) + hole)
				at = x[1]
			}
			if re, err := regexp.Compile("^" + b.String() + regexp.QuoteMeta(n[at:]) + "$"); err == nil {
				patterns = append(patterns, pattern{re, i.kind})
			}
		} else {
			exact[n] = i.kind
		}
		if socketName(i.kind) != "" && !i.mgmt {
			plain = append(plain, i)
			byNumber[portNumber(i.name)] = i.kind
		}
	}
	out := map[int]string{}
	for _, p := range ports {
		for _, n := range []string{canon(p.Name), canon(p.Descr), strings.TrimLeft(canon(p.short), ".")} {
			hit := exact[n]
			for _, x := range patterns {
				if hit == "" && x.re.MatchString(n) {
					hit = x.kind
				}
			}
			if hit != "" {
				out[p.Index] = hit
				break
			}
		}
	}
	if inOrder && len(plain) == len(ports) && len(ports) > len(out) {
		// Ports renamed by the owner, or numbered per speed: go by their order if that fits.
		guess, fits := map[int]string{}, true
		for i, p := range ports {
			guess[p.Index] = plain[i].kind
			fits = fits && (p.Oper != 1 || p.Mbit <= nominalMbit(plain[i].kind))
		}
		for i, k := range out {
			fits = fits && guess[i] == k
		}
		if fits {
			return guess
		}
	}
	if len(out) > 0 || len(patterns) > 0 {
		return out
	}
	// Different names on both sides: use the port numbers, but only if they line up exactly.
	seen := map[int]int{}
	for _, p := range ports {
		if mgmtRE.MatchString(p.Name) {
			continue
		}
		n := portNumber(p.Name)
		if _, twice := seen[n]; twice || byNumber[n] == "" {
			return out
		}
		seen[n] = p.Index
	}
	if len(byNumber) != len(plain) || len(seen) != len(byNumber) {
		return out
	}
	for n, i := range seen {
		out[i] = byNumber[n]
	}
	return out
}

var (
	laneRE    = regexp.MustCompile(`^(qsfpplus\d+|qsfp28-\d+|qsfp56-(?:dd-)?\d+)-(\d+)$`)
	ethRE     = regexp.MustCompile(`^eth(\d+)$`)
	stackRE   = regexp.MustCompile(`(\d+)/\d+/\d+$`)
	hpStackRE = regexp.MustCompile(`^(\d+)/([A-Z]?\d+)$`)
)

// Lookup returns a copy of the device with the socket types filled in. With a
// model, that one is looked up instead of what the device reports.
func (l *Library) Lookup(ctx context.Context, dev *Device, as string) (*Device, error) {
	d := dev.clone()
	if as != "" {
		d.Models, d.Words = []string{as}, []string{}
		if len(dev.Models) == 0 {
			d.Model = as
		}
	}
	if d.Folder == "" {
		d.Notes = append(d.Notes, "The manufacturer is unknown, so socket types can't be looked up.")
		return d, nil
	}
	s, err := l.open(ctx)
	if err == nil {
		err = s.sockets(d)
	}
	if err != nil {
		return nil, fmt.Errorf("the lookup of the socket types failed: %w", err)
	}
	if s.copy != nil && !l.Offline {
		d.Notes = append(d.Notes, "GitHub can't be reached from this server, so the built-in socket types from "+s.copy.Date+" were used.")
	}
	return d, nil
}

func (s *session) sockets(d *Device) error {
	ports := filter(d.Ports, func(p *Port) bool { return p.Role == Ethernet || p.Role == FibreChannel })
	if d.Vendor == mikrotik { // RouterOS lists every lane of a QSFP cage. Lane 1 stands for it.
		for _, p := range ports {
			if m := laneRE.FindStringSubmatch(p.Name); m != nil {
				p.short = m[1]
				p.Lane, _ = strconv.Atoi(m[2])
			}
		}
		ports = filter(ports, (*Port).Physical)
	}
	if d.Vendor == ubiquiti || d.Vendor == ubnt { // eth0 of a gateway is the port marked 1
		if l := filter(ports, func(p *Port) bool { return ethRE.MatchString(p.Name) }); len(l) > 2 {
			for _, p := range l {
				p.short = fmt.Sprintf("port.%d", portNumber(p.Name)+1)
			}
		}
	}
	byUnit := map[int][]*Port{}
	var slots []int
	for _, p := range ports {
		u := noUnit
		if m := stackRE.FindStringSubmatch(p.Name); m != nil {
			u, _ = strconv.Atoi(m[1])
		} else if m := hpStackRE.FindStringSubmatch(p.Name); m != nil && d.Vendor == hp {
			u, _ = strconv.Atoi(m[1])
			p.short = m[2]
		}
		if byUnit[u] == nil && u != noUnit {
			slots = append(slots, u)
		}
		byUnit[u] = append(byUnit[u], p)
	}
	slices.Sort(slots)
	models := d.Models
	if len(models) == 0 {
		models = []string{""}
	}
	// In a stack each unit can be another model. It owns the ports that start with its number.
	stack := len(models) > 1 && len(models) == len(slots)
	if !stack {
		models = models[:1]
	}
	found, types := map[string]*model{}, map[int]string{}
	for n, name := range models {
		m, known := found[name]
		if !known {
			var words, names []string
			if !stack {
				words = d.Words
			}
			if name != "" {
				names = []string{name}
			}
			var near []string
			var err error
			if m, near, err = s.find("device-types", d.Folder, names, words); err != nil {
				return err
			}
			found[name] = m
			d.Suggested = unique(append(d.Suggested, near...))
		}
		if m == nil {
			continue
		}
		mine, unit := ports, noUnit
		if stack {
			unit = slots[n]
			mine = slices.Clone(byUnit[unit])
			if n == 0 {
				mine = append(mine, byUnit[noUnit]...)
			}
		}
		for i, t := range matchPorts(mine, m, unit, d.Vendor == ubiquiti || d.Vendor == ubnt || d.Vendor == mikrotik) {
			types[i] = t
		}
		d.Reference = unique(append(d.Reference, m.file))
		if n == 0 && hpePartRE.MatchString(d.Model) {
			d.Model += " " + m.model // a part number alone says little
		}
	}
	left := filter(ports, func(p *Port) bool { return types[p.Index] == "" })
	for _, name := range d.Modules { // uplink modules and line cards
		if len(left) == 0 {
			break
		}
		m, _, err := s.find("module-types", d.Folder, []string{name}, nil)
		if err != nil {
			return err
		}
		if m == nil {
			continue
		}
		got := map[int]string{}
		take := func(ports []*Port, unit int) {
			for i, t := range matchPorts(ports, m, unit, false) {
				if got[i] == "" && types[i] == "" {
					got[i] = t
				}
			}
		}
		for _, u := range slots {
			take(byUnit[u], u)
		}
		if len(slots) == 0 {
			take(left, noUnit)
		}
		for i, t := range got {
			types[i] = t
		}
		if len(got) > 0 {
			d.Reference = append(d.Reference, m.file)
		}
	}
	for _, p := range ports {
		kind := types[p.Index]
		name, top := socketName(kind), nominalMbit(kind)
		if name == "" || p.Oper == 1 && top > 0 && p.Mbit > top {
			continue // a port that is faster than its supposed socket was matched wrongly
		}
		p.Socket, p.Source, p.Kind = name, "NetBox device type library", kind
		if p.Oper != 1 && top > 0 {
			p.Mbit = top
		}
	}
	return nil
}
