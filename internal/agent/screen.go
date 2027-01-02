package agent

import (
	"context"
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

const fbPath = "/dev/fb0"

// monitorFree lets one localScreen at a time have the monitor.
var monitorFree = make(chan struct{}, 1)

// localScreen shows the VM on the client's own monitor and lets people there
// use it, while the web console shows the same.
type localScreen struct {
	tty   string
	dial  func() (net.Conn, error) // to the VNC server with the picture
	sized func(w, h int)           // gets the size of the picture, can be nil
	send  func([]any)
	state func(string) // tells what is on the monitor
	card  bool         // the VM draws on a graphics card of its own, and only needs the keyboard and mouse

	mu     sync.Mutex
	status bool // the status screen is shown instead
	blank  bool // nothing is shown and typed for a moment
	redraw chan struct{}
}

// guard keeps a mistake in the local screen from taking the agent down, which
// has the VM to look after.
func guard(what string) {
	if e := recover(); e != nil {
		log.Printf("%s: %v\n%s", what, e, debug.Stack())
	}
}

func (s *localScreen) poke() {
	select {
	case s.redraw <- struct{}{}:
	default:
	}
}

func (s *localScreen) setBlank(on bool) {
	s.mu.Lock()
	s.blank = on
	s.mu.Unlock()
	s.poke()
}

func (s *localScreen) toggle() {
	s.mu.Lock()
	s.status = !s.status
	s.mu.Unlock()
	s.poke()
}

func (s *localScreen) mode() (status, blank bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status, s.blank
}

// run shows the VM until ctx ends.
func (s *localScreen) run(ctx context.Context) {
	defer guard("local screen")
	select { // the one before has to give the monitor back first
	case monitorFree <- struct{}{}:
		defer func() { <-monitorFree }()
	case <-ctx.Done():
		return
	}
	if s.card {
		s.runCard(ctx)
		return
	}
	if fb, err := openFramebuffer(fbPath); err != nil { // the text needs it too
		log.Print("local screen: ", err)
		s.state(proto.ScreenNone)
		return
	} else {
		fb.close()
	}
	tty, err := os.OpenFile(s.tty, os.O_RDWR, 0)
	if err != nil {
		log.Print("local screen: ", err)
		s.state(proto.ScreenNone)
		return
	}
	defer tty.Close()
	defer s.state("")
	defer ioctl(tty, kdSetMode, kdText) // Linux draws its text again

	in := newLocalInput(s.send, s.toggle)
	defer in.close()
	go func() {
		for ctx.Err() == nil {
			in.scan()
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
			}
		}
	}()
	for ctx.Err() == nil {
		if err := s.show(ctx, tty, in); err != nil && ctx.Err() == nil {
			log.Print("local screen: ", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

func (s *localScreen) show(ctx context.Context, tty *os.File, in *localInput) error {
	c, err := s.dial()
	if err != nil {
		return err
	}
	v, err := newVNC(c)
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { v.c.Close() })
	defer stop()
	defer v.c.Close()

	var mu sync.Mutex // guards the picture and the monitor
	var src []uint32
	var sc scaler
	var fb *framebuffer // nil while the status screen is shown
	var row []uint32
	var buf []byte
	drawn := make(chan struct{}, 1)
	plugged := "" // the monitors when the picture was set up
	visible := false
	release := func() {
		if fb != nil {
			fb.close()
			fb = nil
		}
	}
	defer func() { mu.Lock(); defer mu.Unlock(); visible = false; release() }()
	changed := func() {
		select {
		case drawn <- struct{}{}:
		default:
		}
	}
	scale := func() {
		if fb != nil && sc.sw > 0 {
			sc = fb.fit(sc.sw, sc.sh, ownScreen())
		}
	}
	held := false // what QEMU says itself is kept from the monitor
	size := func(w, h int) {
		src, sc = make([]uint32, w*h), scaler{sw: w, sh: h}
		scale()
		if visible {
			fb.clear()
			changed()
		}
		in.size(w, h)
		if s.sized != nil {
			s.sized(w, h)
		}
	}
	apply := func() {
		mu.Lock()
		defer mu.Unlock()
		status, blank := s.mode()
		visible = !status && !blank
		in.setActive(visible)
		if status {
			release() // Linux shows its text again
			ioctl(tty, kdSetMode, kdText)
			s.state(proto.ScreenStatus)
			return
		}
		ioctl(tty, kdSetMode, kdGraphics)
		if fb == nil {
			var err error
			plugged = pluggedIn()
			if fb, err = openKMS(); err != nil {
				fb, err = openFramebuffer(fbPath)
			}
			if err != nil {
				log.Print("local screen: ", err)
				visible = false
				in.setActive(false)
				s.state(proto.ScreenNone)
				return
			}
			row, buf = make([]uint32, max(fb.w, 1)), make([]byte, fb.w*4)
			scale()
		}
		fb.clear()
		if held = hold(src, sc.sw, sc.sh); visible && !held {
			sc.draw(fb, src, 0, 0, sc.sw, sc.sh, row, buf)
		}
		changed()
		s.state(proto.ScreenVM)
	}
	size(v.w, v.h)
	apply()
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer guard("local screen")
		look := time.NewTicker(2 * time.Second)
		defer look.Stop()
		for {
			select {
			case <-done:
				return
			case <-s.redraw:
				apply()
			case <-look.C: // for another monitor
				if status, _ := s.mode(); status || pluggedIn() == plugged {
					continue
				}
				mu.Lock()
				visible = false
				release()
				mu.Unlock()
				apply()
			}
		}
	}()
	go func() {
		defer guard("local screen")
		for {
			select {
			case <-done:
				return
			case <-drawn:
			}
			time.Sleep(15 * time.Millisecond) // what comes together is shown together
			mu.Lock()
			if fb != nil {
				fb.flush()
			}
			mu.Unlock()
		}
	}()
	return v.loop(vncEvents{
		size: func(w, h int) { mu.Lock(); defer mu.Unlock(); size(w, h) },
		rect: func(x, y, w, h int, points []byte) {
			mu.Lock()
			defer mu.Unlock()
			for i := range h {
				d := src[(y+i)*sc.sw+x:]
				for j := range w {
					d[j] = binary.LittleEndian.Uint32(points[(i*w+j)*4:]) & 0xffffff
				}
			}
			was := held
			if held = hold(src, sc.sw, sc.sh); !visible || was && held {
				return
			}
			if held {
				fb.clear()
			} else if was {
				sc.draw(fb, src, 0, 0, sc.sw, sc.sh, row, buf)
			} else {
				sc.draw(fb, src, x, y, w, h, row, buf)
			}
			changed()
		},
		leds: in.setLEDs,
	})
}

// hold recognizes QEMU's own notes, such as "Guest has not initialized the
// display (yet)": one line in the middle of a black picture of 640x480. They
// would tell that this is a VM.
func hold(src []uint32, w, h int) bool {
	if w != 640 || h != 480 || len(src) < w*h || ownScreen().ShowStart {
		return false
	}
	for i, p := range src[:w*h] {
		if y := i / w; p != 0 && (y < 224 || y >= 256) {
			return false
		}
	}
	return true
}

// pluggedIn changes when another monitor is connected, or is to be used in another way.
func pluggedIn() string {
	var b strings.Builder
	o := ownScreen()
	fmt.Fprintln(&b, o.Size, o.Fill)
	for _, m := range monitorsIn(drmDir, "") {
		b.WriteString(m.Port + " " + m.Name + " " + m.Size() + "\n")
	}
	return b.String()
}
