package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

var (
	serialPort = proto.Device{Bus: "usb", ID: "1-1", Kind: "0403:6001", Serial: "A1", Name: "Serial port", Class: "Communications"}
	scanner    = proto.Device{Bus: "usb", ID: "1-2", Kind: "04b8:0005", Name: "Scanner", Class: "Vendor specific"}
	printer    = proto.Device{Bus: "usb", ID: "1-3", Kind: "04f9:0027", Serial: "P1", Name: "Laser", Class: "Printer"}
)

func refTo(from int, d proto.Device) proto.USBRef {
	return proto.USBRef{From: from, Kind: d.Kind, Serial: d.Serial, Port: d.ID, Name: d.Name}
}

// usbPC is a client on our Linux that answers what the server asks.
type usbPC struct {
	t     *testing.T
	url   string
	token string
	ws    *websocket.Conn
	got   chan string // USB commands, as "name port"
	page  chan string // what was printed
	deny  string
	stuck atomic.Bool
}

func usbClient(t *testing.T, s *Server, url, uuid, mac string, devices ...proto.Device) *usbPC {
	t.Helper()
	h := hello(uuid, proto.ModeHypervisor, mac)
	h.Inventory.Devices = devices
	var id int
	p := &usbPC{t: t, url: strings.Replace(url, "http", "ws", 1), got: make(chan string, 50), page: make(chan string, 50)}
	s.store.Update(func(st *State) error { id = reg(t, st, h, "").id; p.token = st.client(id).Token; return nil })
	ws, _, err := websocket.Dial(t.Context(), p.url+"/agent", p.auth())
	if err != nil {
		t.Fatal(err)
	}
	p.ws = ws
	b, _ := json.Marshal(h)
	wsjson.Write(t.Context(), ws, proto.Message{Type: proto.MsgHello, Data: b})
	var m proto.Message
	if err := wsjson.Read(t.Context(), ws, &m); err != nil || m.Err != "" {
		t.Fatal(err, m.Err)
	}
	until(t, "not connected", func() bool { return s.hub.get(id) != nil })
	t.Cleanup(func() { ws.CloseNow(); until(t, "still connected", func() bool { return s.hub.get(id) == nil }) })
	go p.serve()
	return p
}

func (p *usbPC) auth() *websocket.DialOptions {
	return &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + p.token}}}
}

func (p *usbPC) run(vm string, own ...string) {
	b, _ := json.Marshal(proto.Status{VM: proto.VMStatus{State: vm, USB: own}})
	wsjson.Write(p.t.Context(), p.ws, proto.Message{Type: proto.MsgStatus, Data: b})
}

// runCT reports one container, with these of the client's own devices.
func (p *usbPC) runCT(id, state string, own ...proto.Device) {
	x := proto.CTStatus{ID: id, State: state}
	for _, d := range own {
		x.USB = append(x.USB, proto.USBPort{Port: d.ID, Kind: d.Kind})
	}
	b, _ := json.Marshal(proto.Status{VM: proto.VMStatus{State: proto.VMStopped}, Containers: []proto.CTStatus{x}})
	wsjson.Write(p.t.Context(), p.ws, proto.Message{Type: proto.MsgStatus, Data: b})
}

func setCTUSB(s *Server, client int, id string, l ...proto.USBRef) {
	s.store.Update(func(st *State) error {
		c := st.client(client)
		if x := c.container(id); x != nil {
			x.Config.USB = l
		} else {
			c.Containers = append(c.Containers, &ClientCT{ID: id, Name: "Box " + id, Config: proto.CTConfig{USB: l}})
		}
		return nil
	})
}

