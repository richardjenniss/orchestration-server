package vulns

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Machine is what is known about a machine: the systems that are installed
// on it, or that it is a network device.
type Machine struct {
	Systems []proto.Windows `json:"systems,omitempty"`
	Device  *Device         `json:"device,omitempty"`
}

// Kinds of a Finding.
const (
	KindSystem  = "system"
	KindProgram = "program"
	KindPackage = "package"
)

// Finding is a program with known flaws, or the operating system itself.
type Finding struct {
	Kind    string `json:"kind"`
	System  string `json:"system,omitempty"` // which one, when the machine has several
	Name    string `json:"name"`
	Version string `json:"version"`
	// Fixed is the version that has the fixes for all of Vulns, as far as there are some.
	Fixed string `json:"fixed,omitempty"`
	// Sure is false when the program was only found in the lists by its name, or
	// when something else about it is not certain.
	Sure   bool   `json:"sure"`
	Counts Counts `json:"counts"`
	Vulns  []Vuln `json:"vulns"` // the worst, up to KeepVulns
}

// KeepVulns is how many flaws of a program are kept one by one. An old
// system can have thousands, and the same update fixes them all.
const KeepVulns = 200

// Counts says how many flaws there are of each kind.
type Counts struct {
	Critical  int `json:"critical"`
	High      int `json:"high"`
	Medium    int `json:"medium"`
	Low       int `json:"low"`
	Unrated   int `json:"unrated"`
	Exploited int `json:"exploited"`
	Code      int `json:"code"`
	Unfixed   int `json:"unfixed"` // without a fix that is known
}

// Total is the number of flaws.
func (c *Counts) Total() int { return c.Critical + c.High + c.Medium + c.Low + c.Unrated }

// Add counts those of x too.
func (c *Counts) Add(x Counts) {
	c.Critical += x.Critical
	c.High += x.High
	c.Medium += x.Medium
	c.Low += x.Low
	c.Unrated += x.Unrated
	c.Exploited += x.Exploited
	c.Code += x.Code
	c.Unfixed += x.Unfixed
}

func (c *Counts) count(v *Vuln) {
	switch v.Level() {
	case Critical:
		c.Critical++
	case High:
		c.High++
	case Medium:
		c.Medium++
	case Low:
		c.Low++
	default:
		c.Unrated++
	}
	if v.Exploited {
		c.Exploited++
	}
	if v.Code {
		c.Code++
	}
	if v.Fixed == "" {
		c.Unfixed++
	}
}

// Vuln is one flaw.
type Vuln struct {
	ID    string  `json:"id"`           // CVE-2026-1234
	By    string  `json:"by,omitempty"` // the notice of the distribution
	Text  string  `json:"text,omitempty"`
	Score float64 `json:"score,omitempty"` // CVSS, 0 if nobody rated it yet
	Day   string  `json:"day,omitempty"`   // when it was published
	// Fixed is the first version without it. It is empty when a distribution has no fix yet,
	// and when the maker of a program only listed the versions with the flaw.
	Fixed string `json:"fixed,omitempty"`
	// Maybe means that only some models or settings have it.
	Maybe     bool `json:"maybe,omitempty"`
	Exploited bool `json:"exploited,omitempty"`
	Ransom    bool `json:"ransom,omitempty"`
	Code      bool `json:"code,omitempty"`
}

// Levels of a flaw, from its score.
const (
	Critical = "critical"
	High     = "high"
	Medium   = "medium"
	Low      = "low"
	Unrated  = "unrated"
)

// Level is the usual word for the score.
func (v *Vuln) Level() string {
	switch {
	case v.Score >= 9:
		return Critical
	case v.Score >= 7:
		return High
	case v.Score >= 4:
		return Medium
	case v.Score > 0:
		return Low
	}
	return Unrated
}

// End is the end of support for a system, a program or a device.
type End struct {
	What   string `json:"what"`
	Kind   string `json:"kind"`
	Date   string `json:"date,omitempty"` // the last day, empty when only the fact is known
	Ended  bool   `json:"ended"`
	Paid   string `json:"paid,omitempty"`   // the last day of updates that cost extra
	Latest string `json:"latest,omitempty"` // the newest version of the same release
	Source string `json:"source"`
}

// Result is what was found out about a Machine.
type Result struct {
	Findings []Finding `json:"findings"`
	Ends     []End     `json:"ends"`
	Notes    []string  `json:"notes"`
	// Programs is how many there are, and Unknown lists those that are in none of the lists.
	Programs int      `json:"programs"`
	Unknown  []string `json:"unknown"`
}

