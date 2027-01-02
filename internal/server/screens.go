package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/thumb"
)

// The Screens page shows a small picture of every client. A client only takes
// one while somebody looks at the page, and only one for everybody who looks.

const screenFresh = 1500 * time.Millisecond

type shot struct {
	mu    sync.Mutex
	at    time.Time
	width int
	pic   proto.ScreenPicture
}

type shots struct {
	mu sync.Mutex
	m  map[vmKey]*shot
}

func (s *shots) get(id vmKey) *shot {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[vmKey]*shot{}
	}
	for k, x := range s.m { // nobody looks at those any more
		if k != id && x.mu.TryLock() {
			if time.Since(x.at) > time.Minute {
				delete(s.m, k)
			}
			x.mu.Unlock()
		}
	}
	if s.m[id] == nil {
		s.m[id] = &shot{at: time.Now().Add(-screenFresh)}
	}
	return s.m[id]
}

// agentScreens says whether a PC's own screen may be shown. That is allowed
// per group, and off until the administrator turns it on.
func (s *State) agentScreens(id int) bool {
	return slices.ContainsFunc(s.Groups, func(g *Group) bool { return g.AgentScreens && slices.Contains(g.Clients, id) })
}

// Kinds of pictures that a client can have at the moment.
const (
	screenVM    = "vm"
	screenAgent = "agent"
	screenCT    = "container" // the desktop of one
)

// screenKind is empty for a client without a picture.
func (s *Server) screenKind(st *State, id int) string {
	if a := s.hub.get(id); a != nil {
		if x := a.vmState(); x == proto.VMRunning || x == proto.VMPaused {
			return screenVM
		}
		if a.ctDesktop() != "" {
			return screenCT
		}
		return ""
	}
	if w := s.win.pc(id); w != nil && st.agentScreens(id) {
		if c := st.client(id); c != nil && c.Windows != nil && !c.Windows.Linux {
			return screenAgent
		}
	}
	return ""
}

// ownScreen stands for the client's own screen in place of a VM's ID. A PC that
// runs its own system counts as well, if its group allows pictures.
const ownScreen = "own"

// takeScreen takes the picture of one VM, or with nil what a client shows now.
func (s *Server) takeScreen(ctx context.Context, id int, vm *string, width int) (*proto.ScreenPicture, error) {
	k := vmKey{id, "-"}
	if vm != nil {
		k.vm = *vm
	}
	own := vm != nil && *vm == ownScreen
	x := s.shots.get(k)
	x.mu.Lock()
	defer x.mu.Unlock()
	kind := s.screenKind(s.store.Get(), id)
	if own && s.hub.get(id) != nil {
		kind = screenVM // the client answers, whatever it shows
	}
	if kind == "" || vm != nil && !own && s.hub.get(id).runs(*vm) == nil {
		x.pic, x.width = proto.ScreenPicture{}, 0
		return nil, errors.New("this client has no picture of its screen")
	}
	if time.Since(x.at) < screenFresh && x.width >= width {
		return &x.pic, nil
	}
	conn := s.hub.get(id)
	if w := s.win.pc(id); kind == screenAgent && w != nil {
		conn = w.agentConn
	}
	if conn == nil {
		return nil, errOffline
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	req := proto.ScreenRequest{VM: vm, Width: width}
	if own {
		req.VM, req.Own = nil, true
	}
	b, err := conn.ask(ctx, proto.CmdScreen, req)
	if err != nil {
		return nil, err
	}
	var p proto.ScreenPicture
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, errors.New("the client sent no usable picture")
	}
	if p.Note == "" {
		if err := thumb.Check(p.JPEG); err != nil { // it goes to the administrator's browser
			return nil, err
		}
	}
	x.pic, x.width, x.at = p, width, time.Now()
	return &p, nil
}

func (s *Server) screenRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/screens/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := s.pathClient(w, r)
		if !ok {
			return
		}
		if id == hostID && !r.URL.Query().Has("vm") {
			httpError(w, http.StatusConflict, errors.New("the server itself has no picture of its screen"))
			return
		}
		width, _ := strconv.Atoi(r.URL.Query().Get("width"))
		// A few fixed sizes, so that several viewers can share a picture.
		for _, x := range []int{320, 640, thumb.MaxWidth} {
			if width <= x || x == thumb.MaxWidth {
				width = x
				break
			}
		}
		// The client finishes the picture even if this viewer leaves, because
		// others may wait for it.
		var vm *string
		if q := r.URL.Query(); q.Has("vm") {
			vm = new(s.store.Get().client(id).runsAs(q.Get("vm")))
		} else if q.Has("console") { // the same as the console window
			vm = new(ownScreen)
			if c := s.store.Get().client(id); c.setupRuns() {
				vm = new(proto.InstallVM)
			} else if c != nil {
				if x := s.store.Get().console(c, s.hub.get(id)); !x.NoScreen && s.hub.get(id).runs(x.Monitor) != nil {
					vm = new(x.Monitor)
				}
			}
		}
		p, err := s.takeScreen(s.ctx, id, vm, width)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		if p.Note != "" {
			writeJSON(w, map[string]string{"note": p.Note})
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(p.JPEG)
	})
}
