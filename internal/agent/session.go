package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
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

// screenArgs gives the VM a screen that suits the client's monitor.
func screenArgs(c proto.Console) []string {
	dev := "VGA,vgamem_mb=64"
	if !c.NoScreen {
		if f, err := os.Open(fbPath); err == nil {
			if fb, _, err := fbInfo(f); err == nil {
				w, h := guestSize(fb.w, fb.h)
				dev += fmt.Sprintf(",xres=%d,yres=%d", w, h)
			}
			f.Close()
		}
	}
	return []string{"-device", dev}
}

// localScreen starts or ends the display on the client's monitor, whichever
// is right now. An installation stays off it, so that nobody disturbs it.
func (v *vmManager) localScreen() {
	v.mu.Lock()
	defer v.mu.Unlock()
	want := v.q != nil && v.input != nil && !v.session.Console.NoScreen && v.tty != "" && (v.inst == nil || v.inst.State != proto.InstallRunning)
	if want == (v.screen != nil) {
		return
	}
	if !want {
		v.hide()
		v.screen, v.hide = nil, nil
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &localScreen{tty: v.tty, vnc: v.vncSocket(), redraw: make(chan struct{}, 1), send: func(ev []any) { v.sendInput(ev) }, state: func(st string) {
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
	switch name {
	case "RESET", "STOP":
		v.mu.Lock()
		if v.typing != nil {
			v.typing.cancel()
		}
		if name == "RESET" {
			v.armed = time.Now().Add(unlockWindow)
		}
		v.mu.Unlock()
	}
	v.notify()
}
