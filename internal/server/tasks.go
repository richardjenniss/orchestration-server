package server

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// The task list. Everything that somebody or the server itself does is a task.
// A context says who does it, and which task its commands belong to:
//
//	ctx, t := s.events.begin(ctx, client, "Deploy GLPI")
//	t.plan("Download", "Make the container")       // steps that are known already
//	sctx, st := s.events.begin(ctx, client, "Download")  // in a task, begin makes a step
//	out, err := s.sys.with(sctx).run("lxc-create", ...)  // is recorded
//	err = trace.Command(sctx, "tar", ...).Run()          // this too
//	st.end(err)
//	t.end(err)
//
// What is over at once needs only s.events.add(ctx, client, what, err).

const (
	userSystem = "System"
	userLocal  = "admin (local)"

	taskSteps    = 400
	taskCommands = 3000
	taskSize     = 4 << 20 // of the commands and their output
)

// Task is a line of the list.
type Task struct {
	ID      string    `json:"id"`
	Start   time.Time `json:"start"`
	End     time.Time `json:"end,omitzero"`
	Client  int       `json:"client"` // 0 is this server
	Node    string    `json:"node"`   // the client's name at that time
	User    string    `json:"user"`
	What    string    `json:"what"`
	State   string    `json:"state"` // JobRunning, JobPassed, JobFailed or JobCanceled
	Error   string    `json:"error,omitempty"`
	Percent float64   `json:"percent,omitempty"`
	Step    string    `json:"step,omitempty"`   // what it does now
	Ref     string    `json:"ref,omitempty"`    // what goes on without us, see follow
	Parent  string    `json:"parent,omitempty"` // the task that started this one
	Details bool      `json:"details,omitempty"`
	Guest   string    `json:"guest,omitempty"` // the VM, container or service it is about: vm:, ct: or svc: and its ID
}

func (t *Task) running() bool { return t.State == proto.JobRunning }

// TaskStep is a part of a task. The first one of a task without steps has no name.
type TaskStep struct {
	Name     string         `json:"name"`
	State    string         `json:"state"`
	Start    time.Time      `json:"start,omitzero"`
	End      time.Time      `json:"end,omitzero"`
	Error    string         `json:"error,omitempty"`
	Note     string         `json:"note,omitempty"`
	Commands []*taskCommand `json:"commands,omitempty"`
	Changes  []Change       `json:"changes,omitempty"` // of our own settings

	planned bool // by plan, and not started yet
	auto    bool // it has commands, and nobody says when it is over
}

// settle ends a step by itself when none of its commands runs. A command that
// fails is often only a question, so that alone doesn't make the step fail.
func (s *TaskStep) settle(over bool) {
	if !s.auto || !over && slices.ContainsFunc(s.Commands, func(c *taskCommand) bool { return !c.Done }) {
		return
	}
	s.State = proto.JobPassed
	if n := len(s.Commands); n > 0 {
		c := s.Commands[n-1]
		s.End = c.At.Add(time.Duration(c.Ms) * time.Millisecond)
	}
}

type taskCommand struct {
	proto.TaskCommand
	At time.Time `json:"at"` // by this server's clock
}

type taskDetail struct {
	Steps []*TaskStep `json:"steps"`
}

// entry is a task in memory. The details of finished ones are only on the drive.
type entry struct {
	Task
	detail *taskDetail
	stop   context.CancelFunc
	hide   []string
	draft  bool
	size   int
	n      int // commands
	dirty  bool
	saved  time.Time
}

type eventLog struct {
	mu      sync.Mutex
	l       []*entry // the oldest first
	byID    map[string]*entry
	refs    map[string]*entry // those that run
	dir     string            // empty: nothing is saved
	secrets func() []string
	name    func(client int) string
	state   func() *State
	limits  func() TaskLimits
	size    int64 // on the drive, at the last look
}

func newEventLog(dir string) *eventLog {
	return &eventLog{dir: dir, byID: map[string]*entry{}, refs: map[string]*entry{}, secrets: func() []string { return nil },
		name: func(int) string { return "" }, state: func() *State { return nil }, limits: func() TaskLimits { return defaultTaskLimits }}
}

// ---- who does it ----

type originKey struct{}

