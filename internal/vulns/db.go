// Package vulns finds out which known flaws the software of a machine has, by
// comparing versions with public lists. It never touches the machine.
package vulns

import (
	"archive/zip"
	"cmp"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// DB is the folder with what is needed of the public lists.
type DB struct {
	Dir string
	mu  sync.RWMutex // held for reading during a check
}

// Names of its files. NVD has one for each year, and one with what changed since.
const (
	FileChanges   = "nvd-changes.gz"
	FileKEV       = "exploited.gz"
	FileLifetimes = "lifetimes.gz"
	fileInfo      = "info.json"
)

func FileYear(y int) string { return fmt.Sprintf("nvd-%d.gz", y) }

var fileRE = regexp.MustCompile(`^(nvd-(\d{4}|changes)|linux-[a-z-]+|exploited|lifetimes)\.gz$`)

// Info says how old a file is.
type Info struct {
	Date    time.Time `json:"date"`    // of what is in it
	Checked time.Time `json:"checked"` // the last time that it was known to be the newest
	Count   int       `json:"count"`
	Tag     string    `json:"tag,omitempty"` // of the download, to see whether there is a new one
}

// Info lists the files that are there.
func (d *DB) Info() map[string]Info {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.info()
}

func (d *DB) info() map[string]Info {
	out := map[string]Info{}
	b, err := os.ReadFile(filepath.Join(d.Dir, fileInfo))
	if err != nil || json.Unmarshal(b, &out) != nil {
		return map[string]Info{}
	}
	for n := range out {
		if _, err := os.Stat(filepath.Join(d.Dir, n)); err != nil {
			delete(out, n)
		}
	}
	return out
}

func (d *DB) setInfo(f func(map[string]Info)) error {
	m := d.info()
	f(m)
	b, err := json.MarshalIndent(m, "", " ")
	if err != nil {
		return err
	}
	t := filepath.Join(d.Dir, ".info")
	if err := os.WriteFile(t, b, 0o600); err != nil {
		return err
	}
	return os.Rename(t, filepath.Join(d.Dir, fileInfo))
}

// Touch notes that a file is still the newest.
func (d *DB) Touch(name string, at time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.setInfo(func(m map[string]Info) {
		if i, ok := m[name]; ok {
			i.Checked = at
			m[name] = i
		}
	})
}

// Size is what all files need on the drive.
func (d *DB) Size() (n int64) {
	l, _ := os.ReadDir(d.Dir)
	for _, e := range l {
		if i, err := e.Info(); err == nil {
			n += i.Size()
		}
	}
	return n
}

// Put replaces a file with what f writes. Nothing changes when that fails.
func (d *DB) Put(name string, f func(io.Writer) (Info, error)) error {
	return d.PutAll([]string{name}, func(w []io.Writer) ([]Info, error) {
		i, err := f(w[0])
		return []Info{i}, err
	})
}

// PutAll replaces several files together.
func (d *DB) PutAll(names []string, f func([]io.Writer) ([]Info, error)) (err error) {
	if err := os.MkdirAll(d.Dir, 0o700); err != nil {
		return err
	}
	var files []*os.File
	var zips []*gzip.Writer
	var to []io.Writer
	defer func() {
		for _, t := range files {
			t.Close()
			os.Remove(t.Name())
		}
	}()
	for _, n := range names {
		if !fileRE.MatchString(n) {
			return errors.New("no such list")
		}
		t, err := os.CreateTemp(d.Dir, ".new-")
		if err != nil {
			return err
		}
		z := gzip.NewWriter(t)
		files, zips, to = append(files, t), append(zips, z), append(to, z)
	}
	info, err := f(to)
	if err != nil {
		return err
	}
	for i, t := range files {
		if err := errors.Join(zips[i].Close(), t.Sync(), t.Close()); err != nil {
			return fmt.Errorf("the lists could not be saved: %w", err)
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, t := range files {
		if err := os.Rename(t.Name(), filepath.Join(d.Dir, names[i])); err != nil {
			return err
		}
	}
	return d.setInfo(func(m map[string]Info) {
		for i, n := range names {
			m[n] = info[i]
		}
	})
}

// Remove deletes files that are not needed any more.
func (d *DB) Remove(names ...string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, n := range names {
		if err := os.Remove(filepath.Join(d.Dir, n)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return d.setInfo(func(m map[string]Info) {})
}

func (d *DB) read(name string, f func(io.Reader) error) error {
	t, err := os.Open(filepath.Join(d.Dir, name))
	if err != nil {
		return err
	}
	defer t.Close()
	z, err := gzip.NewReader(t)
	if err == nil {
		err = f(z)
	}
	if err != nil {
		return fmt.Errorf("the saved list %s can't be read. Load it again: %w", name, err)
	}
	return nil
}

func (d *DB) readJSON(name string, to any) error {
	err := d.read(name, func(r io.Reader) error { return json.NewDecoder(r).Decode(to) })
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Merge adds what changed to the list of changes. An entry that is in both is taken from r.
func (d *DB) Merge(r io.Reader, at time.Time) (n int, err error) {
	fresh := map[string]string{}
	var order []string
	var b strings.Builder
	count, newest, err := ConvertNVD(r, &b)
	if err != nil {
		return 0, err
	}
	keep := func(head, body []byte) error {
		id, _, _ := strings.Cut(string(head), "|")
		if _, ok := fresh[id]; !ok {
			order = append(order, id)
			fresh[id] = string(head) + "\t" + string(body)
		}
		return nil
	}
	if err := lines(strings.NewReader(b.String()), keep); err != nil {
		return 0, err
	}
	b.Reset()
	d.mu.RLock()
	err = d.read(FileChanges, func(r io.Reader) error { return lines(r, keep) })
	d.mu.RUnlock()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	slices.Sort(order)
	return count, d.Put(FileChanges, func(w io.Writer) (Info, error) {
		for _, id := range order {
			if _, err := io.WriteString(w, fresh[id]); err != nil {
				return Info{}, err
			}
		}
		return Info{Date: nvdTime(newest), Checked: at, Count: len(order)}, nil
	})
}

func nvdTime(s string) time.Time {
	t, _ := time.Parse("2006-01-02T15:04:05", strings.SplitN(s, ".", 2)[0])
	return t
}

// PutYear saves the file of NVD for a year.
func (d *DB) PutYear(year int, r io.Reader, at time.Time, tag string) error {
	return d.Put(FileYear(year), func(w io.Writer) (Info, error) {
		n, newest, err := ConvertNVD(r, w)
		return Info{Date: nvdTime(newest), Checked: at, Count: n, Tag: tag}, err
	})
}

func putJSON[T any](d *DB, name string, r io.Reader, at time.Time, tag string, read func(io.Reader) (map[string]T, time.Time, error)) error {
	return d.Put(name, func(w io.Writer) (Info, error) {
		m, made, err := read(r)
		if err != nil {
			return Info{}, err
		}
		if made.IsZero() {
			made = at
		}
		return Info{Date: made, Checked: at, Count: len(m), Tag: tag}, json.NewEncoder(w).Encode(m)
	})
}

// PutKEV saves the list of CISA.
func (d *DB) PutKEV(r io.Reader, at time.Time, tag string) error {
	return putJSON(d, FileKEV, r, at, tag, ReadKEV)
}

// PutLifetimes saves the list of endoflife.date.
func (d *DB) PutLifetimes(r io.Reader, at time.Time, tag string) error {
	return putJSON(d, FileLifetimes, r, at, tag, ReadLifetimes)
}

// years lists the files of NVD, the newest first.
func years(info map[string]Info) (out []string) {
	for n := range info {
		if strings.HasPrefix(n, "nvd-") && n != FileChanges {
			out = append(out, n)
		}
	}
	slices.SortFunc(out, func(a, b string) int { return cmp.Compare(b, a) })
	return out
}

// PutDistro saves the list for a distribution, from a zip file of OSV.dev.
func (d *DB) PutDistro(x *Distro, r io.ReaderAt, size int64, at time.Time, tag string, progress func(float64)) error {
	z, err := zip.NewReader(r, size)
	if err != nil {
		return fmt.Errorf("the list for %s can't be read: %w", x.Name, err)
	}
	return d.Put(x.File(), func(w io.Writer) (Info, error) {
		var made time.Time
		for _, f := range z.File {
			if f.Modified.After(made) {
				made = f.Modified
			}
		}
		if made.IsZero() || made.Year() < 2020 || made.After(at) {
			made = at
		}
		n, err := x.Convert(z, w, progress)
		return Info{Date: made, Checked: at, Count: n, Tag: tag}, err
	})
}