// job is a program to look for in NVD.
type job struct {
	m       int // the machine
	kind    string
	system  string
	title   string
	version string
	in      []string // vendor:product
	maker   string   // for a guess
	known   *known
	sure    bool
	on      string // w, l or empty
	windows bool   // the build of Windows
	chrome  string // the first number of a browser that is built from Chrome
	seen    bool   // in the lists
	vulns   map[string]Vuln
}

// pkg is a package of a distribution.
type pkg struct {
	m       int
	system  string
	release string
	name    string // as the distribution lists it
	source  string // what it was built from
	version string
	shown   string // the version as installed
	dist    *Distro
	vulns   map[string]*Vuln
}

var kernelRE = regexp.MustCompile(`^linux-(image|modules)-[\w.]*\d`)

// Check looks for the flaws of all machines. now decides what is out of date.
func (d *DB) Check(machines []Machine, now time.Time) ([]*Result, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	info := d.info()
	kev, lifetimes := map[string]Exploited{}, map[string][]Cycle{}
	if err := errors.Join(d.readJSON(FileKEV, &kev), d.readJSON(FileLifetimes, &lifetimes)); err != nil {
		return nil, err
	}
	out := make([]*Result, len(machines))
	var jobs []*job
	packages := map[*Distro]map[string][]*pkg{}
	for i, m := range machines {
		r := &Result{Findings: []Finding{}, Ends: []End{}, Notes: []string{}, Unknown: []string{}}
		out[i] = r
		c := &collector{r: r, m: i, life: lifetimes, now: now}
		for _, w := range m.Systems {
			if c.system = ""; len(m.Systems) > 1 {
				c.system = SystemName(&w)
			}
			if !w.Linux {
				c.windows(&w)
				continue
			}
			c.linux(&w)
			dist := FindDistro(w.Distro)
			switch {
			case w.Distro == "":
				r.Notes = append(r.Notes, fmt.Sprintf("The packages of %s can't be checked yet, because they were read by an older version of our software. Restart the client or update the agent.", SystemName(&w)))
			case dist == nil:
				r.Notes = append(r.Notes, fmt.Sprintf("There is no public list for the packages of %s that this server can use, so only programs from other makers were checked.", SystemName(&w)))
			case info[dist.File()].Count == 0:
				r.Notes = append(r.Notes, fmt.Sprintf("The list for %s is not loaded yet, so its packages were not checked.", dist.Name))
			default:
				if packages[dist] == nil {
					packages[dist] = map[string][]*pkg{}
				}
				c.packages(dist, &w, packages[dist])
			}
		}
		if m.Device != nil {
			c.device(m.Device)
		}
		jobs = append(jobs, c.jobs...)
	}
	need := map[string][]*Vuln{} // what NVD has to say about them
	for dist, by := range packages {
		if err := d.checkPackages(dist, by); err != nil {
			return nil, err
		}
		for _, l := range by {
			for _, p := range l {
				for id, v := range p.vulns {
					need[id] = append(need[id], v)
				}
			}
		}
	}
	if err := d.checkNVD(info, jobs, need); err != nil {
		return nil, err
	}
	same := map[int]map[string]*Finding{}
	for _, by := range packages {
		for _, name := range slices.Sorted(maps.Keys(by)) {
			for _, p := range by[name] {
				if len(p.vulns) == 0 {
					continue
				}
				// Packages that were built together have the same flaws.
				k := p.system + "|" + p.source
				if same[p.m] == nil {
					same[p.m] = map[string]*Finding{}
				}
				f := same[p.m][k]
				if f == nil {
					f = &Finding{Kind: KindPackage, System: p.system, Name: p.source, Version: p.shown, Sure: true}
					same[p.m][k] = f
				}
				for id, v := range p.vulns {
					if slices.ContainsFunc(f.Vulns, func(o Vuln) bool { return o.ID == id }) {
						continue
					}
					v.Fixed = strings.TrimPrefix(v.Fixed, "0:")
					f.Vulns = append(f.Vulns, *v)
					if v.Fixed != "" && (f.Fixed == "" || p.dist.order(v.Fixed, f.Fixed) > 0) {
						f.Fixed = v.Fixed
					}
				}
			}
		}
	}
	for m, l := range same {
		for _, f := range l {
			out[m].Findings = append(out[m].Findings, *f)
		}
	}
	for _, j := range jobs {
		r := out[j.m]
		if len(j.vulns) == 0 {
			if !j.seen && j.kind == KindProgram && !slices.Contains(r.Unknown, j.title) {
				r.Unknown = append(r.Unknown, j.title)
			}
			continue
		}
		f := Finding{Kind: j.kind, System: j.system, Name: j.title, Version: j.version, Sure: j.sure, Vulns: slices.Collect(maps.Values(j.vulns))}
		for _, v := range f.Vulns {
			// A test version is only named when there is nothing else.
			if v.Fixed != "" && (f.Fixed == "" || testRE.MatchString(f.Fixed) && !testRE.MatchString(v.Fixed) || testRE.MatchString(f.Fixed) == testRE.MatchString(v.Fixed) && Compare(v.Fixed, f.Fixed) > 0) {
				f.Fixed = v.Fixed
			}
		}
		r.Findings = append(r.Findings, f)
	}
	for _, r := range out {
		r.finish(kev)
	}
	return out, nil
}

