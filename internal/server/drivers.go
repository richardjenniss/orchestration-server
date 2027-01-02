package server

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/inf"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/unattend"
)

// Drivers come from ISO files on a storage. The server picks the folders that
// are needed and hands them out as a zip file: to the client for the CD with
// the answer file, or to the agent in a Windows that is already installed.

// DriverInfo is one .inf file on an ISO.
type DriverInfo struct {
	Folder   string `json:"folder"` // "." for the top
	File     string `json:"file"`
	Name     string `json:"name"`
	Class    string `json:"class"`
	Provider string `json:"provider"`
	Version  string `json:"version"`
	Date     string `json:"date"`
	Storage  bool   `json:"storage"` // Windows may need it to reach its drive

	intel []string
}

const (
	maxInf         = 4 << 20
	maxInfs        = 5000
	maxDriverBytes = 1 << 30 // they end up in the client's memory for a while
)

// scanDrivers lists the drivers for 64-bit Windows below a folder.
func scanDrivers(dir string) ([]DriverInfo, error) {
	out := []DriverInfo{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == dir {
				return err
			}
			return nil
		}
		if !d.Type().IsRegular() || !strings.EqualFold(path.Ext(p), ".inf") {
			return nil
		}
		fi, err := d.Info()
		if err != nil || fi.Size() > maxInf {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		x := inf.Parse(b)
		if x == nil || !x.X64() {
			return nil
		}
		folder, _ := filepath.Rel(dir, filepath.Dir(p))
		out = append(out, DriverInfo{Folder: folder, File: d.Name(), Name: clip(x.Name, 200), Class: clip(x.Class, 60), Provider: clip(x.Provider, 100),
			Version: clip(x.Version, 60), Date: x.Date, Storage: x.Storage(), intel: x.IntelIDs})
		if len(out) >= maxInfs {
			return fs.SkipAll
		}
		return nil
	})
	return out, err
}

// virtioSystems names the folders on the VirtIO ISO for a version of Windows,
// the best one first.
func virtioSystems(build int, server bool) []string {
	l := []string{"w10", "2k16"}
	if server {
		l = []string{"2k25", "2k22", "2k19", "2k16"}
		for _, x := range []struct {
			build int
			skip  int
		}{{26100, 0}, {20348, 1}, {17763, 2}, {0, 3}} {
			if build >= x.build {
				return l[x.skip:]
			}
		}
	}
	if build >= 22000 {
		return append([]string{"w11"}, l...)
	}
	return l
}

// virtioDrivers are those that QEMU has devices for, or that help a VM.
var virtioDrivers = []string{"viostor", "vioscsi", "NetKVM", "Balloon", "vioserial", "viorng", "viogpudo", "vioinput", "viofs", "pvpanic", "smbus", "qemufwcfg"}

// virtioFolders finds the folders on the VirtIO ISO for a version of Windows.
func virtioFolders(dir string, build int, server bool) ([]string, error) {
	var out []string
	for _, n := range virtioDrivers {
		for _, sys := range virtioSystems(build, server) {
			f := n + "/" + sys + "/amd64"
			if l, _ := filepath.Glob(filepath.Join(dir, n, sys, "amd64", "*.inf")); len(l) > 0 {
				out = append(out, f)
				break
			}
		}
	}
	if !slices.ContainsFunc(out, func(f string) bool { return strings.HasPrefix(f, "viostor/") }) {
		return nil, errors.New("the VirtIO ISO has no drivers for this version of Windows")
	}
	return out, nil
}

// fitting turns a choice of folders into what is there. No folders means all.
func fitting(l []DriverInfo, folders []string) (out []DriverInfo, err error) {
	if len(folders) == 0 {
		if len(l) == 0 {
			return nil, errors.New("there are no drivers for 64-bit Windows on this ISO. Setup needs .inf files")
		}
		return l, nil
	}
	for _, f := range folders {
		n := len(out)
		for _, d := range l {
			if d.Folder == f {
				out = append(out, d)
			}
		}
		if n == len(out) {
			return nil, fmt.Errorf("the folder %s with drivers is not on the ISO any more", f)
		}
	}
	return out, nil
}