// origin is what a context knows about the task list.
type origin struct {
	user   string
	task   string   // that runs
	step   string   // of that task
	parent string   // of new tasks
	before *changes // the settings before this request
	draft  *draft
	guest  string // Task.Guest
}

func originOf(ctx context.Context) origin {
	o, _ := ctx.Value(originKey{}).(origin)
	o.user = cmp.Or(o.user, userSystem)
	return o
}

// draft collects what a request runs before it is known whether it is a task, and
// which one. The next task of the request takes it over.
type draft struct {
	e    *entry // nil: nothing ran yet
	over bool
	used bool // the request has a task
}

// drafted returns a context for a request, and a function for its end.
func (l *eventLog) drafted(ctx context.Context) (context.Context, func()) {
	o, d := originOf(ctx), &draft{}
	o.draft = d
	ctx = trace.With(context.WithValue(ctx, originKey{}, o), func(c proto.TaskCommand) {
		l.mu.Lock()
		e := l.draftEntry(d)
		l.mu.Unlock()
		if e != nil {
			l.record(e.ID, "", c)
		}
	})
	return ctx, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if d.over = true; d.e != nil && d.e.draft {
			delete(l.byID, d.e.ID)
		}
	}
}

// draftEntry needs the lock.
func (l *eventLog) draftEntry(d *draft) *entry {
	if d == nil {
		return nil
	}
	if d.e == nil && !d.over {
		now := time.Now()
		d.e = &entry{Task: Task{ID: newTaskID(now), Start: now, State: proto.JobRunning}, detail: &taskDetail{}, draft: true}
		l.byID[d.e.ID] = d.e
	}
	return d.e
}

func newTaskID(now time.Time) string { return now.UTC().Format("20060102-150405-") + randomHex(3) }

// by makes user the one who starts the next tasks.
func by(ctx context.Context, user string) context.Context {
	o := originOf(ctx)
	o.user = user
	return context.WithValue(ctx, originKey{}, o)
}

// apart is for what a task starts that is a task of its own.
func apart(ctx context.Context) context.Context {
	o := originOf(ctx)
	o.task, o.step, o.parent, o.draft = "", "", cmp.Or(o.task, o.parent), nil
	return trace.Off(context.WithValue(ctx, originKey{}, o))
}

// values are those of from, with the end of ctx. It is for work that outlives a request.
func values(ctx, from context.Context) context.Context { return &valueContext{ctx, from} }

type valueContext struct {
	context.Context
	from context.Context
}

func (v *valueContext) Value(k any) any {
	if x := v.from.Value(k); x != nil {
		return x
	}
	return v.Context.Value(k)
}

// ---- tasks ----

// work is a task or a step of one that runs.
type work struct {
	l    *eventLog
	id   string
	step *TaskStep // nil: the task itself
}

// begin starts a task. When ctx belongs to a running task, it starts a step of that.
func (l *eventLog) begin(ctx context.Context, client int, what string) (context.Context, *work) {
	if client == hostID {
		client = 0 // the list calls the server so
	}
	o := originOf(ctx)
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if e := l.byID[o.task]; e != nil && e.running() && e.detail != nil {
		st := e.stepFor(what, true, now)
		e.Step, e.dirty = what, true
		o.step = what
		return l.context(ctx, e, o), &work{l, e.ID, st}
	}
	var e *entry
	if o.draft != nil {
		o.draft.used = true
	}
	if o.draft != nil && o.draft.e != nil && o.draft.e.draft {
		e, o.draft.e = o.draft.e, nil
		e.draft = false
		for _, s := range e.detail.Steps {
			s.settle(false)
		}
	} else {
		e = &entry{Task: Task{ID: newTaskID(now), Start: now}, detail: &taskDetail{}}
	}
	e.dirty = true
	e.Task = Task{ID: e.ID, Start: e.Start, Client: client, Node: l.name(client), User: o.user, What: what, State: proto.JobRunning, Parent: o.parent, Details: e.Details, Guest: o.guest}
	if c := o.before.since(l.state(), client); len(c) > 0 {
		st := e.stepFor("", false, now)
		st.State, st.End, st.Changes = proto.JobPassed, now, c
	}
	l.l = append(l.l, e)
	l.byID[e.ID] = e
	o.task, o.step, o.draft = e.ID, "", nil
	return l.context(ctx, e, o), &work{l: l, id: e.ID}
}

