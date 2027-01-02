package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/image"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Backups of container templates. The disk of a container holds only what
// differs from its template, so it is worth nothing without that. A template
// never changes, so as with root images one checked copy is enough. The copy is
// the same file, and can also be uploaded as a template by hand.

const (
	templatePrefix = "template:"           // names one in a backup: template:<ID>
	templateCopy   = "container-template-" // names of the copies begin with it
)

func (s *State) templateItems() []*RunItem {
	var l []*RunItem
	for _, t := range s.Templates {
		l = append(l, &RunItem{Drive: templatePrefix + t.ID, Name: "Container template " + t.Name, State: proto.JobWaiting})
	}
	return l
}

type templateFile struct {
	image.Info
	Path string
	Size int64
}

// templateCopies lists the copies of templates on a storage, the newest first.
func templateCopies(dir string) ([]templateFile, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	l, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []templateFile
	for _, e := range l {
		if !strings.HasPrefix(e.Name(), templateCopy) || !strings.HasSuffix(e.Name(), ".squashfs") {
			continue
		}
		f := templateFile{Path: e.Name()}
		info, err := root.Open(f.Path + ".json")
		if err != nil {
			continue
		}
		err = json.NewDecoder(io.LimitReader(info, 1<<20)).Decode(&f.Info)
		info.Close()
		fi, serr := root.Stat(f.Path)
		if err != nil || serr != nil || !fi.Mode().IsRegular() || !strings.HasPrefix(f.Source, templatePrefix) {
			continue
		}
		f.Size = fi.Size()
		out = append(out, f)
	}
	slices.SortStableFunc(out, func(a, b templateFile) int { return b.Made.Compare(a.Made) })
	return out, nil
}

// backupTemplate is one item of a schedule.
func (s *Server) backupTemplate(ctx context.Context, x *Schedule, i *RunItem, note func(string)) error {
	st := s.store.Get()
	t := st.template(strings.TrimPrefix(i.Drive, templatePrefix))
	if t == nil {
		return fmt.Errorf("%w: it was deleted meanwhile", errSkipItem)
	}
	for _, id := range []string{x.Storage, t.Storage} {
		to := st.storage(id)
		if to == nil {
			return errors.New("the storage was removed")
		}
		if l := s.storage.Live(id); !l.Online {
			return fmt.Errorf("storage %q is not available: %s", to.Name, l.Error)
		}
	}
	src := filepath.Join(s.cfg.StorageDir, t.Storage, t.File)
	fi, err := os.Stat(src)
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("the file of the template is missing. Put it back from a backup, on the page LXC containers of the server")
	} else if err != nil {
		return err
	}
	dir := filepath.Join(s.cfg.StorageDir, x.Storage)
	old, err := templateCopies(dir)
	if err != nil {
		return err
	}
	for _, f := range old {
		if f.Schedule != x.ID || f.Source != i.Drive {
			continue
		}
		note("Checking the copy from " + f.Made.In(st.zone()).Format("2006-01-02"))
		if err := sameFiles(ctx, src, filepath.Join(dir, f.Path)); err == nil {
			i.File, i.Bytes = f.Path, uint64(f.Size)
			return nil
		} else if ctx.Err() != nil {
			return errRunCanceled
		} else {
			s.events.add(ctx, 0, "Check "+f.Path, fmt.Errorf("%w. A new copy is made", err))
		}
	}
	made := time.Now()
	file := templateCopy + strings.Trim(fileNameRE.ReplaceAllString(t.Name, "-"), "-") + "-" + made.In(st.zone()).Format("20060102-150405") + ".squashfs"
	note("Copying")
	w, err := s.createBackupFile(x.Storage, file, fi.Size())
	if err != nil {
		return err
	}
	defer w.Abort()
	tmp := filepath.Join(dir, w.tmp)
	if err := copyFile(ctx, src, tmp, func(int64) {}); err != nil {
		if ctx.Err() != nil {
			return errRunCanceled
		}
		return err
	}
	if err := w.Commit(); err != nil {
		return err
	}
	if err := s.describeImageCopy(x.Storage, file, image.Info{Client: "Container template", Drive: t.Name, Made: made, Source: i.Drive, Schedule: x.ID}); err != nil {
		s.removeFile(x.Storage, file) // nobody would know what it is
		return err
	}
	i.File, i.Bytes = file, uint64(fi.Size())
	return s.pruneFiles(ctx, x, file, func(root string) ([]string, error) {
		l, err := templateCopies(root)
		st := s.store.Get()
		var out []string
		for _, f := range l {
			// The only copy of a template that still exists is never an old one.
			if f.Schedule == x.ID && (f.Source == i.Drive || st.template(strings.TrimPrefix(f.Source, templatePrefix)) == nil) {
				out = append(out, f.Path)
			}
		}
		return out, err
	})
}