func (p *usbPC) serve() {
	ctx := context.Background()
	for {
		var m proto.Message
		if wsjson.Read(ctx, p.ws, &m) != nil {
			return
		}
		var in struct {
			Tunnel, Port, ID, CT string
			Devices              []proto.USBPort
		}
		json.Unmarshal(m.Data, &in)
		answer := proto.Message{Type: proto.MsgResult, ID: m.ID}
		if answer.Err = p.deny; p.deny == "" && in.Tunnel != "" {
			ws, _, err := websocket.Dial(ctx, p.url+"/agent/tunnel?id="+in.Tunnel, p.auth())
			if err != nil {
				return
			}
			c := websocket.NetConn(ctx, ws, websocket.MessageBinary)
			switch m.Name {
			case proto.CmdUSBShare:
				answer.Data = json.RawMessage(`{"id":65538,"speed":2}`)
				go func() { c.Write([]byte("device")); io.Copy(io.Discard, c); c.Close() }()
			case proto.CmdUSBUse:
				go func() {
					b := make([]byte, 6)
					io.ReadFull(c, b)
					p.got <- "data " + string(b)
					io.Copy(io.Discard, c)
					c.Close()
				}()
			case proto.CmdPrint:
				go func() {
					defer c.Close()
					var all []byte
					for {
						k, b, err := proto.ReadFrame(c)
						if err != nil {
							return
						}
						if p.stuck.Load() {
							time.Sleep(20 * time.Second)
							return
						}
						if all = append(all, b...); k == proto.FrameEnd {
							p.page <- string(all)
							proto.WriteFrame(c, proto.FrameEnd, nil)
							return
						}
					}
				}()
			}
		}
		if strings.Contains(m.Name, "usb") {
			p.got <- strings.TrimSpace(m.Name + " " + in.Port + in.ID + in.CT + devices(in.Devices))
		}
		wsjson.Write(ctx, p.ws, answer)
	}
}

func devices(l []proto.USBPort) string {
	out := ""
	for _, d := range l {
		out += " " + d.Port
	}
	return out
}

// expect waits for these commands, in any order.
func (p *usbPC) expect(want ...string) {
	p.t.Helper()
	m := map[string]bool{}
	for _, w := range want {
		m[w] = true
	}
	for len(m) > 0 {
		select {
		case g := <-p.got:
			if !m[g] {
				p.t.Fatalf("%q came instead of %v", g, want)
			}
			delete(m, g)
		case <-time.After(5 * time.Second):
			p.t.Fatalf("%v did not come", m)
		}
	}
}

func (p *usbPC) quiet() {
	p.t.Helper()
	select {
	case g := <-p.got:
		p.t.Fatalf("%q came", g)
	case <-time.After(150 * time.Millisecond):
	}
}

func usbServer(t *testing.T) (*Server, string) {
	s, ts := testServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	s.ctx = ctx
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			s.syncUSB()
			time.Sleep(20 * time.Millisecond)
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	return s, ts.URL
}

func setUSB(s *Server, client int, l ...proto.USBRef) {
	s.store.Update(func(st *State) error { st.client(client).vm("").Config.USB = l; return nil })
}

func notes(s *Server) string {
	_, n := s.usbViews(s.store.Get())
	var l []string
	for _, x := range n {
		l = append(l, x.Text)
	}
	return strings.Join(l, "; ")
}

func TestUSBForOtherVMs(t *testing.T) {
	s, url := usbServer(t)
	a := usbClient(t, s, url, uuidA, macA, serialPort, scanner)
	b := usbClient(t, s, url, "", macB)
	c := usbClient(t, s, url, "", macA2)
	setUSB(s, 101, refTo(100, serialPort))
	setUSB(s, 102, refTo(100, serialPort))
	a.quiet() // no VM runs
	b.run(proto.VMRunning)
	a.expect("usb.share 1-1")
	b.expect("vm.usb.use", "data device")
	until(t, "not connected", func() bool {
		l, _ := s.usbViews(s.store.Get())
		return len(l) == 2 && l[0].Client == 101 && l[0].Up && l[1].Client == 0
	})

	// Only one at a time.
	c.run(proto.VMRunning)
	until(t, "the second VM is not told who has it", func() bool { return strings.Contains(notes(s), "the VM of "+s.store.Get().machineName(101)) })
	if w := do(t, s.localOnly(s.api()), "POST", "/api/clients/100/usb", `{"id":"1-1","attach":true}`); w.Code == 200 {
		t.Error("the console gave away a device that is in use")
	}
	b.run(proto.VMStopped)
	a.expect("usb.share 1-1")
	c.expect("vm.usb.use", "data device")

	// Taken out of the settings while the VM runs.
	setUSB(s, 102, refTo(100, scanner))
	a.expect("usb.share 1-2")
	c.expect("vm.usb.use", "data device")
	until(t, "still connected", func() bool { l, _ := s.usbViews(s.store.Get()); return l[0].Client == 0 && l[1].Up })

	// The VM runs without a device that is missing, and gets it later.
	setUSB(s, 102, refTo(100, printer))
	until(t, "no reason", func() bool { return strings.Contains(notes(s), "not plugged in") })
	s.store.Update(func(st *State) error {
		i := *st.client(100).Inventory
		i.Devices = append(i.Devices[:2:2], printer)
		st.client(100).Inventory = &i
		return nil
	})
	a.expect("usb.share 1-3")
	c.expect("vm.usb.use", "data device")
}