// context records the commands that run with it.
func (l *eventLog) context(ctx context.Context, e *entry, o origin) context.Context {
	ctx = context.WithValue(ctx, originKey{}, o)
	id, step := e.ID, o.step
	return trace.With(ctx, func(c proto.TaskCommand) { l.record(id, step, c) })
}

// stepFor finds the last step with this name, or adds it. With fresh, one that
// is over does not count.
func (e *entry) stepFor(name string, fresh bool, now time.Time) *TaskStep {
	if e.detail == nil {
		e.detail = &taskDetail{}
	}
	l := e.detail.Steps
	for _, x := range slices.Backward(l) {
		if x.Name == name && (!fresh || x.planned) {
			if x.planned {
				x.planned, x.State, x.Start = false, proto.JobRunning, now
			}
			return x
		}
	}
	if len(l) >= taskSteps {
		return l[len(l)-1]
	}
	x := &TaskStep{Name: name, State: proto.JobRunning, Start: now}
	i := slices.IndexFunc(l, func(s *TaskStep) bool { return s.planned })
	if i < 0 {
		i = len(l)
	}
	e.detail.Steps = slices.Insert(l, i, x)
	return x
}

// with calls f for the task while it is in memory.
func (w *work) with(f func(*entry)) {
	if w == nil {
		return
	}
	w.l.mu.Lock()
	defer w.l.mu.Unlock()
	if e := w.l.byID[w.id]; e != nil {
		f(e)
		e.dirty = true
	}
}

// plan names the steps that are to come, in order.
func (w *work) plan(steps ...string) {
	w.with(func(e *entry) {
		for _, s := range steps {
			e.detail.Steps = append(e.detail.Steps, &TaskStep{Name: s, State: proto.JobWaiting, planned: true})
		}
	})
}

// hide keeps secrets out of the commands that are recorded from now on. What the
// settings hold is always left out.
func (w *work) hide(secrets ...string) {
	w.with(func(e *entry) { e.hide = append(e.hide, secrets...) })
}

// stopWith allows the Stop button, which calls cancel.
func (w *work) stopWith(cancel context.CancelFunc) { w.with(func(e *entry) { e.stop = cancel }) }

func (w *work) progress(percent float64, step string) {
	w.with(func(e *entry) { e.Percent, e.Step = percent, cmp.Or(step, e.Step) })
}

// note adds a remark to a step.
func (w *work) note(text string) {
	w.with(func(e *entry) {
		st := w.step
		if st == nil {
			st = e.stepFor("", false, time.Now())
		}
		st.Note = text
	})
}

// end says how it went. A canceled one ends with errCanceledTask or context.Canceled.
func (w *work) end(err error) {
	w.with(func(e *entry) {
		if w.step == nil {
			w.l.finish(e, err)
			return
		}
		if w.step.End.IsZero() {
			w.step.State, w.step.Error = outcome(err)
			w.step.End = time.Now()
		}
	})
}

// follow lets a task go on that something else works on now. finish ends it.
func (w *work) follow(ref string) {
	w.with(func(e *entry) {
		if e.running() {
			e.Ref = ref
			w.l.refs[ref] = e
		}
	})
}

// alias lets an agent name the task of ctx for the commands it reports.
func (l *eventLog) alias(ctx context.Context, key string) (undo func()) {
	if l == nil {
		return func() {}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	o := originOf(ctx)
	e := l.byID[o.task]
	if e == nil {
		e = l.draftEntry(o.draft)
	}
	if e == nil || !e.running() {
		return func() {}
	}
	l.refs[key] = e
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.refs, key)
	}
}

var errCanceledTask = errors.New("canceled")

func outcome(err error) (state, text string) {
	switch {
	case err == nil:
		return proto.JobPassed, ""
	case errors.Is(err, errCanceledTask) || errors.Is(err, errRunCanceled) || errors.Is(err, context.Canceled):
		return proto.JobCanceled, ""
	}
	return proto.JobFailed, err.Error()
}

