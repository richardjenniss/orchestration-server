package server

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/vulns"
)

// The public lists of known vulnerabilities and ends of support. This server
// loads them from their makers, or somebody brings them on a USB drive. The
// machines are compared with them here, so nothing about them leaves the server.

type vulnData struct {
	db   vulns.DB
	mu   sync.Mutex // one update at a time
	runs sync.Mutex // one comparison at a time

	stMu   sync.Mutex
	tried  time.Time
	worked time.Time
	err    string
	busy   string // what is being done

	cur assessments
}

// Addresses of the lists. Tests use others.
var vulnURLs = struct {
	NVD, KEV, KEVMirror, Lifetimes string
	Distro                         func(*vulns.Distro) string
}{
	"https://nvd.nist.gov/feeds/json/cve/2.0/",
	"https://www.cisa.gov/sites/default/files/feeds/known_exploited_vulnerabilities.json",
	"https://raw.githubusercontent.com/cisagov/kev-data/develop/known_exploited_vulnerabilities.json",
	"https://endoflife.date/api/v1/products/full",
	(*vulns.Distro).URL,
}

const (
	firstYear   = 2002 // the file of NVD for this year has the older ones too
	vulnNeeds   = 300 << 20
	vulnMaxFile = 4 << 30
	// NVD's list of changes goes back 8 days. After a longer pause the files of all years are needed.
	changesReach = 7 * 24 * time.Hour
	// The changes are merged into the years after this time, so that they don't grow for ever.
	yearsKeep = 60 * 24 * time.Hour
)

var errNoVulnData = errors.New("this server has no vulnerability data yet. Load it on the page Vulnerabilities, from the internet or from a file")

// VulnSettings are what the administrator chose for the check.
type VulnSettings struct {
	Manual bool `json:"manual,omitempty"` // the lists are not loaded every day
	Ticket bool `json:"ticket,omitempty"` // a ticket in GLPI for each machine with an urgent flaw
	// The access to Cisco's list of ends of support, which each customer gets from Cisco.
	CiscoID     string       `json:"ciscoId,omitempty"`
	CiscoSecret string       `json:"ciscoSecret,omitempty"`
	Lives       []vulns.Life `json:"lives,omitempty"` // ends of support that were entered here
}

func (s *State) vulns() VulnSettings {
	if s.Vulns == nil {
		return VulnSettings{}
	}
	return *s.Vulns
}

func (s *Server) initVulns() {
	dir := filepath.Join(s.cfg.DataDir, "vulns")
	s.vuln.db.Dir = filepath.Join(dir, "data")
	s.vuln.cur.dir = filepath.Join(dir, "results")
}

func (d *vulnData) say(what string) {
	d.stMu.Lock()
	d.busy = what
	d.stMu.Unlock()
}

// haveVulns tells whether enough is there to compare something.
func (s *Server) haveVulns() bool {
	for n := range s.vuln.db.Info() {
		if strings.HasPrefix(n, "nvd-") && n != vulns.FileChanges {
			return true
		}
	}
	return false
}

// vulnDate is how new the lists are: the older one of the two that change every day.
func (s *Server) vulnDate() time.Time {
	var at time.Time
	info := s.vuln.db.Info()
	for n, i := range info {
		if strings.HasPrefix(n, "nvd-") && i.Checked.After(at) {
			at = i.Checked
		}
	}
	return at
}

// updateVulns loads what is new. need are the Linux distributions that are in use.
func (s *Server) updateVulns(ctx context.Context, need []*vulns.Distro) error {
	d := &s.vuln
	d.mu.Lock()
	defer d.mu.Unlock()
	ctx, t := s.events.begin(ctx, 0, "Load the lists of known vulnerabilities")
	d.stMu.Lock()
	d.tried, d.busy = time.Now(), "Starting"
	d.stMu.Unlock()
	err := s.loadVulns(ctx, t, need)
	d.stMu.Lock()
	d.busy, d.err = "", errText(err)
	if err == nil {
		d.worked = time.Now()
	}
	d.stMu.Unlock()
	t.end(err)
	return err
}

