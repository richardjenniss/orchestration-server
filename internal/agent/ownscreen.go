package agent

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/thumb"
)

// The web console can also show the client's own monitor: the VM or the desktop
// that is on it, or else its text, such as the start menu. Linux keeps the text
// of each screen as characters, so this makes a picture of them with the same
// font, and a small VNC server hands that to the browser.

// onMonitor tells what is on the client's monitor: "rdp", "vm:" or "ct:" with
// an ID, or "text". The VM comes along.
func (a *Agent) onMonitor() (string, *vmManager) {
	if a.term.status().Busy() {
		return "rdp", nil
	}
	if v := a.vms.onMonitor(); v != nil && v.front() {
		return "vm:" + v.vmID, v
	}
	a.ct.mu.Lock()
	defer a.ct.mu.Unlock()
	if a.ct.shown.desktop {
		return "ct:" + a.ct.shown.id, nil
	}
	return "text", nil
}

func (a *Agent) openOwn(tunnel string) error {
	front, v := a.onMonitor()
	var local net.Conn
	var err error
	switch {
	case front == "rdp": // what somebody does there is not for others to see
		return errTerminalBusy
	case v != nil:
		local, err = net.DialTimeout("unix", v.vncSocket(), 3*time.Second)
	case front == "text":
		t := &textScreen{}
		if err = t.look(); err == nil {
			var far net.Conn
			local, far = net.Pipe()
			go func() {
				defer guard("text screen")
				defer far.Close()
				t.serve(far)
			}()
		}
	default:
		if c := a.ct.get(strings.TrimPrefix(front, "ct:")); c != nil {
			local, err = a.ct.dialDesktop(c)
		} else {
			err = errors.New("the container is not running")
		}
	}
	if err != nil {
		return err
	}
	go func() {
		c, err := a.tunnel(tunnel)
		if err != nil {
			local.Close()
			return
		}
		// Once something else is on the monitor, the browser connects again.
		done := make(chan struct{})
		go func() {
			for {
				select {
				case <-done:
					return
				case <-time.After(500 * time.Millisecond):
				}
				if now, _ := a.onMonitor(); now != front {
					local.Close()
					return
				}
			}
		}()
		proto.Pipe(local, c)
		close(done)
	}()
	return nil
}

func (a *Agent) textPicture(front string, width int) (*proto.ScreenPicture, error) {
	if front == "rdp" {
		return &proto.ScreenPicture{Note: "A remote terminal is in use on this client"}, nil
	}
	t := &textScreen{}
	if err := t.look(); err != nil {
		return nil, err
	}
	img := t.draw(0, t.rows)
	pix := make([]byte, 0, len(img.Pix)*3)
	for _, p := range img.Pix {
		c := t.colors[p].(color.RGBA)
		pix = append(pix, c.R, c.G, c.B)
	}
	out, err := thumb.Scale(pix, img.Rect.Dx(), img.Rect.Dy(), width)
	if err != nil {
		return nil, err
	}
	b, err := thumb.JPEG(out)
	return &proto.ScreenPicture{JPEG: b}, err
}

const (
	kdFontOp      = 0x4b72
	gioCmap       = 0x4b70
	vtGetHiFont   = 0x560d
	fontPitch     = 32 // rows that the kernel keeps for each character
	maxFontW      = 64
	encTightPNG   = -260
	textEvery     = 60 * time.Millisecond
	activeVT      = "/sys/class/tty/tty0/active"
	maxTextCells  = 1 << 16
	maxClipboard  = 1 << 20
	maxTextPixels = 1 << 26
	menuVT        = 1 // the agent hides the cursor there
)

// textScreen is the text console that is shown now.
type textScreen struct {
	vt         int
	cols, rows int
	cx, cy     int    // the cursor, negative without one
	cells      []byte // two bytes each: the character in the font, and its colors
	hi         uint16 // the bit that a font of more than 256 characters uses
	fw, fh     int
	font       []byte
	colors     color.Palette
}

