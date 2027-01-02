package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// A client's own monitor shows one of its VMs, a remote terminal, or nothing but
// our own screen. With a remote terminal it is a thin client, and its VMs run
// in the background. That is apart from the boot choice of a remote terminal
// ("rdp:"), with which no VM starts.

// runs is the boot choice that the client runs now.
func (c *Client) runs(a *agentConn) string {
	if l := c.LastStart; a != nil && a.once && l != nil && !l.Changed {
		return l.Choice
	}
	return c.Orchestration
}

// onMonitor is the boot choice of the remote terminal that the client shows when
// it runs the hypervisor, or empty.
func (c *Client) onMonitor(a *agentConn) string {
	if r := c.runs(a); showsDesktop(r) {
		return r
	}
	if c.Terminal != "" {
		return choiceRDP + c.Terminal
	}
	return ""
}

// showsSomething tells that somebody has decided what its monitor shows.
func (c *Client) showsSomething() bool { return c.localVM() != nil || c.Terminal != "" }

// displayLocally puts a VM or a remote terminal on the client's monitor, or
// neither. That replaces the boot choice of a remote terminal.
func (c *Client) displayLocally(v *ClientVM, terminal string, a *agentConn) {
	c.showLocally(v)
	c.Terminal = terminal
	if c.LastStart != nil && showsDesktop(c.runs(a)) {
		c.LastStart.Changed = true
	}
	if showsDesktop(c.Orchestration) {
		c.Orchestration = OrchHypervisor
	}
}

// displayChanged tells the client about that.
func (s *Server) displayChanged(ctx context.Context, id int) error {
	a := s.hub.get(id)
	c := s.store.Get().client(id)
	if c == nil || a == nil || a.mode != proto.ModeHypervisor {
		return nil
	}
	err := s.sendConsole(ctx, id)
	a.mu.Lock()
	var now *proto.TerminalStatus
	if a.status != nil {
		now = a.status.Terminal
	}
	a.mu.Unlock()
	if now.Busy() && choiceRDP+now.ID != c.onMonitor(a) {
		s.sendDesktop(id, a) // before the end, so that the client goes on with the new one
		err = errors.Join(err, s.command(ctx, id, "Disconnect remote terminal "+now.Name, proto.CmdTerminalEnd, nil, 20*time.Second))
	}
	return err
}

func (s *Server) localDisplayRoutes(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/clients/{id}/local", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		var in struct {
			Show string `json:"show"` // vm: and the ID of a VM, rdp: and that of a remote terminal, or empty for neither
		}
		if !found || !readJSON(w, r, &in) {
			return
		}
		what := "Nothing is displayed locally any more"
		if !s.save(w, func(st *State) error {
			c, a := st.client(id), s.hub.get(id)
			if c == nil {
				return errors.New("no such client")
			}
			switch {
			case in.Show == "":
				c.displayLocally(nil, "", a)
			case showsDesktop(in.Show): // choosing it allows it
				if err := st.addDesktop(c, in.Show); err != nil {
					return err
				}
				st.keepDesktops(c)
				c.displayLocally(nil, strings.TrimPrefix(in.Show, choiceRDP), a)
				what = "The remote terminal " + st.desktop(in.Show).Name + " is displayed locally"
			default:
				v := c.vmOf(in.Show)
				if v == nil {
					return errors.New("that VM does not exist any more")
				}
				c.displayLocally(v, "", a)
				what = v.Name + " is displayed locally"
			}
			return nil
		}) {
			return
		}
		s.events.add(r.Context(), id, what, nil)
		s.menuChanged(id)
		if err := s.displayChanged(r.Context(), id); err != nil {
			httpError(w, http.StatusConflict, fmt.Errorf("the setting is saved, but the client could not apply it: %w", err))
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
}
