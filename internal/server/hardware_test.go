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
	if c.first().Config.Screen != proto.ScreenAuto {
		t.Errorf("a new client has %q", c.first().Config.Screen)
	}
	set := func(size string) int {
		vm := c.first().Config
		vm.Screen = size
		b, _ := json.Marshal(map[string]any{"vm": vm})
		return do(t, s.localOnly(s.api()), "PATCH", "/api/clients/100", string(b)).Code
	}
	for _, x := range append([]string{proto.ScreenAuto, proto.ScreenFull}, proto.ScreenSizes...) {
		if code := set(x); code != 200 || s.store.Get().client(100).first().Config.Screen != x {
			t.Errorf("%s: %d", x, code)
		}
	}
	if set("") != 200 || s.store.Get().client(100).first().Config.Screen != "3840x2160" {
		t.Error("leaving the size out changed it")
	}
	if set("1x1") != 400 {
		t.Error("an unknown size was accepted")
	}
	b := []byte(`{"version":1,"clients":[{"id":100,"vm":{"cores":1,"autoStart":true},"orchestration":"qemu-hypervisor"}]}`)
	if st, err := decodeState(b); err != nil || st.Clients[0].first().Config.Screen != proto.DefaultScreen {
		t.Errorf("a client from before has no size: %v", err)
	}
}

func TestVMInBootMenu(t *testing.T) {
	s := bootServer(t)
	post := func(body string) *Client {
		if c := do(t, s.localOnly(s.api()), "POST", "/api/clients/100/boot", body).Code; c != 200 {
			t.Fatalf("%s: %d", body, c)
		}
		return s.store.Get().client(100)
	}
	s.store.Update(func(st *State) error { st.client(100).first(); return nil })
	post(`{"choice":"drive:/dev/sda","once":false}`)
	if c := post(`{"choice":"vm:","once":true}`); c.first().Config.AutoStart || c.Next == nil || c.Next.Choice != "vm:" || c.Orchestration != "drive:/dev/sda" {
		t.Errorf("a VM for the next start: %+v %+v", c.Next, c)
	}
	if c := post(`{"choice":"vm:","once":false}`); !c.first().Config.AutoStart || c.Next != nil || c.Orchestration != OrchHypervisor {
		t.Errorf("a VM for every start: %+v", c)
	}
	if c := post(`{"choice":"drive:/dev/sda","once":false}`); !c.first().Config.AutoStart {
		t.Error("the setting of the VM changed")
	}
}
