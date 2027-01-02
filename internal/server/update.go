package server

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Updating a server that is installed on a local drive. The new version goes
// into a folder of its own, next to the one that runs. How GRUB gets from one
// to the other is explained in bootenv.go.

const (
	releaseURL  = "https://api.github.com/repos/richardjenniss/orchestration-server/releases/latest"
	isoName     = "orchestration-server.iso"
	updateISO   = "update.iso"      // on the system's file system, while an update is prepared
	confirmedAt = "/run/orch-ready" // tells orch-fallback.service that the new version works
	confirmWait = time.Minute
)

type systemView struct {
	Installed bool         `json:"installed"` // on a local drive
	Previous  string       `json:"previous"`  // version to go back to
	Pending   string       `json:"pending"`   // version that the next start tries
	Failed    string       `json:"failed"`    // version that did not start
	Trying    bool         `json:"trying"`    // this version runs, but is not confirmed yet
	Task      progressView `json:"task"`
	Release   *release     `json:"release"` // what was found at the last look
}

type release struct {
	Version string `json:"version"`
	Size    int64  `json:"size"`
	Notes   string `json:"notes"`
	Newer   bool   `json:"newer"`

	iso, sums string
}

func slotVersion(root, slot string) string {
	if !slotRE.MatchString(slot) {
		return ""
	}
	return sysfs(filepath.Join(root, slot, "version"))
}

func (s *Server) systemView() systemView {
	v := systemView{Installed: runningSlot() != "", Task: s.install.get()}
	s.relMu.Lock()
	v.Release = s.latest
	s.relMu.Unlock()
	if !v.Installed {
		return v
	}
	if e, err := readEnv(liveMedium); err == nil {
		v.Previous, v.Pending, v.Failed = slotVersion(liveMedium, e["old"]), slotVersion(liveMedium, e["try"]), e["failed"]
		v.Trying = trying()
	}
	return v
}

// trying is true while a new version runs that is not confirmed yet.
func trying() bool {
	if _, ok := bootArg(sysfs("/proc/cmdline"), "orch.try"); !ok {
		return false
	}
	_, err := os.Stat(confirmedAt)
	return err != nil
}

// ---- after a start ----

// saveBefore keeps the settings as the old version left them.
const saveBefore = "before-update.json"

