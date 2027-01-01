// Package thumb makes the small pictures of the Screens page.
package thumb

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
)

// MaxWidth is the widest picture anybody may ask for.
const MaxWidth = 960

// Scale makes a picture smaller by averaging, which keeps text on a screen
// readable for longer than picking single dots. It never makes one larger.
// pix has three bytes per dot: red, green, blue.
func Scale(pix []byte, w, h, width int) (*image.RGBA, error) {
	if w < 1 || h < 1 || len(pix) < w*h*3 {
		return nil, errors.New("the picture is incomplete")
	}
	width = min(max(width, 16), MaxWidth, w)
	height := max(1, h*width/w)
	out := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		y0, y1 := y*h/height, max((y+1)*h/height, y*h/height+1)
		for x := range width {
			x0, x1 := x*w/width, max((x+1)*w/width, x*w/width+1)
			var r, g, b int
			for sy := y0; sy < y1; sy++ {
				row := pix[(sy*w+x0)*3 : (sy*w+x1)*3]
				for i := 0; i < len(row); i += 3 {
					r, g, b = r+int(row[i]), g+int(row[i+1]), b+int(row[i+2])
				}
			}
			n, o := (y1-y0)*(x1-x0), out.PixOffset(x, y)
			out.Pix[o], out.Pix[o+1], out.Pix[o+2], out.Pix[o+3] = byte(r/n), byte(g/n), byte(b/n), 255
		}
	}
	return out, nil
}

func JPEG(img image.Image) ([]byte, error) {
	var b bytes.Buffer
	err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 72})
	return b.Bytes(), err
}

// PPM reads what QEMU writes for a screendump.
func PPM(b []byte) (pix []byte, w, h int, err error) {
	r := bytes.NewReader(b)
	br := bufio.NewReader(r)
	var depth int
	if _, err := fmt.Fscanf(br, "P6\n%d %d\n%d\n", &w, &h, &depth); err != nil || depth != 255 {
		return nil, 0, 0, errors.New("unknown format")
	}
	b = b[len(b)-r.Len()-br.Buffered():]
	if w < 1 || h < 1 || w > 1<<15 || h > 1<<15 || len(b) < w*h*3 {
		return nil, 0, 0, errors.New("incomplete")
	}
	return b[:w*h*3], w, h, nil
}

// Check says whether b is a small JPEG, before it is handed to a browser.
func Check(b []byte) error {
	c, err := jpeg.DecodeConfig(io.LimitReader(bytes.NewReader(b), 64<<10))
	if err != nil || c.Width > MaxWidth || c.Height > 4*MaxWidth || len(b) > 1<<20 {
		return errors.New("the client sent no usable picture")
	}
	return nil
}