func (s *Server) loadVulns(ctx context.Context, t *work, need []*vulns.Distro) error {
	db := &s.vuln.db
	if err := os.MkdirAll(db.Dir, 0o700); err != nil {
		return err
	}
	if _, free := diskSpace(db.Dir); free < vulnNeeds && !s.haveVulns() {
		return fmt.Errorf("the save area has only %s free, and the lists need %s. Use a larger USB drive for this server", sizeText(free), sizeText(vulnNeeds))
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Hour)
	defer cancel()
	var errs []error
	step := func(percent float64, text string) {
		s.vuln.say(text)
		t.progress(percent, text)
	}
	if err := s.loadNVD(ctx, step); err != nil {
		errs = append(errs, err)
	}
	step(80, "The list of flaws that are exploited")
	if err := s.loadOne(ctx, vulns.FileKEV, vulnURLs.KEV, db.PutKEV); err != nil {
		if s.loadOne(ctx, vulns.FileKEV, vulnURLs.KEVMirror, db.PutKEV) != nil {
			errs = append(errs, err)
		}
	}
	step(82, "The list with the ends of support")
	if err := s.loadOne(ctx, vulns.FileLifetimes, vulnURLs.Lifetimes, db.PutLifetimes); err != nil {
		errs = append(errs, err)
	}
	for i, x := range need {
		from := 84 + 16*float64(i)/float64(len(need))
		say := func(p float64) { step(from+16/float64(len(need))*p, "The list for "+x.Name) }
		say(0)
		if err := s.loadDistro(ctx, x, say); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Server) loadDistro(ctx context.Context, x *vulns.Distro, say func(float64)) error {
	db, now := &s.vuln.db, time.Now()
	r, err := vulns.OpenRemote(ctx, downloadClient, vulnURLs.Distro(x))
	if err != nil {
		return fmt.Errorf("the list for %s could not be loaded: %w", x.Name, netError(err))
	}
	if i := db.Info()[x.File()]; i.Tag != "" && i.Tag == r.Tag {
		return db.Touch(x.File(), now)
	}
	return db.PutDistro(x, r, r.Size, now, r.Tag, say)
}

// fetchList gets a file. tag is the one of our copy; nothing comes back when that is still the newest.
func fetchList(ctx context.Context, url, tag string) (io.ReadCloser, string, error) {
	q, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", err
	}
	if tag != "" {
		q.Header.Set("If-None-Match", tag)
	}
	r, err := downloadClient.Do(q)
	if err != nil {
		return nil, "", fmt.Errorf("%s can't be reached: %w", q.URL.Host, netError(err))
	}
	switch r.StatusCode {
	case http.StatusOK:
		return r.Body, r.Header.Get("ETag"), nil
	case http.StatusNotModified:
		r.Body.Close()
		return nil, tag, nil
	}
	r.Body.Close()
	return nil, "", fmt.Errorf("%s answered %q for %s", q.URL.Host, r.Status, path.Base(q.URL.Path))
}

// netError leaves out the address, which is in the sentence already.
func netError(err error) error {
	for {
		u := errors.Unwrap(err)
		if u == nil || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		err = u
	}
}

func (s *Server) loadOne(ctx context.Context, name, url string, put func(io.Reader, time.Time, string) error) error {
	now := time.Now()
	r, tag, err := fetchList(ctx, url, s.vuln.db.Info()[name].Tag)
	if err != nil {
		return err
	}
	if r == nil {
		return s.vuln.db.Touch(name, now)
	}
	defer r.Close()
	if err := put(io.LimitReader(r, 1<<30), now, tag); err != nil {
		return fmt.Errorf("the list from %s can't be read: %w", hostOf(url), err)
	}
	return nil
}

func hostOf(url string) string {
	_, h, _ := strings.Cut(url, "://")
	h, _, _ = strings.Cut(h, "/")
	return h
}

var feedSumRE = regexp.MustCompile(`(?m)^sha256:([0-9A-Fa-f]{64})`)

