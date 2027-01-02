// Package files moves files between a browser and a client, a VM or a
// container. One connection does one thing: a line with the request, a line
// with the answer, and then the contents of a file where there is one.
package files

import (
	"archive/zip"
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// What can be asked.
const (
	OpPlaces = "places" // the usual folders, and with At the one at a point of the screen
	OpList   = "list"   // what is in the folder Dir
	OpCheck  = "check"  // which of Names exist in Dir already, and whether files can be made there
	OpMkdir  = "mkdir"  // make the folder Name in Dir
	OpPut    = "put"    // the contents of Name in Dir follow
	OpGet    = "get"    // answers with the contents of Name in Dir. Folders come as a ZIP archive
)

type Request struct {
	Op      string   `json:"op"`
	Dir     string   `json:"dir,omitempty"`
	Name    string   `json:"name,omitempty"` // below Dir, with slashes
	Names   []string `json:"names,omitempty"`
	At      *Point   `json:"at,omitempty"`
	Size    int64    `json:"size,omitempty"`
	Time    int64    `json:"time,omitempty"` // of the last change, in milliseconds since 1970
	Replace bool     `json:"replace,omitempty"`
}

// Point is a place on the screen, as parts of its width and height.
type Point struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

type Place struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type Entry struct {
	Name string `json:"name"`
	Dir  bool   `json:"dir,omitempty"`
	Size int64  `json:"size"`
	Time int64  `json:"time"`
}

type Answer struct {
	Error   string  `json:"error,omitempty"`
	User    string  `json:"user,omitempty"` // whose folders these are
	Places  []Place `json:"places,omitempty"`
	Under   *Place  `json:"under,omitempty"`
	Path    string  `json:"path"`             // of the listed folder
	Parent  *string `json:"parent,omitempty"` // missing at the top
	Entries []Entry `json:"entries,omitzero"`
	More    bool    `json:"more,omitempty"` // there are too many to list them all
	Exist   []Entry `json:"exist,omitzero"`
	Free    int64   `json:"free,omitempty"` // space on that drive, 0 when unknown
	Name    string  `json:"name,omitempty"`
	Size    int64   `json:"size"` // of what follows, -1 when unknown
	Time    int64   `json:"time,omitempty"`
}

const (
	maxLine    = 16 << 20
	maxEntries = 5000
	chunk      = 256 << 10
	idle       = 2 * time.Minute // without any progress
	// TempMark is in the name of a file that has not arrived completely.
	TempMark = ".orch-part"
)

// System is where the files are.
type System struct {
	Places func(*Answer) error
	Under  func(Point) *Place // nil where nothing can be found out about the screen
	// Open opens a folder by its full path. Everything below it is reached
	// through that, so a link can't lead out of it.
	Open func(dir string) (*os.Root, error)
	// Own gives a new file or folder to the right person, where that does not
	// happen by itself.
	Own    func(dir *os.Root, name string) error
	Drives func() []Entry // the top in Windows
	Free   func(dir string) int64
	// WindowsNames refuses names that Windows can't have.
	WindowsNames bool
}

var errTop = errors.New("choose a folder first")

// Serve answers the one request of a connection.
func (s *System) Serve(c io.ReadWriter) error {
	r := bufio.NewReaderSize(c, 64<<10)
	line, err := readLine(r)
	if err != nil {
		return err
	}
	var q Request
	if err := json.Unmarshal(line, &q); err != nil {
		return err
	}
	a := &Answer{}
	switch q.Op {
	case OpPlaces:
		if err = s.Places(a); err == nil && q.At != nil && s.Under != nil {
			a.Under = s.Under(*q.At)
		}
	case OpList:
		err = s.list(q.Dir, a)
	case OpCheck:
		err = s.check(&q, a)
	case OpMkdir:
		err = s.mkdir(&q)
	case OpPut:
		err = s.put(c, r, &q)
	case OpGet:
		return s.get(c, &q)
	default:
		err = errors.New("unknown request")
	}
	if err != nil {
		a = &Answer{Error: Plain(err)}
	}
	return writeLine(c, a)
}

// Plain leaves out the technical beginning of an error.
func Plain(err error) string {
	var p *fs.PathError
	var l *os.LinkError
	switch {
	case errors.Is(err, fs.ErrPermission):
		return "no permission for this folder or file"
	case errors.Is(err, fs.ErrNotExist):
		return "this folder or file does not exist any more"
	case errors.As(err, &p):
		return p.Err.Error()
	case errors.As(err, &l):
		return l.Err.Error()
	}
	return err.Error()
}

func (s *System) open(dir string) (*os.Root, error) {
	if dir == "" && s.Drives != nil {
		return nil, errTop
	}
	return s.Open(dir)
}

func (s *System) list(dir string, a *Answer) error {
	a.Path, a.Entries = dir, []Entry{}
	if dir == "" && s.Drives != nil {
		a.Entries = s.Drives()
		return nil
	}
	root, err := s.Open(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	a.Parent = s.parent(dir)
	f, err := root.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	l, err := f.ReadDir(maxEntries + 1)
	if err != nil && err != io.EOF {
		return err
	}
	if a.More = len(l) > maxEntries; a.More {
		l = l[:maxEntries]
	}
	for _, d := range l {
		if strings.Contains(d.Name(), TempMark) || hidden(d) {
			continue
		}
		i, err := root.Stat(d.Name()) // where a link leads to
		if err != nil || !i.IsDir() && !i.Mode().IsRegular() {
			continue
		}
		a.Entries = append(a.Entries, entry(d.Name(), i))
	}
	slices.SortFunc(a.Entries, func(x, y Entry) int {
		if x.Dir != y.Dir {
			if x.Dir {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.ToLower(x.Name), strings.ToLower(y.Name))
	})
	return nil
}

func entry(name string, i fs.FileInfo) Entry {
	e := Entry{Name: name, Dir: i.IsDir(), Time: i.ModTime().UnixMilli()}
	if !e.Dir {
		e.Size = i.Size()
	}
	return e
}

func (s *System) parent(dir string) *string {
	up := ""
	if s.Drives != nil {
		if up = filepath.Dir(dir); up == dir { // a drive
			up = ""
		}
		return &up
	}
	if dir = path.Clean("/" + dir); dir == "/" {
		return nil
	}
	up = path.Dir(dir)
	return &up
}

// Names that Windows can't have, whatever it does with them.
var reserved = []string{"con", "prn", "aux", "nul", "com1", "com2", "com3", "com4", "com5", "com6", "com7", "com8", "com9", "lpt1", "lpt2", "lpt3", "lpt4", "lpt5", "lpt6", "lpt7", "lpt8", "lpt9"}

// CheckName accepts a path below the chosen folder.
func CheckName(name string, windows bool) error {
	if name == "" || len(name) > 4000 || !fs.ValidPath(name) || name == "." || strings.ContainsRune(name, 0) {
		return errors.New("this name can't be used here")
	}
	if !windows {
		return nil
	}
	for _, p := range strings.Split(name, "/") {
		base, _, _ := strings.Cut(strings.ToLower(p), ".")
		if strings.ContainsAny(p, `<>:"\|?*`) || strings.TrimRight(p, ". ") != p || slices.Contains(reserved, strings.TrimSpace(base)) ||
			strings.ContainsFunc(p, func(r rune) bool { return r < 32 }) {
			return fmt.Errorf("Windows can't have a file with the name %s", p)
		}
	}
	return nil
}

func (s *System) name(name string) (string, error) {
	return filepath.FromSlash(name), CheckName(name, s.WindowsNames)
}

func (s *System) check(q *Request, a *Answer) error {
	root, err := s.open(q.Dir)
	if err != nil {
		return err
	}
	defer root.Close()
	a.Exist = []Entry{}
	for _, n := range q.Names {
		n, err := s.name(n)
		if err != nil {
			return err
		}
		if i, err := root.Lstat(n); err == nil {
			a.Exist = append(a.Exist, entry(filepath.ToSlash(n), i))
		}
	}
	f, tmp, err := temp(root, ".")
	if err != nil {
		return err
	}
	f.Close()
	if s.Free != nil {
		a.Free = s.Free(q.Dir)
	}
	return root.Remove(tmp)
}

func temp(root *os.Root, dir string) (*os.File, string, error) {
	name := filepath.Join(dir, fmt.Sprintf(".%x%s", time.Now().UnixNano(), TempMark))
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	return f, name, err
}

// folders makes what is missing of a path.
func (s *System) folders(root *os.Root, dir string) error {
	if dir == "." {
		return nil
	}
	if i, err := root.Stat(dir); err == nil {
		if !i.IsDir() {
			return fmt.Errorf("%s is a file, not a folder", filepath.Base(dir))
		}
		return nil
	}
	if err := s.folders(root, filepath.Dir(dir)); err != nil {
		return err
	}
	err := root.Mkdir(dir, 0o755)
	if errors.Is(err, fs.ErrExist) { // another file of the same transfer was faster
		return nil
	}
	if err == nil && s.Own != nil {
		err = s.Own(root, dir)
	}
	return err
}

func (s *System) mkdir(q *Request) error {
	name, err := s.name(q.Name)
	if err != nil {
		return err
	}
	root, err := s.open(q.Dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return s.folders(root, name)
}

// put receives a file under another name, and gives it its own only when it is
// complete. So a canceled one leaves nothing behind and replaces nothing.
func (s *System) put(c io.Writer, r *bufio.Reader, q *Request) (err error) {
	name, err := s.name(q.Name)
	if err != nil {
		return err
	}
	root, err := s.open(q.Dir)
	if err != nil {
		return err
	}
	defer root.Close()
	free := func() error {
		i, err := root.Lstat(name)
		switch {
		case err != nil:
			return nil
		case i.IsDir():
			return errors.New("a folder has this name already")
		case !q.Replace:
			return errors.New("a file with this name exists already")
		}
		return nil
	}
	if err := free(); err != nil {
		return err
	}
	if err := s.folders(root, filepath.Dir(name)); err != nil {
		return err
	}
	f, tmp, err := temp(root, filepath.Dir(name))
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			f.Close()
			root.Remove(tmp)
		}
	}()
	if err := writeLine(c, &Answer{}); err != nil { // the contents may come now
		return err
	}
	n, err := ReadBody(f, r)
	if err == nil && n != q.Size {
		err = fmt.Errorf("the file is incomplete: %d of %d bytes arrived", n, q.Size)
	}
	if err == nil {
		err = f.Close()
	}
	if err == nil && s.Own != nil {
		err = s.Own(root, tmp)
	}
	if err == nil && q.Time > 0 {
		t := time.UnixMilli(q.Time)
		root.Chtimes(tmp, t, t)
	}
	if err == nil {
		err = free()
	}
	if err == nil {
		err = root.Rename(tmp, name)
	}
	return err
}

func (s *System) get(c io.Writer, q *Request) error {
	fail := func(err error) error { return writeLine(c, &Answer{Error: Plain(err)}) }
	name, err := s.name(q.Name)
	if err != nil {
		return fail(err)
	}
	root, err := s.open(q.Dir)
	if err != nil {
		return fail(err)
	}
	defer root.Close()
	i, err := root.Stat(name)
	if err != nil {
		return fail(err)
	}
	base := filepath.Base(name)
	if i.IsDir() {
		dir, err := root.OpenRoot(name)
		if err != nil {
			return fail(err)
		}
		defer dir.Close()
		if err := writeLine(c, &Answer{Name: base + ".zip", Size: -1, Time: i.ModTime().UnixMilli()}); err != nil {
			return err
		}
		w := NewBody(c)
		return w.Finish(archive(w, dir, base))
	}
	if !i.Mode().IsRegular() {
		return fail(errors.New("this is not a file"))
	}
	f, err := root.Open(name)
	if err != nil {
		return fail(err)
	}
	defer f.Close()
	if err := writeLine(c, &Answer{Name: base, Size: i.Size(), Time: i.ModTime().UnixMilli()}); err != nil {
		return err
	}
	w := NewBody(c)
	n, err := io.CopyBuffer(w, io.LimitReader(struct{ io.Reader }{f}, i.Size()), make([]byte, chunk))
	if err == nil && n != i.Size() {
		err = errors.New("the file became shorter while it was read")
	}
	return w.Finish(err)
}

// archive packs a folder. Links are left out, because they could lead anywhere.
func archive(w io.Writer, dir *os.Root, base string) error {
	z, buf := zip.NewWriter(w), make([]byte, chunk)
	err := fs.WalkDir(dir.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("%s: %s", p, Plain(err))
		}
		if strings.Contains(d.Name(), TempMark) {
			return nil
		}
		i, err := d.Info()
		if err != nil {
			return nil // deleted meanwhile
		}
		h := &zip.FileHeader{Name: path.Join(base, p), Method: zip.Deflate, Modified: i.ModTime()}
		if d.IsDir() {
			h.Name, h.Method = h.Name+"/", zip.Store
			_, err := z.CreateHeader(h)
			return err
		}
		if !i.Mode().IsRegular() {
			return nil
		}
		f, err := dir.Open(filepath.FromSlash(p))
		if err != nil {
			return fmt.Errorf("%s: %s", p, Plain(err))
		}
		defer f.Close()
		out, err := z.CreateHeader(h)
		if err == nil {
			_, err = io.CopyBuffer(out, struct{ io.Reader }{f}, buf)
		}
		return err
	})
	return errors.Join(err, z.Close())
}

