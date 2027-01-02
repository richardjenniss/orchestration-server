package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// Linux systems that this server can install, and where their ISOs come from.

type linuxSystem struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Short string `json:"short"` // for the boot menu
	Repo  string `json:"repo"`  // on GitHub. Its releases hold the ISO and a .sha256 file
	File  string `json:"file"`  // pattern of the ISO's name
	About string `json:"about"`
}

var linuxSystems = []linuxSystem{{
	ID: "debian-cis", Name: "Debian Server 13 (Trixie) with kernel 7.3, CIS Level 1", Short: "Debian 13 CIS Level 1",
	Repo: "richardjenniss/Debian_Server_Trixie_Kernel7.3_CIS_L1", File: `^debian-[0-9.]+-amd64-cis-l1-server-backports-kernel\.iso$`,
	About: "Hardened to the CIS Debian Linux 13 Benchmark, Level 1 Server. SSH is the only open port.",
}}

func linuxSystemByID(id string) *linuxSystem {
	for i := range linuxSystems {
		if linuxSystems[i].ID == id {
			return &linuxSystems[i]
		}
	}
	return nil
}

const linuxFolder = "linux" // on the storage

// linuxDownload is the running download of an ISO, or the last one.
type linuxDownload struct {
	System  string    `json:"system"`
	Storage string    `json:"storage"`
	File    string    `json:"file"`
	Version string    `json:"version"`
	State   string    `json:"state"` // running, done or failed
	Done    int64     `json:"done"`
	Total   int64     `json:"total"`
	Error   string    `json:"error"`
	Note    string    `json:"note"`
	At      time.Time `json:"at"`
}

type linuxFetch struct {
	mu   sync.Mutex
	cur  *linuxDownload
	stop context.CancelFunc
	task *work
}

func (f *linuxFetch) view() *linuxDownload {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cur == nil {
		return nil
	}
	d := *f.cur
	return &d
}

func (f *linuxFetch) set(fn func(*linuxDownload)) {
	f.mu.Lock()
	fn(f.cur)
	d, t := *f.cur, f.task
	f.mu.Unlock()
	if d.Total > 0 {
		t.progress(100*float64(d.Done)/float64(d.Total), "")
	}
}

var githubAPI = "https://api.github.com" // tests use another

var downloadClient = &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, ResponseHeaderTimeout: 30 * time.Second, TLSHandshakeTimeout: 20 * time.Second}, CheckRedirect: staySecure}

// staySecure keeps a download encrypted when the site redirects to plain HTTP,
// as the one with the VirtIO drivers does.
func staySecure(r *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	if via[0].URL.Scheme == "https" {
		r.URL.Scheme = "https"
	}
	return nil
}

var errNotThere = errors.New("not found")

func fetch(ctx context.Context, url string) (_ *http.Response, err error) {
	rec := trace.Begin(ctx, "GET "+url)
	defer func() { rec.End(err) }()
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "orchestration-server")
	r, err := downloadClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("the site %s can't be reached. This server needs the internet for this, through the router under Network or a second adapter (%w)", siteName(req.URL.Host), err)
	}
	if r.StatusCode != http.StatusOK {
		r.Body.Close()
		if r.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%s has no file %s: %w", siteName(req.URL.Host), path.Base(req.URL.Path), errNotThere)
		}
		return nil, fmt.Errorf("%s answered %s for %s", siteName(req.URL.Host), r.Status, path.Base(req.URL.Path))
	}
	return r, nil
}

func siteName(host string) string {
	if strings.Contains(host, "github") {
		return "GitHub"
	}
	return host
}

type githubAsset struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	URL  string `json:"browser_download_url"`
}

// latestISO looks up the newest release.
func latestISO(ctx context.Context, x *linuxSystem) (version string, iso, sum githubAsset, err error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	r, err := fetch(ctx, githubAPI+"/repos/"+x.Repo+"/releases/latest")
	if err != nil {
		return
	}
	defer r.Body.Close()
	var rel struct {
		Tag    string        `json:"tag_name"`
		Assets []githubAsset `json:"assets"`
	}
	if err = json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&rel); err != nil {
		return "", iso, sum, errors.New("GitHub's answer can't be read")
	}
	re := regexp.MustCompile(x.File)
	for _, a := range rel.Assets {
		if re.MatchString(a.Name) {
			iso = a
		}
	}
	for _, a := range rel.Assets {
		if a.Name == iso.Name+".sha256" {
			sum = a
		}
	}
	if iso.Name == "" || sum.Name == "" {
		return "", iso, sum, errors.New("the newest release on GitHub has no ISO with a checksum")
	}
	return rel.Tag, iso, sum, nil
}

