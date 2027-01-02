package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// The web interface of away.go.

var errGuestVM = errors.New("this VM belongs to another client. Change it there, or keep it here first")

// vmPlace is the VM on the other client.
type vmPlace struct {
	Client int    `json:"client"`
	Name   string `json:"name"` // of the client
	VM     string `json:"vm"`
}

func (s *State) placeView(c *Client, v *vmView) {
	if g, x := s.guestOf(c.ID, v.ID); g != nil {
		v.Away = &vmPlace{g.ID, g.Name, x.ID}
		return
	}
	x := c.more(v.ID)
	if x == nil || x.Home == nil {
		return
	}
	v.Home, v.Moves = &vmPlace{x.Home.Client, s.clientName(x.Home.Client), x.Home.VM}, x.Move != nil
	for _, d := range lentDisks(&x.Config) {
		v.Lent = append(v.Lent, d.ID)
	}
	if h, hv := s.origin(c, v.ID); h != c {
		v.Notes = fitNotes(h, h.vm(hv).Config, c)
	}
}

// shownUses leaves out the keys of lent disks.
func shownUses(l []DiskUse) []DiskUse {
	out := append([]DiskUse{}, l...)
	for i := range out {
		if x := out[i].Lend; x != nil {
			y := *x
			y.Key = ""
			out[i].Lend = &y
		}
	}
	return out
}

// noGuests refuses to delete a client while a VM of it is elsewhere, or one of another client on it.
func (s *State) noGuests(id int) error {
	c := s.client(id)
	if c == nil {
		return nil
	}
	for _, r := range c.vms() {
		if r.Home != nil {
			return fmt.Errorf("the VM %s of %s is on this client. Return it or keep it here first", r.Name, s.clientName(r.Home.Client))
		}
		if g, _ := s.guestOf(id, r.ID); g != nil {
			return fmt.Errorf("the VM %s of this client is on %s. Return it or keep it there first", r.Name, g.Name)
		}
	}
	return nil
}

type awayTarget struct {
	ID      int      `json:"id"`
	Name    string   `json:"name"`
	Online  bool     `json:"online"`
	Problem string   `json:"problem"` // why the VM can't go there
	Notes   []string `json:"notes"`
}

type awayView struct {
	Problem string       `json:"problem"` // why the VM can't go anywhere
	Local   []string     `json:"local"`   // drives that only its own client has
	Discs   bool         `json:"discs"`   // a disc in it is on one of them
	Online  bool         `json:"online"`  // whether its own client can lend them now
	Targets []awayTarget `json:"targets"`
}

func (s *Server) awayView(c *Client, vm string) awayView {
	st := s.store.Get()
	v := awayView{Local: []string{}, Targets: []awayTarget{}}
	r := c.vm(vm)
	if r == nil {
		v.Problem = "that VM does not exist any more"
		return v
	}
	v.Problem = errText(s.canLeave(st, c, vm))
	labels := st.diskLabels(c, r.Config)
	for _, d := range localDisks(r.Config) {
		if v.Discs = v.Discs || d.CDROM; !d.CDROM {
			v.Local = append(v.Local, labels[d.ID])
		}
	}
	a := s.hub.get(c.ID)
	v.Online = a != nil && a.mode == proto.ModeHypervisor
	for _, x := range st.Clients {
		if x.ID == c.ID {
			continue
		}
		t := awayTarget{ID: x.ID, Name: x.Name, Problem: errText(s.takes(st, c, vm, x)), Notes: []string{}}
		b := s.hub.get(x.ID)
		if t.Online = b != nil && b.mode == proto.ModeHypervisor; t.Problem == "" {
			t.Notes = fitNotes(c, r.Config, x)
			if len(b.running()) > 0 && !x.Several {
				t.Notes = append(t.Notes, "Another VM runs there now")
			}
		}
		v.Targets = append(v.Targets, t)
	}
	return v
}

// checkPlace makes sure that copies can go there.
func (s *State) checkPlace(c *Client, p movePlace) error {
	d := proto.VMDisk{Kind: proto.DiskLocal, Path: p.Path, Format: "qcow2", File: "x.qcow2"}
	switch {
	case p.Storage != "":
		d.Kind, d.Path, d.Storage = proto.DiskFile, "", p.Storage
	case p.Path == "":
		return errors.New("choose where the copies of the drives go")
	}
	return validateDisk(s, c, &d)
}

