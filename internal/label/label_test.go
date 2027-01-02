package label

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"strings"
	"testing"
	"time"
)

const address = "https://glpi.orch.lan/front/computer.form.php?id=3"

func TestDraw(t *testing.T) {
	for _, w := range Widths {
		short, err := Draw(Label{"PC1", address}, w)
		if err != nil {
			t.Fatal(err)
		}
		long, err := Draw(Label{strings.Repeat("very long name ", 17), address}, w)
		if err != nil || short.Bounds().Dy() != printable[w] || long.Bounds().Dy() != printable[w] || long.Bounds().Dx() > 2500 {
			t.Errorf("%d mm: %v %v %v", w, short.Bounds(), long.Bounds(), err)
		}
	}
	for _, x := range []struct {
		l    Label
		tape int
	}{{Label{"PC1", address}, 9}, {Label{" ", address}, 24}, {Label{"PC1", address + strings.Repeat("x", 60)}, 12}} {
		if _, err := Draw(x.l, x.tape); err == nil {
			t.Errorf("drawn: %+v", x)
		}
	}
	if lines, _ := fit("DESKTOP-AB12CD3", 448, 128); len(lines) != 2 || lines[0] != "DESKTOP-" {
		t.Error(lines)
	}
	if lines, _ := fit("dadpc", 448, 128); len(lines) != 1 {
		t.Error(lines)
	}
}

// fakePrinter reads what a PT-E550W would, and draws the labels.
type fakePrinter struct {
	t     *testing.T
	in    chan []byte
	mute  bool
	width byte
	err2  byte
	fail  int // the label that runs out of tape

	pages []*image.Gray
	cuts  int
}

func (f *fakePrinter) say(kind, err1, phase byte) {
	if f.mute {
		return
	}
	b := make([]byte, 32)
	copy(b, "\x80\x20B0f0")
	b[8], b[9], b[10], b[11], b[18], b[20], b[25] = err1, f.err2, f.width, 1, kind, phase, 8
	f.in <- b[:20] // in two parts
	f.in <- b[20:]
}

func (f *fakePrinter) Send(b []byte) error {
	f.t.Helper()
	var rows [][]byte
	lines, cut := 0, false
	for len(b) > 0 {
		n := 0
		switch {
		case b[0] == 0:
			n = 1
		case bytes.HasPrefix(b, []byte("\x1b@")):
			n = 2
		case bytes.HasPrefix(b, []byte("\x1biS")):
			n = 3
			f.say(kindReply, 0, 0)
		case bytes.HasPrefix(b, []byte("\x1biz")):
			if n = 13; b[5] != f.width || b[11] != byte(min(len(f.pages), 1)) {
				f.t.Errorf("print information % x", b[:13])
			}
			lines = int(binary.LittleEndian.Uint32(b[7:]))
		case bytes.HasPrefix(b, []byte("\x1biM\x40")):
			n, cut = 4, true
		case bytes.HasPrefix(b, []byte("\x1bia\x01")), bytes.HasPrefix(b, []byte("\x1biA\x01")), bytes.HasPrefix(b, []byte("\x1biK\x08")):
			n = 4
		case bytes.HasPrefix(b, []byte("\x1bid\x0e\x00")):
			n = 5
		case bytes.HasPrefix(b, []byte("M\x02")):
			n = 2
		case b[0] == 'Z':
			n = 1
			rows = append(rows, make([]byte, 16))
		case b[0] == 'G':
			n = 3 + int(binary.LittleEndian.Uint16(b[1:]))
			var row []byte
			for c := b[3:n]; len(c) > 0; {
				if k := int(int8(c[0])); k < 0 {
					row, c = append(row, bytes.Repeat(c[1:2], 1-k)...), c[2:]
				} else {
					row, c = append(row, c[1:k+2]...), c[k+2:]
				}
			}
			if len(row) != 16 {
				f.t.Fatalf("a line of %d bytes", len(row))
			}
			rows = append(rows, row)
		case b[0] == 0x0c || b[0] == 0x1a:
			if n = 1; len(rows) != lines || !cut {
				f.t.Errorf("%d lines, announced %d, cut %v", len(rows), lines, cut)
			}
			img := image.NewGray(image.Rect(0, 0, len(rows), head))
			for x, r := range rows {
				for y := range head {
					if r[y/8]&(0x80>>(y%8)) == 0 {
						img.Pix[y*img.Stride+x] = 255
					}
				}
			}
			f.say(kindPhase, 0, 1)
			if f.pages = append(f.pages, img); len(f.pages) == f.fail {
				f.say(kindError, 1, 0)
				return nil
			}
			f.say(kindDone, 0, 0)
			f.say(kindPhase, 0, 0)
			rows = nil
		default:
			f.t.Fatalf("unknown command % x", b[:min(len(b), 8)])
		}
		b = b[n:]
	}
	return nil
}

func TestPrint(t *testing.T) {
	for _, mute := range []bool{false, true} {
		for _, tape := range Widths {
			f := &fakePrinter{t: t, in: make(chan []byte, 100), width: byte(tape), mute: mute}
			p := &Printer{Send: f.Send, In: f.in, Patience: time.Second}
			if !mute { // asking a silent one only takes time
				if s, err := p.Ask(t.Context()); err != nil || s.Width != tape || s.Problem() != nil {
					t.Fatal(s, err)
				}
			}
			var l []*image.Gray
			for _, n := range []string{"PC1", "DESKTOP-AB12CD3"} {
				img, err := Draw(Label{n, address}, tape)
				if err != nil {
					t.Fatal(err)
				}
				l = append(l, img)
			}
			if n, err := p.Print(t.Context(), l, tape); n != 2 || err != nil || len(f.pages) != 2 {
				t.Fatal(n, err)
			}
			for i, img := range l {
				top := (head - img.Bounds().Dy()) / 2
				for y := range head {
					for x := range img.Bounds().Dx() {
						want := uint8(255)
						if y >= top && y < head-top {
							want = img.GrayAt(x, y-top).Y
						}
						if f.pages[i].GrayAt(x, y).Y != want {
							t.Fatalf("%d mm, label %d: wrong dot at %d, %d", tape, i, x, y)
						}
					}
				}
			}
		}
	}
}

func TestPrinterProblems(t *testing.T) {
	f := &fakePrinter{t: t, in: make(chan []byte, 100), width: 24, fail: 2}
	p := &Printer{Send: f.Send, In: f.in, Patience: time.Second}
	img, _ := Draw(Label{"PC1", address}, 24)
	p.Ask(t.Context())
	if n, err := p.Print(t.Context(), []*image.Gray{img, img, img}, 24); n != 1 || err == nil || !strings.Contains(err.Error(), "no tape") {
		t.Error(n, err)
	}
	for text, s := range map[string]Status{"no tape": {}, "cover": {err2: 0x10}, "9 mm": {Width: 9, media: 1}, "heat shrink": {Width: 24, media: 0x11}, "jammed": {Width: 24, err1: 4}} {
		if err := s.Problem(); err == nil || !strings.Contains(err.Error(), text) {
			t.Errorf("%s: %v", text, err)
		}
	}
	close(f.in)
	for range 20 {
		if _, err := p.next(context.Background(), time.Second); err != nil {
			return
		}
	}
	t.Error("a lost connection was not noticed")
}
