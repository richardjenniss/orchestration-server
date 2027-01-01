package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/agent"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// USB devices of one machine in the VM of another. A VM's settings name the
// devices it should have, see VMConfig.USB. watchUSB compares that with what is
// plugged in and what is connected, and connects or disconnects the rest. So it
// doesn't matter whether a VM, a client or a device comes first.
//
// A connection goes from the machine with the device through this server to the
// client with the VM. Both halves are tunnels that the clients opened.

const maxUSB = 8 // for one VM

type usbPort struct {
	From int
	Port string
}

// usbLink is a device that the VM of another client has, or is about to get.
type usbLink struct {
	id     string
	at     usbPort
	ref    proto.USBRef
	client int
	vm     string
	a, b   *agentConn // of the machine with the device, nil for this server, and of the client
	up     bool
	cancel context.CancelFunc
}

type usbTry struct {
	next time.Time
	text string // why the VM does not have the device
	bad  bool   // it was refused, and not only missing
}

type usbManager struct {
	lender agent.Lender
	kick   chan struct{}

	mu    sync.Mutex
	links map[usbPort]*usbLink
	tries map[string]*usbTry
	// given are the client's own devices that its running VM got from here. When
	// somebody takes one back in the console, it stays out until the VM's next start.
	given map[int]map[string]proto.USBRef
}

func newUSBManager() *usbManager {
	return &usbManager{kick: make(chan struct{}, 1), links: map[usbPort]*usbLink{}, tries: map[string]*usbTry{}, given: map[int]map[string]proto.USBRef{}}
}

func (u *usbManager) look() {
	select {
	case u.kick <- struct{}{}:
	default:
	}
}