func TestUSBRefused(t *testing.T) {
	s, url := usbServer(t)
	a := usbClient(t, s, url, uuidA, macA, serialPort)
	a.deny = "a program uses it"
	b := usbClient(t, s, url, "", macB)
	setUSB(s, 101, refTo(100, serialPort))
	b.run(proto.VMRunning)
	a.expect("usb.share 1-1")
	until(t, "no reason", func() bool { return strings.Contains(notes(s), "a program uses it") })
	a.quiet() // it waits before the next try
}

func TestOwnUSB(t *testing.T) {
	s, url := usbServer(t)
	a := usbClient(t, s, url, uuidA, macA, serialPort)
	setUSB(s, 100, refTo(100, serialPort))
	a.run(proto.VMRunning)
	a.expect("vm.usb 1-1")
	a.run(proto.VMRunning, "1-1")
	a.quiet()
	if n := notes(s); n != "" {
		t.Error(n)
	}
	// Taken back in the console: it stays out until the next start.
	a.run(proto.VMRunning)
	until(t, "no reason", func() bool { return strings.Contains(notes(s), "taken back") })
	a.quiet()
	a.run(proto.VMStopped)
	time.Sleep(60 * time.Millisecond)
	a.run(proto.VMRunning)
	a.expect("vm.usb 1-1")
	a.run(proto.VMRunning, "1-1")
	setUSB(s, 100)
	a.expect("vm.usb 1-1") // back to the client
}

func (s *Server) openTestPort(t *testing.T, id string) string {
	port := &printerPort{id: id, turn: make(chan struct{}, 1)}
	s.printers.m[id] = port
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go s.acceptPrints(port, ln)
	return ln.Addr().String()
}

func TestPrinterClientCrash(t *testing.T) {
	s, url := usbServer(t)
	a := usbClient(t, s, url, uuidA, macA, printer)
	s.store.Update(func(st *State) error {
		return st.putPrinter(&Printer{ID: "r00000001", Name: "Laser", Device: refTo(100, printer)})
	})
	addr := s.openTestPort(t, "r00000001")
	// The client crashes in the middle of a job. The computer has to know, so that it prints it again.
	a.stuck.Store(true)
	c, err := net.Dial("tcp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "lost")
	a.expect("usb.print 1-3")
	a.ws.CloseNow()
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error("the computer is not told: ", err)
	}
	until(t, "the lost job has no reason", func() bool {
		l := s.printerViews(s.store.Get())
		return l[0].Last.State == printFailed && strings.Contains(l[0].Last.Error, "lost")
	})
}

