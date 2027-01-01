package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestWindowsKeyIsNotShown(t *testing.T) {
	const key = "ABCDE-FGHJK-MNPQR-TVWXY-23467"
	s := bootServer(t)
	local := s.localOnly(s.api())
	if c := do(t, local, "GET", "/api/clients/100/windows-key", "").Code; c != 404 {
		t.Errorf("a PC without a key: %d", c)
	}
	s.store.Update(func(st *State) error { st.client(100).Inventory.WindowsKey = key; return nil })
	state := do(t, local, "GET", "/api/state", "").Body.String()
	if strings.Contains(state, key) || !strings.Contains(state, `"windowsKey":{"generic":false}`) {
		t.Error("the state holds the key, or doesn't say that there is one")
	}
	if strings.Contains(do(t, local, "GET", "/api/backup", "").Body.String(), key) {
		t.Error("a backup without a password holds the key")
	}
	if b := do(t, local, "GET", "/api/clients/100/windows-key", "").Body.String(); !strings.Contains(b, key) {
		t.Errorf("asked for the key, got %s", b)
	}
	if s.store.Get().client(100).Inventory.WindowsKey != key {
		t.Error("the key is gone")
	}
	s.store.Update(func(st *State) error {
		st.client(100).Inventory.WindowsKey = "VK7JG-NPHTM-C97JM-9MPGT-3V66T"
		return nil
	})
	if !strings.Contains(do(t, local, "GET", "/api/state", "").Body.String(), `"windowsKey":{"generic":true}`) {
		t.Error("a generic key is not marked")
	}
}

func TestScreenSize(t *testing.T) {
	s := bootServer(t)
	c := s.store.Get().client(100)
	if c.VM.Screen != proto.ScreenAuto {
		t.Errorf("a new client has %q", c.VM.Screen)
	}
	set := func(size string) int {
		vm := c.VM
		vm.Screen = size
		b, _ := json.Marshal(map[string]any{"vm": vm})
		return do(t, s.localOnly(s.api()), "PATCH", "/api/clients/100", string(b)).Code
	}
	for _, x := range append([]string{proto.ScreenAuto, proto.ScreenFull}, proto.ScreenSizes...) {
		if code := set(x); code != 200 || s.store.Get().client(100).VM.Screen != x {
			t.Errorf("%s: %d", x, code)
		}
	}
	if set("") != 200 || s.store.Get().client(100).VM.Screen != "3840x2160" {
		t.Error("leaving the size out changed it")
	}
	if set("1x1") != 400 {
		t.Error("an unknown size was accepted")
	}
	old := *s.store.Get().client(100)
	old.VM.Screen = ""
	b, _ := json.Marshal(State{Version: stateVersion, Clients: []*Client{&old}})
	if st, err := decodeState(b); err != nil || st.Clients[0].VM.Screen != proto.DefaultScreen {
		t.Errorf("a client from before has no size: %v", err)
	}
}

func TestAutoStartInBootMenu(t *testing.T) {
	s := bootServer(t)
	post := func(body string) *Client {
		if c := do(t, s.localOnly(s.api()), "POST", "/api/clients/100/boot", body).Code; c != 200 {
			t.Fatalf("%s: %d", body, c)
		}
		return s.store.Get().client(100)
	}
	post(`{"choice":"drive:/dev/sda","once":true}`)
	if c := post(`{"choice":"qemu-hypervisor","once":false,"autoStart":true}`); !c.VM.AutoStart || c.Next == nil {
		t.Error("only the box was changed: it is not saved, or the next start was lost")
	}
	if c := post(`{"choice":"qemu-hypervisor","once":false,"autoStart":true}`); c.Next != nil {
		t.Error("the choice for every start did not end the one for the next start")
	}
	if c := post(`{"choice":"drive:/dev/sda","once":false}`); !c.VM.AutoStart || c.Orchestration != "drive:/dev/sda" {
		t.Error("the setting changed although it was left out")
	}
	if c := post(`{"choice":"drive:/dev/sdb","once":true,"autoStart":false}`); c.VM.AutoStart || c.Next == nil {
		t.Error("the box does not work together with a choice for the next start")
	}
}