// finish needs the lock.
func (l *eventLog) finish(e *entry, err error) {
	if !e.running() {
		return
	}
	now := time.Now()
	e.State, e.Error = outcome(err)
	e.End, e.Percent, e.Step, e.stop, e.dirty = now, 0, "", nil, true
	for k, x := range l.refs {
		if x == e {
			delete(l.refs, k)
		}
	}
	if e.detail != nil {
		if e.State == proto.JobFailed {
			for _, s := range slices.Backward(e.detail.Steps) { // what an agent did, up to the command that failed
				if s.planned {
					continue
				}
				if n := len(s.Commands); s.auto && n > 0 {
					if c := s.Commands[n-1]; c.Error != "" {
						s.State, s.Error = proto.JobFailed, c.Error
					}
					break
				}
			}
		}
		for _, s := range e.detail.Steps {
			switch {
			case s.planned:
				s.planned, s.State = false, proto.JobSkipped
			case s.End.IsZero():
				s.End = now
				if s.State, s.Error = e.State, ""; e.State == proto.JobFailed && s.Name != "" {
					s.Error = e.Error
				}
			}
			for _, c := range s.Commands {
				if !c.Done { // such as one that restarted the machine
					c.Done = true
				}
			}
		}
		e.Details = len(e.detail.Steps) > 0
	}
	what := e.What
	if e.Error != "" {
		what += ": " + e.Error
	} else if e.State == proto.JobCanceled {
		what += " (canceled)"
	}
	log.Printf("client=%d %s", e.Client, what)
}

// add is for something that is over already. In a running task it is a step, and
// ends one with that name.
func (l *eventLog) add(ctx context.Context, client int, what string, err error) {
	if l.endStep(originOf(ctx).task, what, err) {
		return
	}
	_, w := l.begin(ctx, client, what)
	w.end(err)
}

func (l *eventLog) endStep(task, what string, err error) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.byID[task]
	if e == nil || e.detail == nil || !e.running() {
		return false
	}
	for _, s := range slices.Backward(e.detail.Steps) {
		if s.Name == what && s.State == proto.JobRunning {
			for _, x := range e.detail.Steps { // what an agent did meanwhile
				x.settle(true)
			}
			s.State, s.Error = outcome(err)
			s.End, e.dirty = time.Now(), true
			return true
		}
	}
	return false
}

// of returns a context for the task behind ref, so that what follows belongs to
// it. Without one it returns ctx and false.
func (l *eventLog) of(ctx context.Context, ref string) (context.Context, *work, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.refs[ref]
	if e == nil {
		return ctx, nil, false
	}
	o := originOf(ctx)
	o.user, o.task, o.step, o.parent, o.before, o.draft = e.User, e.ID, "", e.Parent, nil, nil
	return l.context(ctx, e, o), &work{l: l, id: e.ID}, true
}

// done ends the task behind ref and reports whether there was one.
func (l *eventLog) done(ref string, err error) bool {
	_, w, ok := l.of(context.Background(), ref)
	if ok {
		w.end(err)
	}
	return ok
}

// ---- commands ----

// heard takes what an agent reports.
func (l *eventLog) heard(where string, in *proto.Trace) {
	l.mu.Lock()
	e := l.refs[in.Key]
	l.mu.Unlock()
	if e == nil {
		return
	}
	for _, c := range in.Commands {
		c.Where = strings.TrimPrefix(where+", "+c.Where, ", ")
		c.Where = strings.TrimSuffix(c.Where, ", ")
		l.record(e.ID, "", c)
	}
}

