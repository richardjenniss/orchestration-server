package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// The clients get what ClamAV knows about viruses from this server, which
// loads it from the internet, or gets it uploaded.

type definitions struct {
	mu     sync.Mutex // one update at a time
	stMu   sync.Mutex
	tried  time.Time
	worked time.Time // the last time that they were known to be the newest
	err    string
	busy   bool
}

type definitionsView struct {
	Date    time.Time `json:"date"` // zero if there are none
	Checked time.Time `json:"checked"`
	Error   string    `json:"error"`
	Busy    bool      `json:"busy"`
	Missing bool      `json:"missing"` // can't be used yet
}

const (
	clamHost    = "database.clamav.net"
	clamMaxFile = 600 << 20
)

var clamFiles = []string{"main", "daily", "bytecode"}

func (s *Server) clamDir() string { return filepath.Join(s.cfg.DataDir, "clamav") }

// definitionFiles lists the files for the clients. Each part is there as .cvd
// from ClamAV, or as .cld after an update in small steps.
func (s *Server) definitionFiles() []string {
	var out []string
	for _, n := range clamFiles {
		var best string
		var at time.Time
		for _, ext := range []string{".cvd", ".cld"} {
			if d, err := cvdDate(filepath.Join(s.clamDir(), n+ext)); err == nil && (best == "" || d.After(at)) {
				best, at = n+ext, d
			}
		}
		if best != "" {
			out = append(out, best)
		}
	}
	return out
}

// cvdDate reads the header of a file with definitions, such as
// ClamAV-VDB:16 Dec 2026 04-23 -0500:27850:2070000:90:...
func cvdDate(name string) (time.Time, error) {
	f, err := os.Open(name)
	if err != nil {
		return time.Time{}, err
	}
	defer f.Close()
	b := make([]byte, 512)
	n, _ := io.ReadFull(f, b)
	return cvdHeader(b[:n])
}

func cvdHeader(b []byte) (time.Time, error) {
	p := strings.Split(string(b), ":")
	if len(p) < 8 || p[0] != "ClamAV-VDB" {
		return time.Time{}, errors.New("this is not a file with virus definitions")
	}
	return time.Parse("02 Jan 2006 15-04 -0700", p[1])
}

func (s *Server) definitionsView() definitionsView {
	d := &s.clam
	d.stMu.Lock()
	v := definitionsView{Checked: d.worked, Error: d.err, Busy: d.busy}
	d.stMu.Unlock()
	l := s.definitionFiles()
	for _, n := range l {
		if t, err := cvdDate(filepath.Join(s.clamDir(), n)); err == nil && t.After(v.Date) {
			v.Date = t
		}
	}
	v.Missing = !complete(l)
	return v
}

func complete(l []string) bool {
	has := func(n string) bool {
		return slices.ContainsFunc(l, func(x string) bool { return strings.HasPrefix(x, n+".") })
	}
	return has("main") && has("daily")
}

// updateDefinitions loads the newest definitions. freshclam checks their signatures.
func (s *Server) updateDefinitions(ctx context.Context) error {
	d := &s.clam
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stMu.Lock()
	d.tried, d.busy = time.Now(), true
	d.stMu.Unlock()
	err := s.freshclam(ctx)
	d.stMu.Lock()
	d.busy, d.err = false, ""
	if err != nil {
		d.err = err.Error()
	} else {
		d.worked = time.Now()
	}
	d.stMu.Unlock()
	return err
}

