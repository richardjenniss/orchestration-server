package vulns

import (
	"archive/zip"
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// The makers of a Linux distribution bring fixes to the version that they
// have, so the version alone says nothing. OSV.dev collects what they say
// about their own packages. Each package of each entry becomes a line:
//
//	package|<tab>{...}

type advisory struct {
	ID   string   `json:"i"`
	CVEs []string `json:"c,omitempty"`
	Text string   `json:"t,omitempty"`
	Day  string   `json:"d,omitempty"`
	In   []fix    `json:"r"`
}

// fix is about one release of the distribution.
type fix struct {
	Release string `json:"r"`
	From    string `json:"f,omitempty"`
	Fixed   string `json:"x,omitempty"` // empty while there is none
}

// Distro is a Linux distribution whose makers are listed there.
type Distro struct {
	ID     string // in /etc/os-release
	Name   string
	OSV    string   // the name of its folder
	prefix []string // of the entries that count
	binary bool     // it lists packages as they are installed, and not their source
	order  func(a, b string) int
	// release turns the name of a release there, and the version of an
	// installed system, into the same text.
	release func(eco string) string
	version func(v string) string
}

func major(v string) string { v, _, _ = strings.Cut(v, "."); return v }
func minor(v string) string {
	if p := strings.SplitN(v, ".", 3); len(p) > 2 {
		return p[0] + "." + p[1]
	}
	return v
}
func same(v string) string { return v }

var redHatRE = regexp.MustCompile(`^Red Hat:enterprise_linux:(\d+)(?:\.\d+)?(?:::|$)`)

// Distros are those that can be checked.
var Distros = []*Distro{
	{ID: "debian", Name: "Debian", OSV: "Debian", prefix: []string{"DEBIAN-CVE-"}, order: compareDpkg, version: major,
		release: func(e string) string { v, _ := strings.CutPrefix(e, "Debian:"); return v }},
	{ID: "ubuntu", Name: "Ubuntu", OSV: "Ubuntu", prefix: []string{"USN-"}, order: compareDpkg, version: minor,
		release: func(e string) string { // Ubuntu:24.04:LTS. Those of Ubuntu Pro are left out
			v, ok := strings.CutPrefix(e, "Ubuntu:")
			if v = strings.TrimSuffix(v, ":LTS"); !ok || strings.Contains(v, ":") {
				return ""
			}
			return v
		}},
	{ID: "alpine", Name: "Alpine Linux", OSV: "Alpine", prefix: []string{""}, order: compareAPK, version: minor,
		release: func(e string) string { v, _ := strings.CutPrefix(e, "Alpine:v"); return v }},
	{ID: "rhel", Name: "Red Hat Enterprise Linux", OSV: "Red Hat", prefix: []string{"RHSA-"}, binary: true, order: compareRPM, version: major,
		release: func(e string) string {
			if m := redHatRE.FindStringSubmatch(e); m != nil {
				return m[1]
			}
			return ""
		}},
	{ID: "rocky", Name: "Rocky Linux", OSV: "Rocky Linux", prefix: []string{"RLSA-"}, binary: true, order: compareRPM, version: major,
		release: func(e string) string { v, _ := strings.CutPrefix(e, "Rocky Linux:"); return v }},
	{ID: "almalinux", Name: "AlmaLinux", OSV: "AlmaLinux", prefix: []string{"ALSA-"}, binary: true, order: compareRPM, version: major,
		release: func(e string) string { v, _ := strings.CutPrefix(e, "AlmaLinux:"); return v }},
	{ID: "opensuse-leap", Name: "openSUSE Leap", OSV: "openSUSE", prefix: []string{""}, order: compareRPM, version: same,
		release: func(e string) string { v, _ := strings.CutPrefix(e, "openSUSE:Leap "); return v }},
}

// FindDistro is nil for a distribution that nobody lists in a way that we can use.
func FindDistro(id string) *Distro {
	for _, d := range Distros {
		if d.ID == id {
			return d
		}
	}
	return nil
}

// File is where the lines of the distribution are kept.
func (d *Distro) File() string { return "linux-" + d.ID + ".gz" }

// URL is where OSV.dev gives out its entries.
func (d *Distro) URL() string {
	return "https://osv-vulnerabilities.storage.googleapis.com/" + strings.ReplaceAll(d.OSV, " ", "%20") + "/all.zip"
}

var cveRE = regexp.MustCompile(`^CVE-\d{4}-\d{4,}$`)

type osvEntry struct {
	ID        string   `json:"id"`
	Summary   string   `json:"summary"`
	Withdrawn string   `json:"withdrawn"`
	Published string   `json:"published"`
	Upstream  []string `json:"upstream"`
	Related   []string `json:"related"`
	Aliases   []string `json:"aliases"`
	Affected  []struct {
		Package struct {
			Name      string `json:"name"`
			Ecosystem string `json:"ecosystem"`
		} `json:"package"`
		Ranges []struct {
			Type   string `json:"type"`
			Events []struct {
				Introduced string `json:"introduced"`
				Fixed      string `json:"fixed"`
			} `json:"events"`
		} `json:"ranges"`
		Specific struct {
			Urgency string `json:"urgency"`
		} `json:"ecosystem_specific"`
	} `json:"affected"`
}

const maxOSVEntry = 32 << 20

// Convert writes the lines of a file of OSV.dev. Only the entries that count are read,
// so a part of a large file is enough when z reads from the internet.
func (d *Distro) Convert(z *zip.Reader, w io.Writer, progress func(float64)) (n int, err error) {
	l := slices.DeleteFunc(slices.Clone(z.File), func(f *zip.File) bool {
		return !strings.HasSuffix(f.Name, ".json") || !slices.ContainsFunc(d.prefix, func(p string) bool { return strings.HasPrefix(f.Name, p) })
	})
	for i, f := range l {
		if progress != nil && i%500 == 0 {
			progress(float64(i) / float64(len(l)))
		}
		if f.UncompressedSize64 > maxOSVEntry {
			continue
		}
		r, err := f.Open()
		if err != nil {
			return n, err
		}
		var x osvEntry
		err = json.NewDecoder(io.LimitReader(r, maxOSVEntry)).Decode(&x)
		r.Close()
		if err != nil {
			return n, fmt.Errorf("the list for %s is damaged or not complete: %w", d.Name, err)
		}
		lines, err := d.write(&x, w)
		if err != nil {
			return n, err
		}
		n += lines
	}
	if n == 0 {
		return 0, errors.New("this is not the list for " + d.Name)
	}
	return n, nil
}

func (d *Distro) write(x *osvEntry, w io.Writer) (n int, err error) {
	if x.Withdrawn != "" {
		return 0, nil
	}
	a := advisory{ID: x.ID, Text: clip(strings.Join(strings.Fields(x.Summary), " "), 160), Day: x.Published[:min(10, len(x.Published))]}
	for _, id := range slices.Concat(x.Upstream, x.Aliases, x.Related) {
		if cveRE.MatchString(id) && !slices.Contains(a.CVEs, id) {
			a.CVEs = append(a.CVEs, id)
		}
	}
	slices.Sort(a.CVEs)
	in := map[string][]fix{}
	for _, p := range x.Affected {
		rel := d.release(p.Package.Ecosystem)
		if rel == "" || rel == p.Package.Ecosystem || p.Package.Name == "" || strings.ContainsAny(p.Package.Name, "|\t\n") || p.Specific.Urgency == "unimportant" {
			continue
		}
		for _, r := range p.Ranges {
			if r.Type != "ECOSYSTEM" {
				continue
			}
			f := fix{Release: rel}
			for _, e := range r.Events {
				if e.Introduced != "" && e.Introduced != "0" {
					f.From = e.Introduced
				}
				f.Fixed = cmp.Or(e.Fixed, f.Fixed)
			}
			if !slices.Contains(in[p.Package.Name], f) {
				in[p.Package.Name] = append(in[p.Package.Name], f)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(in)) {
		a.In = in[name]
		b, err := json.Marshal(&a)
		if err != nil {
			return n, err
		}
		if _, err := fmt.Fprintf(w, "%s|\t%s\n", name, b); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// lines reads a file of lines. f gets the part before the tab and the rest, both only for the moment.
func lines(r io.Reader, f func(head, body []byte) error) error {
	b := bufio.NewReaderSize(r, 1<<20)
	var long []byte
	for {
		l, err := b.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			long = append(long, l...)
			continue
		}
		if len(long) > 0 {
			l = append(long, l...)
			long = nil
		}
		if err != nil {
			if err == io.EOF && len(l) == 0 {
				return nil
			}
			return cmp.Or(err, io.ErrUnexpectedEOF)
		}
		for i, c := range l {
			if c == '\t' {
				if err := f(l[:i], l[i+1:]); err != nil {
					return err
				}
				break
			}
		}
	}
}