// record saves a command. Every command comes at least twice: when it starts
// and when it ends.
func (l *eventLog) record(id, step string, c proto.TaskCommand) {
	secrets := l.secrets()
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.byID[id]
	if e == nil || e.detail == nil {
		return
	}
	secrets = append(slices.Clone(secrets), e.hide...)
	c.Line, c.Error, c.Output = trace.Mask(clip(c.Line, 64<<10), secrets), trace.Mask(clip(c.Error, 4<<10), secrets), trace.Mask(c.Output, secrets)
	if n := len(c.Output); n > 2*trace.MaxOutput {
		c.Output = strings.ToValidUTF8(c.Output[n-trace.MaxOutput:], "")
	}
	e.dirty = true
	for _, s := range slices.Backward(e.detail.Steps) {
		for _, x := range slices.Backward(s.Commands) {
			if x.ID != c.ID {
				continue
			}
			if x.Done && !c.Done {
				return
			}
			e.size += len(c.Output) - len(x.Output)
			if e.size > taskSize {
				e.size -= len(c.Output)
				c.Output = "(left out, because the output of this task is too long)"
			}
			c.Step = x.Step
			x.TaskCommand = c
			s.settle(false)
			return
		}
	}
	if e.n >= taskCommands {
		return
	}
	if step = cmp.Or(c.Step, step); step == "" { // it belongs to what the task does now
		for _, s := range slices.Backward(e.detail.Steps) {
			if s.State == proto.JobRunning {
				step = s.Name
				break
			}
		}
	}
	c.Step = ""
	began := now.Add(-time.Duration(max(0, c.Ms)) * time.Millisecond)
	n := len(e.detail.Steps)
	st := e.stepFor(step, false, began)
	if len(e.detail.Steps) > n || st.auto {
		st.auto, st.State, st.End = step != "", proto.JobRunning, time.Time{}
	}
	if !e.running() && st.End.IsZero() {
		st.State, st.End = e.State, now
	}
	e.n++
	e.size += len(c.Line) + len(c.Output)
	st.Commands = append(st.Commands, &taskCommand{TaskCommand: c, At: began})
	st.settle(false)
	e.Details = true
}

// stepTo makes name the step that a followed task is at, and ends the one before.
func (w *work) stepTo(name string, percent float64) {
	w.with(func(e *entry) {
		e.Percent = percent
		if name == "" || e.Step == name || e.detail == nil || !e.running() {
			return
		}
		now := time.Now()
		for _, s := range e.detail.Steps {
			if s.State == proto.JobRunning {
				s.State, s.End = proto.JobPassed, now
			}
		}
		e.stepFor(name, true, now)
		e.Step = name
	})
}

// setSteps replaces the state of steps that an agent keeps account of itself,
// such as the tests of a hardware test.
func (w *work) setSteps(l []TaskStep) {
	w.with(func(e *entry) {
		if e.detail == nil {
			return
		}
		for _, in := range l {
			i := slices.IndexFunc(e.detail.Steps, func(s *TaskStep) bool { return s.Name == in.Name })
			if i < 0 {
				x := in
				if x.State != proto.JobWaiting && x.Start.IsZero() {
					x.Start = time.Now()
				}
				if x.State != proto.JobWaiting && x.State != proto.JobRunning {
					x.End = time.Now()
				}
				e.detail.Steps = append(e.detail.Steps, &x)
				continue
			}
			s := e.detail.Steps[i]
			if s.Start.IsZero() && in.State != proto.JobWaiting {
				s.Start = time.Now()
			}
			if s.End.IsZero() && in.State != proto.JobWaiting && in.State != proto.JobRunning {
				s.End = time.Now()
			}
			s.State, s.Error, s.Note, s.planned = in.State, in.Error, in.Note, false
		}
	})
}

// ---- the list ----

// Event is the short form of a task.
type Event struct {
	Time   time.Time `json:"time"`
	Client int       `json:"client"`
	What   string    `json:"what"`
	Error  string    `json:"error,omitempty"`
}

func (l *eventLog) list() []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Event, len(l.l))
	for i, e := range l.l {
		out[i] = Event{e.Start, e.Client, e.What, e.Error}
	}
	return out
}

// taskQuery says which tasks to show.
type taskQuery struct {
	Text   string
	Client int // -1 for all
	State  string
	People bool // only what somebody started
	Parent string
	Guest  string
	Before string // ID
	Limit  int
}

// find lists tasks, those that run and the newest first.
func (l *eventLog) find(q taskQuery) (out []Task, more bool) {
	words := strings.Fields(strings.ToLower(q.Text))
	l.mu.Lock()
	defer l.mu.Unlock()
	out = []Task{}
	var open []Task
	past := q.Before == ""
	for _, e := range slices.Backward(l.l) {
		if !past {
			past = e.ID == q.Before
			continue
		}
		if q.Client >= 0 && e.Client != q.Client || q.State != "" && e.State != q.State || q.People && e.User == userSystem || q.Parent != "" && e.Parent != q.Parent || q.Guest != "" && e.Guest != q.Guest {
			continue
		}
		if len(words) > 0 {
			t := strings.ToLower(strings.Join([]string{e.What, e.User, e.Node, e.Error, e.Step}, " "))
			if slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(t, w) }) {
				continue
			}
		}
		if e.running() && q.Before == "" {
			open = append(open, e.Task)
			continue
		}
		if e.running() {
			continue // it was on the first page
		}
		if len(out) >= q.Limit {
			more = true
			break
		}
		out = append(out, e.Task)
	}
	return append(open, out...), more
}

