package agent

import (
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/richardjenniss/orchestration-server/internal/keyboard"
)

// Numbers from Linux's input-event-codes.h.
const (
	evKey, evRel, evAbs, evLED = 1, 2, 3, 0x11

	relX, relY, relWheel   = 0, 1, 8
	absX, absY             = 0, 1
	keyF12, keyA           = 88, 30
	keyLeftCtrl, keyLeftA  = 29, 56
	keyRightCtrl, keyRghtA = 97, 100
	btnLeft, btnRight      = 0x110, 0x111
	btnTouch, btnToolTwo   = 0x14a, 0x14d
	propPointer            = 0
	inputEventSize         = 24
)

func evioc(dir, nr, size uintptr) uintptr { return dir<<30 | size<<16 | 'E'<<8 | nr }

// inputDevice is a keyboard, mouse, touchpad or touch screen at the client.
type inputDevice struct {
	f        *os.File
	name     string
	touchpad bool
	min, max [2]int32 // range of absolute positions
}

func (d *inputDevice) bits(ev uintptr) []byte {
	b := make([]byte, 96)
	ioctl(d.f, evioc(2, 0x20+ev, uintptr(len(b))), uintptr(unsafe.Pointer(&b[0])))
	return b
}

func hasBit(b []byte, n int) bool { return n/8 < len(b) && b[n/8]>>(n%8)&1 != 0 }

// openInput takes a device for the VM alone. It returns nil for what the VM
// can't use, such as the power button.
func openInput(path string) *inputDevice {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil
	}
	d := &inputDevice{f: f}
	name := make([]byte, 128)
	ioctl(f, evioc(2, 0x06, uintptr(len(name))), uintptr(unsafe.Pointer(&name[0])))
	d.name = strings.TrimRight(string(name), "\x00")
	types, keys, rel, abs := d.bits(0), d.bits(evKey), d.bits(evRel), d.bits(evAbs)
	useful := hasBit(types, evRel) && hasBit(rel, relX) || hasBit(keys, btnLeft)
	if hasBit(types, evAbs) && hasBit(abs, absX) && (hasBit(keys, btnTouch) || hasBit(keys, btnLeft)) {
		useful = true
		prop := make([]byte, 8)
		ioctl(f, evioc(2, 0x09, uintptr(len(prop))), uintptr(unsafe.Pointer(&prop[0])))
		d.touchpad = hasBit(prop, propPointer)
		for i := range 2 {
			var info [6]int32
			ioctl(f, evioc(2, 0x40+uintptr(i), 24), uintptr(unsafe.Pointer(&info)))
			d.min[i], d.max[i] = info[1], info[2]
		}
	}
	for k := range 128 {
		useful = useful || hasBit(keys, k) && keyboard.EvdevNumber(k) != 0
	}
	if !useful || ioctl(f, evioc(1, 0x90, 4), 1) != nil {
		f.Close()
		return nil
	}
	return d
}

// localInput sends what people do at the client's own keyboard and mouse to the VM.
type localInput struct {
	send   func([]any) // to QEMU
	hotkey func()

	mu      sync.Mutex
	w, h    float64 // the VM's picture
	x, y    float64
	active  bool // the VM is on the monitor
	pressed map[int]bool
	buttons map[string]bool
	devs    map[string]*inputDevice
	leds    byte
	closed  bool

	relative bool // only tell how far the mouse moved, not where it is
	rx, ry   float64
}

func newLocalInput(send func([]any), hotkey func()) *localInput {
	return &localInput{send: send, hotkey: hotkey, pressed: map[int]bool{}, buttons: map[string]bool{}, devs: map[string]*inputDevice{}, w: 1, h: 1}
}

// scan opens devices that are new. It runs again and again, because keyboards
// get plugged in and come back from the VM.
func (l *localInput) scan() {
	paths, _ := filepath.Glob("/dev/input/event*")
	for _, p := range paths {
		l.mu.Lock()
		known := l.devs[p] != nil
		l.mu.Unlock()
		if sensor := sensorAt("/sys/class/input/" + filepath.Base(p)); sensor || known {
			if sensor && known { // it has become one
				l.mu.Lock()
				if d := l.devs[p]; d != nil {
					d.f.Close()
				}
				l.mu.Unlock()
			}
			continue
		}
		d := openInput(p)
		if d == nil {
			continue
		}
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			d.f.Close()
			return
		}
		l.devs[p] = d
		leds := l.leds
		l.mu.Unlock()
		d.setLEDs(leds)
		go func() {
			defer guard("local input")
			l.read(d)
			l.mu.Lock()
			delete(l.devs, p)
			l.mu.Unlock()
			d.f.Close()
			l.release()
		}()
	}
}

