package server

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/agent"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// The web interface shows with a green dot which remote terminals answer, while
// somebody looks at them. This server asks them, so it can differ for a client
// in another network.

const (
	checkAgain = 45 * time.Second
	// VNC servers turn away a computer that connects often without a sign-in.
	checkVNCAgain = 10 * time.Minute
)

type terminalCheck struct {
	Up bool      `json:"up"`
	No string    `json:"no,omitempty"` // why not
	At time.Time `json:"at"`

	of   proto.Terminal // as it was then
	busy chan struct{}  // closed when the answer is there
}

type terminalChecks struct {
	mu sync.Mutex
	m  map[string]*terminalCheck
	do func(context.Context, *proto.Terminal) error // tests have their own
}

func (c *terminalCheck) good(t *proto.Terminal, now time.Time) bool {
	select {
	case <-c.busy:
	default:
		return reflect.DeepEqual(c.of, *t) // it is being asked now
	}
	d := checkAgain
	if c.Up && t.Type() == proto.TerminalVNC && !t.SSH {
		d = checkVNCAgain
	}
	return reflect.DeepEqual(c.of, *t) && now.Sub(c.At) < d
}

// checkTerminals asks those whose last answer is too old, all at once.
func (s *Server) checkTerminals() map[string]*terminalCheck {
	c := &s.terminals
	now, out := time.Now(), map[string]*terminalCheck{}
	l := s.store.Get().Desktops
	c.mu.Lock()
	for _, d := range l {
		t := d.Terminal
		if t.Type() != proto.TerminalWeb && t.Host == "" && t.Gateway == "" {
			continue // the person at the client enters the address
		}
		x := c.m[d.ID]
		if x == nil || !x.good(&t, now) {
			x = &terminalCheck{of: t, busy: make(chan struct{})}
			go func() {
				ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
				defer cancel()
				defer close(x.busy)
				err := c.do(ctx, &t)
				if x.At, x.Up = time.Now(), err == nil; err != nil {
					x.No = err.Error()
				}
			}()
		}
		out[d.ID] = x
	}
	c.m = out
	c.mu.Unlock()
	for _, x := range out {
		<-x.busy
	}
	return out
}

func (s *Server) terminalCheckRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/desktops/checks", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, s.checkTerminals())
	})
	// One sign-in with what the form has, saved or not.
	mux.HandleFunc("POST /api/desktops/test", func(w http.ResponseWriter, r *http.Request) {
		d, err := s.readDesktop(w, r, r.URL.Query().Get("id"), false)
		if err == nil && d.Asks() {
			err = errors.New("enter the address and the account for the test")
		}
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
		defer cancel()
		note, err := agent.TestTerminal(ctx, &d.Terminal, filepath.Join(s.cfg.BootDir, "filesystem.squashfs"), s.addition("remote-desktop.squashfs"))
		s.events.add(r.Context(), 0, "Test the sign-in of the remote terminal "+d.Name, err)
		v := map[string]any{"ok": err == nil, "note": note}
		if err != nil {
			v["note"] = err.Error()
		}
		writeJSON(w, v)
	})
}
