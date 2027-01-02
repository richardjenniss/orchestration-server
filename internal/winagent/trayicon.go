package winagent

import (
	"image"
	"image/color"
)

// trayIcon draws the picture of the web interface, with a dot for the
// connection: green, or grey without one.
func trayIcon(size int, on bool) *image.NRGBA {
	const fine = 4 // points per pixel and direction
	back, white, dot := color.NRGBA{0x1b, 0x3a, 0x4b, 255}, color.NRGBA{255, 255, 255, 255}, color.NRGBA{0x8a, 0x94, 0x9b, 255}
	if on {
		dot = color.NRGBA{0x35, 0xc7, 0x59, 255}
	}
	// box is a rectangle with round corners, on a picture of 32 x 32.
	box := func(x, y, l, t, r, b, round float64) bool {
		if x < l || x > r || y < t || y > b {
			return false
		}
		dx, dy := max(l+round-x, x-(r-round), 0), max(t+round-y, y-(b-round), 0)
		return dx*dx+dy*dy <= round*round
	}
	frame := func(x, y, l, t, r, b float64) bool {
		return box(x, y, l-1.2, t-1.2, r+1.2, b+1.2, 2) && !box(x, y, l+1.2, t+1.2, r-1.2, b-1.2, .5)
	}
	at := func(x, y float64) (color.NRGBA, bool) {
		if dx, dy := x-25, y-25; dx*dx+dy*dy <= 49 {
			if dx*dx+dy*dy <= 30 {
				return dot, true
			}
			return back, true
		}
		switch {
		case !box(x, y, 0, 0, 32, 32, 6):
			return color.NRGBA{}, false
		case frame(x, y, 10, 5, 22, 12), frame(x, y, 3, 21, 11, 27), frame(x, y, 21, 21, 29, 27),
			box(x, y, 14.8, 12, 17.2, 17, 0), box(x, y, 5.8, 15.8, 26.2, 18.2, 0), box(x, y, 5.8, 17, 8.2, 20, 0), box(x, y, 23.8, 17, 26.2, 20, 0):
			return white, true
		}
		return back, true
	}
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	for py := range size {
		for px := range size {
			var r, g, b, n int
			for i := range fine * fine {
				x := (float64(px) + (float64(i%fine)+.5)/fine) * 32 / float64(size)
				y := (float64(py) + (float64(i/fine)+.5)/fine) * 32 / float64(size)
				if c, ok := at(x, y); ok {
					r, g, b, n = r+int(c.R), g+int(c.G), b+int(c.B), n+1
				}
			}
			if n > 0 {
				img.SetNRGBA(px, py, color.NRGBA{uint8(r / n), uint8(g / n), uint8(b / n), uint8(255 * n / (fine * fine))})
			}
		}
	}
	return img
}
