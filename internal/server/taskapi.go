package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// userOf is the name for the task list of whoever sent a request.
func (s *Server) userOf(r *http.Request) string {
	return cmp.Or(s.auth.account(r).User, userLocal)
}

// asUser lets the tasks of a request name who sent it, and what it changed.
func (s *Server) asUser(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			h.ServeHTTP(w, r.WithContext(by(r.Context(), s.userOf(r))))
			return
		}
		o := origin{user: s.userOf(r), before: &changes{st: s.store.Get()}}
		ctx, done := s.events.drafted(context.WithValue(r.Context(), originKey{}, o))
		defer done()
		h.ServeHTTP(w, r.WithContext(ctx))
		s.noteChanges(ctx, r.URL.Path)
	})
}

// noteChanges makes a task for a request that changed settings and has none yet.
func (s *Server) noteChanges(ctx context.Context, path string) {
	o := originOf(ctx)
	s.events.mu.Lock()
	used := o.draft.used
	s.events.mu.Unlock()
	now := s.store.Get()
	if used || o.before.st == now {
		return
	}
	client := 0
	if p, ok := strings.CutPrefix(path, "/api/clients/"); ok {
		p, _, _ = strings.Cut(p, "/")
		client, _ = strconv.Atoi(p)
	}
	l := (&changes{st: o.before.st}).since(now, client)
	var names []string
	for _, c := range l {
		n := strings.TrimPrefix(c.What, "client › ")
		if a, _, ok := strings.Cut(n, " › "); ok && len(l) > 3 {
			n = a
		}
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	if len(names) > 4 {
		names = append(names[:3], fmt.Sprintf("%d more", len(names)-3))
	}
	if len(names) > 0 {
		s.events.add(ctx, client, "Change "+strings.Join(names, ", "), nil)
	}
}

func (s *Server) initTasks() {
	l, cache := s.events, &secretCache{}
	l.state = s.store.Get
	l.secrets = func() []string { return cache.get(s.store.Get()) }
	l.limits = func() TaskLimits { return s.store.Get().taskLimits() }
	l.name = func(client int) string {
		if c := s.store.Get().client(client); c != nil {
			return c.Name
		}
		return ""
	}
	s.timeline.name = l.name
	l.load()
}

func (s *State) taskLimits() TaskLimits {
	if s.TaskLimits == nil {
		return defaultTaskLimits
	}
	return *s.TaskLimits
}

const taskPage = 100

// taskView is a task with what it can do now.
type taskView struct {
	Task
	CanStop bool `json:"canStop,omitempty"`
}

func (s *Server) taskViews(l []Task) []taskView {
	out := make([]taskView, len(l))
	for i, t := range l {
		out[i] = s.taskView(t)
	}
	return out
}

func (s *Server) taskView(t Task) taskView {
	v := taskView{Task: t}
	if t.running() {
		v.CanStop = s.stopper(&t) != nil
		if p, step, ok := s.taskProgress(&t); ok {
			v.Percent, v.Step = p, cmp.Or(step, v.Step)
		}
	}
	return v
}

// taskProgress asks for the current numbers of something that a client does.
func (s *Server) taskProgress(t *Task) (percent float64, step string, ok bool) {
	kind, id, _ := strings.Cut(t.Ref, ":")
	switch kind {
	case "job":
		if a := s.hub.get(t.Client); a != nil {
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.status != nil && a.status.Job.Running() && a.status.Job.ID == id {
				return a.status.Job.Percent, a.status.Job.Step, true
			}
		}
	case "deploy":
		if r := s.linuxRuns.get(t.Client, id); r != nil {
			return float64(r.Percent), r.Step, true
		}
	case "win":
		if at, _ := s.store.Get().client(t.Client).winJob(id); s.win.get(at) != nil {
			c := s.win.get(at)
			if st := c.last(); st != nil && st.Job.Running() && st.Job.ID == id {
				return winPercent(st.Job), st.Job.Step, true
			}
		}
	}
	return 0, "", false
}

func winPercent(j *proto.WinJobStatus) float64 {
	done := 0
	for _, x := range j.Items {
		if x.State != proto.JobWaiting && x.State != proto.JobRunning {
			done++
		}
	}
	if len(j.Items) == 0 {
		return 0
	}
	return 100 * float64(done) / float64(len(j.Items))
}

// stopper returns what ends a task, or nil if it can't be stopped safely.
// Installations are canceled on their own page, which says what becomes of the drive.
func (s *Server) stopper(t *Task) func(context.Context) error {
	if !t.running() {
		return nil
	}
	kind, id, _ := strings.Cut(t.Ref, ":")
	c := s.store.Get().client(t.Client)
	switch {
	case kind == "job" && c != nil:
		if f := c.FirmwareJob; f != nil && f.ID == id {
			return nil // half of a firmware is worse than any of them
		}
		if s.hub.get(t.Client) == nil {
			return nil
		}
		return func(ctx context.Context) error {
			return s.command(ctx, t.Client, "Cancel: "+t.What, proto.CmdJobCancel, nil, 30*time.Second)
		}
	case kind == "win":
		if _, r := c.winJob(id); r == nil {
			return nil
		}
		return func(ctx context.Context) error { return s.cancelWinJob(ctx, t.Client, id) }
	}
	if kind == "run" {
		return func(context.Context) error { return s.cancelRun(id) }
	}
	s.events.mu.Lock()
	defer s.events.mu.Unlock()
	if e := s.events.byID[t.ID]; e != nil && e.stop != nil {
		stop := e.stop
		return func(context.Context) error { stop(); return nil }
	}
	return nil
}

func (s *Server) taskRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/tasks", func(w http.ResponseWriter, r *http.Request) {
		v := r.URL.Query()
		q := taskQuery{Text: v.Get("q"), Client: -1, State: v.Get("state"), People: v.Get("people") != "", Parent: v.Get("parent"), Guest: v.Get("guest"), Before: v.Get("before"), Limit: taskPage}
		if n, err := strconv.Atoi(v.Get("client")); err == nil {
			q.Client = n
		}
		l, more := s.events.find(q)
		writeJSON(w, map[string]any{"tasks": s.taskViews(l), "more": more})
	})
	find := func(w http.ResponseWriter, r *http.Request) (*Task, []TaskStep, bool) {
		t, steps, ok := s.events.get(r.PathValue("id"))
		if !ok {
			httpError(w, http.StatusNotFound, errors.New("this task is not in the list any more"))
		}
		return t, steps, ok
	}
	mux.HandleFunc("GET /api/tasks/{id}", func(w http.ResponseWriter, r *http.Request) {
		if t, steps, ok := find(w, r); ok {
			l, _ := s.events.find(taskQuery{Client: -1, Parent: t.ID, Limit: 500})
			writeJSON(w, map[string]any{"task": s.taskView(*t), "steps": steps, "children": s.taskViews(l)})
		}
	})
	mux.HandleFunc("GET /api/tasks/{id}/file", func(w http.ResponseWriter, r *http.Request) {
		if t, steps, ok := find(w, r); ok {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Content-Disposition", `attachment; filename="task-`+t.ID+`.txt"`)
			w.Write([]byte(taskText(t, steps, s.store.Get().zone())))
		}
	})
	mux.HandleFunc("POST /api/tasks/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		t, _, ok := find(w, r)
		if !ok {
			return
		}
		stop := s.stopper(t)
		if stop == nil {
			httpError(w, http.StatusConflict, errors.New("this task can't be stopped now"))
			return
		}
		if err := stop(r.Context()); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("PUT /api/task-limits", func(w http.ResponseWriter, r *http.Request) {
		var in TaskLimits
		if !readJSON(w, r, &in) {
			return
		}
		if err := in.validate(); err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		if s.save(w, func(st *State) error { st.TaskLimits = &in; return nil }) {
			s.events.add(r.Context(), 0, "Time limit for the task list saved", nil)
			go s.events.prune()
			writeJSON(w, map[string]bool{"ok": true})
		}
	})
}