var testRE = regexp.MustCompile(`\d(a|b|rc|alpha|beta|preview)[.\d]|-(alpha|beta|rc|pre)`)

// finish adds what CISA knows, and puts the worst first.
func (r *Result) finish(kev map[string]Exploited) {
	for i := range r.Findings {
		l := r.Findings[i].Vulns
		for n := range l {
			if x, ok := kev[l[n].ID]; ok {
				l[n].Exploited, l[n].Ransom = true, x.Ransom
			}
		}
		slices.SortFunc(l, compareVulns)
		f := &r.Findings[i]
		for n := range l {
			f.Counts.count(&l[n])
		}
		f.Vulns = slices.Clone(l[:min(len(l), KeepVulns)])
	}
	slices.SortFunc(r.Findings, func(a, b Finding) int {
		return cmp.Or(compareVulns(a.Vulns[0], b.Vulns[0]), cmp.Compare(len(b.Vulns), len(a.Vulns)), cmp.Compare(a.System, b.System), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Version, b.Version))
	})
	slices.SortFunc(r.Ends, func(a, b End) int {
		return cmp.Or(-compareBool(a.Ended, b.Ended), cmp.Compare(cmp.Or(a.Date, "9"), cmp.Or(b.Date, "9")), cmp.Compare(a.What, b.What))
	})
	r.Ends = slices.Compact(r.Ends)
	slices.Sort(r.Unknown)
}

func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

func compareVulns(a, b Vuln) int {
	return cmp.Or(-compareBool(a.Exploited, b.Exploited), -compareBool(a.Fixed != "", b.Fixed != ""), cmp.Compare(b.Score, a.Score), cmp.Compare(b.Day, a.Day), cmp.Compare(b.ID, a.ID))
}

// SystemName is how people call a system: Windows 11 Pro 24H2, Debian GNU/Linux 13.
func SystemName(w *proto.Windows) string {
	v := w.Release
	if w.Linux {
		v = cmp.Or(w.DistroVersion, w.Release)
	}
	return strings.TrimSpace(w.Product + " " + v)
}

// ---- what to look for ----

type collector struct {
	r      *Result
	m      int
	system string
	jobs   []*job
	life   map[string][]Cycle
	now    time.Time
}

// ends notes until when something gets updates, when that is known.
func (c *collector) ends(kind, what, product, cycle string) bool {
	l := c.life[product]
	if len(l) == 0 || cycle == "" {
		return false
	}
	x := findCycle(l, cycle)
	if x == nil {
		return false
	}
	e := End{What: what, Kind: kind, Date: x.End, Ended: x.Ended, Paid: x.Extended, Latest: x.Latest, Source: "endoflife.date"}
	if t, err := time.Parse("2006-01-02", x.End); err == nil {
		e.Ended = c.now.After(t.AddDate(0, 0, 1))
	}
	if !e.Ended && e.Date == "" {
		return true // no date yet, so it is supported
	}
	c.r.Ends = append(c.r.Ends, e)
	return true
}

