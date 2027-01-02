package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// LVFS is the public list of firmware updates that manufacturers give out.
// fwupd loads it and checks its signature. This file finds out which entry fits which
// machine, also for machines that are off.

const (
	lvfsList = "/var/lib/fwupd/metadata/lvfs/firmware.xml.zst"
)

// Fix is a newer firmware for a device of a machine.
type Fix struct {
	Device   string   `json:"device"` // proto.FirmwarePart.ID
	Name     string   `json:"name"`
	Current  string   `json:"current"`
	Version  string   `json:"version"`
	Urgency  string   `json:"urgency"`
	Summary  string   `json:"summary"`
	Issues   []string `json:"issues"` // such as CVE-2026-1234
	Released string   `json:"released"`
	SHA256   string   `json:"sha256"`
	Size     uint64   `json:"size"`
	URL      string   `json:"url"`
	Install  bool     `json:"install"` // fwupd can write it
}

// A release has the checksum of the firmware inside. What is loaded is the
// artifact, a cabinet file with that and its signature.
type lvfsRelease struct {
	Version   string `xml:"version,attr"`
	Timestamp int64  `xml:"timestamp,attr"`
	Urgency   string `xml:"urgency,attr"`
	Artifacts []struct {
		Type      string     `xml:"type,attr"`
		Location  string     `xml:"location"`
		Checksums []lvfsPart `xml:"checksum"`
		Sizes     []lvfsPart `xml:"size"`
	} `xml:"artifacts>artifact"`
	Issues      []lvfsPart `xml:"issues>issue"`
	Description struct {
		Paragraphs []string `xml:"p"`
		Items      []string `xml:"ul>li"`
	} `xml:"description"`
}

type lvfsPart struct {
	Type  string `xml:"type,attr"`
	Value string `xml:",chardata"`
}

// lvfsVersion asks for a version of the device itself, or of the one with this GUID.
type lvfsVersion struct {
	Compare string `xml:"compare,attr"`
	Version string `xml:"version,attr"`
	Depth   string `xml:"depth,attr"`
	What    string `xml:",chardata"`
}

type lvfsComponent struct {
	Name     string `xml:"name"`
	Branch   string `xml:"branch"`
	Provides []struct {
		Type string `xml:"type,attr"`
		GUID string `xml:",chardata"`
	} `xml:"provides>firmware"`
	Releases []lvfsRelease `xml:"releases>release"`
	Requires struct {
		Hardware    []string      `xml:"hardware"`
		NotHardware []string      `xml:"not_hardware"`
		Firmware    []lvfsVersion `xml:"firmware"`
	} `xml:"requires"`
	Custom []struct {
		Key   string `xml:"key,attr"`
		Value string `xml:",chardata"`
	} `xml:"custom>value"`
}

type lvfs struct {
	mu     sync.Mutex                  // for all but the last two
	parts  map[string][]*lvfsComponent // by GUID
	date   time.Time                   // when it was loaded
	err    string
	tried  time.Time
	busy   bool
	load   sync.Mutex
	fileMu sync.Mutex
}

type lvfsView struct {
	Date  time.Time `json:"date"` // when it was loaded, zero if never
	Error string    `json:"error"`
	Busy  bool      `json:"busy"`
}

func (l *lvfs) view() lvfsView {
	l.mu.Lock()
	defer l.mu.Unlock()
	return lvfsView{l.date, l.err, l.busy}
}

