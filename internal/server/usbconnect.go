package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// "Connect shared USB" in the web interface: a device goes to a VM, to a container
// or to a machine's own Linux, from wherever it is plugged in.

// ownUser stands for a machine's own Linux, where usbLink and the like name a VM.
// It only takes drives. They then are like drives of that machine. The server has
// the number hostID there.
const ownUser = "own"

type usbOwner struct {
	client int
	user   string
}

// usbTurn says who gets a device that several want.
type usbTurn struct {
	usbOwner
	until time.Time
}

// borrower is the part of agent.Local that connects a drive to the server.
type borrower interface {
	BorrowDrive(link string, info proto.USBInfo, t net.Conn) (<-chan struct{}, error)
}

// machines are all clients and the server itself.
func (s *State) machines() []*Client {
	if s.Host == nil {
		return s.Clients
	}
	return append(slices.Clone(s.Clients), s.Host)
}

// A device of the server is from machine 0, and its user has the number hostID.
func usbFrom(client int) int {
	if client == hostID {
		return 0
	}
	return client
}

func usbMachine(from int) int {
	if from == 0 {
		return hostID
	}
	return from
}

// usbList is where the settings keep the devices of a VM, a container or a machine.
func (c *Client) usbList(user string) (list *[]proto.USBRef, profile bool, err error) {
	if user == ownUser {
		return &c.USB, false, nil
	}
	if isCTOwner(user) {
		if x := c.container(strings.TrimPrefix(user, choiceCT)); x != nil {
			return &x.Config.USB, x.Profile, nil
		}
		return nil, false, errors.New("that container does not exist any more")
	}
	if r := c.vm(user); r != nil {
		return &r.Config.USB, r.Profile, nil
	}
	return nil, false, errors.New("that VM does not exist any more")
}

// usbRuns tells that a VM or container runs.
func (a *agentConn) usbRuns(user string) bool {
	if a == nil {
		return false
	}
	if id, ok := strings.CutPrefix(user, choiceCT); ok {
		return slices.ContainsFunc(a.containers(), func(x proto.CTStatus) bool { return x.ID == id && x.State == proto.CTRunning })
	}
	return a.runs(user) != nil
}

// addTemp adds the devices that a user has for now, and forgets those of a user that stopped.
func (u *usbManager) addTemp(client int, a *agentConn, refs map[string][]proto.USBRef) {
	a.mu.Lock()
	known := a.status != nil // right after the connection it's not known what runs
	a.mu.Unlock()
	u.mu.Lock()
	defer u.mu.Unlock()
	for k, l := range u.temp {
		if k.client != client || !known {
			continue
		}
		have, runs := refs[k.user]
		if !runs {
			if !a.usbRuns(k.user) {
				delete(u.temp, k)
			}
			continue
		}
		refs[k.user] = slices.Concat(have, slices.DeleteFunc(slices.Clone(l), func(r proto.USBRef) bool { return slices.ContainsFunc(have, r.Same) }))
	}
}

// chosenFirst has the one who was chosen last get a device before the others who wait for it.
func (u *usbManager) chosenFirst(wants []usbWant, now time.Time) {
	for at, t := range u.first {
		if now.After(t.until) {
			delete(u.first, at)
		}
	}
	slices.SortStableFunc(wants, func(a, b usbWant) int {
		rank := func(w usbWant) int {
			if t, ok := u.first[w.at]; ok && t.usbOwner == (usbOwner{w.client, w.vm}) {
				return 0
			}
			return 1
		}
		return rank(a) - rank(b)
	})
}

// useOnServer is the second half of a connection that ends at the server itself.
func (s *Server) useOnServer(ctx context.Context, l *usbLink, info proto.USBInfo, dev net.Conn, connected func()) error {
	b, ok := l.b.local.(borrower)
	if !ok {
		return errors.New("the server can't use drives of other machines")
	}
	ended, err := b.BorrowDrive(l.id, info, dev)
	if err != nil {
		return err
	}
	connected()
	s.storage.Kick() // one may be on it
	select {
	case <-ended:
	case <-ctx.Done():
		dev.Close()
		<-ended
	}
	return nil
}

// usbChange is what the web interface asks for.
type usbChange struct {
	Device proto.USBRef `json:"device"`
	Client int          `json:"client"`
	User   string       `json:"user"` // the ID of a VM, "ct:" and that of a container, or ownUser
	Keep   bool         `json:"keep"` // at every start, and not only now
	Take   bool         `json:"take"` // away from whoever has it
}

// usbAt finds a device and who has it now.
func (s *Server) usbAt(st *State, ref proto.USBRef) (*usbView, error) {
	if err := checkUSBRef(&ref); err != nil {
		return nil, err
	}
	l, _, err := s.usbDevices(st, ref.From)
	if err != nil {
		return nil, err
	}
	d, err := ref.Find(l)
	if err != nil {
		return nil, err
	}
	all, _ := s.usbViews(st)
	for i := range all {
		if all[i].From == ref.From && all[i].Port == d.ID {
			return &all[i], nil
		}
	}
	return nil, errors.New("this device can't be used on another machine")
}

