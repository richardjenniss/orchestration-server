package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/files"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// Files between a browser and a client's system, VM or container. The browser
// sends each file on its own, as part of a transfer that is one task.

const (
	transferIdle = 3 * time.Minute // the browser was closed
	askFiles     = 20 * time.Second
)

// fileTarget is where files go or come from.
type fileTarget struct {
	id    int
	conn  *agentConn
	open  proto.FilesOpen
	name  string // for the log, empty when the client's name says it all
	kind  string // agent, container or drive
	linux bool
}

type transfer struct {
	id, dir, place string
	to             *fileTarget
	names          []string
	count          int
	replace        bool
	ctx            context.Context // of its task
	task           *work

	mu     sync.Mutex
	active int
	done   int
	last   time.Time
	failed error
}

type transfers struct {
	mu sync.Mutex
	m  map[string]*transfer
}

// fileTarget finds who has the files: "vm:" or "ct:" with an ID, or "pc" for
// the system that a PC runs on its own.
func (s *Server) fileTarget(id int, at string) (*fileTarget, error) {
	c := s.store.Get().client(id)
	if c == nil {
		return nil, errors.New("no such client")
	}
	kind, x, _ := strings.Cut(at, ":")
	t := &fileTarget{id: id, conn: s.hub.get(id)}
	w := s.win.pc(id)
	agent := func(w *winConn, sys *WinPC) (*fileTarget, error) {
		if w.old {
			return nil, errors.New("the agent in this system is being updated. Try again in a minute")
		}
		t.conn, t.kind, t.linux = w.agentConn, "agent", sys != nil && sys.Linux
		return t, nil
	}
	switch {
	case kind == "pc" && w != nil && t.conn == nil:
		return agent(w, c.Windows)
	case t.conn == nil:
		return nil, errOffline
	case kind == "ct":
		ct := c.container(x)
		if ct == nil || !t.conn.ctRuns(x) {
			return nil, errors.New("the container is not running")
		}
		t.open.CT, t.name, t.kind, t.linux = x, ct.Name, "container", true
		return t, nil
	case kind == "vm":
		v := c.vm(x)
		if v == nil || t.conn.runs(x) == nil {
			return nil, errors.New("the VM is not running")
		}
		t.name = v.Name
		h, hv := s.store.Get().origin(c, x) // the agent of a guest stays with its own client
		if w := s.win.get(sysID{h.ID, hv}); w != nil {
			return agent(w, h.win(hv))
		}
		t.open.VM, t.kind = new(x), "drive"
		return t, nil
	}
	return nil, errors.New("there is no system to copy files to or from")
}

