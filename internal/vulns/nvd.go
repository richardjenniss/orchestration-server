package vulns

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

// The National Vulnerability Database has a description of each CVE, and the
// products and versions with that flaw: in the field "configurations" by the
// people at NIST, and in "affected" by the maker. What is needed of it goes
// into a line of its own in a smaller file:
//
//	CVE-2026-1234|product|product|<tab>{...}

type entry struct {
	Text  string  `json:"t"`
	Score float64 `json:"s,omitempty"`
	Day   string  `json:"d,omitempty"`
	Code  bool    `json:"c,omitempty"` // code that shows the attack is public
	Rules []rule  `json:"r,omitempty"`
}

// rule says which versions of a product have the flaw.
type rule struct {
	Vendor  string `json:"v,omitempty"`
	Product string `json:"p"`
	Is      string `json:"=,omitempty"` // exactly this one
	From    string `json:"f,omitempty"`
	After   string `json:"a,omitempty"`
	Below   string `json:"b,omitempty"` // the version with the fix
	To      string `json:"t,omitempty"`
	Edition string `json:"e,omitempty"`
	On      string `json:"o,omitempty"` // w, l, m: only on Windows, Linux, macOS. h: only on some hardware
	Maker   bool   `json:"m,omitempty"` // from the maker and not from NIST
}

// hit reports whether a version is in the range of the rule.
func (r *rule) hit(v string) bool {
	if r.Is != "" {
		return Compare(v, r.Is) == 0
	}
	return (r.From == "" || Compare(v, r.From) >= 0) && (r.After == "" || Compare(v, r.After) > 0) &&
		(r.Below == "" || Compare(v, r.Below) < 0) && (r.To == "" || Compare(v, r.To) <= 0) && (r.Below != "" || r.To != "")
}

type nvdCVE struct {
	ID           string `json:"id"`
	Published    string `json:"published"`
	Modified     string `json:"lastModified"`
	Status       string `json:"vulnStatus"`
	Descriptions []struct{ Lang, Value string }
	Metrics      map[string][]struct {
		Type string `json:"type"`
		CVSS struct {
			Score float64 `json:"baseScore"`
		} `json:"cvssData"`
		SSVC struct {
			Options []map[string]any `json:"options"`
		} `json:"ssvcData"`
	} `json:"metrics"`
	Configurations []struct {
		Operator string    `json:"operator"`
		Nodes    []nvdNode `json:"nodes"`
	} `json:"configurations"`
	Affected []struct {
		Data []nvdAffected `json:"affectedData"`
	} `json:"affected"`
}

type nvdNode struct {
	Negate  bool `json:"negate"`
	Matches []struct {
		Vulnerable bool   `json:"vulnerable"`
		Criteria   string `json:"criteria"`
		From       string `json:"versionStartIncluding"`
		After      string `json:"versionStartExcluding"`
		To         string `json:"versionEndIncluding"`
		Below      string `json:"versionEndExcluding"`
	} `json:"cpeMatch"`
}

type nvdAffected struct {
	Vendor    string   `json:"vendor"`
	Product   string   `json:"product"`
	Default   string   `json:"defaultStatus"`
	Platforms []string `json:"platforms"`
	Versions  []struct {
		Version string `json:"version"`
		Status  string `json:"status"`
		Below   string `json:"lessThan"`
		To      string `json:"lessThanOrEqual"`
	} `json:"versions"`
}

const maxRules = 400

var (
	bracketRE = regexp.MustCompile(`\([^)]*\)|[®™©]`)
	otherRE   = regexp.MustCompile(`[^a-z0-9+.]+`)
)

// Key writes the name of a product or its maker in one way, whoever wrote it.
func Key(s string) string {
	s = bracketRE.ReplaceAllString(strings.ToLower(s), " ")
	return strings.Trim(otherRE.ReplaceAllString(s, "_"), "_.")
}

// short drops the name of the maker in front of the product.
func short(vendor, product string) string {
	first, _, _ := strings.Cut(vendor, "_")
	if p, ok := strings.CutPrefix(product, first+"_"); ok && p != "" {
		return strings.TrimLeft(p, ".")
	}
	return product
}

// splitCPE cuts cpe:2.3:a:vendor:product:version:... into its parts.
func splitCPE(s string) []string {
	var out []string
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '\\' && i+1 < len(s):
			i++
			b.WriteByte(s[i])
		case s[i] == ':':
			out = append(out, b.String())
			b.Reset()
		default:
			b.WriteByte(s[i])
		}
	}
	return append(out, b.String())
}