// windowsNames are the names of a Windows in NVD, and its name at endoflife.date.
func windowsNames(w *proto.Windows) (in []string, product, cycle string) {
	p, rel := strings.ToLower(w.Product), strings.ToLower(w.Release)
	if strings.Contains(p, "server") {
		y := yearRE.FindString(p)
		if y == "" {
			return nil, "", ""
		}
		k := "windows_server_" + y
		if y == "2012" && strings.Contains(p, "r2") || y == "2008" && strings.Contains(p, "r2") {
			return []string{"microsoft:" + k + "_r2"}, "windows-server", y + "-r2"
		}
		return []string{"microsoft:" + k}, "windows-server", y
	}
	n := regexp.MustCompile(`windows (\d+(?:\.\d)?)`).FindStringSubmatch(p)
	if n == nil {
		return nil, "", ""
	}
	if n[1] != "10" && n[1] != "11" {
		return []string{"microsoft:windows_" + n[1]}, "windows", n[1]
	}
	k, edition := "microsoft:windows_"+n[1]+"_", strings.ToLower(w.Edition+" "+p)
	in = []string{k + rel, k + "version_" + rel}
	cycle = n[1] + "-" + rel
	switch {
	case strings.Contains(edition, "iotenterprises"), strings.Contains(edition, "iot enterprise ltsc"):
		cycle += "-iot-lts"
	case strings.Contains(edition, "enterprises"), strings.Contains(edition, "ltsc"), strings.Contains(edition, "ltsb"):
		cycle += "-e-lts"
	case rel == "22h2" && n[1] == "10": // the last one is the same for all
	case strings.Contains(edition, "enterprise"), strings.Contains(edition, "education"):
		cycle += "-e"
	default:
		cycle += "-w"
	}
	return in, "windows", cycle
}

func (c *collector) windows(w *proto.Windows) {
	in, product, cycle := windowsNames(w)
	name := SystemName(w)
	if product == "" || !c.ends(KindSystem, name, product, cycle) {
		c.r.Notes = append(c.r.Notes, "Nobody lists until when "+name+" gets updates.")
	}
	if len(strings.Split(w.Build, ".")) == 4 && len(in) > 0 {
		c.jobs = append(c.jobs, &job{m: c.m, kind: KindSystem, system: c.system, title: name, version: w.Build, in: in, sure: true, windows: true, on: "w"})
	} else {
		c.r.Notes = append(c.r.Notes, "The exact build of "+name+" is not known, so Windows itself was not checked.")
	}
	done := map[string]bool{}
	for _, p := range w.Software {
		if patchRE.MatchString(p.Name) {
			continue
		}
		c.r.Programs++
		j := &job{m: c.m, kind: KindProgram, system: c.system, title: p.Name, version: p.Version, on: "w"}
		if x := find(windowsPrograms, p.Name); x != nil {
			j.known, j.in, j.sure, j.title = x, x.in, !x.guess, cmp.Or(x.title, plainTitle(p.Name))
			if j.version = x.installed(p.Name, p.Version); j.version == "" {
				continue // it is a part of another entry
			}
			if x.life != "" {
				what := j.title
				if !yearRE.MatchString(what) {
					what += " " + j.version
				}
				c.ends(KindProgram, what, x.life, x.cycle(j.version, p.Name))
			}
			if len(x.in) == 0 {
				continue
			}
			if chromium.MatchString(strings.ToLower(p.Name)) {
				j.chrome = major(p.Version)
			}
		} else {
			j.in, j.maker = guesses(p.Name, p.Publisher)
		}
		k := j.title + "|" + j.version
		if len(j.in) == 0 || !strings.ContainsAny(j.version, "0123456789") || done[k] {
			continue
		}
		done[k] = true
		c.jobs = append(c.jobs, j)
	}
}

// Updates of Windows and language packs are in the list of programs, too.
var patchRE = regexp.MustCompile(`(?i)\(KB\d+\)|^(security |cumulative )?update for |language pack|^KB\d+$`)

var lifeOfLinux = map[string]string{"debian": "debian", "ubuntu": "ubuntu", "alpine": "alpine-linux", "rhel": "rhel", "rocky": "rocky-linux", "almalinux": "almalinux",
	"opensuse-leap": "opensuse", "fedora": "fedora", "centos": "centos", "linuxmint": "linuxmint", "ol": "oracle-linux", "amzn": "amazon-linux", "sles": "sles", "devuan": "devuan", "raspbian": "debian", "mageia": "mageia", "pop": "pop-os"}

func (c *collector) linux(w *proto.Windows) {
	if p := lifeOfLinux[w.Distro]; p != "" {
		c.ends(KindSystem, SystemName(w), p, w.DistroVersion)
	}
	for _, p := range w.Software {
		c.r.Programs++
		x := find(linuxPrograms, p.Name)
		if x == nil {
			continue
		}
		_, v := cutEpoch(p.Version)
		v = trailRE.ReplaceAllString(v, "")
		if x.life != "" {
			c.ends(KindProgram, x.title+" "+v, x.life, x.cycle(v, ""))
		}
		if len(x.in) == 0 {
			continue
		}
		j := &job{m: c.m, kind: KindProgram, system: c.system, title: x.title, version: v, in: x.in, known: x, sure: true, on: "l"}
		if x.title == "Microsoft Edge" || x.title == "Brave" {
			j.chrome = major(v)
		}
		c.jobs = append(c.jobs, j)
	}
}

