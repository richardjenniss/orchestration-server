package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/keyboard"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestSignIn(t *testing.T) {
	now := time.Now()
	got := make(chan proto.Terminal, 1)
	form := func(c proto.Terminal) *signIn {
		s := newSignIn(c)
		s.connect = func(c proto.Terminal) { got <- c }
		return s
	}
	s := form(proto.Terminal{Name: "Office", AskHost: true, Host: "pc7", User: `EX\anna`})
	if s.fields[s.at].label != "Password" {
		t.Error("starts at", s.fields[s.at].label)
	}
	s.keys("geh\x7fé m")
	out := s.render(now)
	if strings.Contains(out, "geé") || !strings.Contains(out, "*****_") || !strings.Contains(out, `EX\anna`) {
		t.Errorf("%q", out)
	}
	s.keys("\033[Z\033[Z\x15pc8 \r\r") // back to the address, and Enter goes on
	if c := <-got; c.Host != "pc8" || c.User != `EX\anna` || c.Password != "geé m" {
		t.Errorf("%+v", c)
	}
	if s.keys("x"); s.busy == "" || string(s.fields[2].value) != "geé m" {
		t.Error("takes keys while it connects")
	}
	s.busy = ""
	s.clear(false)
	if len(s.fields[2].value) != 0 || string(s.fields[0].value) != "pc8 " {
		t.Error("clears the wrong fields")
	}
	s.keys("\r") // the password is missing
	select {
	case <-got:
		t.Error("connects without a password")
	case <-time.After(20 * time.Millisecond):
	}

	// A saved password: by itself, until somebody presses a key.
	s = form(proto.Terminal{Name: "Office", Host: "pc7", User: "a", Password: "b"})
	s.next = now.Add(time.Second)
	if s.tick(now); s.busy != "" {
		t.Error("too early")
	}
	if out := s.render(now); !strings.Contains(out, "again in") {
		t.Errorf("%q", out)
	}
	s.keys("x")
	if s.tick(now.Add(time.Hour)); s.busy != "" {
		t.Error("a key does not stop it")
	}
	s.next = now
	s.tick(now)
	if c := <-got; c.Password != "b" {
		t.Errorf("%+v", c)
	}
	left := false
	s = form(proto.Terminal{})
	s.back, s.leave = true, func() { left = true }
	if s.keys("\033"); !left {
		t.Error("Esc does not go back")
	}
}

func TestKeyEntries(t *testing.T) {
	for _, l := range []string{"us", "de", "fr", "pl"} {
		for _, e := range keyEntries(keyboard.Get(l)) {
			if e.index == 0 || e.index > 127 || e.table > 3 {
				t.Errorf("%s: %+v", l, e)
			}
		}
	}
	find := func(l string, table, index uint8) uint16 {
		for _, e := range keyEntries(keyboard.Get(l)) {
			if e.table == table && e.index == index {
				return e.value
			}
		}
		return 0
	}
	if v := find("de", 0, 21); v != 11<<8|'z' { // the key that is Y on a US keyboard
		t.Errorf("%#x", v)
	}
	if v := find("de", 2, 16); v != '@' {
		t.Errorf("%#x", v)
	}
	if v := find("de", 2, 18); v != 0x20ac^0xf000 { // the euro sign
		t.Errorf("%#x", v)
	}
}

func TestRDPArgs(t *testing.T) {
	a, err := rdpArgs(&proto.Terminal{Host: "pc7:3390", User: `EX\anna`, Password: "a b,c", Gateway: "gw", GatewayUser: "u", GatewayPassword: "p", Layout: "de", Sound: true, Monitors: true, Client: "front"},
		"/run/usb", []string{"Laser"})
	for _, want := range []string{"/v:pc7:3390", `/u:EX\anna`, "/p:a b,c", "/gateway:g:gw,u:u,p:p", "/kbd:layout:0x407", "/sound:sys:alsa", "/multimon", "/drive:USB,/run/usb", "/printer:Laser," + postScriptDriver, "/client-hostname:front", "/cert:tofu"} {
		if !slices.Contains(a, want) {
			t.Errorf("no %s in %q", want, a)
		}
	}
	if err != nil || slices.ContainsFunc(a, func(s string) bool { return strings.HasPrefix(s, "/microphone") }) {
		t.Error(err, a)
	}
	if _, err := rdpArgs(&proto.Terminal{User: "a\n/v:evil"}, "", nil); err == nil {
		t.Error("a line break gets through")
	}
	var all struct{ Layouts []struct{ ID string } }
	if json.Unmarshal(keyboard.JSON(), &all); len(all.Layouts) < 10 {
		t.Error(all)
	}
	for _, l := range all.Layouts {
		if layoutIDs[l.ID] == "" {
			t.Errorf("no number for the keyboard %s", l.ID)
		}
	}
}

