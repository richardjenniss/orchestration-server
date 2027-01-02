package server

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Files on a storage: browse, upload, delete. Storages are mounted read-only.
// Whoever writes holds the storage for that time, see hold.

// ---- writing ----

// hold makes a storage writable until release is called as often. It is used
// for uploads and for the shares that clients write backups to.
func (g *storageManager) hold(st *Storage) error {
	g.writeMu.Lock()
	defer g.writeMu.Unlock()
	if g.holds[st.ID] == 0 {
		if err := g.remount(st, "rw"); err != nil {
			return err
		}
	}
	g.holds[st.ID]++
	return nil
}

// adopt counts a storage that an earlier run of this program left writable.
func (g *storageManager) adopt(id string) {
	g.writeMu.Lock()
	defer g.writeMu.Unlock()
	g.holds[id]++
}

func (g *storageManager) release(st *Storage) error {
	g.writeMu.Lock()
	defer g.writeMu.Unlock()
	if g.holds[st.ID] > 1 {
		g.holds[st.ID]--
		return nil
	}
	delete(g.holds, st.ID)
	g.sys.run("sync", "-f", filepath.Join(g.base, st.ID))
	return g.remount(st, "ro")
}

func (g *storageManager) held(id string) bool { return g.holdCount(id) > 0 }

func (g *storageManager) holdCount(id string) int {
	g.writeMu.Lock()
	defer g.writeMu.Unlock()
	return g.holds[id]
}

func (g *storageManager) remount(st *Storage, mode string) error {
	dir := filepath.Join(g.base, st.ID)
	if g.sys.Dev {
		return nil
	}
	if st.Kind != "usb" {
		return mountShare(MountSource(st), dir, "remount,"+mode)
	}
	if _, err := g.sys.run("mount", "-o", "remount,"+mode, dir); err != nil {
		if mode == "ro" {
			return err
		}
		return errors.New("this server can't write to the storage. Use Check on the Storage page to repair the drive. If it came from a Windows PC, shut that PC down fully first")
	}
	return nil
}

var (
	errNoFile      = errors.New("that file is not there any more")
	errFileExists  = errors.New("a file with that name is already there")
	errStorageFull = errors.New("there is not enough free space on the storage")
)

const (
	uploadPrefix = ".orch-upload-" // of files that are not complete yet
	syncEvery    = 64 << 20
	maxFAT       = 1<<32 - 1 // the largest file on FAT32
)

// storageWriter writes one file. It shows up under its name only after Commit.
type storageWriter struct {
	s     *Server
	st    *Storage
	root  *os.Root
	f     *os.File
	tmp   string
	path  string
	dirty int64
	done  bool
}

// createFile starts a new file on a storage. Folders in the path are made.
// size may be 0 when it is unknown. Always call Abort in the end: after Commit
// it does nothing.
//
//	w, err := s.createFile(id, "linux/debian.iso", size, false)
//	if err != nil { return err }
//	defer w.Abort()
//	if _, err := io.Copy(w, src); err != nil { return err }
//	return w.Commit()
func (s *Server) createFile(id, p string, size int64, replace bool) (*storageWriter, error) {
	if st := s.store.Get().storage(id); st != nil && !st.forFiles() {
		return nil, fmt.Errorf("storage %q is only for backups", st.Name)
	}
	return s.newFile(id, p, size, replace)
}

// createBackupFile is createFile for a storage that is for backups.
func (s *Server) createBackupFile(id, p string, size int64) (*storageWriter, error) {
	if st := s.store.Get().storage(id); st != nil && !st.forBackups() {
		return nil, fmt.Errorf("storage %q is not for backups", st.Name)
	}
	return s.newFile(id, p, size, false)
}

func (s *Server) newFile(id, p string, size int64, replace bool) (*storageWriter, error) {
	if err := checkFilePath(p); err != nil {
		return nil, err
	}
	st := s.store.Get().storage(id)
	if st == nil {
		return nil, errors.New("that storage is not there any more")
	}
	if l := s.storage.Live(id); !l.Online {
		return nil, fmt.Errorf("storage %q is not available: %s", st.Name, l.Error)
	}
	dir := filepath.Join(s.cfg.StorageDir, id)
	if _, free := diskSpace(dir); size > 0 && uint64(size) > free {
		return nil, errStorageFull
	}
	if size > maxFAT && isFAT(dir) {
		return nil, errors.New("this drive has the FAT32 format, which can't hold files of 4 GB or more")
	}
	if err := s.storage.hold(st); err != nil {
		return nil, err
	}
	w := &storageWriter{s: s, st: st, path: p}
	err := w.open(dir, replace)
	if err != nil {
		w.Abort()
		return nil, writeError(err)
	}
	return w, nil
}

