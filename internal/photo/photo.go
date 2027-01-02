// Package photo prepares pictures from phones, so that they can be given to others.
package photo

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	_ "image/png"
	"sync"

	xdraw "golang.org/x/image/draw"
)

const (
	MaxUpload = 32 << 20 // bytes of one picture as it comes from a phone
	maxDots   = 64e6     // a phone's picture has 12 to 50 million
	maxSide   = 2560     // of what Clean returns. The small print on a nameplate stays readable
)

// turn lets one picture after the other in, because an unpacked one takes up to
// some hundred megabytes of memory.
var turn sync.Mutex

// Clean draws a picture anew and returns it as JPEG, upright and with no side longer
// than 2560 dots. Only the dots are taken over: the place where it was taken, the
// owner of the phone and whatever else was hidden in the file are gone.
func Clean(b []byte) ([]byte, error) {
	turn.Lock()
	defer turn.Unlock()
	img, err := read(b)
	if err != nil {
		return nil, err
	}
	return encode(fit(img, maxSide, xdraw.CatmullRom), 88)
}

// Thumb makes a small JPEG with no side longer than side.
func Thumb(b []byte, side int) ([]byte, error) {
	turn.Lock()
	defer turn.Unlock()
	img, err := read(b)
	if err != nil {
		return nil, err
	}
	return encode(fit(img, side, xdraw.ApproxBiLinear), 75)
}

func read(b []byte) (image.Image, error) {
	c, kind, err := image.DecodeConfig(bytes.NewReader(b))
	switch {
	case err != nil:
		return nil, errors.New("this is not a picture that can be used here. JPEG and PNG work")
	case c.Width < 1 || c.Height < 1 || float64(c.Width)*float64(c.Height) > maxDots:
		return nil, errors.New("this picture is too large. Use one with at most 64 megapixels")
	}
	img, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("the picture is damaged: %w", err)
	}
	if kind == "jpeg" {
		img = upright(img, orientation(b))
	}
	return img, nil
}

func encode(img image.Image, quality int) ([]byte, error) {
	var b bytes.Buffer
	err := jpeg.Encode(&b, img, &jpeg.Options{Quality: quality})
	return b.Bytes(), err
}

// fit makes a picture smaller, never larger. What is transparent becomes white.
func fit(img image.Image, side int, how xdraw.Interpolator) image.Image {
	r := img.Bounds()
	w, h := r.Dx(), r.Dy()
	if m := max(w, h); m > side {
		w, h = max(1, w*side/m), max(1, h*side/m)
	}
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(out, out.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	how.Scale(out, out.Bounds(), img, r, draw.Over, nil)
	return out
}

// turned shows a picture the way its orientation from the camera says, 2 to 8.
type turned struct {
	image.Image
	o int
}

func upright(img image.Image, o int) image.Image {
	if o < 2 || o > 8 {
		return img
	}
	// Drawing it once is much faster than asking turned for each dot while scaling.
	t := turned{img, o}
	out := image.NewRGBA(t.Bounds())
	draw.Draw(out, out.Bounds(), t, image.Point{}, draw.Src)
	return out
}

func (t turned) Bounds() image.Rectangle {
	r := t.Image.Bounds()
	if t.o >= 5 {
		return image.Rect(0, 0, r.Dy(), r.Dx())
	}
	return image.Rect(0, 0, r.Dx(), r.Dy())
}

func (t turned) At(x, y int) color.Color {
	r := t.Image.Bounds()
	w, h := r.Dx()-1, r.Dy()-1
	switch t.o {
	case 2:
		x = w - x
	case 3:
		x, y = w-x, h-y
	case 4:
		y = h - y
	case 5:
		x, y = y, x
	case 6:
		x, y = y, h-x
	case 7:
		x, y = w-y, h-x
	case 8:
		x, y = w-y, x
	}
	return t.Image.At(r.Min.X+x, r.Min.Y+y)
}

// orientation reads how the camera was held from the Exif part of a JPEG. It is 1, as
// it is, when nothing says otherwise.
func orientation(b []byte) int {
	for i := 2; i+4 <= len(b) && b[i] == 0xff; {
		kind, n := b[i+1], int(binary.BigEndian.Uint16(b[i+2:]))
		if kind == 0xda || n < 2 || i+2+n > len(b) { // the dots start here
			break
		}
		part := b[i+4 : i+2+n]
		i += 2 + n
		x, ok := bytes.CutPrefix(part, []byte("Exif\x00\x00"))
		if kind != 0xe1 || !ok || len(x) < 8 {
			continue
		}
		var o binary.ByteOrder = binary.BigEndian
		if x[0] == 'I' {
			o = binary.LittleEndian
		}
		at := uint64(o.Uint32(x[4:]))
		if at+2 > uint64(len(x)) {
			break
		}
		for k := range uint64(o.Uint16(x[at:])) {
			e := at + 2 + k*12
			if e+12 > uint64(len(x)) {
				break
			}
			if o.Uint16(x[e:]) == 0x0112 {
				return int(o.Uint16(x[e+8:]))
			}
		}
		break
	}
	return 1
}
