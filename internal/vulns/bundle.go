package vulns

import (
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Files that somebody carries to a server without a way to the internet: the
// originals of the makers, or everything of another server in one file.

// ErrNotKnown is for a file that is none of them.
var ErrNotKnown = errors.New("this is not a file with vulnerability data")

// Export writes all lists into one zip file for another server.
func (d *DB) Export(w io.Writer) error {
	d.mu.RLock()
	defer d.mu.RUnlock()
	info := d.info()
	if len(info) == 0 {
		return errors.New("there is no vulnerability data to save yet")
	}
	z := zip.NewWriter(w)
	add := func(name string, r io.Reader) error {
		f, err := z.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store, Modified: time.Now()})
		if err == nil {
			_, err = io.Copy(f, r)
		}
		return err
	}
	for n, i := range info { // a server with a way to the internet asks itself
		i.Tag = ""
		info[n] = i
	}
	b, err := json.Marshal(info)
	if err != nil {
		return err
	}
	if err := add(fileInfo, bytes.NewReader(b)); err != nil {
		return err
	}
	names := make([]string, 0, len(info))
	for n := range info {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		f, err := os.Open(filepath.Join(d.Dir, n))
		if err != nil {
			return err
		}
		err = add(n, f)
		f.Close()
		if err != nil {
			return err
		}
	}
	return z.Close()
}

var feedRE = regexp.MustCompile(`(?i)nvdcve-2\.0-(\d{4}|modified|recent)\.json`)

// maxList is the size of an unpacked list. The largest today has 600 MB.
const maxList = 6 << 30

// Load takes a file that somebody brought and says what it was.
func (d *DB) Load(name string, r io.ReaderAt, size int64, at time.Time, progress func(float64)) (string, error) {
	if progress == nil {
		progress = func(float64) {}
	}
	head := make([]byte, 4)
	if n, _ := r.ReadAt(head, 0); n < 4 {
		return "", ErrNotKnown
	}
	if string(head) == "PK\x03\x04" {
		z, err := zip.NewReader(r, size)
		if err != nil {
			return "", fmt.Errorf("the zip file is damaged: %w", err)
		}
		if slices.ContainsFunc(z.File, func(f *zip.File) bool { return f.Name == fileInfo }) {
			return "The data of another server", d.load(z, at, progress)
		}
		x := distroOf(z)
		if x == nil {
			return "", ErrNotKnown
		}
		return "The list for " + x.Name, d.PutDistro(x, r, size, at, "", progress)
	}
	var in io.Reader = io.NewSectionReader(r, 0, size)
	if head[0] == 0x1f && head[1] == 0x8b {
		z, err := gzip.NewReader(in)
		if err != nil {
			return "", ErrNotKnown
		}
		in = io.LimitReader(z, maxList)
	}
	b := bufio.NewReaderSize(in, 64<<10)
	start, _ := b.Peek(32 << 10)
	has := func(s string) bool { return bytes.Contains(start, []byte(s)) }
	switch {
	case has(`"NVD_CVE"`):
		m := feedRE.FindStringSubmatch(path.Base(name))
		if m == nil {
			return "", errors.New("keep the name that the file has at NVD, such as nvdcve-2.0-2026.json.gz")
		}
		if y, err := strconv.Atoi(m[1]); err == nil {
			return fmt.Sprintf("The flaws of %d", y), d.PutYear(y, b, at, "")
		}
		_, err := d.Merge(b, at)
		return "The newest changes", err
	case has(`"catalogVersion"`):
		return "The list of exploited flaws", d.PutKEV(b, at, "")
	case has(`"schema_version"`) && has(`"result"`):
		return "The list with the ends of support", d.PutLifetimes(b, at, "")
	}
	return "", ErrNotKnown
}

// distroOf finds out which distribution a zip file of OSV.dev is about.
func distroOf(z *zip.Reader) *Distro {
	for i, f := range z.File {
		if i > 50 {
			break
		}
		r, err := f.Open()
		if err != nil {
			continue
		}
		var x osvEntry
		err = json.NewDecoder(io.LimitReader(r, maxOSVEntry)).Decode(&x)
		r.Close()
		if err != nil {
			continue
		}
		for _, a := range x.Affected {
			eco, _, _ := strings.Cut(a.Package.Ecosystem, ":")
			for _, d := range Distros {
				if d.OSV == eco {
					return d
				}
			}
		}
	}
	return nil
}

// load takes what Export wrote. What is newer here stays.
func (d *DB) load(z *zip.Reader, at time.Time, progress func(float64)) error {
	info := map[string]Info{}
	f, err := z.Open(fileInfo)
	if err == nil {
		err = json.NewDecoder(io.LimitReader(f, 1<<20)).Decode(&info)
		f.Close()
	}
	if err != nil {
		return fmt.Errorf("the file with the data of another server is damaged: %w", err)
	}
	own := d.Info()
	for i, f := range z.File {
		progress(float64(i) / float64(len(z.File)))
		n := f.Name
		x, ok := info[n]
		if !ok || !fileRE.MatchString(n) || own[n].Date.After(x.Date) {
			continue
		}
		if x.Checked.After(at) || x.Checked.IsZero() {
			x.Checked = at
		}
		x.Tag = ""
		err := d.Put(n, func(w io.Writer) (Info, error) {
			r, err := f.Open()
			if err != nil {
				return x, err
			}
			defer r.Close()
			u, err := gzip.NewReader(r)
			if err != nil {
				return x, err
			}
			in := io.TeeReader(io.LimitReader(u, maxList), w)
			if n == FileKEV || n == FileLifetimes {
				var v map[string]any
				err = json.NewDecoder(in).Decode(&v)
			} else {
				err = lines(in, func(head, body []byte) error {
					if !json.Valid(body) {
						return errors.New("it has a line that is not valid")
					}
					return nil
				})
			}
			if err == nil {
				_, err = io.Copy(io.Discard, in)
			}
			return x, err
		})
		if err != nil {
			return fmt.Errorf("%s in this file is damaged: %w", n, err)
		}
	}
	return nil
}
