package agent

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"time"
	"unsafe"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// framebuffer is the client's own monitor. It uses the driver of the graphics
// chip (kms.go), or else the picture that the firmware set up, which works with
// every chip.
type framebuffer struct {
	w, h, stride, bytes int
	red, green, blue    channel
	mem                 []byte
	f                   *os.File
	kms                 uint32 // its number when a graphics driver shows it, else 0
}

type channel struct{ shift, bits uint32 }

const (
	fbGetVar   = 0x4600
	fbGetFix   = 0x4602
	kdSetMode  = 0x4b3a
	kdText     = 0
	kdGraphics = 1
)

// ioctl leaves the file in the mode in which Close ends a waiting Read, which
// f.Fd() would not.
func ioctl(f *os.File, req uintptr, arg uintptr) error {
	c, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var e syscall.Errno
	if err := c.Control(func(fd uintptr) { _, _, e = syscall.Syscall(syscall.SYS_IOCTL, fd, req, arg) }); err != nil {
		return err
	}
	if e != 0 {
		return e
	}
	return nil
}

// fbInfo reads the size and format of the picture, without mapping it.
func fbInfo(f *os.File) (*framebuffer, int, error) {
	var v [40]uint32 // struct fb_var_screeninfo
	var x [80]byte   // struct fb_fix_screeninfo
	if err := ioctl(f, fbGetVar, uintptr(unsafe.Pointer(&v))); err != nil {
		return nil, 0, err
	}
	if err := ioctl(f, fbGetFix, uintptr(unsafe.Pointer(&x))); err != nil {
		return nil, 0, err
	}
	fb := &framebuffer{w: int(v[0]), h: int(v[1]), bytes: int(v[6]) / 8, f: f,
		red: channel{v[8], v[9]}, green: channel{v[11], v[12]}, blue: channel{v[14], v[15]}}
	size := int(binary.NativeEndian.Uint32(x[24:])) // smem_len
	fb.stride = int(binary.NativeEndian.Uint32(x[48:]))
	if fb.w < 320 || fb.h < 200 || fb.bytes < 2 || fb.bytes > 4 || fb.red.bits == 0 || fb.stride*fb.h > size {
		return nil, 0, fmt.Errorf("unusable picture of %dx%d with %d bytes per point", fb.w, fb.h, fb.bytes)
	}
	return fb, size, nil
}

