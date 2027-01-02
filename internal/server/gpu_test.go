package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestVMGraphicsCard(t *testing.T) {
	s, url := severalVMs(t, true)
	arc := proto.GraphicsCard{ID: "0000:03:00.0", Kind: "8086:e20b", Name: "Intel Arc B580"}
	s.store.Update(func(st *State) error {
		c := st.client(100)
		c.first().Config.AutoStart, c.others()[0].Config.AutoStart = false, false
		c.first().Config.Firmware = "uefi"
		c.Inventory.Cards = []proto.GraphicsCard{{ID: "0000:00:02.0", Kind: "8086:a780", Name: "UHD 770", Main: true, Problem: "It is built in."}, arc}
		return nil
	})
	api := s.localOnly(s.api())
	patch := func(change func(*proto.VMConfig)) string {
		v := s.store.Get().client(100).first().Config
		change(&v)
		b, _ := json.Marshal(map[string]any{"vm": v})
		return do(t, api, "PATCH", "/api/clients/100", string(b)).Body.String()
	}
	for want, f := range map[string]func(*proto.VMConfig){
		"needs UEFI":  func(v *proto.VMConfig) { v.Firmware, v.GPU = "bios", &proto.GPURef{ID: arc.ID} },
		"built in":    func(v *proto.VMConfig) { v.GPU = &proto.GPURef{ID: "0000:00:02.0"} },
		"not in this": func(v *proto.VMConfig) { v.GPU = &proto.GPURef{ID: "0000:09:00.0"} },
		"ok":          func(v *proto.VMConfig) { v.GPU = &proto.GPURef{ID: arc.ID} },
	} {
		if b := patch(f); !strings.Contains(b, want) {
			t.Errorf("%s: %s", want, b)
		}
	}
	if b := patch(func(v *proto.VMConfig) { v.GPU = &proto.GPURef{ID: arc.ID} }); !strings.Contains(b, "ok") {
		t.Fatal(b)
	}
	c := s.store.Get().client(100)
	if g := c.first().Config.GPU; g == nil || g.Name != arc.Name || g.Kind != arc.Kind || len(c.wantedCards()) != 1 {
		t.Fatalf("%+v", g)
	}
	pc := connectClient(t, s, url, false, false)
	go do(t, api, "POST", "/api/clients/100/action", `{"action":"start","vm":""}`)
	var in proto.StartVM
	if n := pc.command(&in); n != proto.CmdVMStart || in.Config.GPU == nil || in.Config.GPU.ID != arc.ID {
		t.Fatalf("%s %+v", n, in)
	}
	pc.reports(s, "")
	until(t, "still starting", func() bool { return !s.isStarting(100) })

	// The card failed. Other settings can still be saved, and it is not chosen anew.
	s.store.Update(func(st *State) error {
		st.client(100).Inventory.Cards[1].Problem = "It does not answer any more."
		return nil
	})
	if b := patch(func(v *proto.VMConfig) { v.MemoryMB = 512 }); !strings.Contains(b, "ok") {
		t.Error(b)
	}
	if err := checkGPU(s.store.Get().client(100), &proto.VMConfig{Firmware: "uefi", GPU: &proto.GPURef{}}); err == nil {
		t.Error("no card is left")
	}
	// A profile names no card, because clients differ.
	p := &Profile{ID: "p00000001", Name: "Games", Config: proto.VMConfig{Cores: 1, MemoryMB: 1024, Firmware: "uefi", GPU: &proto.GPURef{ID: arc.ID, NoSound: true}}}
	if err := s.store.Update(func(st *State) error { return st.putProfile(p) }); err != nil {
		t.Fatal(err)
	}
	if g := s.store.Get().profile(p.ID).Config.GPU; g == nil || g.ID != "" || !g.NoSound {
		t.Errorf("%+v", g)
	}
}