var stateWords = map[string]string{proto.JobRunning: "running", proto.JobPassed: "OK", proto.JobFailed: "FAILED", proto.JobCanceled: "canceled", proto.JobSkipped: "skipped", proto.JobWaiting: "waiting"}

// taskText is a task as a file, for somebody who wants to look into a problem.
func taskText(t *Task, steps []TaskStep, zone *time.Location) string {
	var b strings.Builder
	at := func(x time.Time) string {
		if x.IsZero() {
			return "-"
		}
		return x.In(zone).Format("2006-01-02 15:04:05")
	}
	node := "Server"
	if t.Client != 0 {
		node = fmt.Sprintf("%d (%s)", t.Client, t.Node)
	}
	fmt.Fprintf(&b, "%s\n\nResult:   %s\nNode:     %s\nUser:     %s\nStart:    %s\nEnd:      %s\nVersion:  %s\n", t.What, strings.TrimSpace(stateWords[t.State]+" "+t.Error), node, t.User, at(t.Start), at(t.End), Version)
	indent := func(s string) string { return "    " + strings.ReplaceAll(s, "\n", "\n    ") }
	for _, s := range steps {
		if s.Name != "" {
			fmt.Fprintf(&b, "\n== %s: %s  (%s)\n", s.Name, strings.TrimSpace(stateWords[s.State]+" "+s.Error), at(s.Start))
		}
		if s.Note != "" {
			b.WriteString(indent(s.Note) + "\n")
		}
		for _, c := range s.Changes {
			fmt.Fprintf(&b, "\nChanged %s: %q -> %q\n", c.What, c.From, c.To)
		}
		for _, c := range s.Commands {
			fmt.Fprintf(&b, "\n[%s, %s, %.1f s]\n$ %s\n", at(c.At), cmp.Or(c.Where, "server"), float64(c.Ms)/1000, c.Line)
			if c.Output != "" {
				b.WriteString(indent(c.Output) + "\n")
			}
			if c.Error != "" {
				b.WriteString("  FAILED: " + c.Error + "\n")
			}
		}
	}
	return b.String()
}

