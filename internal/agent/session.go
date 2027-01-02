package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// setSession keeps the session on the RAM disk, for when the agent restarts.
func (v *vmManager) setSession(s session) error {
	v.mu.Lock()
	v.session = s
	v.mu.Unlock()
	b, _ := json.Marshal(s)
	return os.WriteFile(v.file("session.json"), b, 0o600)
}

func (v *vmManager) setConsole(c proto.Console) error {
	v.mu.Lock()
	s, on := v.session, v.q != nil
	v.mu.Unlock()
	if !on {
		return nil // the next start brings its own settings
	}
	s.Console = c
	err := v.setSession(s)
	v.localScreen()
	v.notify()
	return err
}

// screenArgs gives the VM a monitor whose best size is the chosen one. The
// system in the VM reads that when it starts and can still choose another.
func (v *vmManager) screenArgs(in *proto.StartVM) []string {
	if in.Config.OnlyCard() {
		return nil
	}
	size := cmp.Or(in.Console.Own.Size, in.Monitor)
	if v.monitorSize != nil {
		size = cmp.Or(v.monitorSize(), size)
	}
	w, h := proto.ScreenSize(in.Config.Screen, size)
	mem := 64
	for w*h*4 > mem<<20 {
		mem *= 2
	}
	// The card only has widths that are a multiple of 8, so 1366 becomes 1360.
	card := fmt.Sprintf("VGA,id="+webScreen+",vgamem_mb=%d,xres=%d,yres=%d", mem, w&^7, h)
	// At QEMU's 75 Hz, a 4K picture doesn't fit into the part of the EDID that
	// UEFI firmware reads, and the VM would start with 1280x800.
	if hz := 655_000_000 * 5 / 7 / (w * h); hz < 75 {
		card += fmt.Sprintf(",refresh_rate=%d", min(hz, 50)*1000)
	}
	return []string{"-device", card}
}

// bestSize is what screenArgs chose.
func bestSize(args []string) string {
	var w, h int
	for _, f := range strings.Split(args[len(args)-1], ",") {
		fmt.Sscanf(f, "xres=%d", &w)
		fmt.Sscanf(f, "yres=%d", &h)
	}
	return fmt.Sprintf("%dx%d", w, h)
}

// measure finds out which size the VM's picture has now.
func (v *vmManager) measure() {
	v.mu.Lock()
	q := v.q
	v.mu.Unlock()
	if q == nil {
		return
	}
	c, err := dialVNC(v.vncSocket())
	if err != nil {
		return
	}
	c.c.Close()
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.q == q {
		v.width, v.height = c.w, c.h
	}
}

// localScreen starts or ends the display on the client's monitor, whichever
// is right now. An installation stays off it, so that nobody disturbs it.
func (v *vmManager) localScreen() {
	front := v.front == nil || v.front()
	v.mu.Lock()
	defer v.mu.Unlock()
	want := front && v.q != nil && v.input != nil && (!v.session.Console.NoScreen || v.card != nil) && v.tty != "" && (v.inst == nil || v.inst.State != proto.InstallRunning)
	if want == (v.screen != nil) {
		return
	}
	if !want {
		v.hide()
		v.screen, v.hide = nil, nil
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &localScreen{tty: v.tty, card: v.card != nil, dial: func() (net.Conn, error) { return net.DialTimeout("unix", v.vncSocket(), 3*time.Second) }, redraw: make(chan struct{}, 1), send: func(ev []any) { v.sendInput(ev) }, state: func(st string) {
		v.mu.Lock()
		changed := v.onLocal != st
		v.onLocal = st
		v.mu.Unlock()
		if changed {
			v.notify()
		}
	}}
	before := v.screenDone
	done := make(chan struct{})
	v.screen, v.hide, v.screenDone = s, cancel, done
	go func() {
		defer close(done)
		if before != nil {
			<-before // the last one has to give the monitor back first
		}
		s.run(ctx)
	}()
}

// event gets QEMU's messages.
func (v *vmManager) event(name string) {
	if strings.HasPrefix(name, "VNC_") {
		return // somebody looks at the screen, or measure does
	}
	name, why, _ := strings.Cut(name, " ")
	switch name {
	case "SHUTDOWN":
		v.mu.Lock()
		v.guestOff = why == "guest-shutdown"
		v.mu.Unlock()
	case "RESET", "STOP":
		v.mu.Lock()
		if v.typing != nil {
			v.typing.cancel()
		}
		if name == "RESET" {
			v.armed = time.Now().Add(unlockWindow)
			v.resets++
		}
		v.mu.Unlock()
	}
	v.notify()
}

// takeOff tells once that the system in the VM shut it down by itself.
func (v *vmManager) takeOff() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	off := v.offAlone && v.q == nil
	if v.q == nil {
		v.offAlone = false
	}
	return off
}
