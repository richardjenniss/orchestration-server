package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

func only1(t *testing.T, l *eventLog, what string) (Task, []TaskStep) {
	t.Helper()
	found, _ := l.find(taskQuery{Client: -1, Text: what, Limit: 10})
	if len(found) != 1 {
		t.Fatalf("%d tasks for %q", len(found), what)
	}
	x, steps, _ := l.get(found[0].ID)
	return *x, steps
}

func TestTaskSteps(t *testing.T) {
	l := newEventLog("")
	ctx, w := l.begin(by(t.Context(), "Ann"), 0, "Deploy wiki")
	w.hide("s3cret-word")
	w.plan("Download", "Set up", "Test")
	c1, st := l.begin(ctx, 0, "Download")
	trace.Command(c1, "echo", "-n", "got s3cret-word").Run()
	st.end(nil)
	c2, st := l.begin(ctx, 0, "Set up")
	err := trace.Command(c2, "sh", "-c", "echo bad; exit 3").Run()
	st.end(err)
	w.end(err)

	x, steps := only1(t, l, "ann wiki")
	if x.State != proto.JobFailed || x.User != "Ann" || x.Error == "" || len(steps) != 3 {
		t.Fatalf("%+v %+v", x, steps)
	}
	if c := steps[0].Commands[0]; c.Line != "echo -n 'got •••••'" || c.Output != "got •••••" || !c.Done || steps[0].State != proto.JobPassed {
		t.Errorf("%+v %+v", steps[0], c)
	}
	if c := steps[1].Commands[0]; c.Error == "" || c.Output != "bad\n" && c.Output != "bad" || steps[1].State != proto.JobFailed {
		t.Errorf("%+v %+v", steps[1], c)
	}
	if steps[2].State != proto.JobSkipped {
		t.Errorf("%+v", steps[2])
	}
	if s := taskText(&x, steps, time.UTC); !strings.Contains(s, "FAILED") || !strings.Contains(s, "$ sh -c 'echo bad; exit 3'") || strings.Contains(s, "s3cret") {
		t.Error(s)
	}
}

// Steps that come from an agent end by themselves, and the last one is to blame.
func TestTaskStepsOfAgents(t *testing.T) {
	l := newEventLog("")
	_, w := l.begin(t.Context(), 5, "Backup")
	w.follow("job:1")
	hear := func(c proto.TaskCommand) {
		l.heard("Client", &proto.Trace{Key: "job:1", Commands: []proto.TaskCommand{c}})
	}
	hear(proto.TaskCommand{ID: "a", Step: "Mount", Line: "mount x"})
	if _, s := only1(t, l, "backup"); s[0].State != proto.JobRunning || s[0].Commands[0].Where != "Client" {
		t.Errorf("%+v", s[0])
	}
	hear(proto.TaskCommand{ID: "a", Line: "mount x", Done: true})
	hear(proto.TaskCommand{ID: "b", Step: "Copy", Line: "dd", Done: true, Error: "exit status 1"})
	hear(proto.TaskCommand{ID: "a", Line: "late"}) // must not reopen it
	l.done("job:1", errors.New("no space"))
	x, s := only1(t, l, "backup")
	if x.Error != "no space" || len(s) != 2 || s[0].State != proto.JobPassed || s[0].Commands[0].Line != "mount x" || s[1].State != proto.JobFailed {
		t.Errorf("%+v %+v", x, s)
	}
	hear(proto.TaskCommand{ID: "c", Line: "ignored"})
	if _, s := only1(t, l, "backup"); len(s) != 2 {
		t.Error("a task that is over took a command")
	}
}

// What a request runs before it names its task belongs to that task.
func TestTaskOfRequest(t *testing.T) {
	s, _ := testServer(t)
	h := s.asUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trace.Command(r.Context(), "true").Run()
		if r.URL.Path == "/quiet" {
			return
		}
		if r.URL.Path == "/save" {
			s.store.Update(func(st *State) error { st.Settings.Router = "10.77.0.9"; return nil })
			return
		}
		s.store.Update(func(st *State) error { st.Settings.Domain = "new.lan"; return nil })
		s.events.add(r.Context(), 0, "First", nil)
		trace.Command(r.Context(), "false").Run()
		s.events.add(r.Context(), 0, "Second", nil)
	}))
	for _, p := range []string{"/quiet", "/x"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", p, nil))
	}
	if n := len(s.events.list()); n != 2 || len(s.events.byID) != 2 {
		t.Fatalf("%d tasks, %d in memory", n, len(s.events.byID))
	}
	x, steps := only1(t, s.events, "first")
	if x.User != userLocal || len(steps) != 1 || len(steps[0].Commands) != 1 || steps[0].Commands[0].Line != "true" || len(steps[0].Changes) != 1 || steps[0].Changes[0].To != "new.lan" {
		t.Errorf("%+v %+v", x, steps)
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/save", nil))
	if x, steps = only1(t, s.events, "router"); x.What != "Change settings › router" || steps[0].Changes[0].To != "10.77.0.9" {
		t.Errorf("%+v %+v", x, steps)
	}
	if _, steps = only1(t, s.events, "second"); len(steps) != 1 || steps[0].Commands[0].Line != "false" || len(steps[0].Changes) != 0 {
		t.Errorf("%+v", steps)
	}
}