// roots leaves out folders that are inside others, which are packed with
// everything below them.
func roots(l []DriverInfo) []string {
	var out []string
	for _, d := range l {
		if !slices.Contains(out, d.Folder) {
			out = append(out, d.Folder)
		}
	}
	slices.Sort(out)
	all := slices.Clone(out)
	return slices.DeleteFunc(out, func(f string) bool {
		return slices.ContainsFunc(all, func(x string) bool { return x != f && x != "." && strings.HasPrefix(f, x+"/") })
	})
}

// packFolders adds folders to a zip file under short names, because Windows has
// limits for long ones. Files directly at the top of an ISO go without its folders.
func packFolders(z *zip.Writer, dir string, folders []string, left *int64, next *int) error {
	for _, f := range folders {
		base := filepath.Join(dir, filepath.FromSlash(f))
		name := strconv.Itoa(*next)
		*next++
		if err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if f == "." && p != base {
					return fs.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() || strings.EqualFold(path.Ext(p), ".pdb") || f == "." && strings.EqualFold(path.Ext(p), ".iso") {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				return err
			}
			if *left -= fi.Size(); *left < 0 {
				return errTooManyDrivers
			}
			if z == nil { // only adds up
				return nil
			}
			rel, _ := filepath.Rel(base, p)
			w, err := z.Create(name + "/" + filepath.ToSlash(rel))
			if err != nil {
				return err
			}
			r, err := os.Open(p)
			if err != nil {
				return err
			}
			defer r.Close()
			_, err = io.Copy(w, r)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

var errTooManyDrivers = errors.New("the chosen drivers are larger than 1 GB. Choose only those that this PC needs")

// driverPick is one ISO and the folders to take from it.
type driverPick struct {
	iso     *proto.ISORef
	folders []string
	virtio  bool // pick the folders for this version of Windows
	build   int
	server  bool
}

// resolve opens the ISO and returns the folders to pack and what they hold.
func (p *driverPick) resolve(dir string) ([]string, []DriverInfo, error) {
	if p.virtio {
		l, err := virtioFolders(dir, p.build, p.server)
		return l, nil, err
	}
	all, err := scanDrivers(dir)
	if err != nil {
		return nil, nil, err
	}
	l, err := fitting(all, p.folders)
	return roots(l), l, err
}

// checkDrivers makes sure that the drivers can be handed out, and returns the
// Intel devices that they support.
func (s *Server) checkDrivers(picks []driverPick) (intel []string, err error) {
	left := int64(maxDriverBytes)
	n := 0
	for _, p := range picks {
		if err := s.withISO(*p.iso, func(dir string) error {
			f, l, err := p.resolve(dir)
			if err != nil {
				return err
			}
			for _, d := range l {
				intel = append(intel, d.intel...)
			}
			return packFolders(nil, dir, f, &left, &n)
		}); err != nil {
			return nil, err
		}
	}
	slices.Sort(intel)
	return slices.Compact(intel), nil
}

func (s *Server) sendDrivers(w http.ResponseWriter, picks []driverPick) {
	w.Header().Set("Content-Type", "application/zip")
	z := zip.NewWriter(w)
	left, n := int64(maxDriverBytes), 0
	for _, p := range picks {
		if err := s.withISO(*p.iso, func(dir string) error {
			f, _, err := p.resolve(dir)
			if err != nil {
				return err
			}
			return packFolders(z, dir, f, &left, &n)
		}); err != nil {
			if n == 0 {
				w.Header().Del("Content-Type")
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			panic(http.ErrAbortHandler) // a zip file without its end is not accepted
		}
	}
	z.Close()
}

// ---- the VirtIO drivers ----

var virtioRE = regexp.MustCompile(`(?i)^virtio-win(?:[-_]([0-9.]+(?:-[0-9]+)?))?.*\.iso$`)

// VirtIOView is the ISO with the VirtIO drivers, if the server has one.
type VirtIOView struct {
	ISO      *proto.ISORef  `json:"iso"`
	Version  string         `json:"version"`
	Download *linuxDownload `json:"download"`
}

// virtio finds the newest ISO with the VirtIO drivers on any storage. It can
// come from the download or from an upload, so only its name counts.
func (s *Server) virtio() (ref *proto.ISORef, version string) {
	for _, st := range s.store.Get().Storages {
		for _, f := range s.storage.Live(st.ID).ISOs {
			m := virtioRE.FindStringSubmatch(path.Base(f.Path))
			if m == nil {
				continue
			}
			if ref == nil || newerVersion(m[1], version) {
				ref, version = &proto.ISORef{Storage: st.ID, Path: f.Path}, m[1]
			}
		}
	}
	return ref, version
}

func newerVersion(a, b string) bool {
	split := func(s string) []string {
		return strings.FieldsFunc(s, func(r rune) bool { return r == '.' || r == '-' })
	}
	x, y := split(a), split(b)
	for i := range min(len(x), len(y)) {
		n, _ := strconv.Atoi(x[i])
		m, _ := strconv.Atoi(y[i])
		if n != m {
			return n > m
		}
	}
	return len(x) > len(y)
}

var (
	virtioURL    = "https://fedorapeople.org/groups/virt/virtio-win/direct-downloads/stable-virtio/virtio-win.iso"
	driverFolder = "drivers" // on the storage
	errNoVirtIO  = errors.New("this server does not have the VirtIO drivers yet. Get them under Deployments, Windows 11, on the server")
)

// downloadVirtIO gets the ISO from the project that makes the drivers. It has
// no checksum file. Windows checks the signature of every driver.
func (s *Server) downloadVirtIO(ctx context.Context, storage string) (string, error) {
	r, err := fetch(ctx, virtioURL)
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	name := path.Base(r.Request.URL.Path) // after the redirect it has the version
	if !virtioRE.MatchString(name) {
		name = "virtio-win.iso"
	}
	m := virtioRE.FindStringSubmatch(name)
	p := path.Join(driverFolder, name)
	s.virtioGet.set(func(d *linuxDownload) { d.File, d.Version, d.Total = p, m[1], r.ContentLength })
	out, err := s.createFile(storage, p, max(0, r.ContentLength), true)
	if err != nil {
		return "", err
	}
	defer out.Abort()
	head := &headWriter{}
	n, err := io.CopyBuffer(struct{ io.Writer }{io.MultiWriter(out, head, counter(func(n int) {
		s.virtioGet.set(func(d *linuxDownload) { d.Done += int64(n) })
	}))}, struct{ io.Reader }{r.Body}, make([]byte, 1<<20))
	if err != nil {
		return "", fmt.Errorf("the download stopped: %w", err)
	}
	if r.ContentLength > 0 && n != r.ContentLength || len(head.b) < 0x8006 || string(head.b[0x8001:0x8006]) != "CD001" {
		return "", errors.New("what was downloaded is not an ISO file. Nothing was kept")
	}
	return "", out.Commit()
}

// headWriter keeps the start of what is written.
type headWriter struct{ b []byte }

func (h *headWriter) Write(b []byte) (int, error) {
	if n := 0x8006 - len(h.b); n > 0 {
		h.b = append(h.b, b[:min(n, len(b))]...)
	}
	return len(b), nil
}

// ---- for installations ----

// driverPicks are the drivers that an answer file asks for.
func (s *Server) driverPicks(o *unattend.Options) ([]driverPick, error) {
	var out []driverPick
	if o.VirtIO {
		ref, _ := s.virtio()
		if ref == nil {
			return nil, fmt.Errorf("the answer file includes the VirtIO drivers, but %w", errNoVirtIO)
		}
		build, _ := strconv.Atoi(o.Image.Build)
		out = append(out, driverPick{iso: ref, virtio: true, build: build, server: o.IsServer()})
	}
	return append(out, picksOf(o.Drivers)...), nil
}

func picksOf(l []unattend.DriverSet) []driverPick {
	var out []driverPick
	for _, d := range l {
		out = append(out, driverPick{iso: d.ISO, folders: d.Folders})
	}
	return out
}

// handleInstallDrivers gives a client the drivers for the installation that
// it runs: those of the answer file, or the ones chosen during the pause.
func (s *Server) handleInstallDrivers(w http.ResponseWriter, r *http.Request) {
	t, st := bearer(r), s.store.Get()
	l := st.machines()
	i := slices.IndexFunc(l, func(c *Client) bool { return tokenRE.MatchString(t) && c.Token == t })
	if i < 0 {
		http.Error(w, "unknown key", http.StatusForbidden)
		return
	}
	d := l[i].Deploy
	if d == nil || d.linux() || d.Stage != DeployInstalling || d.ID != r.URL.Query().Get("id") {
		http.Error(w, "no installation runs on this client", http.StatusConflict)
		return
	}
	var picks []driverPick
	var err error
	if r.URL.Query().Get("more") != "" {
		picks = picksOf(d.MoreDrivers)
	} else if a := st.answer(d.Answer); a == nil {
		err = errors.New("the answer file was removed")
	} else {
		picks, err = s.driverPicks(&a.Options)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	s.sendDrivers(w, picks)
}

// handleWinVirtIO gives a PC the VirtIO drivers for its version of Windows.
func (s *Server) handleWinVirtIO(w http.ResponseWriter, r *http.Request) {
	t := bearer(r)
	if !tokenRE.MatchString(t) || !slices.ContainsFunc(s.store.Get().Clients, func(c *Client) bool { return c.Windows != nil && c.Windows.Token == t }) {
		http.Error(w, "unknown key", http.StatusForbidden)
		return
	}
	ref, _ := s.virtio()
	if ref == nil {
		http.Error(w, errNoVirtIO.Error(), http.StatusNotFound)
		return
	}
	build, _ := strconv.Atoi(r.FormValue("build"))
	s.sendDrivers(w, []driverPick{{iso: ref, virtio: true, build: build, server: r.FormValue("server") == "1"}})
}

// handleContinue ends the pause of an installation.
func (s *Server) handleContinue(w http.ResponseWriter, r *http.Request) {
	id, found := s.pathClient(w, r)
	if !found {
		return
	}
	var in struct {
		Drivers []unattend.DriverSet `json:"drivers"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	d := s.store.Get().client(id).Deploy
	if d == nil || d.linux() || d.Stage != DeployInstalling || !d.Paused {
		httpError(w, http.StatusConflict, errors.New("no installation is paused on this client"))
		return
	}
	err := unattend.CheckDrivers(in.Drivers)
	var vmd []string
	if err == nil {
		vmd, err = s.checkDrivers(picksOf(in.Drivers))
	}
	if err == nil {
		err = s.updateDeploy(id, d.ID, func(_ *Client, d *Deploy) error { d.MoreDrivers, d.Paused = in.Drivers, false; return nil })
	}
	if err != nil {
		httpError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.command(r.Context(), id, "Continue Windows Setup", proto.CmdInstallContinue, proto.InstallContinue{ID: d.ID, Drivers: len(in.Drivers) > 0, VMD: append(vmd, d.VMD...)}, 3*time.Minute); err != nil {
		s.updateDeploy(id, d.ID, func(_ *Client, d *Deploy) error { d.Paused = d.Stage == DeployInstalling; return nil })
		httpError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) driverRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("POST /api/clients/{id}/windows/virtio", s.handlePrepareVirtIO)
	mux.HandleFunc("GET /api/windows/drivers", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var l []DriverInfo
		err := s.withISO(proto.ISORef{Storage: q.Get("storage"), Path: q.Get("path")}, func(dir string) (err error) { l, err = scanDrivers(dir); return err })
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, l)
	})
	mux.HandleFunc("POST /api/windows/virtio/download", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Storage string `json:"storage"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		if err := s.startDownload(r.Context(), &s.virtioGet, linuxDownload{System: "virtio", Storage: in.Storage}, "Download the VirtIO drivers",
			func(ctx context.Context) (string, error) { return s.downloadVirtIO(ctx, in.Storage) }); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, ok)
	})
	mux.HandleFunc("DELETE /api/windows/virtio/download", func(w http.ResponseWriter, r *http.Request) {
		s.virtioGet.cancel()
		writeJSON(w, ok)
	})
	mux.HandleFunc("POST /api/clients/{id}/windows/continue", s.handleContinue)
}