func (w *storageWriter) open(dir string, replace bool) error {
	var err error
	if w.root, err = os.OpenRoot(dir); err != nil {
		return err
	}
	// Linux would allow both a.iso and A.iso, which Windows then can't tell apart.
	parts := strings.Split(w.path, "/")
	for i := range parts {
		n := foldName(w.root, path.Join(parts[:i]...), parts[i])
		if n == "" {
			break
		}
		parts[i] = n
	}
	w.path = strings.Join(parts, "/")
	switch fi, err := w.root.Stat(w.path); {
	case err == nil && fi.IsDir():
		return errors.New("there is a folder with that name")
	case err == nil && !replace:
		return errFileExists
	}
	parent := path.Dir(w.path)
	if parent != "." {
		if err := w.root.MkdirAll(parent, 0o755); err != nil {
			return err
		}
	}
	age := 24 * time.Hour // on a NAS, another server may be uploading
	if w.st.Kind == "usb" && w.s.storage.holdCount(w.st.ID) == 1 {
		age = 0
	}
	cleanUploads(w.root, parent, age)
	w.tmp = path.Join(parent, uploadPrefix+randomHex(6))
	w.f, err = w.root.OpenFile(w.tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	return err
}

// foldName finds a name in a folder without regard to upper and lower case.
func foldName(root *os.Root, dir, name string) string {
	if dir == "" {
		dir = "."
	}
	if _, err := root.Lstat(path.Join(dir, name)); err == nil {
		return name
	}
	d, err := root.Open(dir)
	if err != nil {
		return ""
	}
	defer d.Close()
	l, _ := d.Readdirnames(-1)
	if i := slices.IndexFunc(l, func(n string) bool { return strings.EqualFold(n, name) }); i >= 0 {
		return l[i]
	}
	return ""
}

// cleanUploads removes what a power cut left behind.
func cleanUploads(root *os.Root, dir string, age time.Duration) {
	d, err := root.Open(dir)
	if err != nil {
		return
	}
	defer d.Close()
	l, _ := d.Readdir(-1)
	for _, fi := range l {
		if strings.HasPrefix(fi.Name(), uploadPrefix) && time.Since(fi.ModTime()) >= age {
			root.Remove(path.Join(dir, fi.Name()))
		}
	}
}

func (w *storageWriter) Write(b []byte) (int, error) {
	n, err := w.f.Write(b)
	// Without this, gigabytes pile up in memory and the progress is a lie.
	if w.dirty += int64(n); err == nil && w.dirty >= syncEvery {
		w.dirty = 0
		err = w.f.Sync()
	}
	return n, writeError(err)
}

// Commit makes the file complete and visible, replacing an older one.
func (w *storageWriter) Commit() error {
	err := w.f.Sync()
	if cerr := w.f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = w.root.Rename(w.tmp, w.path)
	}
	if err != nil {
		w.Abort()
		return writeError(err)
	}
	w.tmp = ""
	return w.end()
}

// Abort drops the file. After Commit it does nothing.
func (w *storageWriter) Abort() { w.end() }

func (w *storageWriter) end() error {
	if w.done {
		return nil
	}
	w.done = true
	if w.f != nil {
		w.f.Close()
	}
	if w.root != nil {
		if w.tmp != "" {
			w.root.Remove(w.tmp)
		}
		w.root.Close()
	}
	err := w.s.storage.release(w.st)
	w.s.storage.Kick()
	return err
}

// writeError replaces the system's words for the two usual problems.
func writeError(err error) error {
	switch {
	case err == nil:
		return nil
	case isNoSpace(err):
		return errStorageFull
	case errors.Is(err, os.ErrPermission), isReadOnly(err):
		return errors.New("this server is not allowed to write to the storage")
	}
	return err
}

