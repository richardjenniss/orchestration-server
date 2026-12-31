package agent

import (
	"bytes"
	"fmt"
	"image/png"
	"os"
	"strings"
	"testing"
)

// screenshot turns a PNG into what QEMU writes for a screendump.
func screenshot(t *testing.T, name string) *picture {
	t.Helper()
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	r := img.Bounds()
	fmt.Fprintf(&b, "P6\n%d %d\n255\n", r.Dx(), r.Dy())
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			c, g, bl, _ := img.At(x, y).RGBA()
			b.Write([]byte{byte(c >> 8), byte(g >> 8), byte(bl >> 8)})
		}
	}
	p, err := parsePPM(b.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func shown(p *picture, id string) bool {
	for _, l := range p.idLines() {
		if l.shows(strings.ToUpper(id)) {
			return true
		}
	}
	return false
}

// The pictures are Windows 11's own recovery screens, in the usual and in the
// older style, with a sample drive from the cryptsetup project.
func TestRecoveryScreen(t *testing.T) {
	for _, name := range []string{"recovery-blue.png", "recovery-text.png", "recovery-busy.png"} {
		p := screenshot(t, "testdata/"+name)
		if !shown(p, "79342515-351d-4c1d-bc1d-0046b5a2c879") {
			t.Errorf("%s: the key ID on the screen is not recognized", name)
		}
		for _, id := range []string{
			"e7e48bae-ff13-4f14-8222-971d469fae0d",
			"b7adc334-fe6d-4ae4-b5c4-1c1d0dbc335b",
			"64311dea-4587-4029-924a-ba299647998e",
			"79342516-351d-4c1d-bc1d-1146b5a2c889",
			"00000000-0000-0000-0000-000000000000",
		} {
			if shown(p, id) {
				t.Errorf("%s: %s is not on the screen", name, id)
			}
		}
	}
}

func TestOtherScreens(t *testing.T) {
	plain := &picture{w: 640, h: 480, p: make([]byte, 640*480)}
	if len(plain.idLines()) != 0 {
		t.Error("a key ID on an empty screen")
	}
	for _, s := range []string{"", "P6\n", "P6\n10 10\n255\nxx", "P5\n1 1\n255\n..."} {
		if _, err := parsePPM([]byte(s)); err == nil {
			t.Errorf("%q was accepted", s)
		}
	}
}