var sumRE = regexp.MustCompile(`^([0-9a-fA-F]{64})\s+\*?(\S+)`)

func readSum(ctx context.Context, a githubAsset, iso string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	r, err := fetch(ctx, a.URL)
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if err != nil {
		return "", err
	}
	for _, l := range strings.Split(string(b), "\n") {
		if m := sumRE.FindStringSubmatch(strings.TrimSpace(l)); m != nil && path.Base(m[2]) == iso {
			return strings.ToLower(m[1]), nil
		}
	}
	return "", errors.New("the release's checksum file does not name the ISO")
}

// startLinuxDownload begins in the background. One at a time is enough.
func (s *Server) startLinuxDownload(ctx context.Context, x *linuxSystem, storage string) error {
	return s.startDownload(ctx, &s.linuxGet, linuxDownload{System: x.ID, Storage: storage}, "Download "+x.Short,
		func(ctx context.Context) (string, error) { return s.downloadLinux(ctx, x, storage) })
}

func (s *Server) startDownload(ctx context.Context, f *linuxFetch, d linuxDownload, what string, get func(context.Context) (string, error)) error {
	if s.store.Get().storage(d.Storage) == nil {
		return errors.New("choose a storage of this server")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cur != nil && f.cur.State == "running" {
		return errors.New("a download is already running")
	}
	ctx, cancel := context.WithCancel(values(s.ctx, ctx))
	ctx, task := s.events.begin(ctx, 0, what)
	task.stopWith(cancel)
	d.State, d.At = "running", time.Now()
	f.cur, f.stop, f.task = &d, cancel, task
	go func() {
		defer cancel()
		note, err := get(ctx)
		stopped := err != nil && ctx.Err() != nil
		if stopped {
			err = errors.New("canceled")
		}
		f.set(func(d *linuxDownload) {
			d.State, d.Note, d.At = "done", note, time.Now()
			if err != nil {
				d.State, d.Error = "failed", err.Error()
			}
		})
		if stopped {
			err = errCanceledTask
		} else if note != "" {
			task.note(note)
		}
		task.end(err)
	}()
	return nil
}

func (f *linuxFetch) cancel() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stop != nil {
		f.stop()
	}
}

func (s *Server) downloadLinux(ctx context.Context, x *linuxSystem, storage string) (string, error) {
	version, iso, sum, err := latestISO(ctx, x)
	if err != nil {
		return "", err
	}
	p := path.Join(linuxFolder, iso.Name)
	s.linuxGet.set(func(d *linuxDownload) { d.File, d.Version, d.Total = p, version, iso.Size })
	want, err := readSum(ctx, sum, iso.Name)
	if err != nil {
		return "", err
	}
	// A release can be replaced under the same name, so an older file goes.
	out, err := s.createFile(storage, p, iso.Size, true)
	if err != nil {
		return "", err
	}
	defer out.Abort()
	r, err := fetch(ctx, iso.URL)
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	h := sha256.New()
	buf := make([]byte, 1<<20)
	n, err := io.CopyBuffer(struct{ io.Writer }{io.MultiWriter(out, h, counter(func(n int) {
		s.linuxGet.set(func(d *linuxDownload) { d.Done += int64(n) })
	}))}, struct{ io.Reader }{r.Body}, buf)
	if err != nil {
		return "", fmt.Errorf("the download stopped: %w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return "", fmt.Errorf("the download is damaged: its checksum is wrong after %d bytes. Nothing was kept", n)
	}
	if err := out.Commit(); err != nil {
		return "", err
	}
	return "The checksum is right.", nil
}

type counter func(int)

func (c counter) Write(b []byte) (int, error) { c(len(b)); return len(b), nil }

type linuxView struct {
	Systems  []linuxSystem  `json:"systems"`
	Download *linuxDownload `json:"download"`
	Profiles []LinuxProfile `json:"profiles"`
	Software LinuxSoftware  `json:"software"`
}

func (s *Server) linuxISORoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("POST /api/linux/{system}/download", func(w http.ResponseWriter, r *http.Request) {
		x := linuxSystemByID(r.PathValue("system"))
		var in struct {
			Storage string `json:"storage"`
		}
		if x == nil {
			httpError(w, http.StatusNotFound, errors.New("no such system"))
			return
		}
		if !readJSON(w, r, &in) {
			return
		}
		if err := s.startLinuxDownload(r.Context(), x, in.Storage); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, ok)
	})
	mux.HandleFunc("DELETE /api/linux/download", func(w http.ResponseWriter, r *http.Request) {
		s.linuxGet.cancel()
		writeJSON(w, ok)
	})
}
