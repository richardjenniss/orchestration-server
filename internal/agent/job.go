package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

var errCanceled = errors.New("canceled")

// job is a hardware test, a virus scan, a backup or a restore. It goes on when the connection to the
// server drops, and its last state stays available for when it is back.
type job struct {
	cancel context.CancelFunc
	begin  time.Time

	mu sync.Mutex
	st proto.JobStatus
}

func (j *job) update(f func(*proto.JobStatus)) {
	j.mu.Lock()
	defer j.mu.Unlock()
	f(&j.st)
}

func (j *job) status() *proto.JobStatus {
	j.mu.Lock()
	defer j.mu.Unlock()
	st := j.st
	st.Tests = append([]proto.TestResult{}, st.Tests...)
	if st.State == proto.JobRunning {
		st.Seconds = int64(time.Since(j.begin).Seconds())
	}
	return &st
}

// reports has the commands for the task list of the server.
var reports trace.Queue

// stepName is the part of the job that runs now.
func (j *job) stepName() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, t := range j.st.Tests {
		if t.State == proto.JobRunning {
			return t.Name
		}
	}
	return j.st.Step
}

type jobManager struct {
	mu      sync.Mutex
	cur     *job
	changed func()
}

func (m *jobManager) status() *proto.JobStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cur == nil {
		return nil
	}
	return m.cur.status()
}

func (m *jobManager) busy() error {
	if st := m.status(); st.Running() {
		switch st.Kind {
		case proto.JobBackup:
			return errors.New("a backup is running on this client. Wait for it or cancel it first")
		case proto.JobRestore:
			return errors.New("a drive is being restored on this client. Wait for it or cancel it first")
		case proto.JobCopy:
			return errors.New("a disk is being copied on this client. Wait for it or cancel it first")
		case proto.JobFirmware:
			return errors.New("firmware is being installed on this client. Don't turn it off")
		case proto.JobBackupTest:
			return errors.New("a backup is being tested on this client. Wait for it or cancel it first")
		case proto.JobScan:
			return errors.New("a virus scan is running on this client. Wait for it or cancel it first")
		}
		return errors.New("a hardware test is running on this client. Wait for it or cancel it first")
	}
	return nil
}

// start runs f in the background. f reports success, failure or errCanceled.
func (m *jobManager) start(st proto.JobStatus, f func(context.Context, *job) error) error {
	if err := m.busy(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	st.State = proto.JobRunning
	j := &job{cancel: cancel, begin: time.Now(), st: st}
	ctx = reports.With(ctx, "job:"+st.ID, j.stepName)
	m.mu.Lock()
	m.cur = j
	m.mu.Unlock()
	go func() {
		defer cancel()
		err := f(ctx, j)
		j.update(func(s *proto.JobStatus) {
			s.Seconds, s.Step = int64(time.Since(j.begin).Seconds()), ""
			switch {
			case ctx.Err() != nil:
				s.State = proto.JobCanceled
			case err != nil:
				s.State, s.Error = proto.JobFailed, err.Error()
			default:
				s.State, s.Percent = proto.JobPassed, 100
			}
		})
		m.changed()
	}()
	return nil
}

func (m *jobManager) stop() error {
	m.mu.Lock()
	j := m.cur
	m.mu.Unlock()
	if j == nil || !j.status().Running() {
		return errors.New("nothing is running on this client")
	}
	j.cancel()
	return nil
}

// tool runs a program for a job. Every line of its output goes to onLine as
// it comes; programs that redraw a line end it with \r or backspaces.
// Canceling ends the program and everything it started.
func tool(ctx context.Context, dir string, onLine func(string), name string, args ...string) error {
	cmd := trace.Plain(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LC_ALL=C", "HOME=/root")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer r.Close()
	cmd.Stdout, cmd.Stderr = w, w
	record := func(l string) { cmd.Trace().Line(l); onLine(l) }
	if err := cmd.Start(); err != nil {
		w.Close()
		return err
	}
	w.Close()
	// If memory runs out, this program has to go, not the agent.
	os.WriteFile(fmt.Sprintf("/proc/%d/oom_score_adj", cmd.Process.Pid), []byte("1000"), 0o644)
	done := make(chan struct{})
	go func() {
		defer close(done)
		splitLines(r, record)
	}()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	signal := func(s syscall.Signal) { syscall.Kill(-cmd.Process.Pid, s) }
	select {
	case err = <-exited:
	case <-ctx.Done():
		signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			signal(syscall.SIGKILL)
			<-exited
		}
		err = errCanceled
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second): // something it started still holds the output
		signal(syscall.SIGKILL)
	}
	return err
}

// splitLines passes on one line at a time. A line that the program is about to
// overwrite, such as a progress display, ends in \r.
func splitLines(r io.Reader, onLine func(string)) {
	var line []byte
	flush := func(end string) {
		if s := strings.TrimSpace(string(line)); s != "" {
			onLine(s + end)
		}
		line = line[:0]
	}
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		for _, b := range buf[:n] {
			switch {
			case b == '\n':
				flush("")
			case b == '\r':
				flush("\r")
			case b == '\b':
				if len(line) > 0 {
					line = line[:len(line)-1]
				}
			case len(line) < 4096:
				line = append(line, b)
			}
		}
		if err != nil {
			flush("")
			return
		}
	}
}

// tail keeps the last lines of a program's output.
type tail struct {
	mu    sync.Mutex
	lines []string
	redo  bool // the last line is a progress line, the next one replaces it
}

func (t *tail) add(s string, progress bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	redo := t.redo
	t.redo = progress
	if redo {
		t.lines[len(t.lines)-1] = s
		return
	}
	t.lines = append(t.lines, s)
	if len(t.lines) > 30 {
		t.lines = append([]string{}, t.lines[len(t.lines)-30:]...)
	}
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := strings.Join(t.lines, "\n")
	if len(s) > 6000 {
		s = s[len(s)-6000:]
	}
	return string(bytes.ToValidUTF8([]byte(s), []byte("?")))
}

func (t *tail) last() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.lines) == 0 {
		return ""
	}
	return t.lines[len(t.lines)-1]
}