func (s *Server) connectUSB(ctx context.Context, in *usbChange) error {
	st := s.store.Get()
	c := st.client(in.Client)
	if c == nil {
		return errors.New("that client does not exist any more")
	}
	list, profile, err := c.usbList(in.User)
	if err != nil {
		return err
	}
	d, err := s.usbAt(st, in.Device)
	if err != nil {
		return err
	}
	a, ref, me := s.hub.get(in.Client), d.USBRef, usbOwner{in.Client, in.User}
	drive := strings.Contains(d.Class, "Storage")
	switch {
	case d.Printer != "":
		return fmt.Errorf("this device is shared as the printer %s. Stop sharing it first", st.printer(d.Printer).Name)
	case d.Sensor != "":
		return fmt.Errorf("this device is the sensor %s. Remove that under Monitoring, Sensors first", d.Sensor)
	case in.User == ownUser && !drive:
		return errors.New("only drives can be used by the machine itself. Give this device to a VM or a container")
	case in.User == ownUser && ref.From == usbFrom(in.Client):
		return errors.New("this drive is plugged into that machine already")
	case isCTOwner(in.User) && drive:
		return errors.New("drives work only in VMs, not in containers")
	case in.User != ownUser && !in.Keep && !a.usbRuns(in.User):
		return errors.New("it is not running. Start it first, or connect the device at every start")
	case profile && in.Keep && !slices.ContainsFunc(*list, ref.Same):
		return errors.New("its settings come from a profile. Add the device there, or connect it only for now")
	case len(*list) >= maxUSB:
		return fmt.Errorf("at most %d USB devices are supported", maxUSB)
	}
	if d.Client != 0 && (usbOwner{d.Client, d.User}) != me {
		if !in.Take {
			return fmt.Errorf("%s has this device", st.usbUser(d.Client, d.User))
		}
		if err := s.disconnectUSB(ctx, d, usbOwner{d.Client, d.User}); err != nil {
			return err
		}
	}
	if in.Keep || in.User == ownUser {
		if err := s.store.Update(func(st *State) error {
			c := st.client(in.Client)
			if c == nil {
				return errors.New("that client does not exist any more")
			}
			list, _, err := c.usbList(in.User)
			if err == nil && !slices.ContainsFunc(*list, ref.Same) {
				*list = append(slices.Clone(*list), ref)
			}
			return err
		}); err != nil {
			return err
		}
	}
	u, at := s.usb, usbPort{ref.From, ref.Port}
	u.mu.Lock()
	if !in.Keep && in.User != ownUser && !slices.ContainsFunc(u.temp[me], ref.Same) && !slices.ContainsFunc(*list, ref.Same) {
		u.temp[me] = append(slices.Clone(u.temp[me]), ref)
	}
	if d.Client == 0 { // it may have been taken back before
		delete(u.given[ref.From], ref.Port)
	}
	delete(u.tries, usbTryKey(in.Client, in.User, ref))
	u.first[at] = usbTurn{me, time.Now().Add(time.Minute)}
	u.mu.Unlock()
	u.look()
	return nil
}

// disconnectUSB takes a device from its user, also for the next start.
func (s *Server) disconnectUSB(ctx context.Context, d *usbView, me usbOwner) error {
	st, ref := s.store.Get(), d.USBRef
	c := st.client(me.client)
	if c == nil {
		return errors.New("that client does not exist any more")
	}
	list, profile, err := c.usbList(me.user)
	if err != nil {
		return err
	}
	mine, a := ref.From == usbFrom(me.client) && me.user != ownUser && !isCTOwner(me.user), s.hub.get(me.client)
	set := slices.ContainsFunc(*list, ref.Same)
	if profile && set && !mine {
		return fmt.Errorf("%s has this device from its profile. Remove it there", st.usbUser(me.client, me.user))
	}
	if v := a.runs(me.user); mine && v != nil && slices.Contains(v.USB, ref.Port) {
		if err := s.command(ctx, me.client, "Take USB device back from the VM: "+ref.Name, proto.CmdUSB, proto.USBAction{VM: me.user, ID: ref.Port}, 30*time.Second); err != nil {
			return err
		}
	}
	if me.user == ownUser && a != nil {
		s.usb.mu.Lock()
		link := ""
		if l := s.usb.links[usbPort{ref.From, ref.Port}]; l != nil && l.client == me.client && l.vm == ownUser {
			link = l.id
		}
		s.usb.mu.Unlock()
		if link != "" {
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			if err := a.call(ctx, proto.CmdUSBIdle, proto.USBUse{Link: link}); err != nil {
				return err
			}
		}
	}
	if set && !profile {
		if err := s.store.Update(func(st *State) error {
			if c := st.client(me.client); c != nil {
				if list, _, err := c.usbList(me.user); err == nil {
					*list = slices.DeleteFunc(slices.Clone(*list), ref.Same)
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	s.usb.mu.Lock()
	s.usb.temp[me] = slices.DeleteFunc(slices.Clone(s.usb.temp[me]), ref.Same)
	if len(s.usb.temp[me]) == 0 {
		delete(s.usb.temp, me)
	}
	s.usb.mu.Unlock()
	s.usb.look()
	return nil
}

func (s *Server) usbRoutes(mux *http.ServeMux) {
	handle := func(f func(ctx context.Context, in *usbChange) error) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var in usbChange
			if !readJSON(w, r, &in) {
				return
			}
			if err := f(r.Context(), &in); err != nil {
				httpError(w, http.StatusConflict, err)
				return
			}
			writeJSON(w, map[string]bool{"ok": true})
		}
	}
	mux.HandleFunc("POST /api/usb/connect", handle(s.connectUSB))
	mux.HandleFunc("POST /api/usb/disconnect", handle(func(ctx context.Context, in *usbChange) error {
		if err := checkUSBRef(&in.Device); err != nil {
			return err
		}
		d, err := s.usbAt(s.store.Get(), in.Device)
		if err != nil { // it isn't there now, but can still be in the settings
			d = &usbView{USBRef: in.Device}
		}
		return s.disconnectUSB(ctx, d, usbOwner{in.Client, in.User})
	}))
}
