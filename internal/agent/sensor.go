package agent

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// USB devices that are sensors: readers for cards and buttons, which are keyboards
// to Linux, and everything at a serial port. Nobody else has them meanwhile.

const (
	sensorRetry   = 2 * time.Second
	readerPause   = 300 * time.Millisecond // after that, a reader without Enter at the end is done
	pinEvery      = 50 * time.Millisecond
	maxSensorWait = 500 // events that are kept while the server is away
)

// Sensors watches them. Next gives what they notice, in order.
type Sensors struct {
	mu    sync.Mutex
	list  map[string]*usbSensor
	queue []queuedEvent
	wake  chan struct{}
	note  func()
}

type queuedEvent struct {
	proto.SensorEvent
	at time.Time
}

type usbSensor struct {
	proto.USBSensor
	cancel context.CancelFunc
	done   chan struct{}
	err    string
}

// NewSensors tells changed when Status gives another answer.
func NewSensors(changed func()) *Sensors {
	return &Sensors{list: map[string]*usbSensor{}, wake: make(chan struct{}, 1), note: changed}
}

// sensorPorts are the USB ports whose devices are sensors now. The screen of a VM asks
// this before it takes a keyboard.
var sensorPorts sync.Map

// sensorAt tells that a device, by its path in /sys, is a sensor.
func sensorAt(sys string) bool {
	p, err := filepath.EvalSymlinks(sys)
	if err != nil {
		return false
	}
	for _, x := range strings.Split(p, "/") {
		if _, ok := sensorPorts.Load(x); ok {
			return true
		}
	}
	return false
}

var errSensor = errors.New("this device is used as a sensor")

