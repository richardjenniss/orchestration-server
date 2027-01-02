package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestHiddenText(t *testing.T) {
	before := ownScreen()
	defer setOwnScreen(before)
	setOwnScreen(proto.OwnScreen{})
	now := time.Now()
	m := &monitor{text: "Client 1"}
	m.setOnline(true)
	m.tick(now, true)
	if x := m.render(now); x != "" || !m.splash() {
		t.Errorf("%q", x)
	}
	if later := now.Add(2 * time.Minute); !strings.Contains(m.render(later), "nothing is running") || strings.Contains(m.render(later), "Orchestration") {
		t.Error(m.render(later))
	}
	setOwnScreen(proto.OwnScreen{Picture: "x"})
	if x := m.render(now.Add(2 * time.Minute)); x != "" {
		t.Error("text under the start picture:", x)
	}
	setOwnScreen(proto.OwnScreen{})
	if m.f12("\033[24~") != "" || !strings.Contains(m.render(now), "Client 1") || m.splash() {
		t.Error("F12 doesn't show the text")
	}
	if m.f12("\033[24~"); m.render(now) != "" {
		t.Error("F12 doesn't hide it again")
	}

	// A menu that is not hidden comes without our name.
	menu := proto.Menu{Entries: []proto.MenuEntry{{ID: "a", Name: "Windows"}, {ID: "b", Name: "Other"}}, Default: "a", Seconds: 10}
	m.setMenu(menu, now)
	m.tick(now, true)
	if x := m.render(now); !strings.Contains(x, "Windows") || strings.Contains(x, "Orchestration") {
		t.Error(x)
	}
	// A hidden one counts on, until somebody looks at it.
	menu.Hidden = true
	m.setMenu(menu, now)
	if x := m.render(now); x != "" {
		t.Error(x)
	}
	if id := m.keys(m.f12("\r"), now); id != "" {
		t.Error("a blind choice", id)
	}
	m.f12("\033[24~")
	if id := m.tick(now.Add(time.Minute), true); id != "" || !strings.Contains(m.render(now), "Other") {
		t.Error("it went on counting", id)
	}
	m.f12("\033[24~")
	m.setMenu(menu, now)
	if id := m.tick(now.Add(11*time.Second), true); id != "a" {
		t.Error("the hidden countdown chose", id)
	}

	// Trouble and work are told.
	m.picked = ""
	m.setOnline(false)
	m.tick(now, true)
	m.tick(now.Add(time.Minute), true)
	if x := m.render(now.Add(time.Minute)); !strings.Contains(x, "Client 1") {
		t.Error(x)
	}
	m.setOnline(true)
	m.works = true
	if x := m.render(now); !strings.Contains(x, "leave it on") || m.splash() {
		t.Error(x)
	}
	m.works, m.status = false, true
	if x := m.render(now); !strings.Contains(x, "Client 1") {
		t.Error(x)
	}
	setOwnScreen(proto.OwnScreen{ShowStart: true})
	m.status = false
	if x := m.render(now); !strings.Contains(x, "Orchestration client") || m.splash() {
		t.Error(x)
	}
}

func TestShutDownByItself(t *testing.T) {
	v := newVMManager(t.TempDir(), "", "")
	v.event("SHUTDOWN guest-shutdown")
	if !v.guestOff {
		t.Error("not noticed")
	}
	v.event("SHUTDOWN host-qmp-quit")
	if v.guestOff {
		t.Error("the server stopped it")
	}
	v.offAlone = true
	if !v.takeOff() || v.takeOff() {
		t.Error("told not exactly once")
	}
}

func TestOwnSizeAndFill(t *testing.T) {
	fb := &framebuffer{w: 800, h: 600}
	s := fb.fit(1920, 1080, proto.OwnScreen{})
	if s.dw != 800 || s.dh != 450 {
		t.Errorf("%+v", s)
	}
	if s = fb.fit(1920, 1080, proto.OwnScreen{Fill: true}); s.dw != 800 || s.dh != 600 {
		t.Errorf("fill: %+v", s)
	}
	// The monitor is known to stretch 800x600 to 16:9, so this fits as well.
	if s = fb.fit(1920, 1080, proto.OwnScreen{Size: "1920x1080"}); s.dw != 800 || s.dh != 600 {
		t.Errorf("size: %+v", s)
	}
	if b := ParseCmdline("a orch.quiet=1 b"); !b.Hidden || ParseCmdline("quiet").Hidden {
		t.Error(b)
	}
}

func TestQEMUNotesAreHidden(t *testing.T) {
	defer setOwnScreen(ownScreen())
	setOwnScreen(proto.OwnScreen{})
	p := make([]uint32, 640*480)
	p[240*640+300] = 0xaaaaaa
	if !hold(p, 640, 480) {
		t.Error("QEMU's note is shown")
	}
	p[10*640] = 0xaaaaaa
	if hold(p, 640, 480) || hold(make([]uint32, 800*600), 800, 600) {
		t.Error("a picture of the VM is missing")
	}
	setOwnScreen(proto.OwnScreen{ShowStart: true})
	if hold(make([]uint32, 640*480), 640, 480) {
		t.Error("hidden although everything is to be shown")
	}
}
