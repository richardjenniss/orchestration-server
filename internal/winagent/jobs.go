package winagent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

const (
	itemOutput = 4 << 10 // kept of what a program prints
	jobOutput  = 32 << 10
)

// savedJob is on disk, so that the outcome survives a restart of the PC and
// the server learns it at the next connection.
type savedJob struct {
	Job    proto.WinJob       `json:"job"`
	Status proto.WinJobStatus `json:"status"`
}

type jobRunner struct {
	dir     string
	m       machine
	trace   trace.Queue // the commands, for the server's task list
	changed chan struct{}
	open    func(ctx context.Context, f proto.WinFile, from int64) (io.ReadCloser, int64, error) // a file on the server
	drivers func(ctx context.Context, dir string) error                                          // the VirtIO drivers from the server
	input   func(ctx context.Context, job, file string) error                                    // saves what the server has for a script
	output  func(ctx context.Context, job, file string) error                                    // sends it what the script wrote

	mu      sync.Mutex
	cur     *savedJob
	began   time.Time
	stop    context.CancelFunc
	retired bool
	secrets string // of the job. They are only kept here
	ctx     context.Context
}

func newJobRunner(dir string, m machine) *jobRunner {
	r := &jobRunner{dir: dir, m: m, changed: make(chan struct{}, 1), ctx: context.Background()}
	// Scripts of a job that a restart ended.
	left, _ := filepath.Glob(filepath.Join(m.tempDir(), "job-*"))
	for _, d := range left {
		os.RemoveAll(d)
	}
	var s savedJob
	if b, err := os.ReadFile(r.file()); err == nil && json.Unmarshal(b, &s) == nil && s.Job.ID != "" {
		r.cur = &s
	}
	return r
}

func (r *jobRunner) file() string { return filepath.Join(r.dir, "job.json") }

func (r *jobRunner) notify() {
	select {
	case r.changed <- struct{}{}:
	default:
	}
}

func (r *jobRunner) status() *proto.WinJobStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur == nil {
		return nil
	}
	s := r.cur.Status
	s.Items = append([]proto.WinItem{}, s.Items...)
	if s.Running() {
		s.Seconds = int64(time.Since(r.began).Seconds())
	}
	return &s
}

// set changes the status. With save it also goes to disk.
func (r *jobRunner) set(save bool, fn func(*proto.WinJobStatus)) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn(&r.cur.Status)
	r.notify()
	if !save {
		return nil
	}
	err := writeJSON(r.file(), r.cur)
	if err != nil {
		log.Print("saving the job: ", err)
	}
	return err
}

func (r *jobRunner) start(j proto.WinJob) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur != nil && r.cur.Job.ID == j.ID {
		return nil // the server asks again when it did not get the answer
	}
	if r.cur != nil && r.cur.Status.Running() {
		return errors.New("the PC is still busy with another job")
	}
	if r.retired {
		return errors.New("the agent is being updated. Try again in a moment")
	}
	r.secrets, j.Secrets = j.Secrets, ""
	s := &savedJob{Job: j, Status: proto.WinJobStatus{ID: j.ID, Kind: j.Kind, State: proto.JobRunning}}
	for _, p := range j.Packages {
		s.Status.Items = append(s.Status.Items, proto.WinItem{ID: p.ID, Name: p.Name, State: proto.JobWaiting})
	}
	if err := writeJSON(r.file(), s); err != nil {
		return err
	}
	r.cur = s
	r.launch()
	return nil
}

// launch needs the lock.
func (r *jobRunner) launch() {
	ctx, cancel := context.WithCancel(r.ctx)
	r.stop, r.began = cancel, time.Now()
	j := r.cur.Job
	ctx = r.trace.With(ctx, "job:"+j.ID, r.item)
	go func() {
		defer cancel()
		err := r.do(ctx, j)
		r.finish(ctx, err)
	}()
	r.notify()
}

// item names what of the job is being done now.
func (r *jobRunner) item() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur != nil {
		for _, x := range r.cur.Status.Items {
			if x.State == proto.JobRunning {
				return cmp.Or(x.Name, x.ID)
			}
		}
	}
	return ""
}