// ConvertNVD reads a file of NVD and writes the lines. It returns how many
// there are, and when the newest was changed.
func ConvertNVD(r io.Reader, w io.Writer) (n int, newest string, err error) {
	d := json.NewDecoder(bufio.NewReaderSize(r, 1<<20))
	bad := errors.New("this is not a file of the National Vulnerability Database")
	for { // up to the list
		t, err := d.Token()
		if err != nil {
			return 0, "", bad
		}
		if t == "vulnerabilities" {
			break
		}
	}
	if t, err := d.Token(); err != nil || t != json.Delim('[') {
		return 0, "", bad
	}
	for d.More() {
		var x struct {
			CVE nvdCVE `json:"cve"`
		}
		if err := d.Decode(&x); err != nil {
			return n, newest, fmt.Errorf("the file of the National Vulnerability Database is damaged or not complete: %w", err)
		}
		newest = max(newest, x.CVE.Modified)
		if err := x.CVE.write(w); err != nil {
			return n, newest, err
		}
		n++
	}
	if _, err := d.Token(); err != nil {
		return n, newest, errors.New("the file of the National Vulnerability Database is not complete")
	}
	return n, newest, nil
}

// write is a line without products for a CVE that was withdrawn, which removes an older one.
func (c *nvdCVE) write(w io.Writer) error {
	if !strings.HasPrefix(c.ID, "CVE-") || strings.ContainsAny(c.ID, "|\t\n") {
		return nil
	}
	e := entry{Day: c.Published[:min(10, len(c.Published))]}
	if c.Status != "Rejected" {
		for _, d := range c.Descriptions {
			if d.Lang == "en" {
				e.Text = clip(strings.Join(strings.Fields(d.Value), " "), 240)
				break
			}
		}
		e.Score, e.Code = c.score()
		if e.Rules = c.configured(); len(e.Rules) == 0 {
			e.Rules = c.made()
		}
		if len(e.Rules) > maxRules {
			e.Rules = e.Rules[:maxRules]
		}
	}
	keys := []string{}
	for _, r := range e.Rules {
		if !slices.Contains(keys, r.Product) {
			keys = append(keys, r.Product)
		}
	}
	b, err := json.Marshal(&e)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s|%s|\t%s\n", c.ID, strings.Join(keys, "|"), b)
	return err
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = strings.ToValidUTF8(s[:n], "")
	if i := strings.LastIndexByte(s, ' '); i > n/2 {
		s = s[:i]
	}
	return s + " ..."
}

func (c *nvdCVE) score() (score float64, code bool) {
	for _, k := range []string{"cvssMetricV31", "cvssMetricV40", "cvssMetricV30", "cvssMetricV2"} {
		l := c.Metrics[k]
		if len(l) == 0 || score > 0 {
			continue
		}
		score = l[0].CVSS.Score
		for _, m := range l {
			if m.Type == "Primary" {
				score = m.CVSS.Score
				break
			}
		}
	}
	for k, l := range c.Metrics {
		if !strings.HasPrefix(k, "ssvc") {
			continue
		}
		for _, m := range l {
			for _, o := range m.SSVC.Options {
				if x, _ := o["exploitation"].(string); x == "poc" || x == "active" {
					code = true
				}
			}
		}
	}
	return
}

// system is the letter for rule.On. Apps and add-ons for other systems are left out.
func systemLetter(s string) (string, bool) {
	s = strings.ToLower(s)
	switch {
	case s == "*" || s == "-" || s == "":
		return "", true
	case strings.HasPrefix(s, "windows"):
		return "w", true
	case strings.HasPrefix(s, "linux"):
		return "l", true
	case strings.HasPrefix(s, "mac"):
		return "m", true
	}
	return "", false
}

func (c *nvdCVE) configured() (out []rule) {
	for _, conf := range c.Configurations {
		on := ""
		if conf.Operator == "AND" {
			hardware := false
			for _, n := range conf.Nodes {
				for _, m := range n.Matches {
					p := splitCPE(m.Criteria)
					if m.Vulnerable || len(p) < 6 {
						continue
					}
					if p[2] == "h" {
						hardware = true
					} else if p[2] == "o" {
						l, ok := systemLetter(p[4])
						if !ok || l == "" {
							l = "x" // a system that is none of these
						}
						if !strings.Contains(on, l) {
							on += l
						}
					}
				}
			}
			if on == "" && hardware {
				on = "h"
			}
		}
		for _, n := range conf.Nodes {
			for _, m := range n.Matches {
				p := splitCPE(m.Criteria)
				if !m.Vulnerable || n.Negate || len(p) < 13 || p[2] == "h" {
					continue
				}
				r := rule{Vendor: Key(p[3]), Product: Key(p[4]), From: m.From, After: m.After, To: m.To, Below: m.Below, On: on}
				// The firmware of a device is listed together with the device itself.
				if on == "h" && strings.HasSuffix(r.Product, "_firmware") {
					r.On = ""
				}
				if l, ok := systemLetter(p[10]); !ok {
					continue
				} else if l != "" {
					r.On = l
				}
				if r.Edition = Key(p[9]); r.Edition == "" {
					r.Edition = Key(p[8])
				}
				if m.From+m.After+m.To+m.Below == "" {
					if p[5] == "*" || p[5] == "-" {
						continue // all versions, or nobody knows which
					}
					r.Is = p[5]
					if p[6] != "*" && p[6] != "-" && p[6] != "" {
						r.Is += " " + p[6]
					}
				}
				if r.good() && !slices.Contains(out, r) {
					out = append(out, r)
				}
			}
		}
	}
	return out
}

