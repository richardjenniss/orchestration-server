package photo

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"
)

// shot is a picture as a phone makes it: red at the top left, with an orientation and a place.
func shot(t *testing.T, w, h, orientation int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			c := color.RGBA{0, 0, 255, 255}
			if x < w/2 && y < h/2 {
				c = color.RGBA{255, 0, 0, 255}
			}
			img.Set(x, y, c)
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	exif := append([]byte("Exif\x00\x00II*\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00"), byte(orientation), 0, 0, 0, 0, 0, 0, 0)
	exif = append(exif, "GPS 49.2827N"...)
	n := len(exif) + 2
	return append(append([]byte{0xff, 0xd8, 0xff, 0xe1, byte(n >> 8), byte(n)}, exif...), b.Bytes()[2:]...)
}

func TestClean(t *testing.T) {
	// Where the red corner has to be: left or right, top or bottom.
	for o, want := range map[int][2]bool{1: {true, true}, 2: {false, true}, 3: {false, false}, 4: {true, false}, 5: {true, true}, 6: {false, true}, 7: {false, false}, 8: {true, false}} {
		b, err := Clean(shot(t, 80, 40, o))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte("GPS")) || bytes.Contains(b, []byte("Exif")) {
			t.Error("the place is still in the picture")
		}
		img, err := jpeg.Decode(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		w, h := img.Bounds().Dx(), img.Bounds().Dy()
		if tall := o >= 5; tall != (h > w) {
			t.Errorf("orientation %d: %d x %d", o, w, h)
		}
		for _, left := range []bool{true, false} {
			for _, top := range []bool{true, false} {
				x, y := w*3/4, h*3/4
				if left {
					x = w / 4
				}
				if top {
					y = h / 4
				}
				r, _, _, _ := img.At(x, y).RGBA()
				if red := r > 0x8000; red != ([2]bool{left, top} == want) {
					t.Errorf("orientation %d: left %v, top %v is red: %v", o, left, top, red)
				}
			}
		}
	}
}

func TestSizes(t *testing.T) {
	b, err := Clean(shot(t, 3000, 1500, 6))
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := jpeg.DecodeConfig(bytes.NewReader(b)); c.Width != 1280 || c.Height != 2560 {
		t.Errorf("%d x %d", c.Width, c.Height)
	}
	if b, err = Thumb(b, 320); err != nil {
		t.Fatal(err)
	}
	if c, _ := jpeg.DecodeConfig(bytes.NewReader(b)); c.Width != 160 || c.Height != 320 {
		t.Errorf("%d x %d", c.Width, c.Height)
	}
	var p bytes.Buffer
	png.Encode(&p, image.NewRGBA(image.Rect(0, 0, 10, 10)))
	b, err = Clean(p.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	img, _ := jpeg.Decode(bytes.NewReader(b))
	if r, _, _, _ := img.At(5, 5).RGBA(); r < 0xf000 {
		t.Error("transparent did not become white")
	}
	for _, bad := range [][]byte{nil, []byte("<svg/>"), shot(t, 20, 20, 1)[:200]} {
		if _, err := Clean(bad); err == nil {
			t.Error("accepted what is no picture")
		}
	}
	// Damaged Exif must not stop the program.
	s := shot(t, 20, 20, 6)
	for i := 6; i < 50; i++ {
		x := bytes.Clone(s)
		x[i] = 0xff
		Clean(x)
	}
}