func (r *jobRunner) do(ctx context.Context, j proto.WinJob) error {
	switch j.Kind {
	case proto.WinSoftware:
		return r.software(ctx, j)
	case proto.WinUpdates:
		return r.updates(ctx, j)
	case proto.WinCommand:
		return r.script(ctx, j)
	}
	return fmt.Errorf("this agent does not know the job %q", j.Kind)
}

func (r *jobRunner) finish(ctx context.Context, err error) {
	if r.ctx.Err() != nil {
		return // Windows or the agent is stopping. resume decides what becomes of the job
	}
	seconds := int64(time.Since(r.began).Seconds())
	r.set(true, func(s *proto.WinJobStatus) {
		s.Seconds, s.Step = s.Seconds+seconds, ""
		switch {
		case ctx.Err() != nil:
			s.State = proto.JobCanceled
		case err != nil:
			s.State, s.Error = proto.JobFailed, err.Error()
		default:
			s.State = proto.JobPassed
		}
		for i := range s.Items {
			if x := &s.Items[i]; x.State == proto.JobRunning || x.State == proto.JobWaiting {
				x.State = proto.JobCanceled
			}
		}
	})
}

// resume continues after a restart. Installing a list goes on with the next
// package, because installers may restart the PC.
func (r *jobRunner) resume(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ctx = ctx
	if r.cur == nil || !r.cur.Status.Running() {
		return
	}
	s := &r.cur.Status
	const why = "The PC restarted, or the agent was stopped, before this was finished"
	if r.cur.Job.Kind == proto.WinSoftware {
		for i := range s.Items {
			if x := &s.Items[i]; x.State == proto.JobRunning {
				x.State, x.Detail = proto.JobFailed, why
			}
		}
		r.launch()
		return
	}
	s.State, s.Error = proto.JobFailed, why
	if err := writeJSON(r.file(), r.cur); err != nil {
		log.Print("saving the job: ", err)
	}
}

func (r *jobRunner) cancel(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur == nil || r.cur.Job.ID != id || !r.cur.Status.Running() {
		return errors.New("this job is not running any more")
	}
	r.stop()
	return nil
}

// retire waits until no job runs, and lets no other one start.
func (r *jobRunner) retire(ctx context.Context) bool {
	for {
		r.mu.Lock()
		if r.cur == nil || !r.cur.Status.Running() {
			r.retired = true
			r.mu.Unlock()
			return true
		}
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-time.After(2 * time.Second):
		}
	}
}

func (r *jobRunner) unretire() { r.mu.Lock(); r.retired = false; r.mu.Unlock() }

// tail keeps the end of a text.
type tail struct {
	max int
	b   strings.Builder
	cut bool
}

func (t *tail) add(line string) {
	t.b.WriteString(line + "\n")
	if t.b.Len() > 2*t.max {
		s := t.String()
		t.b.Reset()
		t.b.WriteString(s)
	}
}

func (t *tail) String() string {
	s := t.b.String()
	if len(s) > t.max {
		s = s[len(s)-t.max:]
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[i+1:]
		}
	}
	return strings.ToValidUTF8(s, "\ufffd")
}

// ---- your own commands ----

var powershellArgs = []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command"}

const utf8Prefix = "[Console]::OutputEncoding = New-Object Text.UTF8Encoding $false; $OutputEncoding = [Console]::OutputEncoding; $ProgressPreference = 'SilentlyContinue'; "