func (l *localInput) close() {
	l.setActive(false)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	for _, d := range l.devs {
		ioctl(d.f, evioc(1, 0x90, 4), 0) // the status screen gets the keyboard back
		d.f.Close()
	}
}

func (l *localInput) size(w, h int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.x, l.y = l.x/l.w*float64(w), l.y/l.h*float64(h)
	l.w, l.h = float64(w), float64(h)
}

func (l *localInput) setActive(on bool) {
	if !on {
		l.release()
	}
	l.mu.Lock()
	l.active = on
	l.mu.Unlock()
}

// release lets go of everything, so that no key stays down in the VM.
func (l *localInput) release() {
	l.mu.Lock()
	var ev []any
	for k := range l.pressed {
		ev = append(ev, keyEvent(k, false))
	}
	for b := range l.buttons {
		ev = append(ev, buttonEvent(b, false))
	}
	clear(l.pressed)
	clear(l.buttons)
	on := l.active
	l.mu.Unlock()
	if on && len(ev) > 0 {
		l.send(ev)
	}
}

func (d *inputDevice) setLEDs(state byte) {
	b := make([]byte, 0, 4*inputEventSize)
	add := func(t, code uint16, value uint32) {
		b = append(b, make([]byte, 16)...)
		b = binary.NativeEndian.AppendUint16(b, t)
		b = binary.NativeEndian.AppendUint16(b, code)
		b = binary.NativeEndian.AppendUint32(b, value)
	}
	for bit, code := range []uint16{2, 0, 1} { // VNC counts scroll, num, caps; Linux num, caps, scroll
		add(evLED, code, uint32(state>>bit&1))
	}
	add(0, 0, 0)
	d.f.Write(b)
}

func (l *localInput) setLEDs(state byte) {
	l.mu.Lock()
	l.leds = state
	var devs []*inputDevice
	for _, d := range l.devs {
		devs = append(devs, d)
	}
	l.mu.Unlock()
	for _, d := range devs {
		d.setLEDs(state)
	}
}

func buttonEvent(b string, down bool) any {
	return obj{"type": "btn", "data": obj{"button": b, "down": down}}
}

var mouseButtons = map[uint16]string{btnLeft: "left", btnRight: "right", 0x112: "middle", 0x113: "side", 0x114: "extra"}

// read passes on a device's events until it goes away.
func (l *localInput) read(d *inputDevice) {
	var p pad
	buf := make([]byte, 64*inputEventSize)
	var ev []any
	var dx, dy float64
	moved := false
	for {
		n, err := d.f.Read(buf)
		if err != nil {
			return
		}
		for b := buf[:n]; len(b) >= inputEventSize; b = b[inputEventSize:] {
			t, code := binary.NativeEndian.Uint16(b[16:]), binary.NativeEndian.Uint16(b[18:])
			val := int32(binary.NativeEndian.Uint32(b[20:]))
			switch t {
			case evKey:
				switch {
				case mouseButtons[code] != "":
					ev = append(ev, l.button(mouseButtons[code], val != 0)...)
				case code == btnTouch && d.touchpad:
					if p.touch(val != 0, time.Now()) {
						ev = append(ev, buttonEvent("left", true), buttonEvent("left", false))
					}
				case code == btnTouch: // a finger on a touch screen
					ev = append(ev, l.button("left", val != 0)...)
				case code == btnToolTwo:
					p.two = val != 0
					p.known = [2]bool{}
				default:
					ev = append(ev, l.key(int(code), val)...)
				}
			case evRel:
				switch code {
				case relX:
					dx += float64(val)
				case relY:
					dy += float64(val)
				case relWheel:
					ev = append(ev, wheel(int(val))...)
				}
			case evAbs:
				if code > absY {
					break
				}
				if d.touchpad {
					m, scroll := p.move(int(code), val, d)
					if code == absX {
						dx += m
					} else {
						dy += m
					}
					ev = append(ev, wheel(scroll)...)
				} else if r := d.max[code] - d.min[code]; r > 0 {
					l.mu.Lock()
					pos := float64(val-d.min[code]) / float64(r)
					if code == absX {
						l.x = pos * l.w
					} else {
						l.y = pos * l.h
					}
					l.mu.Unlock()
					moved = true
				}
			case 0: // end of one report
				if dx != 0 || dy != 0 {
					l.move(dx, dy)
					dx, dy, moved = 0, 0, true
				}
				if moved {
					ev = append(l.position(), ev...)
					moved = false
				}
				l.mu.Lock()
				on := l.active
				l.mu.Unlock()
				if on && len(ev) > 0 {
					l.send(ev)
				}
				ev = nil
			}
		}
	}
}