func (s *Server) freshclam(ctx context.Context) error {
	dir := s.clamDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if s.cfg.Dev {
		return errors.New("a development server loads no definitions")
	}
	if _, free := diskSpace(dir); free < 700<<20 && !complete(s.definitionFiles()) {
		return fmt.Errorf("the save area has only %s free, and the virus definitions need 700 MB. Use a larger USB drive for this server", sizeText(free))
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	if err := exec.CommandContext(ctx, "chown", "-R", "clamav:", dir).Run(); err != nil {
		return errors.New("the folder for the virus definitions can't be prepared")
	}
	conf := filepath.Join(os.TempDir(), "orch-freshclam.conf")
	if err := os.WriteFile(conf, []byte("DatabaseDirectory "+dir+"\nDatabaseOwner clamav\nDatabaseMirror "+clamHost+"\nDNSDatabaseInfo current.cvd.clamav.net\nConnectTimeout 30\nReceiveTimeout 0\nMaxAttempts 2\nTestDatabases no\nBytecode yes\n"), 0o644); err != nil {
		return err
	}
	out, err := exec.CommandContext(ctx, "freshclam", "--config-file="+conf, "--stdout", "--foreground").CombinedOutput()
	if err == nil && complete(s.definitionFiles()) {
		return nil
	}
	return freshclamError(out, err)
}

func freshclamError(out []byte, err error) error {
	text := string(out)
	switch {
	case strings.Contains(text, "cool-down") || strings.Contains(text, "429"):
		return errors.New("ClamAV's server asks to wait for a day, because definitions were loaded too often from this internet connection")
	case strings.Contains(text, "resolve") || strings.Contains(text, "onnect") || strings.Contains(text, "imeout") || strings.Contains(text, "Can't query"):
		return errors.New("this server can't reach " + clamHost + ". It needs a way to the internet, see Network. Or upload the definitions")
	}
	for l := range bytes.Lines(out) {
		if x, ok := strings.CutPrefix(strings.TrimSpace(string(l)), "ERROR: "); ok {
			return errors.New("the virus definitions could not be loaded: " + x)
		}
	}
	return fmt.Errorf("the virus definitions could not be loaded: %v", err)
}

// needDefinitions makes sure that there are some before a scan, and tries to
// get today's.
func (s *Server) needDefinitions(ctx context.Context) error {
	s.clam.stMu.Lock()
	fresh := time.Since(s.clam.worked) < 20*time.Hour || time.Since(s.clam.tried) < 15*time.Minute
	s.clam.stMu.Unlock()
	var err error
	if !fresh || !complete(s.definitionFiles()) {
		err = s.updateDefinitions(ctx)
	}
	if complete(s.definitionFiles()) {
		return nil // older ones are better than no scan. Their date is shown
	}
	if err == nil {
		err = errors.New("the server has no virus definitions")
	}
	return err
}

// keepDefinitions updates them every day once scans are in use.
func (s *Server) keepDefinitions() {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		s.clam.stMu.Lock()
		due := time.Since(s.clam.worked) > 20*time.Hour && time.Since(s.clam.tried) > 3*time.Hour
		s.clam.stMu.Unlock()
		used := slices.ContainsFunc(s.store.Get().Schedules, func(x *Schedule) bool { return !x.Off && x.Kind == SchedScan && x.Engine == EngineClam })
		if due && used {
			s.updateDefinitions(s.ctx)
		}
	}
}

// uploadDefinitions takes main.cvd, daily.cvd or bytecode.cvd for a server
// without a way to the internet. ClamAV checks the signature when it loads them.
func (s *Server) uploadDefinitions(w http.ResponseWriter, r *http.Request) {
	fail := func(err error) { httpError(w, http.StatusBadRequest, err) }
	name := strings.ToLower(r.PathValue("name"))
	base, ok := strings.CutSuffix(name, ".cvd")
	if !ok || !slices.Contains(clamFiles, base) {
		fail(errors.New("choose main.cvd, daily.cvd or bytecode.cvd"))
		return
	}
	s.clam.mu.Lock()
	defer s.clam.mu.Unlock()
	dir := s.clamDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fail(err)
		return
	}
	f, err := os.CreateTemp(dir, ".upload-")
	if err != nil {
		fail(err)
		return
	}
	defer os.Remove(f.Name())
	_, err = io.Copy(f, http.MaxBytesReader(w, r.Body, clamMaxFile))
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		fail(errors.New("the upload was not complete, or the save area is full"))
		return
	}
	if _, err = cvdDate(f.Name()); err != nil {
		fail(err)
		return
	}
	os.Chmod(f.Name(), 0o644)
	if err = os.Rename(f.Name(), filepath.Join(dir, name)); err != nil {
		fail(err)
		return
	}
	os.Remove(filepath.Join(dir, base+".cld"))
	s.events.add(0, "Virus definitions uploaded: "+name, nil)
	writeJSON(w, map[string]bool{"ok": true})
}

// serveDefinitions gives the files to clients.
func (s *Server) serveDefinitions(w http.ResponseWriter, r *http.Request) {
	t := bearer(r)
	if !tokenRE.MatchString(t) || !slices.ContainsFunc(s.store.Get().Clients, func(c *Client) bool { return c.Token == t }) {
		http.Error(w, "unknown key", http.StatusForbidden)
		return
	}
	l := s.definitionFiles()
	n := r.PathValue("name")
	if n == "" {
		if !complete(l) {
			http.Error(w, "the server has none", http.StatusNotFound)
			return
		}
		writeJSON(w, l)
		return
	}
	if !slices.Contains(l, n) {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, filepath.Join(s.clamDir(), n))
}