// deleteFile removes one file that nobody needs, or an empty folder.
func (s *Server) deleteFile(id, p string) error {
	if what := s.store.Get().ownVolume(id, p); what != "" {
		return fmt.Errorf("it is %s. Delete it on the Root images page", what)
	}
	return s.removeFile(id, p)
}

func (s *Server) removeFile(id, p string) error {
	if !filepath.IsLocal(p) || path.Clean(p) != p || p == "." || hiddenPath(p) {
		return errors.New("that is not a file on this storage")
	}
	st := s.store.Get()
	x := st.storage(id)
	if x == nil {
		return errors.New("that storage is not there any more")
	}
	if l := s.storage.Live(id); !l.Online {
		return errors.New("the storage is not available: " + l.Error)
	}
	for _, c := range st.machines() {
		if c.usesFile(id, p) {
			return fmt.Errorf("a VM or container of %s still uses this file", c.who())
		}
	}
	if v := st.serviceFile(id, p); v != "" {
		return fmt.Errorf("it is the disk of %s on this server", v)
	}
	if t := st.templateOn(id, p); t != "" {
		return fmt.Errorf("it belongs to the container template %q. Delete that instead", t)
	}
	for _, a := range st.Answers {
		if !a.Draft && a.Options.ISO.Storage == id && a.Options.ISO.Path == p {
			return fmt.Errorf("the answer file %q still uses this file", a.Name)
		}
	}
	if st.Software != nil {
		for _, k := range st.Software.Packages {
			if slices.Contains(k.Files, proto.WinFile{Storage: id, Path: p}) {
				return fmt.Errorf("the package %q still uses this file", k.Name)
			}
		}
	}
	if err := s.storage.hold(x); err != nil {
		return err
	}
	root, err := os.OpenRoot(filepath.Join(s.cfg.StorageDir, id))
	if err == nil {
		err = root.Remove(p)
		root.Close()
	}
	rerr := s.storage.release(x)
	s.storage.Kick()
	if errors.Is(err, os.ErrNotExist) {
		return errNoFile
	}
	if isNotEmpty(err) {
		return errors.New("only an empty folder can be deleted")
	}
	if err != nil {
		return writeError(err)
	}
	return rerr
}