// packages adds the packages of a Linux. Several that were built from the same source count as one.
func (c *collector) packages(d *Distro, w *proto.Windows, by map[string][]*pkg) {
	own := map[string]*pkg{}
	dpkg := d.ID == "debian" || d.ID == "ubuntu"
	for _, p := range w.Software {
		name, version := p.Name, cmp.Or(p.SourceVersion, p.Version)
		kernel := false
		if !d.binary {
			name = cmp.Or(p.Source, p.Name)
		}
		if dpkg && (name == "linux" || strings.HasPrefix(name, "linux-")) && (kernelRE.MatchString(p.Name) || strings.HasPrefix(name, "linux-signed") || name == "linux") {
			// Old kernels stay installed, and only the newest starts. Headers are not a kernel.
			if !kernelRE.MatchString(p.Name) {
				continue
			}
			kernel = true
			if name = strings.Replace(name, "-signed", "", 1); d.ID == "debian" {
				name, version = "linux", p.Version
			}
			p.Source = name
		} else if d.binary && strings.HasPrefix(name, "kernel") {
			kernel = true
		}
		k := name
		if !kernel && d.binary {
			k += "|" + version
		}
		x := &pkg{dist: d, vulns: map[string]*Vuln{}, m: c.m, system: c.system, release: d.version(w.DistroVersion), name: name, source: cmp.Or(p.Source, name), version: version, shown: p.Version}
		if old := own[k]; old != nil && d.order(old.version, version) >= 0 == kernel {
			continue // the newest kernel, and of everything else the oldest
		}
		own[k] = x
	}
	for _, x := range own {
		by[x.name] = append(by[x.name], x)
	}
}

// ---- the lists ----

var moduleRE = regexp.MustCompile(`[.+]module[+_]`)

func (f *fix) hit(d *Distro, v string) bool {
	if f.From != "" && d.order(v, f.From) < 0 {
		return false
	}
	// Red Hat has several versions of some packages side by side. A fix counts for its own.
	if d.binary {
		mod := moduleRE.MatchString(f.Fixed)
		_, a := cutEpoch(f.Fixed)
		_, b := cutEpoch(v)
		if mod != moduleRE.MatchString(v) || mod && minor(a+".0") != minor(b+".0") {
			return false
		}
	}
	return f.Fixed == "" || d.order(v, f.Fixed) < 0
}

func (d *DB) checkPackages(dist *Distro, by map[string][]*pkg) error {
	return d.read(dist.File(), func(r io.Reader) error {
		return lines(r, func(head, body []byte) error {
			l := by[string(bytes.TrimSuffix(head, []byte("|")))]
			if len(l) == 0 {
				return nil
			}
			var a advisory
			if err := json.Unmarshal(body, &a); err != nil {
				return err
			}
			for _, p := range l {
				for _, f := range a.In {
					if f.Release != p.release || !f.hit(dist, p.version) {
						continue
					}
					ids := a.CVEs
					if len(ids) == 0 {
						ids = []string{a.ID}
					}
					for _, id := range ids {
						v := &Vuln{ID: id, Text: a.Text, Day: a.Day, Fixed: f.Fixed}
						if !strings.HasSuffix(a.ID, id) {
							v.By = a.ID
						}
						// A later notice can bring a better fix for the same flaw.
						if old, ok := p.vulns[id]; !ok || v.Fixed != "" && (old.Fixed == "" || dist.order(v.Fixed, old.Fixed) < 0) {
							p.vulns[id] = v
						}
					}
				}
			}
			return nil
		})
	})
}

