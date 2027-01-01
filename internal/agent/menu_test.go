package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestMenu(t *testing.T) {
	now := time.Now()
	list := proto.Menu{Default: "b", Entries: []proto.MenuEntry{{ID: "a", Name: "Windows"}, {ID: "b", Name: "Linux", Hint: "starts from x"}, {ID: "c", Name: "Off"}}}
	first := list
	first.Seconds = 10
	fresh := func() *monitor {
		m := &monitor{online: true, text: "Client 100"}
		m.setMenu(first, now)
		if id := m.tick(now, true); id != "" {
			t.Fatal(id)
		}
		return m
	}

	m := fresh()
	if s := m.render(now.Add(4 * time.Second)); !strings.Contains(s, "starts in 7 seconds") || !strings.Contains(s, "\033[7m 2  Linux  (starts from x) ") {
		t.Errorf("%q", s)
	}
	m.setMenu(list, now) // a change of the list doesn't stop the countdown
	if id := m.tick(now.Add(9*time.Second), true); id != "" {
		t.Error(id)
	}
	if id := m.tick(now.Add(10*time.Second), true); id != "b" {
		t.Errorf("countdown chose %q", id)
	}
	if s := m.render(now); !strings.Contains(s, "Linux: please wait") || strings.Contains(s, "Windows") {
		t.Errorf("%q", s)
	}
	if m.keys("\r", now) != "" {
		t.Error("chosen twice")
	}
	failed := list
	failed.Note = "It could not be started: no disk"
	m.setMenu(failed, now)
	m.tick(now.Add(time.Hour), true)
	if s := m.render(now); !strings.Contains(s, "no disk") || !strings.Contains(s, "Windows") || strings.Contains(s, "seconds") {
		t.Errorf("%q", s)
	}

	// Keys stop the countdown.
	for keys, want := range map[string]string{"\r": "b", "\033[A\n": "a", "\033[B\r": "c", "\033[B\033OB\r": "a", "1\r": "a", "9\r": "b", "\033[15~\r": "b", "\033\r": "b"} {
		if got := fresh().keys(keys, now); got != want {
			t.Errorf("%q chose %q instead of %q", keys, got, want)
		}
	}
	m = fresh()
	m.keys("x", now)
	if id := m.tick(now.Add(time.Hour), true); id != "" {
		t.Error("the countdown went on")
	}

	// A VM that was started from elsewhere ends it too, and hides the menu.
	m = fresh()
	m.tick(now, false)
	if strings.Contains(m.render(now), "Choose") || m.keys("\r", now) != "" {
		t.Error("the menu is there while a VM runs")
	}
	if id := m.tick(now.Add(time.Hour), true); id != "" || !strings.Contains(m.render(now), "Choose") {
		t.Error("the menu is not back after the VM", id)
	}
	// Without a connection nothing can be chosen, but the countdown waits for it.
	m = fresh()
	m.setOnline(false)
	if id := m.tick(now.Add(time.Hour), true); id != "" || m.keys("\r", now) != "" {
		t.Error("chosen without a connection")
	}
	m.setOnline(true)
	if id := m.tick(now.Add(time.Hour), true); id != "b" {
		t.Errorf("%q", id)
	}
	m.setMenu(proto.Menu{}, now)
	if m.tick(now, true); strings.Contains(m.render(now), "Choose") {
		t.Error("the menu can't be turned off")
	}
}