// powershell runs a script from a file, because a command line has a limit.
func (r *jobRunner) powershell(ctx context.Context, env []string, script string, line func(string)) (int, error) {
	dir, err := os.MkdirTemp(r.m.tempDir(), "job-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	p := filepath.Join(dir, "job.ps1")
	// Windows PowerShell reads a file as UTF-8 only when it starts with this mark.
	if err := os.WriteFile(p, []byte("\ufeff"+script), 0o600); err != nil {
		return 0, err
	}
	call := utf8Prefix + "$global:LASTEXITCODE = 0; & '" + strings.ReplaceAll(p, "'", "''") + "' *>&1 | Out-String -Stream -Width 200; exit $LASTEXITCODE"
	return r.m.run(trace.Script(ctx, script), env, line, "powershell.exe", append(append([]string{}, powershellArgs...), call)...)
}

const restartCode = 3010 // the usual one of installers that need a restart

// scripter is a machine with its own way to run commands instead of PowerShell.
type scripter interface {
	script(ctx context.Context, text string, line func(string)) (int, error)
}

func (r *jobRunner) script(ctx context.Context, j proto.WinJob) error {
	env := []string{"ORCH_DIR=" + r.m.tempDir()} // a script can keep files there. Only administrators can read it
	r.mu.Lock()
	if r.secrets != "" {
		env = append(env, "ORCH_SECRETS="+r.secrets)
		r.secrets = ""
	}
	r.mu.Unlock()
	if j.VirtIO {
		r.set(false, func(s *proto.WinJobStatus) { s.Step = "Loading the drivers" })
		dir, err := os.MkdirTemp(r.m.tempDir(), "job-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		if err := r.drivers(ctx, dir); err != nil {
			return fmt.Errorf("the drivers could not be loaded from the server: %w", err)
		}
		env = append(env, "ORCH_DRIVERS="+dir)
	}
	result := ""
	if j.Input || j.Output {
		dir, err := os.MkdirTemp(r.m.tempDir(), "job-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		if j.Input {
			in := filepath.Join(dir, "data")
			r.set(false, func(s *proto.WinJobStatus) { s.Step = "Loading the settings" })
			if err := r.input(ctx, j.ID, in); err != nil {
				return fmt.Errorf("the settings could not be loaded from the server: %w", err)
			}
			env = append(env, "ORCH_DATA="+in)
		}
		if j.Output {
			result = filepath.Join(dir, "result")
			env = append(env, "ORCH_RESULT="+result)
		}
	}
	r.set(false, func(s *proto.WinJobStatus) { s.Step = "Running the command" })
	limit := time.Duration(max(1, j.Minutes)) * time.Minute
	tctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	out := &tail{max: jobOutput}
	line := func(l string) {
		if x := settingLine(l); j.Settings && x != nil {
			r.set(false, func(s *proto.WinJobStatus) { s.Items = append(s.Items, *x) })
			return
		}
		out.add(l)
		r.set(false, func(s *proto.WinJobStatus) { s.Output = out.String() })
	}
	var code int
	var err error
	if m, ok := r.m.(scripter); ok {
		code, err = m.script(tctx, j.Script, line)
	} else {
		code, err = r.powershell(tctx, env, j.Script, line)
	}
	if ctx.Err() == nil && tctx.Err() != nil {
		return fmt.Errorf("the command was stopped, because it took longer than %d minutes", j.Minutes)
	}
	if err != nil {
		return err
	}
	r.set(false, func(s *proto.WinJobStatus) { s.ExitCode = &code })
	if code == restartCode && j.Restart != "" {
		code = 0
		how, err := r.restartAfterUpdates(proto.WinUpdateOptions{Restart: j.Restart})
		if err != nil {
			return err
		}
		r.set(false, func(s *proto.WinJobStatus) { s.Restart = how })
	}
	if result != "" && code == 0 {
		r.set(false, func(s *proto.WinJobStatus) { s.Step = "Sending the result to the server" })
		if err := r.output(ctx, j.ID, result); err != nil {
			return fmt.Errorf("the server could not take the result: %w", err)
		}
	}
	if j.Settings && code == 0 {
		return settingsResult(r.status().Items)
	}
	if code != 0 {
		return fmt.Errorf("the command ended with exit code %d", code)
	}
	return nil
}

// ---- commands that report single settings ----

var settingRE = regexp.MustCompile(`^\[(changed|ok|differs|skipped|failed)\] (.+?)(?: \| (.*))?$`)

// settingLine reads a line such as "[changed] Guest account | Was on, is off".
func settingLine(l string) *proto.WinItem {
	m := settingRE.FindStringSubmatch(strings.TrimSpace(l))
	if m == nil {
		return nil
	}
	x := &proto.WinItem{ID: m[2], Name: m[2], Detail: m[3]}
	switch m[1] {
	case "changed", "ok":
		x.State = proto.JobPassed
	case "differs":
		x.State = proto.ItemDiffers
	case "skipped":
		x.State = proto.JobSkipped
	case "failed":
		x.State = proto.JobFailed
	}
	return x
}

func settingsResult(l []proto.WinItem) error {
	failed := 0
	for _, x := range l {
		if x.State == proto.JobFailed {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d settings could not be changed", failed, len(l))
	}
	return nil
}
