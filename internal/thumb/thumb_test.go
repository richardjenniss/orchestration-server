package thumb

import (
	"bytes"
	"image/jpeg"
	"testing"
)

func TestPicture(t *testing.T) {
	w, h := 1283, 721 // no multiple of anything
	ppm := append([]byte("P6\n1283 721\n255\n"), make([]byte, w*h*3)...)
	head := len(ppm) - w*h*3
	for i := range w * h {
		if i%w < w/2 {
			ppm[head+i*3] = 255 // the left half is red
		}
	}
	pix, pw, ph, err := PPM(ppm)
	if err != nil || pw != w || ph != h {
		t.Fatal(pw, ph, err)
	}
	img, err := Scale(pix, w, h, 320)
	if err != nil || img.Bounds().Dx() != 320 || img.Bounds().Dy() != 179 {
		t.Fatal(img.Bounds(), err)
	}
	if c := img.RGBAAt(10, 170); c.R != 255 || c.G != 0 {
		t.Error("left", c)
	}
	if c := img.RGBAAt(310, 5); c.R != 0 {
		t.Error("right", c)
	}
	b, err := JPEG(img)
	if err != nil || Check(b) != nil {
		t.Fatal(err, Check(b))
	}
	if c, err := jpeg.DecodeConfig(bytes.NewReader(b)); err != nil || c.Width != 320 {
		t.Error(c, err)
	}
	if img, _ := Scale(pix, w, h, 5000); img.Bounds().Dx() != MaxWidth {
		t.Error("too wide", img.Bounds())
	}
	if img, err := Scale([]byte{1, 2, 3}, 1, 1, 640); err != nil || img.Bounds().Dx() != 1 {
		t.Error("one dot", err)
	}
	if _, err := Scale(pix[:100], w, h, 320); err == nil {
		t.Error("an incomplete picture was accepted")
	}
	for _, bad := range []string{"", "P5\n1 1\n255\nx", "P6\n9999 9999\n255\nabc", "P6\n-1 5\n255\nabc"} {
		if _, _, _, err := PPM([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if Check([]byte("<script>")) == nil {
		t.Error("text passes for a picture")
	}
}