// watchTasks ends tasks whose work ended without us, such as after a restart
// of this server.
func (s *Server) watchTasks() {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			s.settleTasks()
		}
	}
}

func (s *Server) settleTasks() {
	st := s.store.Get()
	l, _ := s.events.find(taskQuery{Client: -1, State: proto.JobRunning, Limit: 1})
	for _, t := range l {
		if t.Ref == "" || time.Since(t.Start) < time.Minute {
			continue
		}
		if id, ok := strings.CutPrefix(t.Ref, "ct:"); ok && st.client(t.Client) != nil {
			_, ct, _ := strings.Cut(id, ":")
			if a := s.hub.get(t.Client); a == nil && time.Since(t.Start) < 2*time.Hour || a != nil && a.ctRuns(ct) {
				continue
			}
			s.events.done(t.Ref, errors.New("the container ended before this was finished"))
			continue
		}
		if over, err := st.refOver(&t); over {
			s.events.done(t.Ref, err)
		}
	}
}

var errTaskLost = errors.New("nobody works on this any more")

// refOver tells whether what a task follows has ended, and how.
func (s *State) refOver(t *Task) (bool, error) {
	kind, id, _ := strings.Cut(t.Ref, ":")
	c := s.client(t.Client)
	if c == nil && kind != "run" && kind != "bulk" {
		return true, errors.New("the client was deleted")
	}
	result := func(state, text string) (bool, error) {
		switch state {
		case proto.JobRunning, proto.JobWaiting:
			return false, nil
		case proto.JobPassed:
			return true, nil
		case proto.JobCanceled:
			return true, errCanceledTask
		}
		return true, errors.New(cmp.Or(text, "it failed"))
	}
	switch kind {
	case "job":
		for _, k := range []string{proto.JobTest, proto.JobBackup, proto.JobRestore, proto.JobScan, proto.JobCopy, proto.JobFirmware, proto.JobBackupTest} {
			if r := *c.job(k); r != nil && r.ID == id {
				return result(r.State, r.Error)
			}
		}
	case "win":
		if _, r := c.winJob(id); r != nil {
			return result(r.Status.State, r.Status.Error)
		}
	case "deploy":
		if d := c.Deploy; d != nil && d.ID == id {
			switch d.Stage {
			case DeployReady:
				return true, nil
			case DeployCanceled:
				return true, errCanceledTask
			case DeployFailed:
				return true, errors.New(d.Error)
			}
			return false, nil
		}
	case "run":
		if r := s.run(id); r != nil {
			return result(r.State, r.Error)
		}
	}
	return true, errTaskLost
}