// get returns a task with its details.
func (l *eventLog) get(id string) (*Task, []TaskStep, bool) {
	l.mu.Lock()
	e := l.byID[id]
	if e == nil {
		l.mu.Unlock()
		return nil, nil, false
	}
	t := e.Task
	steps := []TaskStep{}
	if e.detail != nil {
		for _, s := range e.detail.Steps {
			x := *s
			x.Commands = make([]*taskCommand, len(s.Commands))
			for i, c := range s.Commands {
				y := *c
				x.Commands[i] = &y
			}
			steps = append(steps, x)
		}
		l.mu.Unlock()
		return &t, steps, true
	}
	l.mu.Unlock()
	if t.Details {
		var d taskDetail
		if err := readGzip(l.detailFile(&t), &d); err != nil {
			log.Print("tasks: ", err)
		}
		for _, s := range d.Steps {
			steps = append(steps, *s)
		}
	}
	return &t, steps, true
}

// ---- on the drive ----

// Each day has a file with one line for each change of a task, of which the last
// one counts, and a folder with the details.

// TaskLimits say how long tasks are kept.
type TaskLimits struct {
	Days int `json:"days"`
	MB   int `json:"mb"`
}

var defaultTaskLimits = TaskLimits{Days: 90, MB: 200}

func (t TaskLimits) validate() error {
	if t.Days < 1 || t.Days > 3650 {
		return errors.New("tasks can be kept for 1 to 3650 days")
	}
	if t.MB < 10 || t.MB > 100000 {
		return errors.New("the space for tasks must be between 10 and 100000 MB")
	}
	return nil
}

var (
	taskIDRE  = regexp.MustCompile(`^\d{8}-\d{6}-[0-9a-f]{6}$`)
	taskDayRE = regexp.MustCompile(`^\d{8}$`)
)

func (l *eventLog) detailFile(t *Task) string {
	return filepath.Join(l.dir, t.ID[:8], t.ID+".json.gz")
}

func readGzip(p string, v any) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	return json.NewDecoder(io.LimitReader(z, 64<<20)).Decode(v)
}

// load reads the list after a start. A task that nobody works on any more ended
// with the last run of this program.
func (l *eventLog) load() {
	if l.dir == "" {
		return
	}
	files, _ := filepath.Glob(filepath.Join(l.dir, "*.jsonl"))
	slices.Sort(files)
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, p := range files {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		r := bufio.NewScanner(f)
		r.Buffer(nil, 1<<20)
		for r.Scan() {
			var t Task
			if json.Unmarshal(r.Bytes(), &t) != nil || !taskIDRE.MatchString(t.ID) {
				continue // half a line after a power cut
			}
			if e := l.byID[t.ID]; e != nil {
				e.Task = t
				continue
			}
			e := &entry{Task: t}
			l.l, l.byID[t.ID] = append(l.l, e), e
		}
		f.Close()
	}
	slices.SortStableFunc(l.l, func(a, b *entry) int { return a.Start.Compare(b.Start) })
	for _, e := range l.l {
		if !e.running() {
			continue
		}
		e.detail = &taskDetail{}
		if e.Details {
			readGzip(l.detailFile(&e.Task), e.detail)
		}
		for _, s := range e.detail.Steps {
			s.planned = s.State == proto.JobWaiting
			for _, c := range s.Commands {
				e.n, e.size = e.n+1, e.size+len(c.Line)+len(c.Output)
			}
		}
		if e.Ref != "" {
			l.refs[e.Ref] = e
			continue
		}
		l.finish(e, errors.New("the server restarted before this was finished"))
	}
}

// run saves what changed until ctx ends.
func (l *eventLog) run(ctx context.Context) {
	if l.dir == "" {
		return
	}
	l.prune()
	hour := time.NewTicker(time.Hour)
	defer hour.Stop()
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			l.flush(true)
			return
		case <-hour.C:
			l.prune()
		case <-t.C:
			l.flush(false)
		}
	}
}