// good is false for a rule with something other than a version in it.
func (r *rule) good() bool {
	for _, v := range []string{r.Is, r.From, r.After, r.Below, r.To} {
		if v != "" && (!strings.ContainsAny(v, "0123456789*") || strings.Contains(v, "://") || len(v) > 60) {
			return false
		}
	}
	return r.Product != "" && r.Is+r.Below+r.To != ""
}

var (
	rangeRE  = regexp.MustCompile(`^(?:(>=?)\s*v?([0-9][\w.()+-]*)\s*,?\s*)?(<=?)\s*v?([0-9][\w.()+-]*)$`)
	proseRE  = regexp.MustCompile(`(?i)^(?:versions?\s+)?(?:(prior to|before|up to|through|earlier than)\s+(?:version\s+)?v?([0-9][\w.()+-]*)|v?([0-9][\w.()+-]*)\s+(?:and|or)\s+(?:earlier|below|prior|lower|older)(?:\s+versions?)?|v?([0-9][\w.()+-]*)\s*(?:-|–|to|through)\s*v?([0-9][\w.()+-]*))$`)
	plainRE  = regexp.MustCompile(`^(?i:version |v)?([0-9][\w.()+-]*(?: update ?\d+)?)$`)
	cleanVer = regexp.MustCompile(`^(?i:version |v)\s*`)
)

// worded understands what makers write in place of a version.
func worded(s string) (r rule, ok bool) {
	s = strings.TrimSpace(s)
	if m := rangeRE.FindStringSubmatch(s); m != nil {
		if m[1] == ">" {
			r.After = m[2]
		} else {
			r.From = m[2]
		}
		if m[3] == "<" {
			r.Below = m[4]
		} else {
			r.To = m[4]
		}
		return r, true
	}
	if m := proseRE.FindStringSubmatch(s); m != nil {
		switch p := strings.ToLower(m[1]); {
		case p == "prior to" || p == "before" || p == "earlier than":
			r.Below = m[2]
		case p != "":
			r.To = m[2]
		case m[3] != "":
			r.To = m[3]
		default:
			r.From, r.To = m[4], m[5]
		}
		return r, true
	}
	if m := plainRE.FindStringSubmatch(s); m != nil {
		r.Is = m[1]
		return r, true
	}
	return r, false
}

func bound(s string) string {
	s = cleanVer.ReplaceAllString(strings.TrimSpace(s), "")
	switch strings.ToLower(s) {
	case "", "0", "unspecified", "n/a", "-", "none", "custom":
		return ""
	}
	return s
}

// made are the rules from what the makers say.
func (c *nvdCVE) made() (out []rule) {
	for _, a := range c.Affected {
		for _, d := range a.Data {
			v := Key(d.Vendor)
			p := short(v, Key(d.Product))
			if p == "" || p == "n/a" || p == "n_a" {
				continue
			}
			base := rule{Vendor: v, Product: p, Maker: true}
			for _, x := range d.Platforms {
				if l, ok := systemLetter(x); ok && !strings.Contains(base.On, l) {
					base.On += l
				}
			}
			add := func(r rule) {
				r.Vendor, r.Product, r.Maker, r.On = base.Vendor, base.Product, true, base.On
				if r.good() && !slices.Contains(out, r) {
					out = append(out, r)
				}
			}
			var safe []rule
			for _, x := range d.Versions {
				from, below, to := bound(x.Version), bound(x.Below), bound(x.To)
				switch {
				case x.Status == "unaffected":
					if d.Default == "affected" {
						safe = append(safe, rule{From: from, Below: below, To: cmp.Or(to, map[bool]string{true: from}[below == ""])})
					}
				case x.Status != "affected":
				case below == "" && to == "":
					if r, ok := worded(x.Version); ok {
						add(r)
					}
				default:
					r := rule{Below: below, To: to}
					if w, ok := worded(from); ok && w.Is != "" && Compare(w.Is, cmp.Or(below, to)) < 0 {
						r.From = w.Is // Chrome writes the fixed version here, too
					}
					add(r)
				}
			}
			if d.Default == "affected" && len(safe) > 0 {
				for _, r := range gaps(safe) {
					add(r)
				}
			}
		}
	}
	return out
}

// gaps returns the ranges between those that are safe.
func gaps(safe []rule) (out []rule) {
	slices.SortFunc(safe, func(a, b rule) int { return Compare(a.From, b.From) })
	var after, from string // where the last one ended
	first := true
	for _, s := range safe {
		if s.From != "" {
			r := rule{After: after, From: from, Below: s.From}
			if first || Compare(cmp.Or(after, from), s.From) < 0 {
				out = append(out, r)
			}
		}
		first = false
		after, from = "", ""
		if s.To == "*" || s.Below == "*" {
			return out
		}
		if s.Below != "" {
			from = s.Below
		} else {
			after = s.To
		}
	}
	return out
}