func (d *DB) checkNVD(info map[string]Info, jobs []*job, need map[string][]*Vuln) error {
	by := map[string][]*job{}
	for _, j := range jobs {
		j.vulns = map[string]Vuln{}
		for _, p := range j.in {
			_, product, ok := strings.Cut(p, ":")
			if !ok {
				product = p
			}
			if !slices.Contains(by[product], j) {
				by[product] = append(by[product], j)
			}
		}
		if j.chrome != "" {
			by["chrome"] = append(by["chrome"], j)
		}
	}
	newer := map[string]bool{}
	read := func(changes bool) func(io.Reader) error {
		return func(r io.Reader) error {
			return lines(r, func(head, body []byte) error {
				id, rest, _ := bytes.Cut(head, []byte("|"))
				if changes {
					newer[string(id)] = true
				} else if newer[string(id)] {
					return nil
				}
				ask := need[string(id)]
				var l []*job
				for len(rest) > 0 {
					var p []byte
					p, rest, _ = bytes.Cut(rest, []byte("|"))
					for _, j := range by[string(p)] {
						if !slices.Contains(l, j) {
							l = append(l, j)
						}
					}
				}
				if len(ask)+len(l) == 0 {
					return nil
				}
				var e entry
				if err := json.Unmarshal(body, &e); err != nil {
					return err
				}
				for _, v := range ask {
					v.Text, v.Score, v.Code, v.Day = cmp.Or(e.Text, v.Text), e.Score, e.Code, cmp.Or(e.Day, v.Day)
				}
				for _, j := range l {
					if fixed, maybe, ok := j.match(&e); ok {
						j.vulns[string(id)] = Vuln{ID: string(id), Text: e.Text, Score: e.Score, Day: e.Day, Code: e.Code, Fixed: fixed, Maybe: maybe}
					}
				}
				return nil
			})
		}
	}
	if err := d.read(FileChanges, read(true)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, n := range years(info) {
		if err := d.read(n, read(false)); err != nil {
			return err
		}
	}
	return nil
}

// match reports whether an entry of NVD is about the program in its version,
// and the version with the fix.
func (j *job) match(e *entry) (fixed string, maybe, ok bool) {
	if j.windows {
		fixed, ok = j.matchWindows(e)
		return fixed, false, ok
	}
	for i := range e.Rules {
		r := &e.Rules[i]
		chrome := j.chrome != "" && r.Product == "chrome" && r.Vendor == "google"
		if !chrome && !j.about(r) {
			continue
		}
		j.seen = true
		if r.On != "" && !strings.Contains(r.On, cmp.Or(j.on, "h")) {
			continue
		}
		if chrome {
			if r.Below != "" && Compare(j.chrome, major(r.Below)) < 0 {
				return major(r.Below), false, true
			}
			continue
		}
		if k := j.known; k != nil {
			if k.skip != nil && k.skip.MatchString(r.Below) {
				continue
			}
			if k.edition != "" && !r.Maker && r.Edition != k.edition && !strings.HasSuffix(r.Product, k.edition) {
				continue
			}
			if k.edition == "" && (r.Edition == "esr" || r.Edition == "lts" && r.Is == "") && slices.ContainsFunc(k.in, func(p string) bool { return p == "mozilla:firefox" || p == "mozilla:thunderbird" }) {
				continue
			}
			if k.upTo {
				x := *r
				if x.Is == "" {
					continue
				}
				v := javaVersion(x.Is)
				if regexp.MustCompile(`^\d+`).FindString(v) == regexp.MustCompile(`^\d+`).FindString(j.version) && Compare(j.version, v) <= 0 {
					return "", false, true
				}
				continue
			}
		}
		if r.hit(j.version) {
			return strings.Trim(r.Below, "*"), r.On == "h", true
		}
	}
	return "", false, false
}

// about reports whether the rule is about the program.
func (j *job) about(r *rule) bool {
	for _, p := range j.in {
		v, product, ok := strings.Cut(p, ":")
		if !ok {
			if p == r.Product && fits(r.Vendor, r.Product, j.maker) {
				return true
			}
		} else if product == r.Product && (v == r.Vendor || strings.HasPrefix(r.Vendor, v+"_")) {
			return true
		}
	}
	return false
}

// matchWindows compares builds such as 10.0.26100.4061. Only the last number
// grows with the updates. When there are two fixes for a build, one is for
// servers that don't restart for updates, and the lower one is enough.
func (j *job) matchWindows(e *entry) (fixed string, ok bool) {
	base := j.version[:strings.LastIndexByte(j.version, '.')+1]
	for i := range e.Rules {
		r := &e.Rules[i]
		if !j.about(r) || !strings.HasPrefix(r.Below, base) {
			continue
		}
		if Compare(j.version, r.Below) >= 0 {
			return "", false
		}
		if fixed == "" || Compare(r.Below, fixed) < 0 {
			fixed = r.Below
		}
	}
	return fixed, fixed != ""
}
