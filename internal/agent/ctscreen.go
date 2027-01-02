package agent

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/thumb"
)

// The client's own monitor shows one thing at a time: the VM, the desktop of a
// container or the text console of one.

// onMonitor is a container on the monitor.
type onMonitor struct {
	id      string
	desktop bool
}

// frontNow chooses what belongs on the monitor. The caller holds m.mu.
func (m *ctManager) frontNow(vm bool) string {
	able := func(c *container) bool { return c != nil && c.state == proto.CTRunning && !c.in.Config.NoScreen }
	if able(m.list[m.pick]) {
		return m.pick
	}
	if vm {
		return frontVM
	}
	var last *container
	for _, c := range m.list {
		if able(c) && (last == nil || c.since.After(last.since)) {
			last = c
		}
	}
	if last == nil {
		return ""
	}
	return last.in.ID
}

// wantsScreen tells whether the VM runs and may be on the monitor.
func (v *vmManager) wantsScreen() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.q != nil && (!v.session.Console.NoScreen || v.card != nil) && (v.inst == nil || v.inst.State != proto.InstallRunning)
}

// onScreen tells whether a container is on the monitor.
func (m *ctManager) onScreen() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.shown.id != ""
}

func (m *ctManager) choose(id string) error {
	if id != frontVM && m.signing != nil && m.signing() {
		return errors.New("a remote terminal has this client's monitor")
	}
	m.mu.Lock()
	c := m.list[id]
	switch {
	case id == frontVM:
	case c == nil || c.state != proto.CTRunning:
		m.mu.Unlock()
		return errors.New("the container is not running")
	case c.in.Config.NoScreen:
		m.mu.Unlock()
		return errors.New("this container is set to stay off the client's monitor")
	}
	m.pick = id
	m.mu.Unlock()
	m.arrange()
	m.notify()
	return nil
}

// arrange brings what has to be on the monitor there.
func (m *ctManager) arrange() {
	if m.tty == "" {
		return
	}
	m.arranging.Lock()
	defer m.arranging.Unlock()
	vm := m.vm.wantsScreen()
	hold := m.hold != nil && m.hold()
	m.mu.Lock()
	if vm && !m.vmThere && m.pick != frontVM {
		m.pick = "" // whoever starts the VM wants to see it
	}
	m.vmThere = vm
	m.front = m.frontNow(vm)
	var want onMonitor
	c := m.list[m.front]
	if c != nil && !hold {
		want = onMonitor{m.front, c.desktop}
	}
	same := want == m.shown
	if !same {
		if m.hide != nil {
			m.hide()
			m.hide = nil
		}
		m.shown = want
		if want.id != "" {
			ctx, cancel := context.WithCancel(context.Background())
			m.hide = cancel
			if want.desktop {
				go m.runDesktop(ctx, c)
			} else {
				go m.runText(ctx, c)
			}
		}
	}
	m.mu.Unlock()
	m.vm.arrange()
	if !same {
		m.notify()
	}
}

func (m *ctManager) runDesktop(ctx context.Context, c *container) {
	in := &vncInput{}
	s := &localScreen{tty: m.tty, redraw: make(chan struct{}, 1), sized: in.size, send: in.send, state: func(string) {}}
	s.dial = func() (net.Conn, error) {
		x, err := m.dialDesktop(c)
		if err == nil {
			in.connect(x)
		}
		return x, err
	}
	s.run(ctx)
}

const (
	vtActivate   = 0x5606
	vtWaitActive = 0x5607
)