func (l *localInput) key(code int, val int32) []any {
	n := keyboard.EvdevNumber(code)
	l.mu.Lock()
	ctrl := l.pressed[keyLeftCtrl] || l.pressed[keyboard.EvdevNumber(keyRightCtrl)]
	alt := l.pressed[keyLeftA] || l.pressed[keyboard.EvdevNumber(keyRghtA)]
	if code == keyF12 && val == 1 && ctrl && alt {
		l.mu.Unlock()
		go l.hotkey()
		return nil
	}
	defer l.mu.Unlock()
	if n == 0 || val == 0 && !l.pressed[n] {
		return nil
	}
	if val == 0 {
		delete(l.pressed, n)
	} else {
		l.pressed[n] = true
	}
	return []any{keyEvent(n, val != 0)} // a value of 2 is the keyboard's repeat
}

func (l *localInput) button(b string, down bool) []any {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buttons[b] == down {
		return nil
	}
	if down {
		l.buttons[b] = true
	} else {
		delete(l.buttons, b)
	}
	return []any{buttonEvent(b, down)}
}

func wheel(n int) []any {
	b := "wheel-up"
	if n < 0 {
		b, n = "wheel-down", -n
	}
	var ev []any
	for range min(n, 10) {
		ev = append(ev, buttonEvent(b, true), buttonEvent(b, false))
	}
	return ev
}

// move adds a mouse's movement. Fast movements reach further.
func (l *localInput) move(dx, dy float64) {
	if l.relative { // the system in the VM makes fast movements reach further
		l.rx, l.ry = l.rx+dx, l.ry+dy
		return
	}
	f := 1 + min(math.Hypot(dx, dy)/12, 1.5)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.x = max(0, min(l.w-1, l.x+dx*f))
	l.y = max(0, min(l.h-1, l.y+dy*f))
}

func (l *localInput) position() []any {
	if l.relative {
		x, y := math.Trunc(l.rx), math.Trunc(l.ry)
		l.rx, l.ry = l.rx-x, l.ry-y
		var ev []any
		for _, a := range []struct {
			name string
			n    float64
		}{{"x", x}, {"y", y}} {
			if a.n != 0 {
				ev = append(ev, obj{"type": "rel", "data": obj{"axis": a.name, "value": int(a.n)}})
			}
		}
		return ev
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	axis := func(name string, v, size float64) any {
		return obj{"type": "abs", "data": obj{"axis": name, "value": int(max(0, min(32767, v/max(1, size-1)*32767)))}}
	}
	return []any{axis("x", l.x, l.w), axis("y", l.y, l.h)}
}

// pad turns the finger positions of a laptop's touchpad into mouse movement:
// one finger moves, two scroll, and a short tap clicks.
type pad struct {
	two      bool
	known    [2]bool
	last     [2]int32
	since    time.Time
	distance float64
	scrolled float64
	hadTwo   bool
}

func (p *pad) touch(on bool, now time.Time) (tap bool) {
	if on {
		p.since, p.distance, p.scrolled, p.hadTwo = now, 0, 0, p.two
	} else {
		tap = now.Sub(p.since) < 200*time.Millisecond && p.distance < 10 && !p.hadTwo
	}
	p.known = [2]bool{}
	return tap
}

func (p *pad) move(axis int, val int32, d *inputDevice) (moved float64, scroll int) {
	delta := val - p.last[axis]
	known := p.known[axis]
	p.last[axis], p.known[axis] = val, true
	p.hadTwo = p.hadTwo || p.two
	if !known {
		return 0, 0
	}
	// The width of the pad is about two thirds of a screen.
	m := float64(delta) / float64(max(1, d.max[absX]-d.min[absX])) * 900
	p.distance += math.Abs(m)
	if !p.two {
		return m, 0
	}
	if axis == absY {
		p.scrolled += m
		scroll = int(p.scrolled / 25)
		p.scrolled -= float64(scroll) * 25
	}
	return 0, -scroll
}