// feedSum is the checksum that NVD publishes for a file, so that only what changed is loaded.
func feedSum(ctx context.Context, name string) (string, error) {
	r, _, err := fetchList(ctx, vulnURLs.NVD+name+".meta", "")
	if err != nil {
		return "", err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, 4096))
	if err != nil {
		return "", err
	}
	m := feedSumRE.FindSubmatch(b)
	if m == nil {
		return "", errors.New("the answer of nvd.nist.gov is not what was expected")
	}
	return strings.ToLower(string(m[1])), nil
}

func (s *Server) loadNVD(ctx context.Context, step func(float64, string)) error {
	db, now := &s.vuln.db, time.Now()
	info := db.Info()
	last := now.Year()
	full := now.Sub(info[vulns.FileChanges].Checked) > changesReach
	oldest := now
	for y := firstYear; y <= last; y++ {
		i, ok := info[vulns.FileYear(y)]
		if !ok {
			full = full || y < last // the one of a new year can come later
			continue
		}
		if i.Checked.Before(oldest) {
			oldest = i.Checked
		}
	}
	full = full || now.Sub(oldest) > yearsKeep
	if full {
		for y := firstYear; y <= last; y++ {
			step(78*float64(y-firstYear)/float64(last-firstYear+1), fmt.Sprintf("Known vulnerabilities of %d", y))
			if err := s.loadYear(ctx, y, info[vulns.FileYear(y)].Tag); err != nil {
				if y == last && now.Month() == time.January {
					continue // on the first days of a year its file is not there yet. The changes have what is new
				}
				return err
			}
		}
		if err := db.Remove(vulns.FileChanges); err != nil { // the years have all of it
			return err
		}
	}
	step(78, "The newest changes")
	r, _, err := fetchList(ctx, vulnURLs.NVD+"nvdcve-2.0-modified.json.gz", "")
	if err != nil {
		return err
	}
	defer r.Close()
	z, err := gzip.NewReader(r)
	if err == nil {
		_, err = db.Merge(z, now)
	}
	if err != nil {
		return fmt.Errorf("the newest changes from nvd.nist.gov can't be read: %w", err)
	}
	return nil
}

func (s *Server) loadYear(ctx context.Context, y int, have string) error {
	db := &s.vuln.db
	name := fmt.Sprintf("nvdcve-2.0-%d", y)
	now := time.Now()
	sum, err := feedSum(ctx, name)
	if err != nil {
		return err
	}
	if sum == have {
		return db.Touch(vulns.FileYear(y), now)
	}
	r, _, err := fetchList(ctx, vulnURLs.NVD+name+".json.gz", "")
	if err != nil {
		return err
	}
	defer r.Close()
	z, err := gzip.NewReader(r)
	if err == nil {
		err = db.PutYear(y, z, now, sum)
	}
	if err != nil {
		return fmt.Errorf("the vulnerabilities of %d can't be read: %w", y, err)
	}
	return nil
}

// keepVulns loads what is new every day once the check is in use, and compares
// the machines again with what was read of them last.
func (s *Server) keepVulns() {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		st := s.store.Get()
		s.vuln.stMu.Lock()
		due := time.Since(s.vuln.worked) > 20*time.Hour && time.Since(s.vuln.tried) > 3*time.Hour
		s.vuln.stMu.Unlock()
		if !due || st.vulns().Manual || s.cfg.Dev || time.Since(s.vulnDate()) < 20*time.Hour || len(s.vuln.cur.keys()) == 0 {
			continue
		}
		if s.updateVulns(s.ctx, s.distrosInUse()) == nil {
			s.compareAgain(s.ctx)
		}
	}
}

// ---- files that somebody brought ----

var errNoVulnFile = errors.New("none of the files there has vulnerability data")

// loadVulnFile takes one file. Nobody may change it meanwhile.
func (s *Server) loadVulnFile(name string, f *os.File) (string, error) {
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	s.vuln.say("Reading " + name)
	defer s.vuln.say("")
	return s.vuln.db.Load(name, f, fi.Size(), time.Now(), nil)
}