func openFramebuffer(path string) (*framebuffer, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	fb, size, err := fbInfo(f)
	if err == nil {
		fb.mem, err = syscall.Mmap(int(f.Fd()), 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return fb, nil
}

func (fb *framebuffer) close() {
	syscall.Munmap(fb.mem)
	fb.f.Close()
}

func (fb *framebuffer) clear() { clear(fb.mem[:fb.stride*fb.h]) }

// put writes a row of points (0xRRGGBB) into the picture.
func (fb *framebuffer) put(x, y int, row []uint32, buf []byte) {
	n := len(row) * fb.bytes
	buf = buf[:n]
	if fb.bytes == 4 && fb.red.shift == 16 && fb.green.shift == 8 && fb.blue.shift == 0 {
		for i, p := range row {
			binary.LittleEndian.PutUint32(buf[i*4:], p)
		}
	} else {
		for i, p := range row {
			c := (p>>16&255)>>(8-fb.red.bits)<<fb.red.shift | (p>>8&255)>>(8-fb.green.bits)<<fb.green.shift | (p&255)>>(8-fb.blue.bits)<<fb.blue.shift
			for b := range fb.bytes {
				buf[i*fb.bytes+b] = byte(c >> (8 * b))
			}
		}
	}
	copy(fb.mem[y*fb.stride+x*fb.bytes:], buf) // reading this memory would be slow, so it is only written
}

// scaler fits the VM's picture into the monitor and keeps its proportions.
type scaler struct {
	sw, sh, dw, dh int // source and result
	ox, oy         int // where the result begins on the monitor
}

func newScaler(sw, sh, w, h int) scaler {
	s := scaler{sw: sw, sh: sh, dw: w, dh: sh * w / sw}
	if s.dh > h {
		s.dw, s.dh = sw*h/sh, h
	}
	s.dw, s.dh = max(1, s.dw), max(1, s.dh)
	// A picture that is a few points smaller is better left sharp.
	if sw <= w && sh <= h && s.dw-sw < 16 {
		s.dw, s.dh = sw, sh
	}
	s.ox, s.oy = (w-s.dw)/2, (h-s.dh)/2
	return s
}

// fit places the picture on a monitor as its settings want it. A picture from
// the firmware can have another shape than the monitor, which then stretches it.
// If the size of the monitor was set by hand, that is evened out.
func (fb *framebuffer) fit(sw, sh int, o proto.OwnScreen) scaler {
	if o.Fill {
		return scaler{sw: sw, sh: sh, dw: fb.w, dh: fb.h}
	}
	var w, h int
	if n, _ := fmt.Sscanf(o.Size, "%dx%d", &w, &h); fb.kms != 0 || n != 2 || w < 1 || h < 1 {
		return newScaler(sw, sh, fb.w, fb.h)
	}
	s := newScaler(sw, sh, w, h)
	s.dw, s.dh = max(1, s.dw*fb.w/w), max(1, s.dh*fb.h/h)
	s.ox, s.oy = (fb.w-s.dw)/2, (fb.h-s.dh)/2
	return s
}

// draw updates the part of the monitor that shows the changed rectangle.
func (s scaler) draw(fb *framebuffer, src []uint32, x, y, w, h int, row []uint32, buf []byte) {
	if s.dw == s.sw && s.dh == s.sh {
		for i := y; i < y+h; i++ {
			fb.put(s.ox+x, s.oy+i, src[i*s.sw+x:i*s.sw+x+w], buf)
		}
		return
	}
	// One more point on each side, because neighbours are mixed.
	x0, x1 := max(0, (x-1)*s.dw/s.sw), min(s.dw, (x+w+1)*s.dw/s.sw+1)
	y0, y1 := max(0, (y-1)*s.dh/s.sh), min(s.dh, (y+h+1)*s.dh/s.sh+1)
	stepX, stepY := s.sw<<16/s.dw, s.sh<<16/s.dh
	at := func(i, step, limit int) (int, int, uint32) { // two neighbours and the weight of the second, up to 256
		p := max(0, i*step+step/2-1<<15)
		a := min(p>>16, limit-1)
		return a, min(a+1, limit-1), uint32(p >> 8 & 255)
	}
	row = row[:x1-x0]
	for j := y0; j < y1; j++ {
		ya, yb, fy := at(j, stepY, s.sh)
		ra, rb := src[ya*s.sw:(ya+1)*s.sw], src[yb*s.sw:(yb+1)*s.sw]
		for i := x0; i < x1; i++ {
			xa, xb, fx := at(i, stepX, s.sw)
			p, q, r, t := ra[xa], ra[xb], rb[xa], rb[xb]
			if p == q && r == t && p == r {
				row[i-x0] = p
				continue
			}
			wt, wr, wq := fx*fy>>8, (256-fx)*fy>>8, fx*(256-fy)>>8
			wp := 256 - wt - wr - wq
			rb1 := (p&0xff00ff)*wp + (q&0xff00ff)*wq + (r&0xff00ff)*wr + (t&0xff00ff)*wt
			g1 := (p>>8&255)*wp + (q>>8&255)*wq + (r>>8&255)*wr + (t>>8&255)*wt
			row[i-x0] = rb1>>8&0xff00ff | g1&0xff00
		}
		fb.put(s.ox+x0, s.oy+j, row, buf)
	}
}

// vncClient receives the VM's picture from QEMU, on the same machine.
type vncClient struct {
	c    net.Conn
	r    *bufio.Reader
	w, h int
}

const (
	encRaw     = 0
	encSize    = -223
	encLED     = -261
	vncTimeout = 10 * time.Second
)

func dialVNC(path string) (*vncClient, error) {
	c, err := net.DialTimeout("unix", path, 3*time.Second)
	if err != nil {
		return nil, err
	}
	return newVNC(c)
}

func newVNC(c net.Conn) (*vncClient, error) {
	v := &vncClient{c: c, r: bufio.NewReaderSize(c, 256<<10)}
	c.SetDeadline(time.Now().Add(vncTimeout))
	if err := v.hello(); err != nil {
		c.Close()
		return nil, err
	}
	c.SetDeadline(time.Time{})
	return v, nil
}

func (v *vncClient) read(n int) []byte { // errors show up at the next read of the caller
	b := make([]byte, n)
	if _, err := io.ReadFull(v.r, b); err != nil {
		clear(b)
	}
	return b
}

func (v *vncClient) hello() error {
	be := binary.BigEndian
	if string(v.read(12)) != "RFB 003.008\n" {
		return errors.New("unexpected VNC version")
	}
	io.WriteString(v.c, "RFB 003.008\n")
	v.read(int(v.read(1)[0])) // kinds of sign-in; QEMU offers "none" here
	v.c.Write([]byte{1})
	if be.Uint32(v.read(4)) != 0 {
		return errors.New("QEMU refused the connection")
	}
	v.c.Write([]byte{1}) // shared with the web console
	b := v.read(24)
	v.w, v.h = int(be.Uint16(b)), int(be.Uint16(b[2:]))
	v.read(int(be.Uint32(b[20:])))
	if _, err := v.c.Write([]byte{0, 0, 0, 0, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0}); err != nil { // 0xRRGGBB, little endian
		return err
	}
	msg := []byte{2, 0, 0, 3}
	for _, e := range []int32{encRaw, encSize, encLED} {
		msg = be.AppendUint32(msg, uint32(e))
	}
	_, err := v.c.Write(msg)
	if err == nil && (v.w == 0 || v.h == 0) {
		err = errors.New("the VM has no picture")
	}
	return err
}

func (v *vncClient) request(incremental bool) error {
	m := []byte{3, 0, 0, 0, 0, 0}
	if incremental {
		m[1] = 1
	}
	m = binary.BigEndian.AppendUint16(m, uint16(v.w))
	m = binary.BigEndian.AppendUint16(m, uint16(v.h))
	_, err := v.c.Write(m)
	return err
}

type vncEvents struct {
	size func(w, h int)
	// rect gets one changed rectangle. The points are only valid during the call.
	rect func(x, y, w, h int, points []byte)
	leds func(byte)
}

// loop reads updates until the connection ends.
func (v *vncClient) loop(ev vncEvents) error {
	be := binary.BigEndian
	if err := v.request(false); err != nil {
		return err
	}
	var points []byte
	for {
		t, err := v.r.ReadByte()
		if err != nil {
			return err
		}
		switch t {
		case 0:
			full := false
			for range int(be.Uint16(v.read(3)[1:])) {
				b := make([]byte, 12)
				if _, err := io.ReadFull(v.r, b); err != nil {
					return err
				}
				x, y, w, h := int(be.Uint16(b)), int(be.Uint16(b[2:])), int(be.Uint16(b[4:])), int(be.Uint16(b[6:]))
				switch int32(be.Uint32(b[8:])) {
				case encRaw:
					if x+w > v.w || y+h > v.h {
						return errors.New("QEMU sent a wrong rectangle")
					}
					if n := w * h * 4; cap(points) < n {
						points = make([]byte, n)
					}
					if _, err := io.ReadFull(v.r, points[:w*h*4]); err != nil {
						return err
					}
					if w > 0 && h > 0 {
						ev.rect(x, y, w, h, points[:w*h*4])
					}
				case encSize:
					if w == 0 || h == 0 {
						return errors.New("the VM has no picture")
					}
					v.w, v.h, full = w, h, true
					ev.size(w, h)
				case encLED:
					ev.leds(v.read(1)[0])
				default:
					return errors.New("QEMU sent an unknown encoding")
				}
			}

			if err := v.request(!full); err != nil {
				return err
			}
		case 1: // color map, only for other formats
			v.read(int(be.Uint16(v.read(5)[3:])) * 6)
		case 2: // bell
		case 3: // clipboard
			io.CopyN(io.Discard, v.r, int64(be.Uint32(v.read(7)[3:])))
		default:
			return errors.New("QEMU sent an unknown message")
		}
	}
}