// look reads what is on the screen.
func (t *textScreen) look() error {
	vt, err := strconv.Atoi(strings.TrimPrefix(readFile(activeVT), "tty"))
	if err != nil {
		return errors.New("this client has no text screen")
	}
	if vt != t.vt || t.font == nil {
		if err := t.setup(vt); err != nil {
			return err
		}
	}
	f, err := os.Open(fmt.Sprintf("/dev/vcsa%d", vt))
	if err != nil {
		return err
	}
	defer f.Close()
	b := make([]byte, 4+t.cols*t.rows*2)
	n, err := io.ReadFull(f, b)
	if n < len(b) {
		t.font = nil // it has another size now
		return fmt.Errorf("the text screen could not be read: %w", err)
	}
	t.cx, t.cy, t.cells = int(b[2]), int(b[3]), b[4:]
	if vt == menuVT || b[2] == 255 || b[3] == 255 {
		t.cx, t.cy = -1, -1
	}
	return nil
}

func (t *textScreen) setup(vt int) error {
	name := "/dev/tty" + strconv.Itoa(vt)
	f, err := os.OpenFile(name, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	var size [4]uint16
	if err := ioctl(f, unix.TIOCGWINSZ, uintptr(unsafe.Pointer(&size))); err != nil {
		return err
	}
	rows, cols := int(size[0]), int(size[1])
	if rows < 1 || cols < 1 || rows*cols > maxTextCells {
		return errors.New("the text screen has an unusable size")
	}
	font := make([]byte, 512*fontPitch*maxFontW/8)
	op := struct {
		op, flags, w, h, count uint32
		data                   *byte
	}{op: 1, w: maxFontW, h: fontPitch, count: 512, data: &font[0]}
	if err := ioctl(f, kdFontOp, uintptr(unsafe.Pointer(&op))); err != nil {
		return errors.New("this client has no picture of its text screen")
	}
	runtime.KeepAlive(font)
	fw, fh := int(op.w), int(op.h)
	if fw < 4 || fw > maxFontW || fh < 4 || fh > fontPitch || rows*fh*cols*fw > maxTextPixels {
		return errors.New("the text screen has an unusable font")
	}
	var cmap [48]byte
	if err := ioctl(f, gioCmap, uintptr(unsafe.Pointer(&cmap))); err != nil {
		return err
	}
	t.hi = 0
	if v, err := os.Open(fmt.Sprintf("/dev/vcsa%d", vt)); err == nil {
		ioctl(v, vtGetHiFont, uintptr(unsafe.Pointer(&t.hi)))
		v.Close()
	}
	t.colors = make(color.Palette, 16)
	for i := range 16 { // the kernel counts red, green, blue from the other end
		p := cmap[(i&8|i&1<<2|i&2|i>>2&1)*3:]
		t.colors[i] = color.RGBA{p[0], p[1], p[2], 255}
	}
	t.vt, t.cols, t.rows, t.fw, t.fh, t.font = vt, cols, rows, fw, fh, font
	return nil
}

// draw makes the picture of some rows.
func (t *textScreen) draw(from, to int) *image.Paletted {
	img := image.NewPaletted(image.Rect(0, 0, t.cols*t.fw, (to-from)*t.fh), t.colors)
	line := (t.fw + 7) / 8
	for r := from; r < to; r++ {
		for c := range t.cols {
			v := binary.NativeEndian.Uint16(t.cells[(r*t.cols+c)*2:])
			ch, fg, bg := int(v&255), v>>8&15, v>>12&7
			switch {
			case t.hi == 0x100: // the picture console moves the colors up by one bit
				ch, fg, bg = int(v&511), v>>9&15, v>>13&7
			case t.hi != 0 && v&t.hi != 0:
				ch, fg = ch+256, fg&7
			}
			if fg == 0 && bg == 0 && ch == 32 {
				continue
			}
			g := t.font[ch*fontPitch*line:]
			for y := range t.fh {
				o := img.PixOffset(c*t.fw, (r-from)*t.fh+y)
				under := r == t.cy && c == t.cx && y >= t.fh-max(2, t.fh/8)
				for x := range t.fw {
					if under || g[y*line+x/8]&(0x80>>(x&7)) != 0 {
						img.Pix[o+x] = byte(fg)
					} else {
						img.Pix[o+x] = byte(bg)
					}
				}
			}
		}
	}
	return img
}

// serve is the VNC server for one browser.
func (t *textScreen) serve(c net.Conn) {
	be, r := binary.BigEndian, bufio.NewReader(c)
	get := func(n int) []byte {
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return nil
		}
		return b
	}
	io.WriteString(c, "RFB 003.008\n")
	if get(12) == nil {
		return
	}
	c.Write([]byte{1, 1}) // no password: the server has checked who this is
	if get(1) == nil {
		return
	}
	c.Write([]byte{0, 0, 0, 0})
	if get(1) == nil {
		return
	}
	w, h, name := t.cols*t.fw, t.rows*t.fh, "Client"
	hello := be.AppendUint16(be.AppendUint16(nil, uint16(w)), uint16(h))
	hello = append(hello, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0)
	hello = append(be.AppendUint32(hello, uint32(len(name))), name...)
	if _, err := c.Write(hello); err != nil {
		return
	}

	var mu sync.Mutex
	wanted, whole := false, false
	stop := make(chan struct{})
	defer close(stop)
	go func() { // sends what has changed
		defer guard("text screen")
		defer c.Close()
		var old []byte
		ox, oy := -1, -1
		for {
			select {
			case <-stop:
				return
			case <-time.After(textEvery):
			}
			mu.Lock()
			go1, all := wanted, whole
			mu.Unlock()
			if !go1 {
				continue
			}
			vt := t.vt
			if err := t.look(); err != nil || t.cols*t.fw != w || t.rows*t.fh != h {
				return // the browser connects again
			}
			if vt != t.vt || all {
				old = nil
			}
			msg, n := t.changes(old, ox, oy)
			if n == 0 {
				continue
			}
			mu.Lock()
			wanted, whole = false, false
			mu.Unlock()
			old, ox, oy = t.cells, t.cx, t.cy
			if _, err := c.Write(msg); err != nil {
				return
			}
		}
	}()

	var keys keyBytes
	for {
		k, err := r.ReadByte()
		if err != nil {
			return
		}
		var b []byte
		switch k {
		case 0:
			b = get(19)
		case 2:
			if b = get(3); b != nil {
				b = get(int(be.Uint16(b[1:])) * 4)
				if !bytes.Contains(b, be.AppendUint32(nil, encodingBits(encTightPNG))) {
					return // only our own web page is expected here
				}
			}
		case 3:
			if b = get(9); b != nil {
				mu.Lock()
				wanted, whole = true, whole || b[0] == 0
				mu.Unlock()
			}
		case 4:
			if b = get(7); b != nil {
				typed, vt := keys.press(be.Uint32(b[3:]), b[0] != 0)
				if vt > 0 {
					showVT(vt)
				}
				typeInto(typed)
			}
		case 5:
			b = get(5)
		case 6:
			if b = get(7); b != nil {
				n := be.Uint32(b[3:])
				if n > maxClipboard {
					return
				}
				io.CopyN(io.Discard, r, int64(n))
			}
		}
		if b == nil {
			return
		}
	}
}

