package server

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/keyboard"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

const maxTyped = 20000 // characters, more than ten minutes at the normal speed

// unlockKeys are the saved BitLocker keys for the drives of a client's VM.
func (s *State) unlockKeys(c *Client, vm *proto.VMConfig) []proto.BitLockerKey {
	var out []proto.BitLockerKey
	if c.Inventory == nil {
		return nil
	}
	for _, d := range c.Inventory.Disks {
		if !slices.ContainsFunc(vm.Disks, func(x proto.VMDisk) bool { return x.Path == d.Path }) {
			continue
		}
		for _, p := range d.Partitions {
			if k := s.bitLockerKey(p); k != nil {
				out = append(out, proto.BitLockerKey{KeyIDs: k.KeyIDs, Key: k.Key})
			}
		}
	}
	return out
}

// unlockReport logs what happened at a BitLocker recovery screen.
func (s *Server) unlockReport(id int, before, now *proto.Status) {
	for _, x := range now.Running() {
		u := x.Unlock
		if u == nil || u.State == proto.UnlockTyping || before == nil {
			continue
		}
		if b := before.RunsVM(x.VMID); b != nil && b.Unlock != nil && *b.Unlock == *u {
			continue
		}
		var err error
		if u.State != proto.UnlockDone {
			err = errors.New(u.Error)
		}
		s.events.add(s.ctx, id, s.store.Get().client(id).vmTask("BitLocker key typed at the recovery screen", x.VMID), err)
	}
}

func (s *Server) consoleRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}

	mux.HandleFunc("GET /api/keyboards", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(keyboard.JSON())
	})

	mux.HandleFunc("PUT /api/clients/{id}/console", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		var in proto.Console
		if !readJSON(w, r, &in) {
			return
		}
		if keyboard.Get(in.Layout) == nil {
			httpError(w, http.StatusBadRequest, errors.New("unknown keyboard layout"))
			return
		}
		if !s.save(w, func(st *State) error {
			c := st.client(id)
			if c == nil {
				return errors.New("no such client")
			}
			in.Monitor, in.Own = "", proto.OwnScreen{}
			c.Console = in
			return nil
		}) {
			return
		}
		s.events.add(r.Context(), id, "Console settings changed", nil)
		if err := s.sendConsole(r.Context(), id); err != nil {
			httpError(w, http.StatusConflict, fmt.Errorf("the settings are saved, but the client could not apply them: %w", err))
			return
		}
		writeJSON(w, ok)
	})

	mux.HandleFunc("POST /api/clients/{id}/type", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		var in proto.TypeText
		if !readJSON(w, r, &in) {
			return
		}
		l := keyboard.Get(in.Layout)
		if l == nil {
			httpError(w, http.StatusBadRequest, errors.New("unknown keyboard layout"))
			return
		}
		// Characters that the layout lacks are left out. The page shows them before.
		in.Text = strings.Map(func(r rune) rune {
			if l.Strokes(r) == nil {
				return -1
			}
			return r
		}, keyboard.Clean(in.Text))
		n := len([]rune(in.Text))
		var err error
		if n == 0 {
			err = errors.New("there is nothing to type")
		} else if n > maxTyped {
			err = fmt.Errorf("the text has %d characters, and %d are allowed at once", n, maxTyped)
		}
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		in.VM = s.pickVM(id, r)
		// The text can be a password, so neither it nor its length goes to the log.
		if err := s.command(r.Context(), id, "Type text into the VM", proto.CmdType, in, 20*time.Second); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, ok)
	})
	mux.HandleFunc("DELETE /api/clients/{id}/type", func(w http.ResponseWriter, r *http.Request) {
		if id, found := s.pathClient(w, r); found {
			if err := s.command(r.Context(), id, "Stop typing", proto.CmdTypeCancel, proto.VMAction{VM: s.pickVM(id, r)}, 20*time.Second); err != nil {
				httpError(w, http.StatusConflict, err)
				return
			}
			writeJSON(w, ok)
		}
	})

	mux.HandleFunc("POST /api/clients/{id}/usb", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		var in proto.USBAction
		if !readJSON(w, r, &in) {
			return
		}
		name := in.ID
		if inv := s.store.Get().client(id).Inventory; inv != nil {
			for _, d := range inv.Devices {
				if d.Bus == "usb" && d.ID == in.ID {
					name = d.Name
				}
			}
		}
		in.VM = s.pickVM(id, r)
		if st := s.store.Get(); in.Attach {
			for _, x := range s.hub.get(id).running() {
				if x.VMID != in.VM && slices.Contains(x.USB, in.ID) {
					httpError(w, http.StatusConflict, fmt.Errorf("%s has this device", st.usbUser(id, x.VMID)))
					return
				}
			}
			if err := s.usbTaken(st, usbPort{id, in.ID}); err != nil {
				httpError(w, http.StatusConflict, err)
				return
			}
		}
		what := "Give USB device to the VM: " + name
		if !in.Attach {
			what = "Take USB device back from the VM: " + name
		}
		if err := s.command(r.Context(), id, what, proto.CmdUSB, in, 30*time.Second); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, ok)
	})
}
