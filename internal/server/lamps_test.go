package server

import (
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestLampColors(t *testing.T) {
	now := time.Now()
	var m lampMemory
	step := func(wait time.Duration, f finding, want string) {
		t.Helper()
		now = now.Add(wait)
		if l := m.set(f, "x", "", defaultLampRules, now); l.Color != want {
			t.Errorf("%s, want %s", l.Color, want)
		}
	}
	step(0, foundNothing, lampGrey)
	step(0, foundFault, lampRed) // never worked
	step(time.Minute, foundGood, lampYellow)
	step(11*time.Minute, foundGood, lampGreen)
	step(time.Minute, foundFault, lampYellow)
	step(4*time.Minute, foundFault, lampYellow)
	step(0, foundNothing, lampYellow) // the settings were saved, so it is checked again
	step(time.Minute, foundFault, lampRed)
	step(time.Minute, foundGood, lampYellow)
	step(5*time.Minute, foundFault, lampYellow)
	step(time.Minute, foundGood, lampYellow)
	step(8*time.Minute, foundGood, lampYellow)
	step(2*time.Minute, foundGood, lampGreen)
	step(0, foundWarning, lampYellow)
	step(0, foundGood, lampGreen)
	step(0, foundFailure, lampRed)
	step(0, foundOff, lampGrey)
	step(0, foundGood, lampGreen)
}

func TestLamps(t *testing.T) {
	s, _ := testServer(t)
	if l := s.lamps(); l["internet"].Color != lampGrey || l["saving"].Color != lampGreen && l["saving"].Color != lampYellow || l["storage"].Color != lampGrey {
		t.Errorf("%+v", l)
	}
	s.store.Update(func(st *State) error {
		st.Storages = []*Storage{{ID: "a", Name: "Backups", Kind: "usb"}, {ID: "b", Name: "NAS", Kind: "nfs"}}
		return nil
	})
	if l := s.lamps()["storage"]; l.Color != lampGrey {
		t.Errorf("%+v", l)
	}
	live := func(id string, x StorageLive) {
		s.storage.mu.Lock()
		s.storage.live[id] = &x
		s.storage.mu.Unlock()
	}
	check := func(want, text string) {
		t.Helper()
		if l := s.lamps()["storage"]; l.Color != want || !strings.Contains(l.Text, text) {
			t.Errorf("%+v, want %s %q", l, want, text)
		}
	}
	live("a", StorageLive{Online: true, Total: 100, Free: 50})
	live("b", StorageLive{Online: true, Total: 100, Free: 50})
	check(lampGreen, "All")
	live("a", StorageLive{Online: true, Total: 100, Free: 10})
	check(lampYellow, "Backups is 90% full")
	live("a", StorageLive{Online: true, Total: 100, Free: 2})
	check(lampRed, "98%")
	live("a", StorageLive{Online: true, Total: 100, Free: 50})
	live("b", StorageLive{Error: "no answer"})
	check(lampYellow, "NAS can't be reached")
	live("a", StorageLive{Error: "not plugged in"})
	check(lampRed, "Backups is not there")
	s.store.Update(func(st *State) error {
		st.HostHealth = &HealthRecord{Health: proto.Health{Drives: []proto.DriveHealth{{Name: "Disk 1", Known: true, Failed: "its own check failed"}}}}
		return nil
	})
	check(lampRed, "Disk 1")

	h := s.localOnly(s.asUser(s.api()))
	if do(t, h, "PUT", "/api/lamp-rules", `{"redAfter":5,"greenAfter":10,"full":96,"tooFull":95}`).Code != 400 || do(t, h, "PUT", "/api/lamp-rules", `{"redAfter":1,"greenAfter":2,"full":60,"tooFull":70}`).Code != 200 {
		t.Error("rules")
	}
}