// ---- on the wire ----

// A file travels in pieces, each with its length in front. Length 0 ends it,
// and its SHA-256 follows. The highest length stands for a failure, and a line
// that says why follows.
const failed = 1<<32 - 1

type Body struct {
	w   io.Writer
	sum hash.Hash
	buf []byte
}

func NewBody(w io.Writer) *Body { return &Body{w: w, sum: sha256.New()} }

func (b *Body) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		part := p[:min(len(p), chunk)]
		b.sum.Write(part)
		b.buf = append(binary.BigEndian.AppendUint32(b.buf[:0], uint32(len(part))), part...)
		if _, err := b.w.Write(b.buf); err != nil {
			return n, err
		}
		n, p = n+len(part), p[len(part):]
	}
	return n, nil
}

// Finish ends the file, or tells the other side why there is no more.
func (b *Body) Finish(err error) error {
	if err != nil {
		b.w.Write(binary.BigEndian.AppendUint32(nil, failed))
		writeLine(b.w, &Answer{Error: Plain(err)})
		return err
	}
	_, err = b.w.Write(b.sum.Sum(make([]byte, 4)))
	return err
}

// ReadBody copies a file to w and makes sure that it arrived as it was sent.
func ReadBody(w io.Writer, r *bufio.Reader) (int64, error) {
	sum, total, head := sha256.New(), int64(0), make([]byte, 4)
	buf := make([]byte, chunk)
	for {
		if _, err := io.ReadFull(r, head); err != nil {
			return total, errLost
		}
		n := binary.BigEndian.Uint32(head)
		if n == failed {
			var a Answer
			line, err := readLine(r)
			if err != nil || json.Unmarshal(line, &a) != nil || a.Error == "" {
				return total, errLost
			}
			return total, errors.New(a.Error)
		}
		if n == 0 {
			got := make([]byte, sha256.Size)
			if _, err := io.ReadFull(r, got); err != nil {
				return total, errLost
			}
			if string(got) != string(sum.Sum(nil)) {
				return total, errors.New("the file was damaged on the way")
			}
			return total, nil
		}
		if n > chunk {
			return total, errors.New("the other side sent something unexpected")
		}
		if _, err := io.ReadFull(r, buf[:n]); err != nil {
			return total, errLost
		}
		sum.Write(buf[:n])
		if _, err := w.Write(buf[:n]); err != nil {
			return total, err
		}
		total += int64(n)
	}
}