// flush saves changed tasks. One that runs is saved only now and then, to
// spare the USB drive.
func (l *eventLog) flush(all bool) {
	if l.dir == "" {
		return
	}
	type out struct {
		t Task
		b []byte
	}
	var todo []out
	l.mu.Lock()
	for _, e := range l.l {
		if !e.dirty || e.running() && !all && time.Since(e.saved) < 20*time.Second {
			continue
		}
		e.dirty, e.saved = false, time.Now()
		o := out{t: e.Task}
		if e.detail != nil && len(e.detail.Steps) > 0 {
			o.t.Details, e.Details = true, true
			o.b, _ = json.Marshal(e.detail)
		}
		todo = append(todo, o)
	}
	l.mu.Unlock()
	lines := map[string]*bytes.Buffer{}
	for _, o := range todo {
		if o.b != nil {
			p := l.detailFile(&o.t)
			os.MkdirAll(filepath.Dir(p), 0o700)
			var z bytes.Buffer
			w := gzip.NewWriter(&z)
			w.Write(o.b)
			w.Close()
			if err := writeAtomic(p, z.Bytes(), 0o600); err != nil {
				log.Print("tasks: ", err)
				continue
			}
		}
		day := o.t.ID[:8]
		if lines[day] == nil {
			lines[day] = &bytes.Buffer{}
		}
		json.NewEncoder(lines[day]).Encode(o.t)
	}
	for day, b := range lines {
		if err := appendLines(filepath.Join(l.dir, day+".jsonl"), b.Bytes()); err != nil {
			log.Print("tasks: ", err)
		}
	}
	// What is saved and over needs no memory for its details.
	l.mu.Lock()
	for _, e := range l.l {
		if !e.running() && !e.dirty && e.detail != nil && time.Since(e.End) > time.Minute {
			if _, err := os.Stat(l.detailFile(&e.Task)); err == nil || len(e.detail.Steps) == 0 {
				e.detail = nil
			}
		}
	}
	l.mu.Unlock()
}

func appendLines(p string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if fi, err := f.Stat(); err == nil && fi.Size() > 0 {
		last := []byte{0}
		if f.ReadAt(last, fi.Size()-1); last[0] != '\n' { // after a power cut
			f.Write([]byte("\n"))
		}
	}
	_, err = f.Write(b)
	return errors.Join(err, f.Close())
}

// prune deletes the oldest days: those that are too old, and as many as it
// takes to stay below the size.
func (l *eventLog) prune() {
	lim := l.limits()
	ents, err := os.ReadDir(l.dir)
	if err != nil {
		return
	}
	size := map[string]int64{}
	for _, x := range ents {
		day := strings.TrimSuffix(x.Name(), ".jsonl")
		if !taskDayRE.MatchString(day) {
			continue
		}
		filepath.WalkDir(filepath.Join(l.dir, x.Name()), func(_ string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if fi, err := d.Info(); err == nil {
					size[day] += (fi.Size() + 4095) &^ 4095
				}
			}
			return nil
		})
	}
	most := int64(lim.MB) << 20
	if total, free := diskSpace(l.dir); total > 0 { // the settings need room too
		most = min(most, int64(total/5), int64(free/2)+sum(size))
	}
	today := time.Now().UTC()
	oldest := today.AddDate(0, 0, -lim.Days).Format("20060102")
	days := slices.Sorted(maps.Keys(size))
	left := sum(size)
	gone := map[string]bool{}
	for _, d := range days {
		if d >= oldest && (left <= most || d == today.Format("20060102")) {
			break
		}
		os.RemoveAll(filepath.Join(l.dir, d))
		os.Remove(filepath.Join(l.dir, d+".jsonl"))
		gone[d], left = true, left-size[d]
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.size = left
	l.l = slices.DeleteFunc(l.l, func(e *entry) bool {
		old := !e.running() && (gone[e.ID[:8]] || e.ID[:8] < oldest)
		if old {
			delete(l.byID, e.ID)
		}
		return old
	})
}

func sum(m map[string]int64) (n int64) {
	for _, x := range m {
		n += x
	}
	return n
}