// ask sends one request and gives back the connection for what follows.
func (s *Server) askFiles(ctx context.Context, t *fileTarget, q *files.Request) (*files.Client, *files.Answer, func(), error) {
	octx, cancel := context.WithTimeout(ctx, askFiles)
	defer cancel()
	c, _, err := s.openTunnel(octx, t.conn, proto.CmdTransfer, func(tunnel string) any {
		in := t.open
		in.Tunnel = tunnel
		return in
	})
	if err != nil {
		return nil, nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	end := func() { stop(); c.Close() }
	k, a, err := files.Ask(c, q)
	if err != nil {
		end()
		return nil, nil, nil, err
	}
	return k, a, end, nil
}

// once is for requests without the contents of a file.
func (s *Server) filesOnce(ctx context.Context, t *fileTarget, q *files.Request) (*files.Answer, error) {
	_, a, end, err := s.askFiles(ctx, t, q)
	if err != nil {
		return nil, err
	}
	end()
	return a, nil
}

// filesDrive puts the extra drive into the VM or takes it out.
func (s *Server) filesDrive(ctx context.Context, t *fileTarget, in bool, need int64) error {
	ctx, cancel := context.WithTimeout(values(s.ctx, ctx), 90*time.Second)
	defer cancel()
	return t.conn.call(ctx, proto.CmdFilesDrive, proto.FilesDrive{VM: *t.open.VM, In: in, Need: need})
}

func (x *transfers) get(id string, client int) *transfer {
	x.mu.Lock()
	defer x.mu.Unlock()
	if t := x.m[id]; t != nil && t.to.id == client {
		return t
	}
	return nil
}

func (x *transfers) take(id string) *transfer {
	x.mu.Lock()
	defer x.mu.Unlock()
	t := x.m[id]
	delete(x.m, id)
	return t
}

// what describes files for the log.
func describeFiles(names []string, count int) string {
	const most = 5
	show := names[:min(len(names), most)]
	text := strings.Join(show, ", ")
	if more := len(names) - len(show); more > 0 {
		text += fmt.Sprintf(" and %d more", more)
	}
	if count > len(names) {
		text += fmt.Sprintf(" (%d files)", count)
	}
	return text
}

// below is the whole path of a file as its own system writes it.
func below(dir, name string) string {
	if strings.Contains(dir, `\`) {
		return strings.TrimSuffix(dir, `\`) + `\` + strings.ReplaceAll(name, "/", `\`)
	}
	return path.Join(dir, name)
}

// of names where the files are.
func (t *fileTarget) of() string {
	if t.name == "" {
		return ""
	}
	return " (" + t.name + ")"
}

// endTransfer ends the task, and gives the VM its drive.
func (s *Server) endTransfer(t *transfer, err error) error {
	t.mu.Lock()
	done := t.done
	if err == nil {
		err = t.failed
	}
	t.mu.Unlock()
	if t.to.kind == "drive" {
		if derr := s.filesDrive(t.ctx, t.to, true, 0); err == nil {
			err = derr
		}
	}
	if err != nil {
		t.task.note(fmt.Sprintf("%d of %d files arrived", done, t.count))
	}
	t.task.end(err)
	return err
}

func (s *Server) startTransfer(ctx context.Context, t *transfer) {
	t.id, t.last = randomHex(12), time.Now()
	ctx, cancel := context.WithCancel(values(s.ctx, ctx))
	t.ctx, t.task = s.events.begin(ctx, t.to.id, "Send "+describeFiles(t.names, t.count)+" to "+t.place+t.to.of())
	t.task.stopWith(cancel)
	s.transfers.mu.Lock()
	if s.transfers.m == nil {
		s.transfers.m = map[string]*transfer{}
	}
	s.transfers.m[t.id] = t
	s.transfers.mu.Unlock()
	go func() {
		defer cancel()
		tick := time.NewTicker(10 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-t.ctx.Done():
				if s.ctx.Err() == nil && s.transfers.take(t.id) != nil {
					s.endTransfer(t, errCanceledTask)
				}
				return
			case <-tick.C:
			}
			if s.transfers.get(t.id, t.to.id) == nil {
				return
			}
			t.mu.Lock()
			gone := t.active == 0 && time.Since(t.last) > transferIdle
			t.mu.Unlock()
			if gone && s.transfers.take(t.id) != nil {
				s.endTransfer(t, errors.New("the browser was closed"))
				return
			}
		}
	}()
}

// putFile receives one file from the browser and passes it on right away.
func (s *Server) putFile(r *http.Request, t *transfer) error {
	name := r.URL.Query().Get("name")
	mtime, _ := strconv.ParseInt(r.URL.Query().Get("time"), 10, 64)
	if r.ContentLength < 0 {
		return errors.New("the size of the file is missing")
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(t.ctx, cancel)()
	k, _, end, err := s.askFiles(ctx, t.to, &files.Request{Op: files.OpPut, Dir: t.dir, Name: name, Size: r.ContentLength, Time: mtime, Replace: t.replace})
	if err != nil {
		return err
	}
	defer end()
	return k.Send(r.Body, r.ContentLength)
}

// lastPiece keeps back what came last, until it is known that all of it is right.
type lastPiece struct {
	w    io.Writer
	keep []byte
}

func (l *lastPiece) Write(b []byte) (int, error) {
	if _, err := l.w.Write(l.keep); err != nil {
		return 0, err
	}
	l.keep = append(l.keep[:0], b...)
	return len(b), nil
}

func (s *Server) getFile(w http.ResponseWriter, r *http.Request, t *fileTarget) {
	dir, name := r.URL.Query().Get("dir"), r.URL.Query().Get("name")
	what := "Get " + path.Base(name) + " from " + dir + t.of()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	ctx, task := s.events.begin(ctx, t.id, what)
	task.stopWith(cancel)
	k, a, end, err := s.askFiles(ctx, t, &files.Request{Op: files.OpGet, Dir: dir, Name: name})
	if err != nil {
		task.end(err)
		httpError(w, http.StatusConflict, err)
		return
	}
	defer end()
	h := w.Header()
	d := mime.FormatMediaType("attachment", map[string]string{"filename": a.Name})
	if d == "" {
		d = "attachment"
	}
	h.Set("Content-Disposition", d)
	h.Set("Content-Type", "application/octet-stream")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox")
	h.Set("Cache-Control", "no-store")
	if a.Size >= 0 {
		h.Set("Content-Length", fmt.Sprint(a.Size))
	}
	out := &lastPiece{w: w}
	if _, err = k.Receive(out); err == nil {
		_, err = w.Write(out.keep)
	}
	if ctx.Err() != nil {
		err = errCanceledTask
	}
	task.end(err)
	if err != nil {
		panic(http.ErrAbortHandler) // the browser then knows that the file is incomplete
	}
}

func (s *Server) transferRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	// with finds the target of a request.
	with := func(f func(w http.ResponseWriter, r *http.Request, t *fileTarget)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			id, found := s.pathClient(w, r)
			if !found {
				return
			}
			t, err := s.fileTarget(id, r.URL.Query().Get("at"))
			if err != nil {
				httpError(w, http.StatusConflict, err)
				return
			}
			f(w, r, t)
		}
	}
	answer := func(w http.ResponseWriter, v any, err error) {
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, v)
	}
	type places struct {
		Kind  string `json:"kind"`
		Linux bool   `json:"linux"`
		*files.Answer
	}

	// The usual folders, and with x and y the one at that point of the screen.
	mux.HandleFunc("GET /api/clients/{id}/files", with(func(w http.ResponseWriter, r *http.Request, t *fileTarget) {
		q := &files.Request{Op: files.OpPlaces}
		x, err1 := strconv.ParseFloat(r.URL.Query().Get("x"), 64)
		y, err2 := strconv.ParseFloat(r.URL.Query().Get("y"), 64)
		if err1 == nil && err2 == nil && x >= 0 && x <= 1 && y >= 0 && y <= 1 {
			q.At = &files.Point{X: x, Y: y}
		}
		if t.kind == "drive" { // it can be in the VM now
			writeJSON(w, places{t.kind, false, &files.Answer{Places: []files.Place{{Name: "Extra drive", Path: "/"}}}})
			return
		}
		a, err := s.filesOnce(r.Context(), t, q)
		answer(w, places{t.kind, t.linux, a}, err)
	}))
	mux.HandleFunc("GET /api/clients/{id}/files/list", with(func(w http.ResponseWriter, r *http.Request, t *fileTarget) {
		a, err := s.filesOnce(r.Context(), t, &files.Request{Op: files.OpList, Dir: r.URL.Query().Get("dir")})
		answer(w, a, err)
	}))
	mux.HandleFunc("POST /api/clients/{id}/files/check", with(func(w http.ResponseWriter, r *http.Request, t *fileTarget) {
		var in struct {
			Dir   string   `json:"dir"`
			Names []string `json:"names"`
		}
		if readJSON(w, r, &in) {
			a, err := s.filesOnce(r.Context(), t, &files.Request{Op: files.OpCheck, Dir: in.Dir, Names: in.Names})
			answer(w, a, err)
		}
	}))
	mux.HandleFunc("GET /api/clients/{id}/files/get", with(s.getFile))
	mux.HandleFunc("POST /api/clients/{id}/files/drive", with(func(w http.ResponseWriter, r *http.Request, t *fileTarget) {
		var in struct {
			In   bool  `json:"in"`
			Need int64 `json:"need"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		if t.kind != "drive" {
			httpError(w, http.StatusConflict, errors.New("this VM has our agent and needs no extra drive"))
			return
		}
		answer(w, ok, s.filesDrive(r.Context(), t, in.In, max(0, in.Need)))
	}))

	mux.HandleFunc("POST /api/clients/{id}/transfers", with(func(w http.ResponseWriter, r *http.Request, t *fileTarget) {
		var in struct {
			Dir     string   `json:"dir"`
			Place   string   `json:"place"`
			Names   []string `json:"names"` // what was dropped, without what is in folders
			Count   int      `json:"count"`
			Replace bool     `json:"replace"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		if len(in.Names) == 0 || in.Count < 0 {
			httpError(w, http.StatusBadRequest, errors.New("choose a file first"))
			return
		}
		if in.Place == "" {
			in.Place = in.Dir
		}
		x := &transfer{dir: in.Dir, place: in.Place, to: t, names: in.Names, count: in.Count, replace: in.Replace}
		s.startTransfer(r.Context(), x)
		writeJSON(w, map[string]string{"id": x.id})
	}))
	of := func(f func(w http.ResponseWriter, r *http.Request, t *transfer)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			id, found := s.pathClient(w, r)
			if !found {
				return
			}
			t := s.transfers.get(r.PathValue("transfer"), id)
			if t == nil {
				httpError(w, http.StatusNotFound, errors.New("this transfer has ended"))
				return
			}
			t.mu.Lock()
			t.active++
			t.mu.Unlock()
			defer func() {
				t.mu.Lock()
				t.active--
				t.last = time.Now()
				t.mu.Unlock()
			}()
			f(w, r, t)
		}
	}
	mux.HandleFunc("PUT /api/clients/{id}/transfers/{transfer}", of(func(w http.ResponseWriter, r *http.Request, t *transfer) {
		err := s.putFile(r, t)
		name := r.URL.Query().Get("name")
		trace.Note(t.ctx, "write "+below(t.dir, name), "", err)
		t.mu.Lock()
		if err == nil {
			t.done++
			t.task.progress(float64(t.done)/float64(max(t.count, 1))*100, name)
		} else if t.failed == nil && r.Context().Err() == nil {
			t.failed = fmt.Errorf("%s: %w", name, err)
		}
		t.mu.Unlock()
		answer(w, ok, err)
	}))
	// Folders without anything in them.
	mux.HandleFunc("POST /api/clients/{id}/transfers/{transfer}/folder", of(func(w http.ResponseWriter, r *http.Request, t *transfer) {
		var in struct {
			Name string `json:"name"`
		}
		if readJSON(w, r, &in) {
			_, err := s.filesOnce(r.Context(), t.to, &files.Request{Op: files.OpMkdir, Dir: t.dir, Name: in.Name})
			answer(w, ok, err)
		}
	}))
	mux.HandleFunc("POST /api/clients/{id}/transfers/{transfer}/end", of(func(w http.ResponseWriter, r *http.Request, t *transfer) {
		var in struct {
			Canceled bool `json:"canceled"`
		}
		if !readJSON(w, r, &in) || s.transfers.take(t.id) == nil {
			return
		}
		var err error
		if in.Canceled {
			err = errCanceledTask
		}
		err = s.endTransfer(t, err)
		if in.Canceled {
			err = nil
		}
		answer(w, ok, err)
	}))
}