var usbKindRE = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{4}$`)
var usbPortRE = regexp.MustCompile(`^[0-9]{1,3}-[0-9]{1,3}(\.[0-9]{1,3}){0,6}$`)

func checkUSBRef(r *proto.USBRef) error {
	if r.From < 0 || !usbKindRE.MatchString(r.Kind) || !usbPortRE.MatchString(r.Port) || len(r.Serial) > 300 {
		return errors.New("the description of a USB device is damaged")
	}
	if len(r.Name) > 300 {
		r.Name = strings.ToValidUTF8(r.Name[:300], "")
	}
	return nil
}

// validateUSB doesn't ask whether the devices are there. They come and go.
func validateUSB(v *proto.VMConfig) error {
	if len(v.USB) > maxUSB {
		return fmt.Errorf("at most %d USB devices are supported", maxUSB)
	}
	for i := range v.USB {
		if err := checkUSBRef(&v.USB[i]); err != nil {
			return err
		}
		if slices.ContainsFunc(v.USB[:i], v.USB[i].Same) {
			return errors.New("a USB device is listed twice")
		}
	}
	return nil
}

func (s *State) machineName(id int) string {
	if id == 0 {
		return "the server"
	}
	if c := s.client(id); c != nil {
		return c.Name
	}
	return "a client that was deleted"
}

// usbDevices lists what is plugged into a machine, or says why that is not known.
func (s *Server) usbDevices(st *State, from int) ([]proto.Device, *agentConn, error) {
	if from == 0 {
		s.host.mu.Lock()
		defer s.host.mu.Unlock()
		if s.host.inv == nil {
			return nil, nil, errors.New("the server still looks at its hardware")
		}
		return s.host.inv.Devices, nil, nil
	}
	c, a := st.client(from), s.hub.get(from)
	if c == nil {
		return nil, nil, errors.New("the client it was plugged into was deleted")
	}
	if a == nil && s.windowsOnline(from) {
		return nil, nil, fmt.Errorf("%s runs its own system. Its USB devices can only be shared while it runs the hypervisor", c.Name)
	}
	if a == nil || c.Inventory == nil {
		return nil, nil, fmt.Errorf("%s is offline", c.Name)
	}
	if a.version != Version {
		return nil, nil, fmt.Errorf("%s still runs version %s. Restart it first", c.Name, a.version)
	}
	return c.Inventory.Devices, a, nil
}

func (s *Server) watchUSB() {
	agent.TakeBackUSB()
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		case <-s.usb.kick:
		}
		s.syncPrinters()
		s.syncUSB()
	}
}

func usbTryKey(client int, vm string, r proto.USBRef) string {
	return fmt.Sprintf("%d|%s|%d|%s|%s|%s", client, vm, r.From, r.Kind, r.Serial, r.Port)
}

// usbWant is a device that a running VM should have.
type usbWant struct {
	client int
	vm     string
	key    string
	ref    proto.USBRef
	at     usbPort
	from   *agentConn
	to     *agentConn
}

func (s *Server) syncUSB() {
	st, u, now := s.store.Get(), s.usb, time.Now()
	var wants []usbWant
	missing := map[string]string{}
	inVM := map[usbPort]int{} // a client's own devices in its VM
	runs := map[int]bool{}
	for _, c := range st.Clients {
		a := s.hub.get(c.ID)
		if a == nil || a.mode != proto.ModeHypervisor {
			continue
		}
		vm, on := a.vmID()
		if !on || c.Deploy.active() {
			continue
		}
		runs[c.ID] = true
		a.mu.Lock()
		own := a.status.VM.USB
		a.mu.Unlock()
		for _, p := range own {
			inVM[usbPort{c.ID, p}] = c.ID
		}
		r := c.vm(vm)
		if r == nil || a.version != Version {
			continue
		}
		for _, ref := range r.Config.USB {
			w := usbWant{client: c.ID, vm: vm, key: usbTryKey(c.ID, vm, ref), ref: ref, to: a}
			l, from, err := s.usbDevices(st, ref.From)
			var d *proto.Device
			if err == nil {
				d, err = ref.Find(l)
			}
			if err != nil {
				missing[w.key] = err.Error()
				continue
			}
			w.at, w.from = usbPort{ref.From, d.ID}, from
			if p := s.printerAt(st, w.at); p != nil {
				missing[w.key] = "it is shared as the printer " + p.Name
				continue
			}
			wants = append(wants, w)
		}
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	// What has to end: nobody wants it any more, or one of the machines is gone.
	for _, l := range u.links {
		if !slices.ContainsFunc(wants, func(w usbWant) bool {
			return w.at == l.at && w.client == l.client && w.vm == l.vm && w.from == l.a && w.to == l.b
		}) {
			l.cancel()
		}
	}
	var give, take []usbWant
	for id, m := range u.given {
		if !runs[id] {
			delete(u.given, id)
			continue
		}
		for port, ref := range m {
			at := usbPort{id, port}
			if slices.ContainsFunc(wants, func(w usbWant) bool { return w.client == id && w.at == at }) {
				continue
			}
			if c := st.client(id); c != nil {
				if _, err := ref.Find(c.Inventory.Devices); err != nil {
					continue // pulled out for now. QEMU takes it again
				}
			}
			delete(m, port)
			if inVM[at] == id {
				take = append(take, usbWant{client: id, at: at, ref: ref})
			}
		}
	}
	old := u.tries
	u.tries = map[string]*usbTry{}
	for k, t := range missing {
		u.tries[k] = &usbTry{text: t}
	}
	for _, w := range wants {
		if t := old[w.key]; t != nil {
			u.tries[w.key] = t
		}
		note := func(text string) { u.tries[w.key] = &usbTry{text: text} }
		l := u.links[w.at]
		if w.at.From == w.client {
			_, done := u.given[w.client][w.at.Port]
			switch {
			case l != nil:
				note("the VM of " + st.machineName(l.client) + " has it")
			case inVM[w.at] != 0:
				delete(u.tries, w.key)
			case done && u.tries[w.key] != nil && u.tries[w.key].text == "" && !u.due(w.key, now):
				// It is on its way.
			case done:
				note("it was taken back in the console, until the VM's next start")
			case u.due(w.key, now):
				if u.given[w.client] == nil {
					u.given[w.client] = map[string]proto.USBRef{}
				}
				u.given[w.client][w.at.Port] = w.ref
				u.tries[w.key] = &usbTry{next: now.Add(time.Minute)}
				give = append(give, w)
			}
			continue
		}
		switch {
		case l != nil && l.client == w.client:
			if l.up {
				delete(u.tries, w.key)
			}
		case l != nil:
			note("the VM of " + st.machineName(l.client) + " has it")
		case inVM[w.at] != 0:
			note("the VM of " + st.machineName(w.at.From) + " has it")
		case u.due(w.key, now):
			ctx, cancel := context.WithCancel(s.ctx)
			l := &usbLink{id: randomHex(6), at: w.at, ref: w.ref, client: w.client, vm: w.vm, a: w.from, b: w.to, cancel: cancel}
			u.links[w.at] = l
			go s.runUSBLink(ctx, l, w.key)
		}
	}
	for _, w := range give {
		go func() {
			err := s.command(w.client, "Give USB device to the VM: "+w.ref.Name, proto.CmdUSB, proto.USBAction{ID: w.at.Port, Attach: true}, 30*time.Second)
			if err != nil {
				u.failed(w.key, err)
				u.mu.Lock()
				delete(u.given[w.client], w.at.Port)
				u.mu.Unlock()
			}
		}()
	}
	for _, w := range take {
		go s.command(w.client, "Take USB device back from the VM: "+w.ref.Name, proto.CmdUSB, proto.USBAction{ID: w.at.Port}, 30*time.Second)
	}
}

// due tells that it is time for the next try.
func (u *usbManager) due(key string, now time.Time) bool {
	t := u.tries[key]
	return t == nil || !now.Before(t.next)
}

const usbPause = 20 * time.Second // after a device was refused

func (u *usbManager) failed(key string, err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.tries[key] = &usbTry{next: time.Now().Add(usbPause), text: err.Error(), bad: true}
}

// runUSBLink connects a device and stays until the connection ends.
func (s *Server) runUSBLink(ctx context.Context, l *usbLink, key string) {
	name := l.ref.Name + " of " + s.store.Get().machineName(l.at.From)
	s.usb.mu.Lock()
	before := ""
	if t := s.usb.tries[key]; t != nil {
		before = t.text
	}
	s.usb.mu.Unlock()
	since := time.Now()
	err := s.usbConnect(ctx, l, func() {
		s.usb.mu.Lock()
		l.up = true
		delete(s.usb.tries, key)
		s.usb.mu.Unlock()
		s.events.add(l.client, "USB device connected to the VM: "+name, nil)
	})
	s.usb.mu.Lock()
	up := l.up
	delete(s.usb.links, l.at)
	s.usb.mu.Unlock()
	if up {
		if ctx.Err() == nil && time.Since(since) < time.Minute { // don't try again at once, and again, and again
			s.usb.failed(key, errors.New("the connection was lost"))
		}
		s.events.add(l.client, "USB device disconnected from the VM: "+name, nil)
	} else if err != nil && s.ctx.Err() == nil && ctx.Err() == nil {
		s.usb.failed(key, err)
		if err.Error() != before { // it is tried again and again
			s.events.add(l.client, "Connect USB device to the VM: "+name, err)
		}
	}
	l.cancel()
	s.usb.look()
}

func (s *Server) usbConnect(ctx context.Context, l *usbLink, connected func()) error {
	var dev net.Conn
	var info proto.USBInfo
	tctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	if l.a == nil {
		set := s.store.Get().Settings
		c, i, err := s.usb.lender.Share(l.at.Port, l.ref.Kind, []string{set.Interface, set.Uplink.Interface}, nil)
		if err != nil {
			return err
		}
		dev, info = c, *i
	} else {
		c, answer, err := s.openTunnel(tctx, l.a, proto.CmdUSBShare, func(t string) any {
			return proto.USBShare{Tunnel: t, Port: l.at.Port, Kind: l.ref.Kind}
		})
		if err != nil {
			return err
		}
		dev = c
		r := <-answer
		if r.err == nil {
			r.err = json.Unmarshal(r.data, &info)
		}
		if r.err != nil {
			dev.Close()
			return r.err
		}
	}
	defer dev.Close()
	vm, answer, err := s.openTunnel(tctx, l.b, proto.CmdUSBUse, func(t string) any {
		return proto.USBUse{Link: l.id, Tunnel: t, Info: info}
	})
	if err != nil {
		return err
	}
	ended := make(chan struct{})
	go func() { proto.Pipe(dev, vm); close(ended) }()
	r := <-answer
	if r.err == nil {
		connected()
		select {
		case <-ended:
		case <-ctx.Done():
		}
	}
	dev.Close()
	vm.Close()
	<-ended
	return r.err
}

type agentAnswer struct {
	data json.RawMessage
	err  error
}

// openTunnel sends a command that makes the client open a tunnel, and waits for
// that. The answer to the command can come later.
func (s *Server) openTunnel(ctx context.Context, a *agentConn, cmd string, data func(tunnel string) any) (net.Conn, <-chan agentAnswer, error) {
	id, ch, answer := randomHex(16), make(chan net.Conn, 1), make(chan agentAnswer, 1)
	s.hub.mu.Lock()
	s.hub.tunnels[id] = ch
	s.hub.mu.Unlock()
	go func() {
		b, err := a.ask(ctx, cmd, data(id))
		answer <- agentAnswer{b, err}
	}()
	fail := func(err error) (net.Conn, <-chan agentAnswer, error) {
		s.hub.mu.Lock()
		delete(s.hub.tunnels, id)
		s.hub.mu.Unlock()
		select {
		case c := <-ch: // arrived after we gave up
			c.Close()
		default:
		}
		return nil, nil, err
	}
	select {
	case c := <-ch:
		return c, answer, nil
	case r := <-answer:
		if r.err != nil {
			return fail(r.err)
		}
		answer <- r
		select {
		case c := <-ch:
			return c, answer, nil
		case <-ctx.Done():
		}
	case <-ctx.Done():
	}
	return fail(errors.New("the client did not open the connection in time"))
}

// ---- web interface ----

// usbView is a device on any machine that runs our Linux.
type usbView struct {
	proto.USBRef
	Class   string `json:"class"`
	Client  int    `json:"client,omitempty"` // whose VM has it
	VM      string `json:"vm,omitempty"`     // the name of that VM
	Up      bool   `json:"up"`
	Printer string `json:"printer,omitempty"` // the ID of the shared printer
}

// usbNote says why a running VM doesn't have a device of its settings.
type usbNote struct {
	Client int          `json:"client"`
	VM     string       `json:"vm"`
	Ref    proto.USBRef `json:"ref"`
	Text   string       `json:"text"`
	Bad    bool         `json:"bad"`
}

func (s *Server) usbViews(st *State) ([]usbView, []usbNote) {
	out, notes := []usbView{}, []usbNote{}
	from := []int{0}
	for _, c := range st.Clients {
		from = append(from, c.ID)
	}
	u := s.usb
	for _, id := range from {
		l, a, err := s.usbDevices(st, id)
		if err != nil {
			continue
		}
		var own []string
		vmName := ""
		if a != nil {
			if vm, on := a.vmID(); on {
				a.mu.Lock()
				own = a.status.VM.USB
				a.mu.Unlock()
				if r := st.client(id).vm(vm); r != nil {
					vmName = r.Name
				}
			}
		}
		for _, d := range l {
			if d.Bus != "usb" || d.Kind == "" || strings.Contains(d.Class, "Hub") || id == 0 && agent.StartedFrom(d.ID) {
				continue
			}
			x := usbView{USBRef: proto.USBRef{From: id, Kind: d.Kind, Serial: d.Serial, Port: d.ID, Name: d.Name}, Class: d.Class}
			if slices.Contains(own, d.ID) {
				x.Client, x.VM, x.Up = id, vmName, true
			}
			at := usbPort{id, d.ID}
			u.mu.Lock()
			if k := u.links[at]; k != nil {
				x.Client, x.Up = k.client, k.up
				if c := st.client(k.client); c != nil && c.vm(k.vm) != nil {
					x.VM = c.vm(k.vm).Name
				}
			}
			u.mu.Unlock()
			if p := s.printerAt(st, at); p != nil {
				x.Printer = p.ID
			}
			out = append(out, x)
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, c := range st.Clients {
		for _, r := range c.vms() {
			for _, ref := range r.Config.USB {
				if t := u.tries[usbTryKey(c.ID, r.ID, ref)]; t != nil && t.text != "" {
					notes = append(notes, usbNote{c.ID, r.ID, ref, t.text, t.bad})
				}
			}
		}
	}
	return out, notes
}

// usbTaken says who uses a device, for somebody else who wants it.
func (s *Server) usbTaken(st *State, at usbPort) error {
	s.usb.mu.Lock()
	l := s.usb.links[at]
	s.usb.mu.Unlock()
	if l != nil {
		return fmt.Errorf("the VM of %s has this device", st.machineName(l.client))
	}
	if p := s.printerAt(st, at); p != nil {
		return fmt.Errorf("this device is shared as the printer %s", p.Name)
	}
	return nil
}