var errLost = errors.New("the connection was lost")

func writeLine(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err == nil {
		_, err = w.Write(append(b, '\n'))
	}
	return err
}

func readLine(r *bufio.Reader) ([]byte, error) {
	var out []byte
	for {
		b, err := r.ReadSlice('\n')
		if out = append(out, b...); err == nil {
			return out, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) || len(out) > maxLine {
			return nil, errLost
		}
	}
}

// ---- the asking side ----

// Client is the server's end of such a connection.
type Client struct {
	c net.Conn
	r *bufio.Reader
}

// Ask sends the request and reads the answer. A connection that stands still
// for too long is given up.
func Ask(c net.Conn, q *Request) (*Client, *Answer, error) {
	x := patient{c}
	k := &Client{c: x, r: bufio.NewReaderSize(x, 64<<10)}
	if err := writeLine(x, q); err != nil {
		return nil, nil, errLost
	}
	a, err := k.answer()
	if err == nil { // the pages expect a list, also an empty one
		if a.Entries == nil && q.Op == OpList {
			a.Entries = []Entry{}
		}
		if a.Exist == nil && q.Op == OpCheck {
			a.Exist = []Entry{}
		}
	}
	return k, a, err
}

func (k *Client) answer() (*Answer, error) {
	line, err := readLine(k.r)
	if err != nil {
		return nil, err
	}
	a := &Answer{}
	if json.Unmarshal(line, a) != nil {
		return nil, errors.New("the other side sent something unexpected")
	}
	if a.Error != "" {
		return nil, errors.New(a.Error)
	}
	return a, nil
}

// Send is for OpPut, after Ask.
func (k *Client) Send(r io.Reader, size int64) error {
	b := NewBody(k.c)
	n, err := io.CopyBuffer(b, struct{ io.Reader }{io.LimitReader(r, size)}, make([]byte, chunk))
	if err == nil && n != size {
		err = errors.New("the upload was interrupted")
	}
	if ferr := b.Finish(err); err != nil {
		// The other side may have ended first and knows better why.
		if _, why := k.answer(); why != nil && why != errLost {
			return why
		}
		return err
	} else if ferr != nil {
		err = ferr
	}
	if _, why := k.answer(); why != nil {
		return why
	}
	return err
}

// Receive is for OpGet, after Ask.
func (k *Client) Receive(w io.Writer) (int64, error) { return ReadBody(w, k.r) }

// patient gives each read and write the same time.
type patient struct{ net.Conn }

func (p patient) Read(b []byte) (int, error) {
	p.SetReadDeadline(time.Now().Add(idle))
	return p.Conn.Read(b)
}

func (p patient) Write(b []byte) (int, error) {
	p.SetWriteDeadline(time.Now().Add(idle))
	return p.Conn.Write(b)
}
