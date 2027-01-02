package agent

import (
	"bytes"
	"encoding/binary"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/files"
)

func TestKeyBytes(t *testing.T) {
	var k keyBytes
	for _, x := range []struct {
		sym  uint32
		want string
	}{{'a', "a"}, {0xff0d, "\r"}, {0xff52, "\033[A"}, {0xff08, "\x7f"}, {0xe4, "ä"}, {0x1000142, "ł"}, {0x20ac, "€"}, {0xffb5, "5"}, {0xffe1, ""}} {
		if s, vt := k.press(x.sym, true); s != x.want || vt != 0 {
			t.Errorf("%x: %q %d", x.sym, s, vt)
		}
	}
	k.press(0xffe3, true)
	if s, _ := k.press('c', true); s != "\x03" {
		t.Errorf("%q", s)
	}
	k.press(0xffe9, true)
	if s, vt := k.press(0xffbe+7, true); s != "" || vt != 8 {
		t.Error(s, vt)
	}
	if s, vt := k.press(0xffff, true); s != "" || vt != 0 { // Ctrl+Alt+Del would restart the client
		t.Errorf("%q %d", s, vt)
	}
	k.press(0xffe3, false)
	if s, _ := k.press('x', true); s != "\033x" {
		t.Errorf("%q", s)
	}
}

func TestTextPicture(t *testing.T) {
	s := &textScreen{cols: 3, rows: 4, cx: -1, cy: -1, fw: 8, fh: 16, font: make([]byte, 512*fontPitch), cells: make([]byte, 24), colors: make(color.Palette, 16)}
	for i := range s.colors {
		s.colors[i] = color.RGBA{byte(i), 0, 0, 255}
	}
	for i := range 12 {
		binary.NativeEndian.PutUint16(s.cells[i*2:], 0x0720)
	}
	s.font['A'*fontPitch] = 0x80
	old := bytes.Clone(s.cells)
	binary.NativeEndian.PutUint16(s.cells[(2*3+1)*2:], 0x1f00|'A') // white on blue, third row
	msg, n := s.changes(old, -1, -1)
	be := binary.BigEndian
	if n != 1 || be.Uint16(msg[2:]) != 1 || be.Uint16(msg[6:]) != 32 || be.Uint16(msg[8:]) != 24 || be.Uint16(msg[10:]) != 16 || int32(be.Uint32(msg[12:])) != encTightPNG || msg[16] != 0xa0 {
		t.Fatal(n, msg)
	}
	i := bytes.Index(msg, []byte("\x89PNG"))
	img, err := png.Decode(bytes.NewReader(msg[i:]))
	if err != nil {
		t.Fatal(err)
	}
	if r, _, _, _ := img.At(8, 0).RGBA(); r>>8 != 15 {
		t.Error("the character has another color", r>>8)
	}
	if r, _, _, _ := img.At(9, 0).RGBA(); r>>8 != 1 {
		t.Error("its background has another color", r>>8)
	}
	if _, n := s.changes(s.cells, -1, -1); n != 0 {
		t.Error("sent without a change")
	}
}

func TestHomes(t *testing.T) {
	l := homes("root:x:0:0::/root:/bin/sh\ndaemon:x:1:1::/usr/sbin:/x\nann:x:1000:1000::/home/ann:/bin/sh\nbob:x:1001:1001::/home/bob:/bin/sh\nbad:x\nnobody:x:65534:1::/none:/x\n", "bob")
	if len(l) != 3 || l[0].Path != "/home/bob" || l[1].Path != "/home/ann" || l[2].Path != "/root" {
		t.Error(l)
	}
}

// A container decides what its links say, so they must not lead out of it.
func TestInsideFiles(t *testing.T) {
	base := t.TempDir()
	os.MkdirAll(filepath.Join(base, "home/ann"), 0o755)
	os.MkdirAll(filepath.Join(base, "etc"), 0o755)
	os.Symlink("/home", filepath.Join(base, "h"))
	os.Symlink("/../../../../../../../../etc", filepath.Join(base, "out"))
	os.WriteFile(filepath.Join(base, "etc/passwd"), []byte("root:x:0:0::/root:/bin/sh\nann:x:1000:1000::/home/ann:/bin/sh\n"), 0o644)
	s := insideFiles(base, "")
	var a files.Answer
	if err := s.Places(&a); err != nil || len(a.Places) != 2 || a.Places[0].Path != "/home/ann" {
		t.Error(a.Places, err)
	}
	r, err := s.Open("/h/ann")
	if err != nil {
		t.Fatal(err)
	}
	r.Mkdir("x", 0o755)
	if err := s.Own(r, "x"); err != nil {
		t.Error(err)
	}
	r.Close()
	if _, err := os.Stat(filepath.Join(base, "home/ann/x")); err != nil {
		t.Error(err)
	}
	r, err = s.Open("/out")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.Stat("hostname"); err == nil {
		t.Error("a link led out of the container")
	}
}
