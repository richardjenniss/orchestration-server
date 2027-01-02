package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/agent"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// USB devices of one machine in the VM or a container of another. Their settings
// name the devices they should have, see VMConfig.USB and CTConfig.USB. watchUSB compares that with what is
// plugged in and what is connected, and connects or disconnects the rest. So it
// doesn't matter whether a VM, a client or a device comes first.
//
// A connection goes from the machine with the device through this server to the
// client with the VM. Both halves are tunnels that the clients opened.

const maxUSB = 8 // for one VM or container

type usbGiven struct {
	ref proto.USBRef
	vm  string
}

type usbPort struct {
	From int
	Port string
}

// usbLink is a device that a VM or container of another client has, or is about to get.
type usbLink struct {
	id     string
	at     usbPort
	ref    proto.USBRef
	client int
	vm     string     // the ID of the VM, or ctOwner of a container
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
	given  map[int]map[string]usbGiven
	giving map[string]bool             // containers that get their list of devices now
	temp   map[usbOwner][]proto.USBRef // only until the VM or container stops
	first  map[usbPort]usbTurn         // who was chosen when several want the same device
}

func newUSBManager() *usbManager {
	return &usbManager{kick: make(chan struct{}, 1), links: map[usbPort]*usbLink{}, tries: map[string]*usbTry{}, given: map[int]map[string]usbGiven{}, giving: map[string]bool{}, temp: map[usbOwner][]proto.USBRef{}, first: map[usbPort]usbTurn{}}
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
func validateUSB(l []proto.USBRef) error {
	if len(l) > maxUSB {
		return fmt.Errorf("at most %d USB devices are supported", maxUSB)
	}
	for i := range l {
		if err := checkUSBRef(&l[i]); err != nil {
			return err
		}
		if slices.ContainsFunc(l[:i], l[i].Same) {
			return errors.New("a USB device is listed twice")
		}
	}
	return nil
}

func (s *State) machineName(id int) string {
	if id == 0 || id == hostID {
		return "the server"
	}
	if c := s.client(id); c != nil {
		return c.Name
	}
	return "a client that was deleted"
}

// usbUser names a VM or container of a client that has a device, for a message.
func (s *State) usbUser(client int, vm string) string {
	if vm == ownUser {
		return s.machineName(client)
	}
	if isCTOwner(vm) {
		name := "a container"
		if x := s.client(client).container(strings.TrimPrefix(vm, choiceCT)); x != nil {
			name = "the container " + x.Name
		}
		return name + " of " + s.machineName(client)
	}
	if c := s.client(client); c != nil && c.Several && c.vm(vm) != nil {
		return "the VM " + c.vm(vm).Name + " of " + s.machineName(client)
	}
	return "the VM of " + s.machineName(client)
}

// usbUserName is the name of a VM or container alone.
func (c *Client) usbUserName(vm string) string {
	if c == nil {
		return ""
	}
	if x := c.container(strings.TrimPrefix(vm, choiceCT)); isCTOwner(vm) && x != nil {
		return x.Name
	}
	if r := c.vm(vm); !isCTOwner(vm) && r != nil {
		return r.Name
	}
	return ""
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

// usbWant is a device that a running VM or container should have.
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
	inVM := map[usbPort]string{} // a client's own devices, in its VM or a container
	type ctKey struct {
		client int
		id     string
	}
	inCT, forCT := map[ctKey][]proto.USBPort{}, map[ctKey][]proto.USBPort{} // what a container has, and should have
	runs := map[int][]string{}                                              // the VMs, by usbFrom
	for _, c := range st.machines() {
		a := s.hub.get(c.ID)
		if a == nil || a.mode != proto.ModeHypervisor {
			continue
		}
		refs := map[string][]proto.USBRef{}
		for _, x := range a.running() {
			if c.Deploy.active() {
				break
			}
			runs[usbFrom(c.ID)] = append(runs[usbFrom(c.ID)], x.VMID)
			for _, p := range x.USB {
				inVM[usbPort{usbFrom(c.ID), p}] = x.VMID
			}
			if r := c.vm(x.VMID); r != nil {
				refs[x.VMID] = r.Config.USB
			}
		}
		for _, x := range a.containers() {
			if x.State != proto.CTRunning {
				continue
			}
			inCT[ctKey{c.ID, x.ID}] = x.USB
			for _, p := range x.USB {
				inVM[usbPort{c.ID, p.Port}] = ctOwner(x.ID)
			}
			if r := c.container(x.ID); r != nil {
				refs[ctOwner(x.ID)] = r.Config.USB
			}
		}
		if !c.Deploy.active() {
			refs[ownUser] = c.USB
		}
		u.addTemp(c.ID, a, refs)
		if a.version != Version {
			clear(refs)
		}
		for _, user := range slices.Sorted(maps.Keys(refs)) {
			for _, ref := range refs[user] {
				vm := user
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
				if x := s.sensorAt(st, w.at); x != nil {
					missing[w.key] = "it is used as the sensor " + x.Name
					continue
				}
				if p := s.printerAt(st, w.at); p != nil {
					missing[w.key] = "it is shared as the printer " + p.Name
					continue
				}
				wants = append(wants, w)
			}
		}
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	u.chosenFirst(wants, now)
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
		for port, g := range m {
			at, ref := usbPort{id, port}, g.ref
			if !slices.Contains(runs[id], g.vm) {
				delete(m, port)
				continue
			}
			if slices.ContainsFunc(wants, func(w usbWant) bool { return usbFrom(w.client) == id && w.at == at && w.vm == g.vm }) {
				continue
			}
			if c := st.client(usbMachine(id)); c != nil && c.Inventory != nil {
				if _, err := ref.Find(c.Inventory.Devices); err != nil {
					continue // pulled out for now. QEMU takes it again
				}
			}
			delete(m, port)
			if vm, ok := inVM[at]; ok && vm == g.vm {
				take = append(take, usbWant{client: usbMachine(id), vm: vm, at: at, ref: ref})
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
		has, used := inVM[w.at]
		g, soon := u.given[w.at.From][w.at.Port] // on its way to the VM
		if w.at.From == usbFrom(w.client) && isCTOwner(w.vm) {
			switch {
			case l != nil:
				note(st.usbUser(l.client, l.vm) + " has it")
			case used && has != w.vm:
				note(st.usbUser(w.client, has) + " has it")
			case !used && soon:
				note(st.usbUser(w.client, g.vm) + " has it")
			default:
				k, p := ctKey{w.client, strings.TrimPrefix(w.vm, choiceCT)}, proto.USBPort{Port: w.at.Port, Kind: w.ref.Kind}
				if slices.Contains(inCT[k], p) {
					delete(u.tries, w.key)
				} else if !u.due(w.key, now) {
					continue
				} else {
					t := usbTry{}
					if u.tries[w.key] != nil {
						t = *u.tries[w.key]
					}
					t.next = now.Add(usbPause) // until the client reports it
					u.tries[w.key] = &t
				}
				inVM[w.at] = w.vm
				forCT[k] = append(forCT[k], p)
			}
			continue
		}
		if w.at.From == usbFrom(w.client) {
			done := soon && g.vm == w.vm
			switch {
			case l != nil:
				note(st.usbUser(l.client, l.vm) + " has it")
			case used && has != w.vm:
				note(st.usbUser(w.client, has) + " has it")
			case soon && !done:
				note(st.usbUser(w.client, g.vm) + " has it")
			case used:
				delete(u.tries, w.key)
			case done && u.tries[w.key] != nil && u.tries[w.key].text == "" && !u.due(w.key, now):
				// It is on its way.
			case done:
				note("it was taken back in the console, until the VM's next start")
			case u.due(w.key, now):
				if u.given[w.at.From] == nil {
					u.given[w.at.From] = map[string]usbGiven{}
				}
				u.given[w.at.From][w.at.Port] = usbGiven{w.ref, w.vm}
				u.tries[w.key] = &usbTry{next: now.Add(time.Minute)}
				give = append(give, w)
			}
			continue
		}
		switch {
		case l != nil && l.client == w.client && l.vm == w.vm:
			if l.up {
				delete(u.tries, w.key)
			}
		case l != nil:
			note(st.usbUser(l.client, l.vm) + " has it")
		case used:
			note(st.usbUser(usbMachine(w.at.From), has) + " has it")
		case u.due(w.key, now):
			ctx, cancel := context.WithCancel(s.ctx)
			l := &usbLink{id: randomHex(6), at: w.at, ref: w.ref, client: w.client, vm: w.vm, a: w.from, b: w.to, cancel: cancel}
			u.links[w.at] = l
			go s.runUSBLink(ctx, l, w.key)
		}
	}
	for k, have := range inCT {
		if list := forCT[k]; !sameDevices(have, list) {
			go s.giveCT(k.client, k.id, list)
		}
	}
	for _, w := range give {
		go func() {
			err := s.command(s.ctx, w.client, "Give USB device to the VM: "+w.ref.Name, proto.CmdUSB, proto.USBAction{VM: w.vm, ID: w.at.Port, Attach: true}, 30*time.Second)
			if err != nil {
				u.failed(w.key, err)
				u.mu.Lock()
				delete(u.given[w.at.From], w.at.Port)
				u.mu.Unlock()
			}
		}()
	}
	for _, w := range take {
		go s.command(s.ctx, w.client, "Take USB device back from the VM: "+w.ref.Name, proto.CmdUSB, proto.USBAction{VM: w.vm, ID: w.at.Port}, 30*time.Second)
	}
}

func sameDevices(a, b []proto.USBPort) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(p proto.USBPort) bool { return !slices.Contains(b, p) })
}

// giveCT has a container use these of its client's own devices, and no others.
func (s *Server) giveCT(client int, id string, list []proto.USBPort) {
	s.usb.mu.Lock()
	key := fmt.Sprint(client, "/", id)
	busy := s.usb.giving[key]
	s.usb.giving[key] = true
	s.usb.mu.Unlock()
	if busy {
		return
	}
	defer func() {
		s.usb.mu.Lock()
		delete(s.usb.giving, key)
		s.usb.mu.Unlock()
	}()
	a, c := s.hub.get(client), s.store.Get().client(client)
	if a == nil || c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	err := a.call(ctx, proto.CmdCTUSB, proto.CTUSB{ID: id, Devices: list})
	known := false // it is tried again and again
	if x := c.container(id); x != nil && err != nil {
		for _, ref := range x.Config.USB {
			if ref.From == client && slices.ContainsFunc(list, func(p proto.USBPort) bool { return p.Kind == ref.Kind }) {
				key := usbTryKey(client, ctOwner(id), ref)
				s.usb.mu.Lock()
				t := s.usb.tries[key]
				known = known || t != nil && t.text == err.Error()
				s.usb.mu.Unlock()
				s.usb.failed(key, err)
			}
		}
	}
	if !known {
		s.events.add(ctx, client, "Change the USB devices of the container "+c.usbUserName(ctOwner(id)), err)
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
	to := "the VM"
	if l.vm == ownUser {
		to = s.store.Get().machineName(l.client)
	} else if isCTOwner(l.vm) {
		to = "the container " + s.store.Get().client(l.client).usbUserName(l.vm)
	}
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
		s.events.add(ctx, l.client, "USB device connected to "+to+": "+name, nil)
	})
	s.usb.mu.Lock()
	up := l.up
	delete(s.usb.links, l.at)
	s.usb.mu.Unlock()
	if up {
		if ctx.Err() == nil && time.Since(since) < time.Minute { // don't try again at once, and again, and again
			s.usb.failed(key, errors.New("the connection was lost"))
		}
		s.events.add(ctx, l.client, "USB device disconnected from "+to+": "+name, nil)
	} else if err != nil && s.ctx.Err() == nil && ctx.Err() == nil {
		s.usb.failed(key, err)
		if err.Error() != before { // it is tried again and again
			s.events.add(ctx, l.client, "Connect USB device to "+to+": "+name, err)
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
	if l.client == hostID && l.vm == ownUser {
		return s.useOnServer(ctx, l, info, dev, connected)
	}
	vm, answer, err := s.openTunnel(tctx, l.b, proto.CmdUSBUse, func(t string) any {
		use := proto.USBUse{Link: l.id, Tunnel: t, Info: info}
		if isCTOwner(l.vm) {
			use.CT = strings.TrimPrefix(l.vm, choiceCT)
		} else if l.vm == ownUser {
			use.Own = true
		} else {
			use.VM = l.vm
		}
		return use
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
	Client  int    `json:"client,omitempty"` // whose VM or container has it
	VM      string `json:"vm,omitempty"`     // the name of that VM or container
	User    string `json:"user,omitempty"`   // the ID of the VM, or "ct:" and that of the container
	Up      bool   `json:"up"`
	Printer string `json:"printer,omitempty"` // the ID of the shared printer
	Sensor  string `json:"sensor,omitempty"`  // the name of the sensor that it is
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
		if id == 0 {
			a = s.hub.get(hostID)
		}
		own := map[string]string{} // who has the device in a port
		if a != nil {
			for _, x := range a.running() {
				for _, p := range x.USB {
					own[p] = x.VMID
				}
			}
			for _, x := range a.containers() {
				for _, p := range x.USB {
					own[p.Port] = ctOwner(x.ID)
				}
			}
		}
		for _, d := range l {
			if d.Bus != "usb" || d.Kind == "" || strings.Contains(d.Class, "Hub") || id == 0 && agent.StartedFrom(d.ID) {
				continue
			}
			x := usbView{USBRef: proto.USBRef{From: id, Kind: d.Kind, Serial: d.Serial, Port: d.ID, Name: d.Name}, Class: d.Class}
			if who, ok := own[d.ID]; ok {
				x.Client, x.VM, x.User, x.Up = usbMachine(id), st.client(usbMachine(id)).usbUserName(who), who, true
			}
			at := usbPort{id, d.ID}
			u.mu.Lock()
			if k := u.links[at]; k != nil {
				x.Client, x.Up, x.VM, x.User = k.client, k.up, st.client(k.client).usbUserName(k.vm), k.vm
			}
			u.mu.Unlock()
			if p := s.printerAt(st, at); p != nil {
				x.Printer = p.ID
			}
			if y := s.sensorAt(st, at); y != nil {
				x.Sensor = y.Name
			}
			out = append(out, x)
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, c := range st.machines() {
		add := func(vm string, l []proto.USBRef) {
			for _, ref := range slices.Concat(l, u.temp[usbOwner{c.ID, vm}]) {
				if t := u.tries[usbTryKey(c.ID, vm, ref)]; t != nil && t.text != "" {
					notes = append(notes, usbNote{c.ID, vm, ref, t.text, t.bad})
				}
			}
		}
		add(ownUser, c.USB)
		for _, r := range c.VMs {
			add(r.ID, r.Config.USB)
		}
		var has []proto.CTStatus
		if a := s.hub.get(c.ID); a != nil {
			has = a.containers()
		}
		for _, x := range c.Containers {
			// A refusal is for the whole list. What the container has is fine.
			var l []proto.USBRef
			for _, ref := range x.Config.USB {
				if !slices.ContainsFunc(has, func(y proto.CTStatus) bool {
					return y.ID == x.ID && ref.From == c.ID && slices.ContainsFunc(y.USB, func(p proto.USBPort) bool { return p.Kind == ref.Kind })
				}) {
					l = append(l, ref)
				}
			}
			add(ctOwner(x.ID), l)
		}
	}
	return out, notes
}

// usbTaken says who uses a device, for somebody else who wants it.
func (s *Server) usbTaken(st *State, at usbPort) error { return s.usbTakenBy(st, at, true) }

// usbTakenBy leaves out the sensors when it is one that asks.
func (s *Server) usbTakenBy(st *State, at usbPort, sensors bool) error {
	s.usb.mu.Lock()
	l := s.usb.links[at]
	s.usb.mu.Unlock()
	if l != nil {
		return fmt.Errorf("%s has this device", st.usbUser(l.client, l.vm))
	}
	if a := s.hub.get(usbMachine(at.From)); a != nil {
		for _, x := range a.running() {
			if !sensors && slices.Contains(x.USB, at.Port) {
				return fmt.Errorf("%s has this device", st.usbUser(usbMachine(at.From), x.VMID))
			}
		}
		for _, x := range a.containers() {
			if slices.ContainsFunc(x.USB, func(p proto.USBPort) bool { return p.Port == at.Port }) {
				return fmt.Errorf("%s has this device", st.usbUser(usbMachine(at.From), ctOwner(x.ID)))
			}
		}
	}
	if x := s.sensorAt(st, at); x != nil && sensors {
		return fmt.Errorf("this device is the sensor %s. Remove that under Monitoring, Sensors first", x.Name)
	}
	if p := s.printerAt(st, at); p != nil {
		return fmt.Errorf("this device is shared as the printer %s", p.Name)
	}
	return nil
}