func showVT(n int) {
	f, err := os.OpenFile("/dev/tty0", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return
	}
	defer f.Close()
	ioctl(f, vtActivate, uintptr(n))
	done := make(chan struct{})
	go func() { ioctl(f, vtWaitActive, uintptr(n)); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
}

// runText has the container's console on a text screen of its own. Ctrl+Alt+F1
// shows the agent's screen, and Ctrl+Alt+F8 the container again.
func (m *ctManager) runText(ctx context.Context, c *container) {
	defer guard("container console")
	select {
	case monitorFree <- struct{}{}:
		defer func() { <-monitorFree }()
	case <-ctx.Done():
		return
	}
	home, err := strconv.Atoi(strings.TrimPrefix(m.tty, "/dev/tty"))
	if err != nil {
		home = 1
	}
	showVT(ctVT)
	defer showVT(home)
	for ctx.Err() == nil {
		tty, err := os.OpenFile("/dev/tty"+strconv.Itoa(ctVT), os.O_RDWR|unix.O_NOCTTY, 0)
		if err != nil {
			log.Print("container console: ", err)
			return
		}
		tty.WriteString("\033c" + c.in.Name + "\r\n\r\n")
		// With the usual key to leave it, Ctrl+A would not reach the container.
		cmd := c.lxc(ctx, "lxc-console", "-t", "0", "-e", "^]")
		cmd.Stdin, cmd.Stdout = tty, tty
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		err = cmd.Start()
		if err == nil {
			stop := context.AfterFunc(ctx, func() { cmd.Process.Signal(syscall.SIGTERM) })
			err = cmd.Wait()
			stop()
		}
		tty.Close()
		if err != nil && ctx.Err() == nil {
			log.Print("container console: ", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
}

// vncInput passes keys and the mouse on to a VNC server. It gets the same
// events that QEMU takes.
type vncInput struct {
	mu      sync.Mutex
	c       net.Conn
	w, h    int
	x, y    int
	buttons byte
}

func (v *vncInput) connect(c net.Conn) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.c, v.buttons = c, 0
}

func (v *vncInput) size(w, h int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.w, v.h = w, h
}

var vncButtons = map[string]byte{"left": 1, "middle": 2, "right": 4, "wheel-up": 8, "wheel-down": 16}

func (v *vncInput) send(events []any) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.c == nil {
		return
	}
	be := binary.BigEndian
	var out []byte
	pointer := func() {
		out = append(out, 5, v.buttons)
		out = be.AppendUint16(out, uint16(v.x))
		out = be.AppendUint16(out, uint16(v.y))
	}
	moved := false
	for _, e := range events {
		b, _ := json.Marshal(e)
		var ev struct {
			Type string
			Data struct {
				Axis   string
				Value  int
				Button string
				Down   bool
				Key    struct{ Data int }
			}
		}
		if json.Unmarshal(b, &ev) != nil {
			continue
		}
		switch d := ev.Data; ev.Type {
		case "abs":
			if d.Axis == "x" {
				v.x = d.Value * max(0, v.w-1) / 32767
			} else {
				v.y = d.Value * max(0, v.h-1) / 32767
			}
			moved = true
		case "btn":
			if d.Down {
				v.buttons |= vncButtons[d.Button]
			} else {
				v.buttons &^= vncButtons[d.Button]
			}
			pointer()
			moved = false
		case "key":
			if moved {
				pointer()
				moved = false
			}
			// QEMU's extended key event: the key as a number, whatever it types.
			down := uint16(0)
			if d.Down {
				down = 1
			}
			out = append(out, 255, 0)
			out = be.AppendUint16(out, down)
			out = be.AppendUint32(out, 0)
			out = be.AppendUint32(out, uint32(d.Key.Data))
		}
	}
	if moved {
		pointer()
	}
	if len(out) > 0 {
		v.c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		v.c.Write(out)
		v.c.SetWriteDeadline(time.Time{})
	}
}

// picture takes a picture of the desktop that is in front, for the page that
// shows all clients.
func (m *ctManager) picture(width int) (*proto.ScreenPicture, error) {
	m.mu.Lock()
	c := m.list[m.frontNow(false)]
	if c == nil || !c.desktop {
		c = nil
		for _, x := range m.list { // another one may have a desktop
			if x.desktop && x.state == proto.CTRunning && (c == nil || x.since.After(c.since)) {
				c = x
			}
		}
	}
	m.mu.Unlock()
	if c == nil {
		return nil, errors.New("no container with a desktop runs")
	}
	x, err := m.dialDesktop(c)
	if err != nil {
		return nil, err
	}
	pix, w, h, err := grab(x)
	if err != nil {
		return nil, err
	}
	img, err := thumb.Scale(pix, w, h, width)
	if err != nil {
		return nil, err
	}
	b, err := thumb.JPEG(img)
	return &proto.ScreenPicture{JPEG: b}, err
}

// grab reads one whole picture from a VNC server, as red, green and blue.
func grab(x net.Conn) ([]byte, int, int, error) {
	v, err := newVNC(x)
	if err != nil {
		return nil, 0, 0, err
	}
	defer x.Close()
	x.SetDeadline(time.Now().Add(vncTimeout))
	w, h := v.w, v.h
	pix, seen := make([]byte, w*h*3), 0
	err = v.loop(vncEvents{
		size: func(int, int) { x.Close() },
		leds: func(byte) {},
		rect: func(px, py, rw, rh int, points []byte) {
			if px+rw > w || py+rh > h {
				return
			}
			for i := range rh {
				for j := range rw {
					s, d := points[(i*rw+j)*4:], pix[((py+i)*w+px+j)*3:]
					d[0], d[1], d[2] = s[2], s[1], s[0]
				}
			}
			if seen += rw * rh; seen >= w*h {
				x.Close()
			}
		},
	})
	if seen < w*h {
		return nil, 0, 0, err
	}
	return pix, w, h, nil
}
