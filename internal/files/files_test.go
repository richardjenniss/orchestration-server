package files

import (
	"archive/zip"
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func ask(t *testing.T, s *System, q *Request) (*Client, *Answer, error) {
	t.Helper()
	a, b := net.Pipe()
	go func() { defer b.Close(); s.Serve(b) }()
	t.Cleanup(func() { a.Close() })
	return Ask(a, q)
}

func send(t *testing.T, s *System, dir, name, text string, replace bool) error {
	t.Helper()
	k, _, err := ask(t, s, &Request{Op: OpPut, Dir: dir, Name: name, Size: int64(len(text)), Time: 1700000000000, Replace: replace})
	if err != nil {
		return err
	}
	return k.Send(strings.NewReader(text), int64(len(text)))
}

func local() *System {
	return &System{Open: os.OpenRoot, Places: func(a *Answer) error { a.Places = []Place{{"Home", "/"}}; return nil }}
}

func TestSendAndGet(t *testing.T) {
	dir, s := t.TempDir(), local()
	big := strings.Repeat("0123456789abcdef", 60000) // several pieces
	if err := send(t, s, dir, "a/b/big.bin", big, false); err != nil {
		t.Fatal(err)
	}
	if err := send(t, s, dir, "empty.txt", "", false); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "a/b/big.bin"))
	i, err := os.Stat(filepath.Join(dir, "a/b/big.bin"))
	if string(b) != big || err != nil || !i.ModTime().Equal(time.UnixMilli(1700000000000)) {
		t.Error("the file is not the same", len(b), err)
	}
	if err := send(t, s, dir, "empty.txt", "x", false); err == nil || !strings.Contains(err.Error(), "exists") {
		t.Error("replaced without asking:", err)
	}
	if err := send(t, s, dir, "empty.txt", "x", true); err != nil {
		t.Error(err)
	}
	if err := send(t, s, dir, "a", "x", true); err == nil {
		t.Error("a file took the place of a folder")
	}

	k, a, err := ask(t, s, &Request{Op: OpGet, Dir: dir, Name: "a/b/big.bin"})
	if err != nil || a.Name != "big.bin" || a.Size != int64(len(big)) {
		t.Fatal(a, err)
	}
	var out bytes.Buffer
	if _, err := k.Receive(&out); err != nil || out.String() != big {
		t.Error("got something else", err)
	}
	k, a, err = ask(t, s, &Request{Op: OpGet, Dir: dir, Name: "a"})
	if err != nil || a.Name != "a.zip" || a.Size != -1 {
		t.Fatal(a, err)
	}
	out.Reset()
	if _, err := k.Receive(&out); err != nil {
		t.Fatal(err)
	}
	z, err := zip.NewReader(bytes.NewReader(out.Bytes()), int64(out.Len()))
	if err != nil {
		t.Fatal(err)
	}
	f, err := z.Open("a/b/big.bin")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(f); string(b) != big {
		t.Error("the archive has something else")
	}
}

// An upload that breaks off leaves nothing behind and replaces nothing.
func TestBrokenUpload(t *testing.T) {
	dir, s := t.TempDir(), local()
	os.WriteFile(filepath.Join(dir, "x"), []byte("old"), 0o644)
	k, _, err := ask(t, s, &Request{Op: OpPut, Dir: dir, Name: "x", Size: 100, Replace: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := k.Send(io.MultiReader(strings.NewReader("new"), broken{}), 100); err == nil {
		t.Error("no error")
	}
	k, _, err = ask(t, s, &Request{Op: OpPut, Dir: dir, Name: "x", Size: 100, Replace: true})
	if err != nil {
		t.Fatal(err)
	}
	NewBody(k.c).Write([]byte("half"))
	k.c.Close()
	for range 100 {
		if l, _ := os.ReadDir(dir); len(l) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	l, _ := os.ReadDir(dir)
	b, _ := os.ReadFile(filepath.Join(dir, "x"))
	if len(l) != 1 || string(b) != "old" {
		t.Error(l, string(b))
	}
}

type broken struct{}

func (broken) Read([]byte) (int, error) { return 0, errors.New("gone") }

func TestDamage(t *testing.T) {
	var b bytes.Buffer
	w := NewBody(&b)
	w.Write([]byte("hello"))
	w.Finish(nil)
	b.Bytes()[6] ^= 1
	if _, err := ReadBody(io.Discard, bufio.NewReader(&b)); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Error(err)
	}
}

func TestStaysInFolder(t *testing.T) {
	dir, out, s := t.TempDir(), t.TempDir(), local()
	os.Symlink(out, filepath.Join(dir, "link"))
	for _, n := range []string{"../x", "/x", "link/x", "a/../../x", "", "."} {
		if err := send(t, s, dir, n, "x", true); err == nil {
			t.Errorf("%q was accepted", n)
		}
	}
	if l, _ := os.ReadDir(out); len(l) != 0 {
		t.Error("something got out", l)
	}
	if k, a, err := ask(t, s, &Request{Op: OpGet, Dir: dir, Name: "link/x"}); err == nil {
		t.Error(k, a)
	}
}

func TestWindowsNames(t *testing.T) {
	for n, ok := range map[string]bool{"a b/c.txt": true, "aux.txt": false, "a/con": false, "x.": false, "a:b": false, `a\b`: false, "q?": false, "console.txt": true, "ü.txt": true} {
		if err := CheckName(n, true); (err == nil) != ok {
			t.Errorf("%q: %v", n, err)
		}
	}
}

func TestListAndCheck(t *testing.T) {
	dir, s := t.TempDir(), local()
	os.Mkdir(filepath.Join(dir, "Zoo"), 0o755)
	for _, n := range []string{"b", "A", ".hidden", "x" + TempMark} {
		os.WriteFile(filepath.Join(dir, n), []byte("12"), 0o644)
	}
	_, a, err := ask(t, s, &Request{Op: OpList, Dir: dir})
	if err != nil || len(a.Entries) != 3 || a.Entries[0].Name != "Zoo" || a.Entries[1].Name != "A" || a.Entries[2].Size != 2 || a.Parent == nil || *a.Parent != filepath.Dir(dir) {
		t.Fatalf("%+v %v", a, err)
	}
	_, a, err = ask(t, s, &Request{Op: OpCheck, Dir: dir, Names: []string{"b", "c", "Zoo"}})
	if err != nil || len(a.Exist) != 2 {
		t.Errorf("%+v %v", a, err)
	}
	if _, _, err := ask(t, s, &Request{Op: OpCheck, Dir: dir + "/nowhere"}); err == nil || !strings.Contains(err.Error(), "not exist") {
		t.Error(err)
	}
}