func encodingBits(e int32) uint32 { return uint32(e) }

// changes makes the message with the rows that differ from old.
func (t *textScreen) changes(old []byte, ox, oy int) ([]byte, int) {
	be, line, n := binary.BigEndian, t.cols*2, 0
	differs := func(r int) bool {
		return len(old) != len(t.cells) || (ox != t.cx || oy != t.cy) && (r == oy || r == t.cy) || !bytes.Equal(old[r*line:(r+1)*line], t.cells[r*line:(r+1)*line])
	}
	msg := []byte{0, 0, 0, 0}
	for r := 0; r < t.rows; r++ {
		if !differs(r) {
			continue
		}
		end := r + 1
		for end < t.rows && differs(end) {
			end++
		}
		var b bytes.Buffer
		if (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&b, t.draw(r, end)) != nil {
			return nil, 0
		}
		msg = be.AppendUint16(be.AppendUint16(msg, 0), uint16(r*t.fh))
		msg = be.AppendUint16(be.AppendUint16(msg, uint16(t.cols*t.fw)), uint16((end-r)*t.fh))
		msg = append(be.AppendUint32(msg, encodingBits(encTightPNG)), 0xa0) // a PNG follows
		for l := b.Len(); ; {                                               // its length, seven bits at a time
			if l < 128 {
				msg = append(msg, byte(l))
				break
			}
			if l>>7 < 128 {
				msg = append(msg, byte(l)|128, byte(l>>7))
				break
			}
			msg = append(msg, byte(l)|128, byte(l>>7)|128, byte(l>>14))
			break
		}
		msg = append(msg, b.Bytes()...)
		n++
		r = end
	}
	be.PutUint16(msg[2:], uint16(n))
	return msg, n
}

