package server

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestHiddenStart(t *testing.T) {
	s := bootServer(t)
	c := s.store.Get().client(100)
	b := c.bootScript("10.77.0.1", "ff")
	for _, want := range []string{"[30;40m", "orch.quiet=1", "console=tty3", "initrd.img || goto orch-trouble\nboot || goto orch-trouble\n", "\n:orch-trouble\n", "orch.token=" + c.Token} {
		if strings.Count(b, want) != 1 {
			t.Errorf("%q is not there once: %s", want, b)
		}
	}
	if strings.Count(b, "goto orch-trouble") != 3 {
		t.Error(b)
	}
	c.Own.ShowStart = true
	if b := c.bootScript("10.77.0.1", "ff"); strings.Contains(b, "quiet=1") || strings.Contains(b, "orch-trouble") || strings.Contains(b, "tty3") {
		t.Error(b)
	}
	c.Own.ShowStart = false
	c.Orchestration = OrchStorage
	if b := c.bootScript("10.77.0.1", "ff"); strings.Contains(b, "quiet=1") {
		t.Error("the iSCSI storage has nothing but text to show")
	}
	c.Orchestration = "drive:/dev/sda"
	if b := c.bootScript("10.77.0.1", "ff"); strings.Count(b, ":orch-trouble\n") != 1 || !strings.Contains(b, "orch.fallback=1") {
		t.Error(b)
	}
}

func TestOwnMonitor(t *testing.T) {
	s, url := severalVMs(t, true)
	call := caller(t, s)
	c := func() *Client { return s.store.Get().client(100) }
	s.store.Update(func(st *State) error {
		c := st.client(100)
		c.first().Config.AutoStart, c.others()[0].Config.AutoStart = false, false
		return nil
	})
	pc := connectClient(t, s, url, false, false)
	pc.reports(s)

	if call("PUT", "/api/clients/100/own", proto.OwnScreen{Size: "1x1"}, nil) != 400 {
		t.Error("a size that no monitor has")
	}
	done := make(chan int, 1)
	go func() {
		done <- call("PUT", "/api/clients/100/own", proto.OwnScreen{Size: "1920x1080", PowerOff: true, Picture: "x"}, nil)
	}()
	var got proto.Console
	if n := pc.command(&got); n != proto.CmdConsole || got.Own.Size != "1920x1080" || got.Own.Picture != "" || <-done != 200 {
		t.Error(n, got)
	}
	// The other settings don't touch these.
	go func() {
		done <- call("PUT", "/api/clients/100/console", proto.Console{Layout: "us", Own: proto.OwnScreen{Fill: true}}, nil)
	}()
	if pc.command(&got); !got.Own.PowerOff || got.Own.Fill || <-done != 200 || c().Own.Size != "1920x1080" {
		t.Error(got, c().Own)
	}

	// The system in the VM was shut down, while another VM runs, and then the last one.
	off := func(vm string) {
		b, _ := json.Marshal(proto.VMOff{VM: vm})
		wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgVMOff, Data: b})
	}
	pc.reports(s, "v00000001")
	off("")
	until(t, "nothing was said", func() bool {
		for _, e := range s.events.list() {
			if strings.Contains(e.What, "because its VM was shut down") && strings.Contains(e.Error, "still running") {
				return true
			}
		}
		return false
	})
	pc.reports(s)
	s.store.Update(func(st *State) error {
		st.Images = []*RootImage{{ID: "i", Versions: []*ImageVersion{{N: 1, Client: 100, State: imageWaits}}}}
		return nil
	})
	s.turnedOff(100, "") // would wait for an answer
	s.store.Update(func(st *State) error { st.Images = nil; return nil })
	off("v00000001")
	if n := pc.command(nil); n != proto.CmdPowerOff {
		t.Error(n)
	}
	s.store.Update(func(st *State) error { st.client(100).Own.PowerOff = false; return nil })
	s.turnedOff(100, "")
}

func TestVMScreen(t *testing.T) {
	s, url := severalVMs(t, true)
	s.store.Update(func(st *State) error {
		c := st.client(100)
		c.first().Config.AutoStart, c.others()[0].Config.AutoStart = false, false
		return nil
	})
	pc := connectClient(t, s, url, false, false)
	id := "4c4c4544-0042-3510-8052-b4c04f4d5232"
	s.store.Update(func(st *State) error { st.client(100).first().Config.UUID = id; return nil })
	if x := s.vmScreen(100, id); x != "" {
		t.Error(x)
	}
	b, _ := json.Marshal(proto.Status{VM: proto.VMStatus{State: proto.VMRunning, Best: "1920x1080"}})
	wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgStatus, Data: b})
	until(t, "no status", func() bool { return s.vmScreen(100, strings.ToUpper(id)) == "1920x1080" })
	if x := s.vmScreen(100, "4c4c4544-0042-3510-8052-b4c04f4d5233"); x != "" {
		t.Error("another PC gets it", x)
	}
}

func TestStartPicture(t *testing.T) {
	s, _ := testServer(t)
	s.store.Update(func(st *State) error { reg(t, st, hello(uuidA, proto.ModeHypervisor, macA), ""); return nil })
	h := s.localOnly(s.api())
	var b bytes.Buffer
	png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 4000, 1000)))
	if w := do(t, h, "PUT", "/api/start-picture", "no picture"); w.Code != 400 {
		t.Error(w.Code)
	}
	if w := do(t, h, "PUT", "/api/start-picture", b.String()); w.Code != 200 {
		t.Fatal(w.Body)
	}
	st := s.store.Get()
	c := st.client(100)
	p, kind, err := image.DecodeConfig(bytes.NewReader(st.StartPicture))
	if err != nil || kind != "jpeg" || p.Width != 1920 || p.Height != 480 {
		t.Error(p, kind, err)
	}
	if len(st.ownScreen(c).Picture) != 16 {
		t.Error(st.ownScreen(c))
	}
	if w := do(t, s.webHandler(), "GET", "/agent/start-picture", ""); w.Code != 403 {
		t.Error(w.Code)
	}
	if w := do(t, s.webHandler(), "GET", "/agent/start-picture", "", "Authorization", "Bearer "+c.Token); w.Code != 200 || w.Body.Len() != len(st.StartPicture) {
		t.Error(w.Code)
	}
	if do(t, h, "DELETE", "/api/start-picture", "").Code != 200 || s.store.Get().ownScreen(c).Picture != "" {
		t.Error("still there")
	}
	time.Sleep(10 * time.Millisecond)
}