// settleSettings runs before the settings are read. A new version copies them
// first, because the old version may not understand what it saves. When the old
// version is back, it gets its copy.
func settleSettings(dir string, trying, wentBack bool) error {
	now, copy := filepath.Join(dir, "state.json"), filepath.Join(dir, saveBefore)
	switch {
	case trying:
		if _, err := os.Stat(copy); err == nil {
			return nil // this program started again in the meantime
		}
		b, err := os.ReadFile(now)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		return writeAtomic(copy, b, 0o600)
	case wentBack:
		if err := os.Rename(copy, now); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// afterStart decides what became of an update. It returns the new environment,
// or nil if nothing changes, and the version folder that did not start.
func afterStart(e bootEnv, running string) (next bootEnv, failed string) {
	if t := e["tried"]; t != "" && t != running && e["try"] == "" {
		return bootEnv{"slot": e["slot"], "old": e["old"]}, t
	}
	return nil, ""
}

// wentBack tells whether the old version runs because the new one did not start.
func wentBack() bool {
	slot := runningSlot()
	if slot == "" {
		return false
	}
	e, err := readEnv(liveMedium)
	if err != nil {
		return false
	}
	_, failed := afterStart(e, slot)
	return failed != ""
}

// watchUpdate confirms a new version, or cleans up after one that did not start.
func (s *Server) watchUpdate() {
	slot := runningSlot()
	if slot == "" {
		return
	}
	if trying() {
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(confirmWait):
		}
		err := s.withMedium(func(root string) error {
			e, err := readEnv(root)
			if err != nil {
				return err
			}
			old := e["slot"]
			if old == slot {
				old = e["old"]
			}
			return writeEnv(root, bootEnv{"slot": slot, "old": old})
		})
		if err == nil {
			err = os.WriteFile(confirmedAt, nil, 0o644)
		}
		s.events.add(s.ctx, 0, "Updated to "+Version, err)
		if err == nil {
			os.Remove(filepath.Join(s.cfg.DataDir, saveBefore))
		}
		return
	}
	e, err := readEnv(liveMedium)
	if err != nil {
		log.Print("reading the boot loader's settings: ", err)
		return
	}
	next, failed := afterStart(e, slot)
	if next == nil {
		return
	}
	version := slotVersion(liveMedium, failed)
	next["failed"] = version
	err = s.withMedium(func(root string) error {
		if err := writeEnv(root, next); err != nil {
			return err
		}
		if failed != next["slot"] && failed != next["old"] && slotRE.MatchString(failed) {
			return os.RemoveAll(filepath.Join(root, failed))
		}
		return nil
	})
	if err != nil {
		log.Print("cleaning up after an update: ", err)
	}
	s.events.add(s.ctx, 0, "Update to "+version, errors.New("it did not start properly, so the server went back to "+Version))
}

// ---- preparing a version ----

var errNotInstalled = errors.New("this server runs from a USB drive or disc. Install it on a local drive first, or write the new ISO to the USB drive")

// startUpdate runs the last steps of an update. get puts the ISO file in place.
func (s *Server) startUpdate(ctx context.Context, what string, get func(ctx context.Context, file string) error) error {
	if runningSlot() == "" {
		return errNotInstalled
	}
	if trying() {
		return errors.New("the last update is being checked. Try again in a minute")
	}
	return s.install.start(s.ctx, ctx, what, what, func(ctx context.Context) error {
		return s.withMedium(func(root string) error {
			file := filepath.Join(root, updateISO)
			defer os.Remove(file)
			if err := s.makeRoom(root); err != nil {
				return err
			}
			if err := get(ctx, file); err != nil {
				return err
			}
			return s.prepare(ctx, root, file)
		})
	})
}

// makeRoom removes every version except those that are in use.
func (s *Server) makeRoom(root string) error {
	e, err := readEnv(root)
	if err != nil {
		return err
	}
	if err := writeEnv(root, bootEnv{"slot": e["slot"], "old": e["old"]}); err != nil {
		return err
	}
	keep := []string{runningSlot(), e["slot"], e["old"]}
	ents, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, x := range ents {
		if slotRE.MatchString(strings.TrimSuffix(x.Name(), ".new")) && !slices.Contains(keep, x.Name()) || x.Name() == updateISO {
			if err := os.RemoveAll(filepath.Join(root, x.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// findSystem looks for the server's system on a mounted ISO.
func findSystem(dir string) (string, error) {
	l, _ := filepath.Glob(filepath.Join(dir, "live-*", "filesystem.squashfs"))
	if len(l) != 1 {
		return "", errors.New("this is not an ISO file of the orchestration server")
	}
	sys := filepath.Dir(l[0])
	for _, f := range systemFiles {
		if _, err := os.Stat(filepath.Join(sys, f)); err != nil {
			return "", errors.New("this version is too old to run from a local drive")
		}
	}
	return sys, nil
}

func (s *Server) prepare(ctx context.Context, root, file string) (err error) {
	s.install.step("Checking the ISO file", 50)
	iso := "/run/orch-update"
	if err := os.MkdirAll(iso, 0o700); err != nil {
		return err
	}
	if _, err := s.sys.with(ctx).run("mount", "-t", "iso9660", "-o", "loop,ro", file, iso); err != nil {
		return errors.New("this is not an ISO file of the orchestration server")
	}
	defer s.sys.with(ctx).run("umount", iso)
	sys, err := findSystem(iso)
	if err != nil {
		return err
	}
	version := sysfs(filepath.Join(sys, "version"))
	slot := newSlot()
	tmp := filepath.Join(root, slot+".new")
	defer os.RemoveAll(tmp)
	if err := copySystem(ctx, sys, filepath.Join(iso, "client"), tmp, func(x float64) {
		s.install.step("Copying "+version, 52+x*0.47)
	}); err != nil {
		if isNoSpace(err) {
			return errors.New("there is not enough room on the system drive")
		}
		return err
	}
	if err := os.Rename(tmp, filepath.Join(root, slot)); err != nil {
		return err
	}
	e, err := readEnv(root)
	if err != nil {
		return err
	}
	os.Remove(filepath.Join(s.cfg.DataDir, saveBefore)) // of an update long ago
	return writeEnv(root, bootEnv{"slot": e["slot"], "old": e["old"], "try": slot})
}

// previousVersion makes the next start try the version before this one.
func (s *Server) previousVersion() (version string, err error) {
	if runningSlot() == "" {
		return "", errNotInstalled
	}
	if s.install.get().State == "running" {
		return "", errTaskRuns
	}
	err = s.withMedium(func(root string) error {
		e, err := readEnv(root)
		if err != nil {
			return err
		}
		version = slotVersion(root, e["old"])
		if version == "" {
			return errors.New("there is no earlier version on this drive")
		}
		os.Remove(filepath.Join(s.cfg.DataDir, saveBefore))
		return writeEnv(root, bootEnv{"slot": e["slot"], "old": e["old"], "try": e["old"]})
	})
	return version, err
}

// ---- releases ----

func getURL(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "orchestration-server")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, errors.New("github.com can't be reached. This server needs a router or a second adapter for that, see the Network page. You can also upload the ISO file")
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("github.com answered with %s", res.Status)
	}
	return res, nil
}

func parseRelease(r io.Reader, running string) (*release, error) {
	var in struct {
		Tag    string `json:"tag_name"`
		Body   string `json:"body"`
		Assets []struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(r, 4<<20)).Decode(&in); err != nil {
		return nil, errors.New("github.com sent an answer that is not valid")
	}
	out := &release{Version: in.Tag, Notes: in.Body, Newer: newer(in.Tag, running)}
	for _, a := range in.Assets {
		switch a.Name {
		case isoName:
			out.iso, out.Size = a.URL, a.Size
		case "SHA256SUMS":
			out.sums = a.URL
		}
	}
	if out.iso == "" || out.sums == "" {
		return nil, fmt.Errorf("release %s has no ISO file yet. New releases get it a few minutes after they are published", in.Tag)
	}
	return out, nil
}

// newer compares versions like v1.6.0. Builds between releases, such as
// v1.6.0-3-g1a2b3c4, count as the release that they follow.
func newer(a, b string) bool {
	var x, y [3]int
	if n, _ := fmt.Sscanf(a, "v%d.%d.%d", &x[0], &x[1], &x[2]); n != 3 {
		return false
	}
	fmt.Sscanf(b, "v%d.%d.%d", &y[0], &y[1], &y[2])
	return slices.Compare(x[:], y[:]) > 0
}

func (s *Server) lookForRelease(ctx context.Context) (*release, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := getURL(ctx, releaseURL)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	r, err := parseRelease(res.Body, Version)
	if err != nil {
		return nil, err
	}
	s.relMu.Lock()
	s.latest = r
	s.relMu.Unlock()
	return r, nil
}

// checksum finds a file in the output of sha256sum.
func checksum(r io.Reader, name string) string {
	for sc := bufio.NewScanner(io.LimitReader(r, 1<<20)); sc.Scan(); {
		if f := strings.Fields(sc.Text()); len(f) == 2 && strings.TrimPrefix(f[1], "*") == name && len(f[0]) == 64 {
			return strings.ToLower(f[0])
		}
	}
	return ""
}

func (s *Server) download(ctx context.Context, r *release, file string) error {
	s.install.step("Downloading "+r.Version, 0)
	sums, err := getURL(ctx, r.sums)
	if err != nil {
		return err
	}
	want := checksum(sums.Body, isoName)
	sums.Body.Close()
	if want == "" {
		return errors.New("the release has no checksum for its ISO file")
	}
	res, err := getURL(ctx, r.iso)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	got := sha256.New()
	if err := saveISO(ctx, file, io.TeeReader(res.Body, got), r.Size, func(x float64) { s.install.step("Downloading "+r.Version, x/2) }); err != nil {
		return err
	}
	if hex.EncodeToString(got.Sum(nil)) != want {
		return errors.New("the download is damaged: its checksum is wrong. Try again")
	}
	return nil
}

func saveISO(ctx context.Context, file string, r io.Reader, size int64, percent func(float64)) error {
	f, err := os.Create(file)
	if err != nil {
		return err
	}
	var n int64
	err = pump(ctx, f, r, func(x int64) { n += x; percent(float64(n) / float64(max(size, 1)) * 100) })
	err = errors.Join(err, f.Close())
	if isNoSpace(err) {
		return errors.New("there is not enough room on the system drive")
	}
	if err == nil && n != size {
		return errors.New("the connection ended too early")
	}
	return err
}

// ---- routes ----

const maxISO = 4 << 30

func (s *Server) updateRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("PUT /api/server/update", func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength <= 0 || r.ContentLength > maxISO {
			httpError(w, http.StatusBadRequest, errors.New("this is not an ISO file of the orchestration server"))
			return
		}
		got := make(chan error, 1) // the request has to stay open until the file is here
		err := s.startUpdate(r.Context(), "Update from an uploaded ISO file", func(ctx context.Context, file string) error {
			err := saveISO(ctx, file, r.Body, r.ContentLength, func(x float64) { s.install.step("Uploading", x/2) })
			got <- err
			return err
		})
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		for {
			select {
			case err = <-got:
			case <-time.After(time.Second):
				if s.install.get().State == "running" {
					continue
				}
				err = errors.New(s.install.get().Error) // it failed before it read the file
			}
			break
		}
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, ok)
	})
	mux.HandleFunc("POST /api/server/update-check", func(w http.ResponseWriter, r *http.Request) {
		x, err := s.lookForRelease(r.Context())
		if err != nil {
			httpError(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, x)
	})
	mux.HandleFunc("POST /api/server/update-download", func(w http.ResponseWriter, r *http.Request) {
		s.relMu.Lock()
		x := s.latest
		s.relMu.Unlock()
		err := errors.New("look for a new version first")
		if x != nil {
			err = s.startUpdate(r.Context(), "Update to "+x.Version, func(ctx context.Context, file string) error { return s.download(ctx, x, file) })
		}
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, ok)
	})
	mux.HandleFunc("POST /api/server/update-cancel", func(w http.ResponseWriter, r *http.Request) {
		s.install.cancel()
		writeJSON(w, ok)
	})
	mux.HandleFunc("POST /api/server/update-back", func(w http.ResponseWriter, r *http.Request) {
		v, err := s.previousVersion()
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		s.events.add(r.Context(), 0, "Go back to "+v+" at the next start", nil)
		writeJSON(w, ok)
	})
}