// ---- keys ----

// keyBytes turns key presses into what a keyboard sends to a text screen.
type keyBytes struct{ ctrl, alt bool }

var keyText = map[uint32]string{
	0xff08: "\x7f", 0xff09: "\t", 0xff0d: "\r", 0xff8d: "\r", 0xff1b: "\033", 0xfe20: "\033[Z",
	0xff50: "\033[1~", 0xff51: "\033[D", 0xff52: "\033[A", 0xff53: "\033[C", 0xff54: "\033[B", 0xff55: "\033[5~", 0xff56: "\033[6~", 0xff57: "\033[4~", 0xff63: "\033[2~", 0xffff: "\033[3~",
	0xff95: "\033[1~", 0xff96: "\033[D", 0xff97: "\033[A", 0xff98: "\033[C", 0xff99: "\033[B", 0xff9a: "\033[5~", 0xff9b: "\033[6~", 0xff9c: "\033[4~", 0xff9e: "\033[2~", 0xff9f: "\033[3~",
	0xffaa: "*", 0xffab: "+", 0xffac: ",", 0xffad: "-", 0xffae: ".", 0xffaf: "/", 0xffbd: "=", 0x20ac: "€",
	0xffbe: "\033[[A", 0xffbf: "\033[[B", 0xffc0: "\033[[C", 0xffc1: "\033[[D", 0xffc2: "\033[[E", 0xffc3: "\033[17~", 0xffc4: "\033[18~", 0xffc5: "\033[19~", 0xffc6: "\033[20~", 0xffc7: "\033[21~", 0xffc8: "\033[23~", 0xffc9: "\033[24~",
}

// press returns what to type, or the text screen that Ctrl+Alt and a function key ask for.
func (k *keyBytes) press(sym uint32, down bool) (string, int) {
	switch sym {
	case 0xffe3, 0xffe4:
		k.ctrl = down
	case 0xffe9, 0xffea, 0xffe7, 0xffe8:
		k.alt = down
	}
	if !down {
		return "", 0
	}
	if k.ctrl && k.alt {
		// The seventh belongs to pictures. Everything else with these two keys,
		// such as Ctrl+Alt+Del, would be for the whole client.
		if n := int(sym) - 0xffbe + 1; n >= 1 && n <= 12 && n != 7 {
			return "", n
		}
		return "", 0
	}
	s := keyText[sym]
	switch {
	case s != "":
	case sym >= 0x20 && sym <= 0x7e, sym >= 0xa0 && sym <= 0xff:
		s = string(rune(sym))
	case sym >= 0xffb0 && sym <= 0xffb9:
		s = string(rune('0' + sym - 0xffb0))
	case sym > 0x1000000 && sym <= 0x110ffff:
		s = string(rune(sym - 0x1000000))
	}
	if k.ctrl && len(s) == 1 {
		switch c := s[0]; {
		case c == ' ' || c == '2':
			s = "\x00"
		case c >= '@' && c <= '~' && c != '`':
			s = string(rune(c & 31))
		}
	}
	if k.alt && s != "" {
		s = "\033" + s
	}
	return s, 0
}

// typeInto puts keys into the text screen that is shown, as if they came from its keyboard.
func typeInto(s string) {
	if s == "" {
		return
	}
	f, err := os.OpenFile("/dev/"+readFile(activeVT), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return
	}
	defer f.Close()
	for i := range len(s) {
		c := s[i]
		ioctl(f, unix.TIOCSTI, uintptr(unsafe.Pointer(&c)))
	}
}
