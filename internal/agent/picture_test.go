package agent

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func testFB(w, h int) *framebuffer {
	return &framebuffer{w: w, h: h, stride: w * 4, bytes: 4, red: channel{16, 8}, green: channel{8, 8}, blue: channel{0, 8}, mem: make([]byte, w*h*4)}
}

func (fb *framebuffer) at(x, y int) uint32 {
	return binary.LittleEndian.Uint32(fb.mem[y*fb.stride+x*4:])
}

func TestScaler(t *testing.T) {
	for _, c := range []struct{ sw, sh, w, h, dw, dh int }{
		{1920, 1080, 1920, 1080, 1920, 1080},
		{1912, 1080, 1920, 1080, 1912, 1080},
		{800, 600, 1920, 1080, 1440, 1080},
		{1920, 1080, 1024, 768, 1024, 576},
		{720, 400, 1920, 1080, 1920, 1066},
	} {
		s := newScaler(c.sw, c.sh, c.w, c.h)
		if s.dw != c.dw || s.dh != c.dh {
			t.Errorf("%+v: %+v", c, s)
		}
		// Every size has to stay inside the monitor, also for changes at the edges.
		fb, src := testFB(c.w, c.h), make([]uint32, c.sw*c.sh)
		for i := range src {
			src[i] = 0x336699
		}
		row, buf := make([]uint32, c.w), make([]byte, c.w*4)
		for _, r := range [][4]int{{0, 0, c.sw, c.sh}, {c.sw - 1, c.sh - 1, 1, 1}, {0, 0, 1, 1}} {
			s.draw(fb, src, r[0], r[1], r[2], r[3], row, buf)
		}
		for _, p := range [][2]int{{s.ox, s.oy}, {s.ox + s.dw - 1, s.oy + s.dh - 1}, {c.w / 2, c.h / 2}} {
			if got := fb.at(p[0], p[1]); got != 0x336699 {
				t.Errorf("%+v at %v: %06x", c, p, got)
			}
		}
	}
}

func TestPartialDrawEqualsFull(t *testing.T) {
	const sw, sh = 64, 40
	src := make([]uint32, sw*sh)
	s := newScaler(sw, sh, 100, 70)
	a, b := testFB(100, 70), testFB(100, 70)
	row, buf := make([]uint32, 100), make([]byte, 400)
	s.draw(a, src, 0, 0, sw, sh, row, buf)
	for y := 10; y < 17; y++ {
		for x := 20; x < 33; x++ {
			src[y*sw+x] = uint32(x*y*7919) & 0xffffff
		}
	}
	s.draw(a, src, 20, 10, 13, 7, row, buf)
	s.draw(b, src, 0, 0, sw, sh, row, buf)
	if string(a.mem) != string(b.mem) {
		t.Error("drawing only the change left something old on the monitor")
	}
}

func TestPut565(t *testing.T) {
	fb := &framebuffer{w: 2, h: 1, stride: 4, bytes: 2, red: channel{11, 5}, green: channel{5, 6}, blue: channel{0, 5}, mem: make([]byte, 4)}
	fb.put(0, 0, []uint32{0xff0000, 0x00ff00}, make([]byte, 8))
	if a, b := binary.LittleEndian.Uint16(fb.mem), binary.LittleEndian.Uint16(fb.mem[2:]); a != 0xf800 || b != 0x07e0 {
		t.Errorf("%04x %04x", a, b)
	}
}

func TestScreenArgs(t *testing.T) {
	for in, want := range map[string]string{"": "xres=1280,yres=1024", "640x480": "xres=640,yres=480", "1366x768": "xres=1360,yres=768",
		"1920x1080": "xres=1920,yres=1080", "9x9": "xres=1280,yres=1024", "auto": "vgamem_mb=64,xres=1920,yres=1080", "full": "vgamem_mb=64,xres=3840,yres=2160,refresh_rate=50000"} {
		if a := (&vmManager{}).screenArgs(&proto.StartVM{Config: proto.VMConfig{Screen: in}, Monitor: "3840x2160"}); !strings.HasSuffix(a[1], want) {
			t.Errorf("%q: %v", in, a)
		}
	}
}