func TestEndOfRDP(t *testing.T) {
	for _, x := range []struct {
		code      int
		changed   bool
		connected bool
		err       string
		again     bool
	}{
		{12, false, true, "", false},
		{132, false, false, "user name or password", false},
		{131, false, false, "can't be reached", true},
		{131, true, false, "another certificate", false},
		{131, false, true, "was lost", true},
		{5, false, true, "somebody else", false},
	} {
		r := endOf(x.code, x.changed, x.connected, "pc7")
		if (r.err == nil) != (x.err == "") || r.err != nil && !strings.Contains(r.err.Error(), x.err) || r.again != x.again {
			t.Errorf("%d: %+v", x.code, r)
		}
	}
}

func TestChangedCert(t *testing.T) {
	known := map[string]string{"pc7_3389.pem": "x"}
	for out, want := range map[string]bool{"": false, "New host key for pc7:3389\nThe fingerprint": true, "The host key for pc7:3389 has changed": true, "The host key for pc8:3389 has changed": false} {
		if changedCert(out, known) != want {
			t.Error(out)
		}
	}
}

func TestMonitorLayout(t *testing.T) {
	list := "Screen 0: minimum 320\nDP-1 connected primary 1920x1080+0+0\nHDMI-1 disconnected\nDP-2 connected\n"
	for _, x := range []struct {
		all, rev bool
		want     string
	}{
		{true, false, "--output DP-1 --auto --primary --output DP-2 --auto --right-of DP-1"},
		{true, true, "--output DP-1 --auto --primary --output DP-2 --auto --left-of DP-1"},
		{false, false, "--output DP-1 --auto --primary --output DP-2 --off"},
	} {
		if got := strings.Join(layoutArgs(list, x.all, x.rev), " "); got != x.want {
			t.Errorf("%s", got)
		}
	}
}

func TestRDPManager(t *testing.T) {
	loads := make(chan string, 9)
	m := &terminalManager{dir: t.TempDir(), mon: &monitor{online: true}, changed: func() {}, certs: make(chan terminalCerts),
		load:  func(context.Context, string, string) error { loads <- "x"; return errors.New("no program") },
		begin: func(f func()) error { f(); return nil }}
	saved := &proto.Terminal{ID: "r1", Name: "Office", Host: "pc7", User: "a", Password: "b"}
	asks := &proto.Terminal{ID: "r2", Name: "Other", Host: "pc8"}
	m.setHome(saved)
	if s := m.sign; s == nil || s.next.IsZero() {
		t.Fatal("does not connect by itself")
	}
	first := m.sign
	same := *saved
	same.Certs = map[string]string{"a": "b"}
	if m.setHome(&same); m.sign != first || first.conn.Certs["a"] != "b" {
		t.Error("new certificates start it again")
	}
	m.setHome(asks)
	if m.status().ID != "r2" || m.sign.next != (time.Time{}) {
		t.Errorf("%+v", m.status())
	}
	// One from the menu, over the usual one.
	m.start(saved)
	if !m.sign.back || m.status().ID != "r1" {
		t.Errorf("%+v", m.status())
	}
	m.setHome(nil)
	if m.status() == nil {
		t.Error("the one from the menu is gone")
	}
	m.goHome()
	if m.status() != nil || m.sign != nil || m.busy() != nil || m.end() == nil {
		t.Error("something is left")
	}
}
