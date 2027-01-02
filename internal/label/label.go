// Package label draws asset labels and prints them on a Brother PT-E550W.
package label

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"strings"
	"sync"

	"github.com/skip2/go-qrcode"
	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// Label is a QR code followed by a name.
type Label struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

const (
	dpi    = 180
	head   = 128 // dots of the print head
	feed   = 14  // dots of empty tape that the printer adds on both sides, 2 mm
	minDot = 2   // dots of a square in the QR code. Smaller ones can't be read
)

// Widths are the tapes that a QR code with an address fits on, in mm.
var Widths = []int{12, 18, 24}

// printable is how many dots of the head are over a tape.
var printable = map[int]int{12: 70, 18: 112, 24: 128}

// CheckWidth tells whether labels fit on a tape.
func CheckWidth(mm int) error {
	if printable[mm] == 0 {
		return fmt.Errorf("a tape of %d mm does not work for labels with a QR code. Use one of 24 mm, or at least 12 mm", mm)
	}
	return nil
}

// code makes the QR code. It has the squares as large as the tape allows, or
// 3 dots (0.4 mm) with as much error correction as possible, so that a scratched label still works.
func code(url string, dots int) (bits [][]bool, scale int, err error) {
	for _, l := range []qrcode.RecoveryLevel{qrcode.Highest, qrcode.High, qrcode.Medium, qrcode.Low} {
		q, err := qrcode.New(url, l)
		if err != nil {
			continue // too long for this level
		}
		q.DisableBorder = true
		b := q.Bitmap()
		if n := dots / len(b); n > scale {
			bits, scale = b, n
		}
		if scale > 2 {
			break
		}
	}
	if scale < minDot {
		return nil, 0, errors.New("the address of the asset is too long for a QR code on this tape. Use a wider tape, or a shorter name for GLPI")
	}
	return bits, scale, nil
}

var boldFont = sync.OnceValue(func() *opentype.Font {
	f, err := opentype.Parse(gobold.TTF)
	if err != nil {
		panic(err)
	}
	return f
})

func face(size int) font.Face {
	f, err := opentype.NewFace(boldFont(), &opentype.FaceOptions{Size: float64(size), DPI: 72, Hinting: font.HintingFull})
	if err != nil {
		panic(err)
	}
	return f
}

// halves lists the ways to put a name on two lines. It breaks after a space,
// a dash, a dot or an underscore.
func halves(name string) (out [][]string) {
	for i, r := range name {
		if a, b := strings.TrimSpace(name[:i+1]), strings.TrimSpace(name[min(i+1, len(name)):]); strings.ContainsRune(" -_.", r) && a != "" && b != "" {
			out = append(out, []string{a, b})
		}
	}
	return out
}

// fit finds the largest letters for a name in an area that is h dots high and about w wide.
func fit(name string, w, h int) (lines []string, f font.Face) {
	width := func(f font.Face, lines []string) int {
		n := 0
		for _, l := range lines {
			n = max(n, font.MeasureString(f, l).Ceil())
		}
		return n
	}
	// best is the widest size up to what the height allows, and the lines for it.
	best := func(options [][]string, size int) ([]string, int) {
		var use []string
		least := math.MaxInt
		f := face(size)
		for _, o := range options {
			if n := width(f, o); n < least {
				use, least = o, n
			}
		}
		for ; size > smallest && least > w; least = width(face(size), use) {
			size -= max(1, size*(least-w)/least/2)
		}
		return use, max(size, smallest)
	}
	lineHeight := func(size int) int { m := face(size).Metrics(); return (m.Ascent + m.Descent).Ceil() }
	highest := func(n int) int {
		size := h
		for lineHeight(size)*n > h {
			size--
		}
		return size
	}
	lines, size := best([][]string{{name}}, highest(1))
	if two := halves(name); len(two) > 0 {
		if l, n := best(two, highest(2)); n > size || n == smallest {
			lines, size = l, n
		}
	}
	return lines, face(size)
}

const smallest = 18 // letters of 2.5 mm. A very long name makes the label longer instead

// Draw makes the picture of a label for a tape. Black is what gets printed. It
// has the height of the printable area, and the label runs from left to right.
func Draw(l Label, tape int) (*image.Gray, error) {
	if err := CheckWidth(tape); err != nil {
		return nil, err
	}
	h := printable[tape]
	bits, scale, err := code(l.URL, h)
	if err != nil {
		return nil, err
	}
	name := strings.Join(strings.Fields(l.Name), " ")
	if name == "" {
		return nil, errors.New("the asset has no name")
	}
	side := len(bits) * scale
	// Around a QR code, four squares have to stay empty. The printer adds some, and above and below is the edge of the tape.
	left, gap := max(0, 4*scale-feed)+scale, 4*scale
	lines, f := fit(name, h*7/2, h)
	m := f.Metrics()
	line := (m.Ascent + m.Descent).Ceil()
	w := 0
	for _, t := range lines {
		w = max(w, font.MeasureString(f, t).Ceil())
	}
	x0 := left + side + gap
	img := image.NewGray(image.Rect(0, 0, x0+w+2, h))
	draw.Draw(img, img.Bounds(), image.White, image.Point{}, draw.Src)
	top := (h - side) / 2
	for y, row := range bits {
		for x, on := range row {
			if on {
				draw.Draw(img, image.Rect(0, 0, scale, scale).Add(image.Pt(left+x*scale, top+y*scale)), image.Black, image.Point{}, draw.Src)
			}
		}
	}
	d := font.Drawer{Dst: img, Src: image.Black, Face: f}
	y := (h - line*len(lines)) / 2
	for i, t := range lines {
		d.Dot = fixed.P(x0, y+i*line+m.Ascent.Ceil())
		d.DrawString(t)
	}
	for i, p := range img.Pix { // the printer knows no gray
		img.Pix[i] = 0
		if p >= 128 {
			img.Pix[i] = 255
		}
	}
	return img, nil
}

// Preview shows a label as a PNG, with the edges of the tape that stay empty.
func Preview(l Label, tape int) ([]byte, error) {
	img, err := Draw(l, tape)
	if err != nil {
		return nil, err
	}
	h := int(math.Round(float64(tape) / 25.4 * dpi))
	out := image.NewPaletted(image.Rect(0, 0, img.Bounds().Dx()+2*feed, h), color.Palette{color.White, color.Black})
	draw.Draw(out, img.Bounds().Add(image.Pt(feed, (h-img.Bounds().Dy())/2)), img, image.Point{}, draw.Src)
	var b bytes.Buffer
	err = png.Encode(&b, out)
	return b.Bytes(), err
}