// sameFiles reads both files completely, from the drive.
func sameFiles(ctx context.Context, a, b string) error {
	var f [2]*os.File
	for n, p := range []string{a, b} {
		x, err := os.Open(p)
		if err != nil {
			return err
		}
		defer x.Close()
		unix.Fadvise(int(x.Fd()), 0, 0, unix.FADV_DONTNEED)
		f[n] = x
	}
	x, y := make([]byte, 1<<20), make([]byte, 1<<20)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		n, errA := io.ReadFull(f[0], x)
		m, errB := io.ReadFull(f[1], y)
		for _, err := range []error{errA, errB} {
			if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
				return err
			}
		}
		if !bytes.Equal(x[:n], y[:m]) {
			return errors.New("the copy is not the same as the template")
		}
		if errA != nil {
			return nil
		}
	}
}

// templateBackups lists the copies of a template on the storages of this server.
func (s *Server) templateBackups(t *Template) []imageBackup {
	out := []imageBackup{}
	if t == nil {
		return out
	}
	for _, x := range s.store.Get().Storages {
		if !x.forBackups() || !s.storage.Live(x.ID).Online {
			continue
		}
		l, _ := templateCopies(filepath.Join(s.cfg.StorageDir, x.ID))
		for _, f := range l {
			if f.Source == templatePrefix+t.ID && f.Size == t.Size {
				out = append(out, imageBackup{x.ID, x.Name, f.Path, f.Made, uint64(f.Size)})
			}
		}
	}
	return out
}

// putBackTemplate copies the file of a template back when it is lost, if need
// be to another storage. It never overwrites a file.
func (s *Server) putBackTemplate(ctx context.Context, id, storage, file, place string) error {
	st := s.store.Get()
	t := st.template(id)
	if t == nil {
		return errors.New("that template does not exist any more")
	}
	if !slices.ContainsFunc(s.templateBackups(t), func(b imageBackup) bool { return b.Storage == storage && b.File == file }) {
		return errors.New("that backup is not there any more")
	}
	there := func(storage string) (bool, error) {
		x := st.storage(storage)
		if x == nil {
			return false, errors.New("the storage of the template was removed. Choose another one")
		}
		if l := s.storage.Live(storage); !l.Online {
			return false, fmt.Errorf("storage %q is not available: %s", x.Name, l.Error)
		}
		_, err := os.Stat(filepath.Join(s.cfg.StorageDir, storage, t.File))
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	}
	place = cmp.Or(place, t.Storage)
	if yes, err := there(t.Storage); yes {
		return errors.New("the template is still there, so nothing has to be put back")
	} else if err != nil && place == t.Storage {
		return err
	}
	if yes, err := there(place); err != nil {
		return err
	} else if yes {
		return errors.New("there is already a file with its name in that place")
	}
	key, what := templatePrefix+id, "Put back the container template "+t.Name
	if _, busy := s.puttingBack.LoadOrStore(key, true); busy {
		return errors.New("it is being put back already")
	}
	ctx, task := s.events.begin(values(s.ctx, ctx), 0, what)
	go func() {
		defer s.puttingBack.Delete(key)
		err := func() error {
			w, err := s.createFile(place, path.Clean(t.File), t.Size, false)
			if err != nil {
				return err
			}
			defer w.Abort()
			if err := copyFile(ctx, filepath.Join(s.cfg.StorageDir, storage, file), filepath.Join(w.root.Name(), w.tmp), func(int64) {}); err != nil {
				return err
			}
			if err := w.Commit(); err != nil {
				return err
			}
			return s.store.Update(func(st *State) error {
				t := st.template(id)
				if t == nil {
					return errors.New("the template was deleted meanwhile")
				}
				t.Storage = place
				return nil
			})
		}()
		task.end(err)
		s.changed()
	}()
	return nil
}