func TestPrinters(t *testing.T) {
	s, url := usbServer(t)
	a := usbClient(t, s, url, uuidA, macA, serialPort, printer)
	h := s.localOnly(s.api())
	body := func(name string, d proto.Device) string {
		b, _ := json.Marshal(Printer{Name: name, Device: refTo(100, d)})
		return string(b)
	}
	if w := do(t, h, "POST", "/api/printers", body("Port", serialPort)); w.Code == 200 {
		t.Error("a serial port became a printer")
	}
	if w := do(t, h, "POST", "/api/printers", body("  Office   laser ", printer)); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if w := do(t, h, "POST", "/api/printers", body("Again", printer)); w.Code == 200 {
		t.Error("shared twice")
	}
	p := s.store.Get().Printers[0]
	if p.Name != "Office laser" || p.TCP != 9100 {
		t.Fatalf("%+v", p)
	}
	if w := do(t, h, "PUT", "/api/printers/"+p.ID, body("Laser", printer)); w.Code != 200 || s.store.Get().Printers[0].Name != "Laser" || s.store.Get().Printers[0].TCP != 9100 {
		t.Error(w.Body)
	}
	// A VM doesn't get it at the same time.
	setUSB(s, 100, refTo(100, printer))
	a.run(proto.VMRunning)
	until(t, "no reason", func() bool { return strings.Contains(notes(s), "shared as the printer Laser") })
	a.quiet()

	addr := s.openTestPort(t, p.ID)
	look, _ := net.Dial("tcp4", addr) // only looks whether the printer is there
	defer look.Close()
	for _, text := range []string{"first page", strings.Repeat("x", 200_000)} {
		c, err := net.Dial("tcp4", addr)
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(c, text)
		c.Close()
		select {
		case got := <-a.page:
			if got != text {
				t.Errorf("%d bytes instead of %d", len(got), len(text))
			}
		case <-time.After(5 * time.Second):
			t.Fatal("nothing was printed")
		}
		a.expect("usb.print 1-3")
	}
	until(t, "the job is not done", func() bool {
		l := s.printerViews(s.store.Get())
		return l[0].Last != nil && l[0].Last.State == printDone && l[0].Waiting == 1
	})

	if w := do(t, h, "DELETE", "/api/printers/"+p.ID, ""); w.Code != 200 {
		t.Error(w.Body)
	}
	a.expect("vm.usb 1-3") // now the VM gets it
}

func TestCheckUSB(t *testing.T) {
	ok := refTo(100, serialPort)
	for _, f := range []func(*proto.USBRef){
		func(r *proto.USBRef) { r.From = -1 }, func(r *proto.USBRef) { r.Kind = "x" },
		func(r *proto.USBRef) { r.Port = "../1" }, func(r *proto.USBRef) { r.Port = "" },
	} {
		r := ok
		if f(&r); checkUSBRef(&r) == nil {
			t.Errorf("%+v was accepted", r)
		}
	}
	if validateUSB([]proto.USBRef{ok, ok}) == nil || validateUSB([]proto.USBRef{ok}) != nil {
		t.Error("the list is not checked")
	}
	st := newState()
	p := Printer{ID: "r00000001", TCP: 9100, Device: ok}
	st.Printers = []*Printer{&p}
	if err := st.checkPrinters(); err != nil {
		t.Error(err)
	}
	st.Printers = append(st.Printers, &Printer{ID: "r00000002", TCP: 9100, Device: ok})
	if st.checkPrinters() == nil {
		t.Error("two printers at one port")
	}
}

func TestUSBInContainers(t *testing.T) {
	const one, two = "c00000001", "c00000002"
	s, url := usbServer(t)
	a := usbClient(t, s, url, uuidA, macA, serialPort, scanner)
	b := usbClient(t, s, url, "", macB)

	// A device of the client itself.
	setCTUSB(s, 100, one, refTo(100, serialPort))
	a.quiet()
	a.runCT(one, proto.CTRunning)
	a.expect("ct.usb " + one + " 1-1")
	a.quiet() // it waits for the client's report
	a.runCT(one, proto.CTRunning, serialPort)
	until(t, "not shown", func() bool {
		l, _ := s.usbViews(s.store.Get())
		return l[0].Client == 100 && l[0].VM == "Box "+one && l[0].Up && notes(s) == ""
	})
	if w := do(t, s.localOnly(s.api()), "POST", "/api/clients/100/usb", `{"id":"1-1","attach":true}`); w.Code == 200 {
		t.Error("the VM got the device of a container")
	}

	// A container of another client waits for it, and gets another one.
	setCTUSB(s, 101, two, refTo(100, serialPort), refTo(100, scanner))
	b.runCT(two, proto.CTRunning)
	a.expect("usb.share 1-2")
	b.expect("vm.usb.use "+two, "data device")
	until(t, "no reason", func() bool { return strings.Contains(notes(s), "the container Box "+one+" of client-100 has it") })

	// Taken out of the settings, so the other one gets it.
	setCTUSB(s, 100, one)
	a.expect("ct.usb " + one)
	a.runCT(one, proto.CTRunning)
	a.expect("usb.share 1-1")
	b.expect("vm.usb.use "+two, "data device")

	// The container ends, and with it both connections.
	b.runCT(two, proto.CTStopped)
	until(t, "still connected", func() bool { l, _ := s.usbViews(s.store.Get()); return l[0].Client == 0 && l[1].Client == 0 })
	a.quiet()
}