// loadVulnFolder takes everything that fits from a folder or a single file of a storage.
func (s *Server) loadVulnFolder(ctx context.Context, id, p string) (done []string, err error) {
	s.vuln.mu.Lock()
	defer s.vuln.mu.Unlock()
	if p != "" {
		if err := checkFilePath(p); err != nil {
			return nil, err
		}
	}
	if l := s.storage.Live(id); !l.Online {
		return nil, errors.New("the storage is not available: " + cmp.Or(l.Error, "it was not checked yet"))
	}
	root, err := os.OpenRoot(filepath.Join(s.cfg.StorageDir, id))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	names := []string{p}
	if fi, err := root.Stat(cmp.Or(p, ".")); err != nil {
		return nil, errNoFile
	} else if fi.IsDir() {
		names = nil
		l, err := s.listFolder(id, p)
		if err != nil {
			return nil, err
		}
		for _, e := range l {
			if n := strings.ToLower(e.Name); !e.Dir && (strings.HasSuffix(n, ".zip") || strings.HasSuffix(n, ".gz") || strings.HasSuffix(n, ".json")) {
				names = append(names, path.Join(p, e.Name))
			}
		}
		// The changes come after the years, which are older.
		slices.SortStableFunc(names, func(a, b string) int {
			late := func(n string) int { return strings.Count(path.Base(n), "modified") }
			return late(a) - late(b)
		})
	}
	var errs []error
	for _, n := range names {
		if ctx.Err() != nil {
			return done, ctx.Err()
		}
		f, err := root.Open(n)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		what, err := s.loadVulnFile(n, f)
		f.Close()
		switch {
		case errors.Is(err, vulns.ErrNotKnown) && len(names) > 1:
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", path.Base(n), err))
		default:
			done = append(done, what)
		}
	}
	if len(done) == 0 && len(errs) == 0 {
		return nil, errNoVulnFile
	}
	return done, errors.Join(errs...)
}

func (s *Server) uploadVulns(w http.ResponseWriter, r *http.Request) {
	fail := func(err error) { httpError(w, http.StatusBadRequest, err) }
	name := path.Base(r.PathValue("name"))
	s.vuln.mu.Lock()
	defer s.vuln.mu.Unlock()
	dir := s.vuln.db.Dir
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fail(err)
		return
	}
	if _, free := diskSpace(dir); r.ContentLength > 0 && free < uint64(r.ContentLength)+100<<20 {
		fail(fmt.Errorf("the save area has only %s free. Put the file on a storage and load it from there", sizeText(free)))
		return
	}
	f, err := os.CreateTemp(dir, ".upload-")
	if err != nil {
		fail(err)
		return
	}
	defer os.Remove(f.Name())
	defer f.Close()
	s.vuln.say("Receiving " + name)
	defer s.vuln.say("")
	if _, err = io.Copy(f, http.MaxBytesReader(w, r.Body, vulnMaxFile)); err != nil {
		fail(errors.New("the upload was not complete, or the save area is full"))
		return
	}
	what, err := s.loadVulnFile(name, f)
	s.events.add(r.Context(), 0, "Vulnerability data uploaded: "+cmp.Or(what, clip(name, 80)), err)
	if err != nil {
		fail(err)
		return
	}
	go s.compareAgain(s.ctx)
	writeJSON(w, map[string]string{"what": what})
}