// Set replaces the list of sensors. Those that stay the same go on.
func (s *Sensors) Set(l []proto.USBSensor) error {
	seen := map[string]bool{}
	for _, x := range l {
		if x.ID == "" || seen[x.ID] || seen[x.Port] || !usbIDRE.MatchString(x.Port) {
			return errors.New("the list of sensors is damaged")
		}
		seen[x.ID], seen[x.Port] = true, true
	}
	s.mu.Lock()
	var old []*usbSensor
	for id, x := range s.list {
		if !slices.Contains(l, x.USBSensor) {
			x.cancel()
			old = append(old, x)
			delete(s.list, id)
		}
	}
	s.mu.Unlock()
	for _, x := range old {
		<-x.done
		sensorPorts.Delete(x.Port)
	}
	s.mu.Lock()
	for _, x := range l {
		if s.list[x.ID] != nil {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		y := &usbSensor{USBSensor: x, cancel: cancel, done: make(chan struct{})}
		s.list[x.ID] = y
		sensorPorts.Store(x.Port, true)
		go s.watch(ctx, y)
	}
	s.mu.Unlock()
	s.changed()
	return nil
}

func (s *Sensors) changed() {
	if s.note != nil {
		s.note()
	}
}

func (s *Sensors) Status() []proto.SensorStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []proto.SensorStatus
	for id, x := range s.list {
		out = append(out, proto.SensorStatus{ID: id, Error: x.err})
	}
	slices.SortFunc(out, func(a, b proto.SensorStatus) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// Next waits for the next event. done says whether it has arrived, otherwise it comes again.
func (s *Sensors) Next(ctx context.Context) (e proto.SensorEvent, done func(bool), err error) {
	for {
		s.mu.Lock()
		if len(s.queue) > 0 {
			q := s.queue[0]
			s.queue = s.queue[1:]
			s.mu.Unlock()
			q.Ago = time.Since(q.at).Milliseconds()
			return q.SensorEvent, func(ok bool) {
				if !ok {
					s.mu.Lock()
					s.queue = append([]queuedEvent{q}, s.queue...)
					s.mu.Unlock()
				}
			}, nil
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return e, nil, ctx.Err()
		case <-s.wake:
		}
	}
}

func (s *Sensors) put(e proto.SensorEvent) {
	s.mu.Lock()
	s.queue = append(s.queue, queuedEvent{e, time.Now()})
	if n := len(s.queue) - maxSensorWait; n > 0 {
		s.queue = slices.Delete(s.queue, 0, n)
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Sensors) watch(ctx context.Context, x *usbSensor) {
	defer close(x.done)
	for {
		err := func() (err error) {
			defer func() {
				if e := recover(); e != nil {
					err = fmt.Errorf("the sensor failed: %v", e)
				}
			}()
			if usbKind(x.Port) != x.Kind {
				return errors.New("it is not plugged in")
			}
			up := func() { s.state(x, "") }
			put := func(e proto.SensorEvent) { e.ID = x.ID; s.put(e) }
			switch x.Mode {
			case proto.SensorReader, proto.SensorButton:
				return readKeys(ctx, usbDir(x.Port), x.Mode == proto.SensorReader, up, put)
			case proto.SensorSerial, proto.SensorPins:
				return readSerial(ctx, usbDir(x.Port), x.USBSensor, up, put)
			}
			return errors.New("this client does not know such a sensor")
		}()
		if ctx.Err() != nil {
			return
		}
		if err == nil || errors.Is(err, io.EOF) || errors.Is(err, unix.ENODEV) || errors.Is(err, unix.EIO) {
			err = errors.New("it is not plugged in")
		}
		s.state(x, err.Error())
		select {
		case <-ctx.Done():
			return
		case <-time.After(sensorRetry):
		}
	}
}

func (s *Sensors) state(x *usbSensor, text string) {
	s.mu.Lock()
	same := x.err == text
	x.err = text
	s.mu.Unlock()
	if !same {
		s.changed()
	}
}

// ---- readers and buttons ----

// keyChars are the characters that readers type, by the numbers of the keys.
var keyChars = func() map[uint16]byte {
	m := map[uint16]byte{11: '0', 12: '-', 82: '0', 74: '-', 52: '/', 39: ';', 13: '=', 57: ' '}
	for i := range uint16(9) {
		m[2+i] = '1' + byte(i)
	}
	for i, c := range "QWERTYUIOP" {
		m[16+uint16(i)] = byte(c)
	}
	for i, c := range "ASDFGHJKL" {
		m[30+uint16(i)] = byte(c)
	}
	for i, c := range "ZXCVBNM" {
		m[44+uint16(i)] = byte(c)
	}
	for i, c := range map[uint16]byte{79: '1', 80: '2', 81: '3', 75: '4', 76: '5', 77: '6', 71: '7', 72: '8', 73: '9'} { // number pad
		m[i] = c
	}
	return m
}()

func isEnter(code uint16) bool { return code == 28 || code == 96 }

// typed collects what a reader types.
type typed struct{ b []byte }

func (t *typed) key(code uint16) (text string, done bool) {
	if isEnter(code) {
		return t.take()
	}
	if c := keyChars[code]; c != 0 && len(t.b) < proto.MaxSensorText {
		t.b = append(t.b, c)
	}
	return "", false
}

func (t *typed) take() (string, bool) {
	s := strings.TrimSpace(string(t.b))
	t.b = nil
	return s, s != ""
}

// keyPresses lists the keys that went down. The repeats of one that is held don't count.
func keyPresses(b []byte) (out []uint16) {
	for ; len(b) >= inputEventSize; b = b[inputEventSize:] {
		if binary.NativeEndian.Uint16(b[16:]) == evKey && binary.NativeEndian.Uint32(b[20:]) == 1 {
			out = append(out, binary.NativeEndian.Uint16(b[18:]))
		}
	}
	return out
}

func readKeys(ctx context.Context, dir string, reader bool, up func(), put func(proto.SensorEvent)) error {
	l, _ := filepath.Glob(dir + "/" + filepath.Base(dir) + ":*/*/input/input*/event*")
	more, _ := filepath.Glob(dir + "/" + filepath.Base(dir) + ":*/input/input*/event*")
	l = append(l, more...)
	if len(l) == 0 {
		return errors.New("Linux does not see a keyboard or button in this device")
	}
	type press struct {
		code uint16
		err  error
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan press)
	var taken error
	n := 0
	for _, p := range l {
		f, err := os.OpenFile("/dev/input/"+filepath.Base(p), os.O_RDONLY, 0)
		if err != nil {
			taken = err
			continue
		}
		defer f.Close()
		// Until the screen of a VM has let go of it, this fails.
		if err := ioctl(f, evioc(1, 0x90, 4), 1); err != nil {
			taken = errors.New("something else uses this device")
			continue
		}
		n++
		go func() {
			buf := make([]byte, 64*inputEventSize)
			for {
				k, err := f.Read(buf)
				for _, c := range keyPresses(buf[:k]) {
					select {
					case ch <- press{code: c}:
					case <-ctx.Done():
						return
					}
				}
				if err != nil {
					select {
					case ch <- press{err: err}:
					case <-ctx.Done():
					}
					return
				}
			}
		}()
	}
	if n < len(l) {
		return taken
	}
	up()
	var t typed
	pause := time.NewTimer(time.Hour)
	defer pause.Stop()
	text := func(s string, ok bool) {
		if ok {
			put(proto.SensorEvent{What: proto.SensorText, Text: s})
		}
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case k := <-ch:
			if k.err != nil {
				return k.err
			}
			if !reader {
				put(proto.SensorEvent{What: proto.SensorPress, Text: strconv.Itoa(int(k.code))})
				continue
			}
			text(t.key(k.code))
			pause.Reset(readerPause)
		case <-pause.C:
			text(t.take())
		}
	}
}

// ---- serial ports ----

var baudFlags = map[int]uint32{1200: unix.B1200, 2400: unix.B2400, 4800: unix.B4800, 9600: unix.B9600, 19200: unix.B19200, 38400: unix.B38400, 57600: unix.B57600, 115200: unix.B115200, 230400: unix.B230400}

// serialNode is the serial port of a USB device.
func serialNode(dir string) (string, error) {
	var l []string
	for n := range usbNodes(dir) {
		if strings.HasPrefix(n, "ttyUSB") || strings.HasPrefix(n, "ttyACM") {
			l = append(l, n)
		}
	}
	if len(l) == 0 {
		return "", errors.New("Linux does not see a serial port in this device")
	}
	slices.Sort(l)
	return "/dev/" + l[0], nil
}

func readSerial(ctx context.Context, dir string, x proto.USBSensor, up func(), put func(proto.SensorEvent)) error {
	node, err := serialNode(dir)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(node, os.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("the serial port can't be opened: %w", err)
	}
	defer f.Close()
	if ioctl(f, unix.TIOCEXCL, 0) != nil {
		return errors.New("something else uses this serial port")
	}
	return serialPort(ctx, f, x, up, put)
}

func serialPort(ctx context.Context, f *os.File, x proto.USBSensor, up func(), put func(proto.SensorEvent)) error {
	c, err := f.SyscallConn()
	if err != nil {
		return err
	}
	control := func(fn func(fd int) error) (err error) {
		if e := c.Control(func(fd uintptr) { err = fn(int(fd)) }); e != nil {
			return e
		}
		return err
	}
	speed := baudFlags[x.Baud]
	if speed == 0 {
		speed = unix.B9600
	}
	err = control(func(fd int) error {
		t := unix.Termios{Cflag: unix.CS8 | unix.CREAD | unix.CLOCAL | speed, Ispeed: speed, Ospeed: speed}
		t.Cc[unix.VMIN] = 1
		return unix.IoctlSetTermios(fd, unix.TCSETS, &t)
	})
	if err != nil {
		return fmt.Errorf("the serial port can't be set up: %w", err)
	}
	if x.Mode == proto.SensorPins {
		return readPins(ctx, control, up, put)
	}
	stop := context.AfterFunc(ctx, func() { f.Close() })
	defer stop()
	up()
	return sensorLines(f, func(s string) { put(proto.SensorEvent{What: proto.SensorText, Text: s}) })
}

// readPins watches a switch. DTR and RTS are the ones with the voltage, and the switch
// connects one of them with CTS, DSR, DCD or RI.
func readPins(ctx context.Context, control func(func(int) error) error, up func(), put func(proto.SensorEvent)) error {
	if err := control(func(fd int) error { return unix.IoctlSetPointerInt(fd, unix.TIOCMBIS, unix.TIOCM_DTR|unix.TIOCM_RTS) }); err != nil {
		return errors.New("the serial port has no pins for a switch")
	}
	t := time.NewTicker(pinEvery)
	defer t.Stop()
	first, was, last := true, false, false
	for {
		bits := 0
		if err := control(func(fd int) (err error) { bits, err = unix.IoctlGetInt(fd, unix.TIOCMGET); return err }); err != nil {
			return err
		}
		on := bits&(unix.TIOCM_CTS|unix.TIOCM_DSR|unix.TIOCM_CAR|unix.TIOCM_RI) != 0
		if on == last && (first || on != was) { // the same twice, because a switch bounces
			if first {
				up()
			}
			first, was = false, on
			put(proto.SensorEvent{What: proto.SensorPin, On: on})
		}
		last = on
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// sensorLines passes on each line. Readers for cards put a number between the
// characters 2 and 3 instead.
func sensorLines(r io.Reader, line func(string)) error {
	var cur []byte
	buf := make([]byte, 1024)
	for {
		n, err := r.Read(buf)
		for _, b := range buf[:n] {
			switch {
			case b == '\n' || b == '\r' || b == 3:
				if s := strings.TrimSpace(strings.ToValidUTF8(string(cur), "")); s != "" {
					line(s)
				}
				cur = cur[:0]
			case b == 2:
				cur = cur[:0]
			case (b >= ' ' || b == '\t') && b != 127 && len(cur) < proto.MaxSensorText:
				cur = append(cur, b)
			}
		}
		if err != nil {
			return err
		}
	}
}