// checkFilePath accepts only names that Windows can use too.
func checkFilePath(p string) error {
	if len(p) > 400 || !filepath.IsLocal(p) || path.Clean(p) != p {
		return errors.New("the file name is not valid")
	}
	for _, n := range strings.Split(p, "/") {
		base, _, _ := strings.Cut(strings.ToUpper(n), ".")
		switch {
		case n == "" || n == "." || len(n) > 200:
			return errors.New("the file name is empty or too long")
		case hidden(n):
			return errors.New("the file name can't start with a dot or a dollar sign")
		case strings.ContainsAny(n, `<>:"|?*\`) || strings.ContainsFunc(n, func(r rune) bool { return r < 32 || r == 127 || r == '\uFFFD' }):
			return errors.New(`the file name can't contain < > : " | ? * or \`)
		case strings.HasSuffix(n, ".") || strings.HasSuffix(n, " ") || strings.HasPrefix(n, " "):
			return errors.New("the file name can't end with a dot, or start or end with a space")
		case slices.Contains([]string{"CON", "PRN", "AUX", "NUL"}, base) || len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '0' && base[3] <= '9':
			return errors.New("Windows doesn't allow that file name")
		}
	}
	return nil
}

func hidden(n string) bool {
	return strings.HasPrefix(n, ".") || strings.HasPrefix(n, "$") || n == "System Volume Information"
}

func hiddenPath(p string) bool { return slices.ContainsFunc(strings.Split(p, "/"), hidden) }

// ---- reading ----

type FileEntry struct {
	Name     string    `json:"name"`
	Dir      bool      `json:"dir"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
}

const maxEntries = 5000

// listFolder lists one folder of a storage, folders first. p is "" for the top.
func (s *Server) listFolder(id, p string) ([]FileEntry, error) {
	if l := s.storage.Live(id); !l.Online {
		if l.Error == "" {
			l.Error = "it was not checked yet"
		}
		return nil, errors.New("the storage is not available: " + l.Error)
	}
	if p == "" {
		p = "."
	}
	if !filepath.IsLocal(p) || p != "." && hiddenPath(p) {
		return nil, os.ErrNotExist
	}
	type result struct {
		l   []FileEntry
		err error
	}
	ch := make(chan result, 1) // a NAS that hangs must not hold up the web interface
	go func() {
		l, err := readFolder(filepath.Join(s.cfg.StorageDir, id), p)
		ch <- result{l, err}
	}()
	select {
	case r := <-ch:
		return r.l, r.err
	case <-time.After(20 * time.Second):
		return nil, errors.New("the storage stopped answering")
	}
}

func readFolder(dir, p string) ([]FileEntry, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	d, err := root.Open(p)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	l, err := d.Readdir(maxEntries)
	if err != nil && err != io.EOF {
		return nil, err
	}
	out := []FileEntry{}
	for _, fi := range l {
		if !hidden(fi.Name()) && (fi.IsDir() || fi.Mode().IsRegular()) {
			e := FileEntry{Name: fi.Name(), Dir: fi.IsDir(), Modified: fi.ModTime()}
			if !e.Dir {
				e.Size = fi.Size()
			}
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b FileEntry) int {
		if a.Dir != b.Dir {
			if a.Dir {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return out, nil
}

// fileURL is a link that works for this one file, without a sign-in and over
// plain HTTP, for iPXE, installers and the like. It supports ranges.
func (s *State) fileURL(storage, p string) string {
	u := url.URL{Scheme: "http", Host: s.Settings.IP(), Path: "/iso/" + isoToken(s.Secret, storage, p) + "/" + storage + "/" + p}
	return u.String()
}

// ---- routes ----

func (s *Server) fileRoutes(mux *http.ServeMux) {
	known := func(w http.ResponseWriter, r *http.Request) (id, p string, ok bool) {
		id, p = r.PathValue("id"), strings.Trim(r.URL.Query().Get("path"), "/")
		if s.store.Get().storage(id) == nil {
			httpError(w, http.StatusNotFound, errors.New("no such storage"))
			return "", "", false
		}
		return id, p, true
	}
	mux.HandleFunc("GET /api/storages/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		id, p, ok := known(w, r)
		if !ok {
			return
		}
		l, err := s.listFolder(id, p)
		if errors.Is(err, os.ErrNotExist) {
			httpError(w, http.StatusNotFound, errors.New("that folder is not there any more"))
			return
		}
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]any{"path": p, "entries": l})
	})
	// The body is the file itself. ?replace=1 overwrites an older one.
	mux.HandleFunc("PUT /api/storages/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		id, p, ok := known(w, r)
		if !ok {
			return
		}
		f, err := s.createFile(id, p, max(r.ContentLength, 0), r.URL.Query().Get("replace") != "")
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		defer f.Abort()
		if _, err := io.CopyBuffer(struct{ io.Writer }{f}, r.Body, make([]byte, 1<<20)); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		if err := f.Commit(); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		s.events.add(r.Context(), 0, "Uploaded "+f.path+" to "+f.st.Name, nil)
		writeJSON(w, map[string]string{"path": f.path})
	})
	// A browser can't show our error while it is still sending a large file,
	// so it asks first whether the upload would work.
	mux.HandleFunc("POST /api/storages/{id}/upload-check", func(w http.ResponseWriter, r *http.Request) {
		id, _, ok := known(w, r)
		var in struct {
			Path string `json:"path"`
			Size int64  `json:"size"`
		}
		if !ok || !readJSON(w, r, &in) {
			return
		}
		f, err := s.createFile(id, in.Path, in.Size, false)
		if err != nil && !errors.Is(err, errFileExists) {
			httpError(w, http.StatusConflict, err)
			return
		}
		if f != nil {
			f.Abort()
		}
		writeJSON(w, map[string]bool{"exists": err != nil})
	})
	mux.HandleFunc("DELETE /api/storages/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		id, p, ok := known(w, r)
		if !ok {
			return
		}
		x := s.store.Get().storage(id)
		if err := s.deleteFile(id, p); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		s.events.add(r.Context(), 0, "Deleted "+p+" from "+x.Name, nil)
		writeJSON(w, map[string]bool{"ok": true})
	})
}

func isFAT(dir string) bool {
	var fs syscall.Statfs_t
	return syscall.Statfs(dir, &fs) == nil && fs.Type == 0x4d44
}