// beginMove lets a guest stay on its client. Without local drives that is done at once.
func (s *Server) beginMove(r *http.Request, id int, vm string, place movePlace, start, undo bool) error {
	err := s.store.Update(func(st *State) error {
		c := st.client(id)
		if c == nil || c.more(vm) == nil || c.more(vm).Home == nil {
			return errors.New("that VM is not a guest here any more")
		}
		v := c.more(vm)
		if v.Move != nil {
			return errors.New("the disks of this VM are being copied already")
		}
		if err := s.still(st, c, vm); err != nil {
			return err
		}
		if slices.ContainsFunc(lentDisks(&v.Config), func(d proto.VMDisk) bool { return !d.CDROM }) {
			if err := st.checkPlace(c, place); err != nil {
				return err
			}
		}
		v.Move = &vmMove{Place: place, Start: start, Undo: undo, At: time.Now()}
		return nil
	})
	if err != nil {
		return err
	}
	ctx := about(r.Context(), aboutVM(vm))
	if err = s.moveNext(ctx, id, vm); errors.Is(err, errLenderOff) {
		err = s.wakeLender(ctx, id, vm, func(ctx context.Context) error {
			err := s.moveNext(ctx, id, vm)
			if err != nil {
				s.events.add(ctx, id, "Copy the disks of a VM", err)
				s.moveFailed(id, vm)
			}
			return err
		})
	}
	if err != nil {
		s.moveFailed(id, vm)
	}
	return err
}

func (s *Server) awayRoutes(mux *http.ServeMux) {
	fail := func(w http.ResponseWriter, err error) { httpError(w, http.StatusConflict, err) }
	mux.HandleFunc("GET /api/clients/{id}/vm-targets", func(w http.ResponseWriter, r *http.Request) {
		if id, found := s.pathClient(w, r); found {
			writeJSON(w, s.awayView(s.store.Get().client(id), r.URL.Query().Get("vm")))
		}
	})
	// A VM goes to another client, with its local drives lent or copied.
	mux.HandleFunc("POST /api/clients/{id}/vm-away", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		var in struct {
			VM     string    `json:"vm"`
			Client int       `json:"client"`
			Move   bool      `json:"move"` // for good
			Place  movePlace `json:"place"`
			Start  bool      `json:"start"`
		}
		if !found || !readJSON(w, r, &in) {
			return
		}
		vm, before := "", s.store.Get()
		if err := s.store.Update(func(st *State) (err error) {
			vm, err = s.addGuest(st, id, in.VM, in.Client)
			return err
		}); err != nil {
			fail(w, err)
			return
		}
		st := s.store.Get()
		name := st.client(in.Client).more(vm).Name
		s.events.add(about(r.Context(), aboutVM(in.VM)), id, "VM "+before.client(id).vm(in.VM).Name+" goes to "+st.clientName(in.Client), nil)
		s.changeVLANs(r.Context(), before)
		s.changed()
		s.menuChanged(0)
		var err error
		if in.Move {
			if err = s.beginMove(r, in.Client, vm, in.Place, in.Start, true); err != nil {
				s.store.Update(func(st *State) error {
					if c := st.client(in.Client); c != nil && c.more(vm) != nil && c.more(vm).Home != nil {
						c.dropVM(vm)
					}
					return nil
				})
			}
		} else if in.Start {
			// If that fails, the VM is there all the same and can be started again or returned.
			err = s.startVMByID(r.Context(), in.Client, vm)
		}
		if err != nil {
			if !in.Move {
				err = fmt.Errorf("%s is on %s now, but it did not start: %w", name, st.clientName(in.Client), err)
			}
			fail(w, err)
			return
		}
		writeJSON(w, map[string]string{"id": vm})
	})
	mux.HandleFunc("POST /api/clients/{id}/vm-return", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		var in struct {
			VM string `json:"vm"`
		}
		if !found || !readJSON(w, r, &in) {
			return
		}
		home, name, hv, before := 0, "", "", s.store.Get()
		if err := s.store.Update(func(st *State) error {
			if v := st.client(id).more(in.VM); v != nil && v.Home != nil {
				home, hv, name = v.Home.Client, v.Home.VM, v.Name
			}
			return s.returnGuest(st, id, in.VM)
		}); err != nil {
			fail(w, err)
			return
		}
		s.events.add(about(r.Context(), aboutVM(hv)), home, "VM "+name+" is back from "+before.clientName(id), nil)
		s.changeVLANs(r.Context(), before)
		s.changed()
		s.menuChanged(0)
		writeJSON(w, map[string]any{"client": home, "vm": hv})
	})
	mux.HandleFunc("POST /api/clients/{id}/vm-keep", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		var in struct {
			VM    string    `json:"vm"`
			Place movePlace `json:"place"`
		}
		if !found || !readJSON(w, r, &in) {
			return
		}
		if err := s.beginMove(r, id, in.VM, in.Place, false, false); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
}