// readLVFS keeps the newest release of each component.
func readLVFS(r io.Reader) (map[string][]*lvfsComponent, error) {
	out := map[string][]*lvfsComponent{}
	d := xml.NewDecoder(r)
	for {
		t, err := d.Token()
		if err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		s, ok := t.(xml.StartElement)
		if !ok || s.Name.Local != "component" {
			continue
		}
		var c lvfsComponent
		if err := d.DecodeElement(&c, &s); err != nil {
			return nil, err
		}
		if len(c.Releases) == 0 {
			continue
		}
		c.Releases = slices.Clone(c.Releases)
		for _, p := range c.Provides {
			g := strings.ToLower(strings.TrimSpace(p.GUID))
			if p.Type == "flashed" && g != "" {
				out[g] = append(out[g], &c)
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("the list is empty")
	}
	return out, nil
}

// refreshLVFS loads today's list.
func (s *Server) refreshLVFS(ctx context.Context) error {
	l := &s.lvfs
	l.load.Lock()
	defer l.load.Unlock()
	l.mu.Lock()
	l.busy, l.tried = true, time.Now()
	l.mu.Unlock()
	parts, err := s.loadLVFS(ctx)
	l.mu.Lock()
	l.busy, l.err = false, ""
	if err != nil {
		l.err = err.Error()
	} else {
		l.parts, l.date = parts, time.Now()
	}
	l.mu.Unlock()
	return err
}

func (s *Server) loadLVFS(ctx context.Context) (map[string][]*lvfsComponent, error) {
	if s.cfg.Dev {
		f, err := os.Open(filepath.Join(s.cfg.DataDir, "firmware.xml"))
		if err != nil {
			return nil, errors.New("a development server loads no list")
		}
		defer f.Close()
		return readLVFS(f)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := trace.Command(ctx, "fwupdtool", "refresh", "--force", "--assume-yes")
	cmd.Env = append(os.Environ(), "LC_ALL=C", "HOME=/root")
	if out, err := cmd.CombinedOutput(); err != nil && !strings.Contains(string(out), "already up to date") {
		s := string(out)
		if strings.Contains(s, "esolv") || strings.Contains(s, "onnect") || strings.Contains(s, "unreachable") || strings.Contains(s, "imed out") || strings.Contains(s, "download") {
			return nil, errors.New("this server can't reach fwupd.org. It needs a way to the internet, see Network")
		}
		lines := strings.Split(strings.TrimSpace(s), "\n")
		return nil, fmt.Errorf("the list of firmware updates could not be loaded: %s", strings.TrimSpace(lines[len(lines)-1]))
	}
	b, err := trace.Command(ctx, "zstd", "-q", "-d", "-c", lvfsList).Output()
	if err != nil {
		return nil, errors.New("the list of firmware updates can't be read")
	}
	parts, err := readLVFS(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("the list of firmware updates can't be read: %w", err)
	}
	return parts, nil
}

// fixes finds newer firmware for a machine.
func (l *lvfs) fixes(h *proto.Health) (out []Fix) {
	l.mu.Lock()
	parts := l.parts
	l.mu.Unlock()
	if h == nil {
		return nil
	}
	for _, d := range h.Devices {
		var best *Fix
		var bestVersion string
		for _, g := range d.GUIDs {
			for _, c := range parts[strings.ToLower(g)] {
				if c.Branch != "" || !c.fits(h.HWIDs) || !c.follows(d, h.Devices) {
					continue
				}
				for i := range c.Releases {
					r := &c.Releases[i]
					if newerRelease(r.Version, d) <= 0 || best != nil && compareVersions(r.Version, bestVersion) <= 0 {
						continue
					}
					if f := r.fix(c, d); f != nil {
						best, bestVersion = f, r.Version
					}
				}
			}
		}
		if best != nil {
			out = append(out, *best)
		}
	}
	return out
}

// fits checks the mainboards that an update asks for. Without knowing ours, it stays out.
func (c *lvfsComponent) fits(hwids []string) bool {
	any := func(l string) bool {
		return slices.ContainsFunc(strings.Split(l, "|"), func(x string) bool { return slices.Contains(hwids, strings.ToLower(strings.TrimSpace(x))) })
	}
	for _, l := range c.Requires.Hardware {
		if !any(l) {
			return false
		}
	}
	return !slices.ContainsFunc(c.Requires.NotHardware, any)
}

var shaRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// follows checks the versions that an update asks for, such as one that has to
// be installed first. fwupd checks the rest when it installs.
func (c *lvfsComponent) follows(d proto.FirmwarePart, all []proto.FirmwarePart) bool {
	for _, x := range c.Requires.Firmware {
		on := d
		if w := strings.ToLower(strings.TrimSpace(x.What)); x.Depth != "" {
			continue
		} else if guidRE.MatchString(w) {
			i := slices.IndexFunc(all, func(o proto.FirmwarePart) bool {
				return slices.ContainsFunc(o.GUIDs, func(g string) bool { return strings.EqualFold(g, w) })
			})
			if i < 0 {
				return false
			}
			on = all[i]
		} else if w != "" {
			continue // about the vendor or the way it is connected
		}
		n := newerRelease(x.Version, on)
		ok := true
		switch x.Compare {
		case "ge":
			ok = n <= 0
		case "gt":
			ok = n < 0
		case "le":
			ok = n >= 0
		case "lt":
			ok = n > 0
		case "eq":
			ok = n == 0
		case "ne":
			ok = n != 0
		case "glob":
			ok, _ = path.Match(x.Version, on.Version)
		case "regex":
			ok, _ = regexp.MatchString(x.Version, on.Version)
		}
		if !ok {
			return false
		}
	}
	return true
}

var guidRE = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

func (r *lvfsRelease) fix(c *lvfsComponent, d proto.FirmwarePart) *Fix {
	f := &Fix{Device: d.ID, Name: cmp.Or(d.Name, c.Name), Current: d.Version, Version: showVersion(r.Version, d.Format), Urgency: r.Urgency, Issues: []string{}, Install: d.Updatable}
	if r.Timestamp > 0 {
		f.Released = time.Unix(r.Timestamp, 0).UTC().Format("2006-01-02")
	}
	for _, a := range r.Artifacts {
		if a.Type != "binary" {
			continue
		}
		f.URL = strings.TrimSpace(a.Location)
		for _, x := range a.Checksums {
			if v := strings.ToLower(strings.TrimSpace(x.Value)); x.Type == "sha256" && shaRE.MatchString(v) {
				f.SHA256 = v
			}
		}
		for _, x := range a.Sizes {
			if x.Type == "download" {
				f.Size, _ = strconv.ParseUint(strings.TrimSpace(x.Value), 10, 64)
			}
		}
	}
	if f.SHA256 == "" || !strings.HasPrefix(f.URL, "https://") {
		f.Install = false
	}
	for _, x := range c.Custom {
		if x.Key == "LVFS::InhibitDownload" {
			f.Install = false
		}
	}
	for _, x := range r.Issues {
		f.Issues = append(f.Issues, strings.TrimSpace(x.Value))
	}
	f.Summary = strings.Join(strings.Fields(strings.Join(append(r.Description.Paragraphs, r.Description.Items...), " ")), " ")
	if x := []rune(f.Summary); len(x) > 600 {
		f.Summary = string(x[:600]) + "…"
	}
	return f
}

// newerRelease compares a release with what a device has. Some lists have the
// version as one number, which the device reports too.
func newerRelease(v string, d proto.FirmwarePart) int {
	if n, err := strconv.ParseUint(v, 10, 64); err == nil && d.Raw > 0 && strings.Trim(d.Version, "0123456789") != "" {
		return cmp.Compare(n, d.Raw)
	}
	return compareVersions(v, d.Version)
}

// compareVersions compares part by part: numbers as numbers, the rest as text.
func compareVersions(a, b string) int {
	split := func(s string) []string {
		return strings.FieldsFunc(s, func(r rune) bool { return r == '.' || r == '-' || r == '_' || r == '+' || r == '~' || r == ' ' })
	}
	x, y := split(a), split(b)
	for i := 0; i < max(len(x), len(y)); i++ {
		if i >= len(x) {
			return -1
		} else if i >= len(y) {
			return 1
		}
		num := func(s string) (uint64, error) {
			if h, ok := strings.CutPrefix(s, "0x"); ok {
				return strconv.ParseUint(h, 16, 64)
			}
			return strconv.ParseUint(s, 10, 64)
		}
		n, e1 := num(x[i])
		m, e2 := num(y[i])
		c := 0
		if e1 == nil && e2 == nil {
			c = cmp.Compare(n, m)
		} else {
			c = cmp.Compare(x[i], y[i])
		}
		if c != 0 {
			return c
		}
	}
	return 0
}

// showVersion writes a version that is one number the way fwupd does.
func showVersion(v, format string) string {
	n, err := strconv.ParseUint(v, 10, 32)
	if err != nil || n == 0 {
		return v
	}
	b := func(shift, bits uint) uint64 { return n >> shift & (1<<bits - 1) }
	switch format {
	case "triplet":
		return fmt.Sprintf("%d.%d.%d", b(24, 8), b(16, 8), b(0, 16))
	case "quad":
		return fmt.Sprintf("%d.%d.%d.%d", b(24, 8), b(16, 8), b(8, 8), b(0, 8))
	case "pair":
		return fmt.Sprintf("%d.%d", b(16, 16), b(0, 16))
	case "dell-bios":
		return fmt.Sprintf("%d.%d.%d", b(16, 8), b(8, 8), b(0, 8))
	}
	return v
}

// ---- the files ----

func (s *Server) firmwareFile(sha string) string {
	return filepath.Join(os.TempDir(), "orch-firmware", sha+".cab")
}

// fetchFirmware loads a file from LVFS. Its checksum comes from the signed list.
func (s *Server) fetchFirmware(ctx context.Context, f *Fix) (string, error) {
	s.lvfs.fileMu.Lock()
	defer s.lvfs.fileMu.Unlock()
	name := s.firmwareFile(f.SHA256)
	if _, err := os.Stat(name); err == nil {
		return name, nil
	}
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", f.URL, nil)
	if err != nil {
		return "", err
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", errors.New("the firmware could not be loaded from fwupd.org. This server needs a way to the internet, see Network")
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the firmware could not be loaded from fwupd.org: %s", r.Status)
	}
	w, err := os.CreateTemp(filepath.Dir(name), ".part-")
	if err != nil {
		return "", err
	}
	defer os.Remove(w.Name())
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(w, h), io.LimitReader(r.Body, 512<<20))
	if err = errors.Join(err, w.Close()); err != nil {
		return "", errors.New("the firmware could not be loaded completely")
	}
	if hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
		return "", errors.New("the firmware file does not have the checksum from the list, so it was thrown away")
	}
	return name, os.Rename(w.Name(), name)
}

func (s *Server) serveFirmware(w http.ResponseWriter, r *http.Request) {
	t, sha := bearer(r), r.PathValue("sha")
	if !tokenRE.MatchString(t) || !slices.ContainsFunc(s.store.Get().Clients, func(c *Client) bool { return c.Token == t }) {
		http.Error(w, "unknown key", http.StatusForbidden)
		return
	}
	if !shaRE.MatchString(sha) {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, s.firmwareFile(sha))
}