func TestTasksOnDrive(t *testing.T) {
	d := t.TempDir()
	l := newEventLog(d)
	ctx, w := l.begin(t.Context(), 0, "Done one")
	trace.Command(ctx, "echo", "hello").Run()
	w.end(nil)
	_, w = l.begin(t.Context(), 7, "Followed")
	w.follow("deploy:x")
	l.begin(t.Context(), 0, "Cut off")
	l.flush(true)

	l = newEventLog(d)
	l.load()
	if x, s := only1(t, l, "done one"); x.State != proto.JobPassed || len(s) != 1 || s[0].Commands[0].Output != "hello\n" && s[0].Commands[0].Output != "hello" {
		t.Errorf("%+v %+v", x, s)
	}
	if x, _ := only1(t, l, "cut off"); x.State != proto.JobFailed || !strings.Contains(x.Error, "restarted") {
		t.Errorf("%+v", x)
	}
	if !l.done("deploy:x", nil) {
		t.Error("a followed task was forgotten")
	}
	// An old day goes away.
	l.mu.Lock()
	old := &entry{Task: Task{ID: "20200101-000000-aaaaaa", State: proto.JobPassed, What: "Ancient"}, dirty: true}
	l.l, l.byID[old.ID] = append([]*entry{old}, l.l...), old
	l.mu.Unlock()
	l.flush(true)
	l.prune()
	if _, err := os.Stat(d + "/20200101.jsonl"); err == nil || len(l.list()) != 3 {
		t.Error("old tasks stay", len(l.list()))
	}
}

func TestTaskList(t *testing.T) {
	s, _ := testServer(t)
	h := s.localOnly(s.asUser(s.api()))
	for range taskPage + 5 {
		s.events.add(t.Context(), 0, "Small thing", nil)
	}
	s.events.add(t.Context(), 0, "Bad thing", errors.New("broken"))
	ctx, cancel := context.WithCancel(t.Context())
	_, w := s.events.begin(ctx, 0, "Long thing")
	w.stopWith(cancel)
	get := func(q string) (out struct {
		Tasks []taskView
		More  bool
	}) {
		json.Unmarshal(do(t, h, "GET", "/api/tasks?"+q, "").Body.Bytes(), &out)
		return
	}
	a := get("")
	if len(a.Tasks) != taskPage+1 || !a.More || a.Tasks[0].What != "Long thing" || !a.Tasks[0].CanStop {
		t.Fatalf("%d %v", len(a.Tasks), a.More)
	}
	if b := get("before=" + a.Tasks[len(a.Tasks)-1].ID); len(b.Tasks) != 6 || b.More {
		t.Errorf("%d %v", len(b.Tasks), b.More)
	}
	if b := get("state=failed"); len(b.Tasks) != 1 || b.Tasks[0].Error != "broken" {
		t.Errorf("%+v", b)
	}
	if b := get("people=1"); len(b.Tasks) != 0 {
		t.Error("the server is not a person")
	}
	p := "/api/tasks/" + a.Tasks[0].ID
	if w := do(t, h, "POST", p+"/stop", ""); w.Code != 200 || ctx.Err() == nil {
		t.Error(w.Code, w.Body)
	}
	w.end(ctx.Err())
	if w := do(t, h, "POST", p+"/stop", ""); w.Code != 409 {
		t.Error(w.Code)
	}
	if b := get("state=canceled"); len(b.Tasks) != 1 {
		t.Errorf("%+v", b)
	}
	if w := do(t, h, "GET", p+"/file", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "canceled") {
		t.Error(w.Body)
	}
	if do(t, h, "GET", "/api/tasks/../../x", "").Code == 200 || do(t, h, "GET", "/api/tasks/20200101-000000-aaaaaa", "").Code != 404 {
		t.Error("unknown tasks")
	}
	if do(t, h, "PUT", "/api/task-limits", `{"days":0,"mb":50}`).Code != 400 || do(t, h, "PUT", "/api/task-limits", `{"days":10,"mb":50}`).Code != 200 || s.store.Get().taskLimits().Days != 10 {
		t.Error("limits")
	}
}

// The task of a Linux installation has the installer's steps.
func TestLinuxInstallTask(t *testing.T) {
	s := linuxServer(t)
	api, web := s.localOnly(s.asUser(s.api())), s.webHandler()
	if w := do(t, api, "POST", "/api/clients/100/linux", linuxBody(nil)); w.Code != 200 {
		t.Fatal(w.Body)
	}
	token := s.store.Get().client(100).Deploy.Token
	do(t, s.plainHandler(), "GET", "/linux/"+token+"/boot", "")
	report := func(r proto.LinuxReport) {
		b, _ := json.Marshal(r)
		do(t, web, "POST", "/linux/report", string(b), "Authorization", "Bearer "+token)
	}
	c := proto.TaskCommand{ID: "step-1", Step: "Installing packages", Line: "main-menu: pkgsel", Output: "Correct-Horse-77"}
	report(proto.LinuxReport{State: proto.InstallRunning, Step: "Installing packages", Percent: 50, Commands: []proto.TaskCommand{c}})
	c.Done, c.Error = true, "no mirror"
	report(proto.LinuxReport{State: proto.InstallFailed, Error: "no mirror", Commands: []proto.TaskCommand{c}})
	l, _ := s.events.find(taskQuery{Client: 100, State: proto.JobFailed, Limit: 5})
	if len(l) != 1 || l[0].Error != "no mirror" || l[0].User != userLocal {
		t.Fatalf("%+v", l)
	}
	_, steps, _ := s.events.get(l[0].ID)
	b, _ := json.MarshalIndent(steps, "", " ")
	if !strings.Contains(string(b), "main-menu: pkgsel") || strings.Contains(string(b), "Correct-Horse") || strings.Contains(string(b), "Boot-Loader") {
		t.Error(string(b))
	}
	for _, x := range steps {
		if x.Name == c.Step && x.State != proto.JobFailed {
			t.Errorf("%+v", x)
		}
	}
}
