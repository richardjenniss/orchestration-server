package server

import (
	"errors"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestUnlockKeys(t *testing.T) {
	st := newState()
	c := withKey(st)
	if k := st.unlockKeys(c, &c.first().Config); len(k) != 0 {
		t.Errorf("%d keys for a VM without the drive", len(k))
	}
	c.first().Config.Disks = []proto.VMDisk{{Path: c.Inventory.Disks[0].Path, Bus: "sata"}}
	if k := st.unlockKeys(c, &c.first().Config); len(k) != 1 || k[0].Key != testKey || k[0].KeyIDs[0] != testKeyID {
		t.Errorf("keys: %v", k)
	}
	st.BitLocker = nil
	if k := st.unlockKeys(c, &c.first().Config); len(k) != 0 {
		t.Errorf("%d keys without a saved one", len(k))
	}
}

func TestUnlockReport(t *testing.T) {
	s, _ := testServer(t)
	status := func(state string) *proto.Status {
		x := proto.Status{VM: proto.VMStatus{State: proto.VMRunning}}
		if state != "" {
			x.VM.Unlock = &proto.Unlock{State: state, Error: "reason"}
		}
		return &x
	}
	n := func() int { return len(s.events.list()) }
	before := n()
	s.unlockReport(1, status(""), status(proto.UnlockTyping))
	s.unlockReport(1, status(proto.UnlockDone), status(proto.UnlockDone))
	if n() != before {
		t.Error("reported without a result")
	}
	s.unlockReport(1, status(proto.UnlockTyping), status(proto.UnlockDone))
	s.unlockReport(1, status(proto.UnlockTyping), status(proto.UnlockRefused))
	if n() != before+2 {
		t.Errorf("%d reports, want 2", n()-before)
	}
}

func TestConsoleSettings(t *testing.T) {
	s, _ := testServer(t)
	id := 0
	if err := s.store.Update(func(st *State) error {
		c := withKey(st)
		id = c.ID
		if c.ID != 100 {
			return errors.New("unexpected ID")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h := s.localOnly(s.api())
	for body, code := range map[string]int{
		`{"noScreen":true,"layout":"de"}`: 200, `{"layout":"xx"}`: 400, `{"other":1}`: 400,
	} {
		if w := do(t, h, "PUT", "/api/clients/100/console", body); w.Code != code {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	if c := s.store.Get().client(id).Console; !c.NoScreen || c.NoSound || c.Layout != "de" {
		t.Errorf("saved: %+v", c)
	}
	for body, code := range map[string]int{
		`{"text":"","layout":"us","perSec":20}`:  400,
		`{"text":"語","layout":"us","perSec":20}`: 400, // nothing left that can be typed
		`{"text":"a","layout":"xx","perSec":20}`: 400,
		`{"text":"a","layout":"us","perSec":20}`: 409, // the client is not connected
	} {
		if w := do(t, h, "POST", "/api/clients/100/type", body); w.Code != code {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
	}
}