func (s *Server) exportVulns(w http.ResponseWriter, r *http.Request) {
	if len(s.vuln.db.Info()) == 0 {
		httpError(w, http.StatusConflict, errNoVulnData)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="vulnerability-data-`+time.Now().Format("2006-01-02")+`.zip"`)
	if err := s.vuln.db.Export(w); err != nil {
		panic(http.ErrAbortHandler) // the browser sees that it is not complete
	}
}

// The script loads the originals on any Windows PC, for a network without a
// way to the internet.
var vulnScript = template.Must(template.New("").Parse(`# Loads the public lists of known vulnerabilities into the folder of this script.
# Copy the folder to a USB drive afterwards, or upload the files on the page Vulnerabilities.
# Run it again before each check: only the years that changed are loaded again.
#   powershell -ExecutionPolicy Bypass -File .\{{.Name}}
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
Set-Location -LiteralPath $PSScriptRoot

function Get-List($Url, $File) {
    Write-Host "Loading $File"
    Invoke-WebRequest -UseBasicParsing -Uri $Url -OutFile "$File.part"
    Move-Item -Force -LiteralPath "$File.part" -Destination $File
}

foreach ($year in {{.First}}..(Get-Date).Year) {
    $name = "nvdcve-2.0-$year"
    try {
        $meta = Invoke-WebRequest -UseBasicParsing -Uri "{{.NVD}}$name.meta"
        $text = if ($meta.Content -is [byte[]]) { [Text.Encoding]::ASCII.GetString($meta.Content) } else { $meta.Content }
        $known = if (Test-Path "$name.meta") { Get-Content -Raw "$name.meta" } else { '' }
        if ((Test-Path "$name.json.gz") -and $known.Trim() -eq $text.Trim()) { continue }
        Get-List "{{.NVD}}$name.json.gz" "$name.json.gz"
        Set-Content -Path "$name.meta" -Value $text
    } catch {
        # On the first days of a year its file is not there yet.
        if ($year -lt (Get-Date).Year) { throw }
    }
}
Get-List '{{.NVD}}nvdcve-2.0-modified.json.gz' 'nvdcve-2.0-modified.json.gz'
Get-List '{{.KEV}}' 'known_exploited_vulnerabilities.json'
Get-List '{{.Life}}' 'endoflife.json'
{{range .Linux}}Get-List '{{.URL}}' '{{.File}}'
{{end}}
Write-Host ''
Write-Host "Done. Copy this folder to a USB drive: $PSScriptRoot"
`))

func (s *Server) sendVulnScript(w http.ResponseWriter, r *http.Request) {
	type list struct{ URL, File string }
	var l []list
	for _, d := range s.distrosInUse() {
		l = append(l, list{vulnURLs.Distro(d), "osv-" + d.ID + ".zip"})
	}
	const name = "Get-VulnerabilityData.ps1"
	var b bytes.Buffer
	vulnScript.Execute(&b, map[string]any{"Name": name, "First": firstYear, "NVD": vulnURLs.NVD, "KEV": vulnURLs.KEV, "Life": vulnURLs.Lifetimes, "Linux": l})
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Write(bytes.ReplaceAll(b.Bytes(), []byte("\n"), []byte("\r\n")))
}

// ---- Cisco's ends of support ----

type ciscoLife struct {
	At   time.Time   `json:"at"`
	Life *vulns.Life `json:"life,omitempty"` // nil when Cisco has announced nothing
}

func (s *Server) ciscoFile() string { return filepath.Join(s.cfg.DataDir, "vulns", "cisco.json") }

// ciscoLives asks Cisco about models that it was not asked about for a month.
func (s *Server) ciscoLives(ctx context.Context, v VulnSettings, models []string) ([]vulns.Life, error) {
	known := map[string]ciscoLife{}
	if b, err := os.ReadFile(s.ciscoFile()); err == nil {
		json.Unmarshal(b, &known)
	}
	var ask []string
	for _, m := range models {
		if m != "" && time.Since(known[m].At) > 30*24*time.Hour && !slices.Contains(ask, m) {
			ask = append(ask, m)
		}
	}
	var err error
	if v.CiscoID != "" && v.CiscoSecret != "" && len(ask) > 0 {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		var l []vulns.Life
		c := vulns.Cisco{ID: v.CiscoID, Secret: v.CiscoSecret, Client: downloadClient}
		if l, err = c.Lives(ctx, ask); err == nil {
			for _, m := range ask {
				known[m] = ciscoLife{At: time.Now(), Life: vulns.FindLife(l, "Cisco", m)}
			}
			b, _ := json.Marshal(known)
			os.MkdirAll(filepath.Dir(s.ciscoFile()), 0o700)
			writeAtomic(s.ciscoFile(), b, 0o600)
		}
	}
	var out []vulns.Life
	for _, m := range models {
		if l := known[m].Life; l != nil {
			out = append(out, *l)
		}
	}
	return out, err
}
