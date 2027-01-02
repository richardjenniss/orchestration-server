package winagent

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// trayPair connects an icon with a service, as the agent of a Linux.
func trayPair(t *testing.T, admin bool) (*Agent, *trayLink, chan struct{}) {
	t.Helper()
	dir := t.TempDir()
	a := &Agent{dir: dir, cfg: proto.WinAgentConfig{Server: "10.0.0.1:443"}, m: powerFake{fake: &fake{dir: dir}}}
	x, y := net.Pipe()
	news := make(chan struct{}, 100)
	link := &trayLink{changed: func() { news <- struct{}{} }}
	go func() { defer x.Close(); a.serveTray(t.Context(), x, admin) }()
	go link.follow(y)
	t.Cleanup(func() { y.Close() })
	return a, link, news
}

func next(t *testing.T, news chan struct{}) {
	t.Helper()
	select {
	case <-news:
	case <-time.After(5 * time.Second):
		t.Fatal("the icon was told nothing")
	}
}

func TestTrayInfo(t *testing.T) {
	a, link, news := trayPair(t, true)
	next(t, news)
	if i := link.get(); i.Connected || i.Server != "10.0.0.1:443" || i.Version != Version || i.state() != "Not connected to the server" {
		t.Errorf("before the connection: %+v", i)
	}
	a.desk.set(&proto.WinWelcome{ClientID: 104, Name: "Reception", Version: "v9"}, "10.0.0.2")
	next(t, news)
	i := link.get()
	text := i.about()
	for _, want := range []string{Version, "Client: 104 (Reception)", "Server: 10.0.0.2", "Version of the server: v9", "\nConnected"} {
		if !strings.Contains(text, want) {
			t.Errorf("About has no %q: %s", want, text)
		}
	}
	a.desk.lost()
	next(t, news)
	if i := link.get(); i.Connected || i.Client != 104 {
		t.Errorf("after the connection: %+v", i)
	}
}

func TestTrayDiagnostics(t *testing.T) {
	a, link, news := trayPair(t, true)
	next(t, news)
	text, err := link.diagnose()
	if err != nil || !strings.Contains(text, "== Memory by program ==") || !strings.Contains(text, "== About ==") || strings.Contains(text, "no administrator") {
		t.Errorf("for an administrator: %v\n%.600s", err, text)
	}
	a.desk.busy.Lock()
	if _, err := link.diagnose(); err == nil {
		t.Error("two at the same time")
	}
	a.desk.busy.Unlock()

	// Whoever is no administrator gets nothing that the service read.
	_, link, news = trayPair(t, false)
	next(t, news)
	text, err = link.diagnose()
	if err != nil || !strings.Contains(text, "no administrator") || !strings.Contains(text, "== Memory by program ==") {
		t.Errorf("for others: %v\n%.600s", err, text)
	}
}

func TestTrayIcon(t *testing.T) {
	for _, n := range []int{16, 24, 128} {
		on, off := trayIcon(n, true), trayIcon(n, false)
		at := n * 25 / 32
		if g := on.NRGBAAt(at, at); g.G <= g.R || g.A != 255 {
			t.Errorf("size %d: the dot is %v", n, g)
		}
		if g := off.NRGBAAt(at, at); g.G > g.R+20 {
			t.Errorf("size %d: without a connection, the dot is %v", n, g)
		}
		if on.NRGBAAt(0, 0).A > 120 {
			t.Errorf("size %d: the corner is not open", n)
		}
	}
}
