// Package trace records the commands that a task runs, so that the task list
// of the web interface can show exactly what was done.
//
// The context says which task a command belongs to. Without one, commands just
// run. Command and Plain take the place of exec.CommandContext and exec.Command.
package trace

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// MaxOutput is how much is kept of what a command prints.
const MaxOutput = 16 << 10

type scopeKey struct{}

type scope struct {
	rec         func(proto.TaskCommand)
	step, where string
	script      string
	hide        []string
}

func of(ctx context.Context) *scope {
	s, _ := ctx.Value(scopeKey{}).(*scope)
	return s
}

func change(ctx context.Context, f func(*scope)) context.Context {
	s := of(ctx)
	if s == nil {
		return ctx
	}
	x := *s
	f(&x)
	return context.WithValue(ctx, scopeKey{}, &x)
}

// With makes rec get every command that is run with the returned context.
func With(ctx context.Context, rec func(proto.TaskCommand)) context.Context {
	return context.WithValue(ctx, scopeKey{}, &scope{rec: rec})
}

// Off is for commands that only look at something every now and then.
func Off(ctx context.Context) context.Context {
	return context.WithValue(ctx, scopeKey{}, (*scope)(nil))
}

// On tells whether somebody records.
func On(ctx context.Context) bool { return of(ctx) != nil }

// Step names the part of the task that the next commands belong to.
func Step(ctx context.Context, name string) context.Context {
	return change(ctx, func(s *scope) { s.step = name })
}

// Where names the place in which commands run when it is not the machine itself,
// such as a container.
func Where(ctx context.Context, name string) context.Context {
	return change(ctx, func(s *scope) { s.where = name })
}

// Script shows what is in the file that the next commands run.
func Script(ctx context.Context, text string) context.Context {
	return change(ctx, func(s *scope) { s.script = text })
}

func withInput(line, text string) string {
	if text == "" {
		return line
	}
	return line + " <<'END'\n" + strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n")) + "\nEND"
}

// Hide keeps secrets out of the commands and their output.
func Hide(ctx context.Context, secrets ...string) context.Context {
	return change(ctx, func(s *scope) { s.hide = append(slices.Clone(s.hide), secrets...) })
}

// Run is a command while it runs.
type Run struct {
	s     *scope
	began time.Time

	mu   sync.Mutex
	c    proto.TaskCommand
	out  []byte
	sent time.Time
	done bool
}

// Begin records something that does not run through Command, such as a request
// to QEMU. Without a task it returns nil, which all methods accept.
func Begin(ctx context.Context, line string) *Run {
	s := of(ctx)
	if s == nil {
		return nil
	}
	b := make([]byte, 8)
	rand.Read(b)
	r := &Run{s: s, began: time.Now(), c: proto.TaskCommand{ID: hex.EncodeToString(b), Step: s.step, Where: s.where, Line: Mask(withInput(line, s.script), s.hide)}}
	r.sent = r.began
	s.rec(r.c)
	return r
}

// Note records something that is over already.
func Note(ctx context.Context, line, output string, err error) {
	r := Begin(ctx, line)
	r.Write([]byte(output))
	r.End(err)
}

// Write adds output. It is passed on once a second.
func (r *Run) Write(b []byte) (int, error) {
	if r == nil {
		return len(b), nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.out = append(r.out, b...)
	if len(r.out) > 2*MaxOutput {
		r.out = append([]byte{}, r.out[len(r.out)-MaxOutput:]...)
	}
	if !r.done && time.Since(r.sent) > time.Second {
		r.sent = time.Now()
		r.send()
	}
	return len(b), nil
}

// Exit is End for a program that ran, by its exit code.
func (r *Run) Exit(code int, err error) {
	if err == nil && code != 0 {
		err = fmt.Errorf("exit code %d", code)
	}
	r.End(err)
}

// Line adds a line of output. One that ends in \r is replaced by the next, as
// programs do for their progress.
func (r *Run) Line(l string) {
	if r == nil {
		return
	}
	if !strings.HasSuffix(l, "\r") {
		l += "\n"
	}
	r.Write([]byte(l))
}

// send needs the lock.
func (r *Run) send() {
	c := r.c
	c.Ms, c.Output = time.Since(r.began).Milliseconds(), Mask(clean(r.out), r.s.hide)
	r.s.rec(c)
}

// End says how it went.
func (r *Run) End(err error) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return
	}
	r.done, r.c.Done = true, true
	if err != nil {
		r.c.Error = Mask(err.Error(), r.s.hide)
	}
	r.send()
}

// clean is the end of the output the way a terminal would show it.
func clean(b []byte) string {
	cut := len(b) > MaxOutput
	if cut {
		b = b[len(b)-MaxOutput:]
	}
	s := strings.ReplaceAll(strings.ToValidUTF8(string(bytes.ReplaceAll(b, []byte{0}, nil)), "\ufffd"), "\r\n", "\n")
	l := strings.Split(s, "\n")
	for i, x := range l {
		x = strings.TrimRight(x, "\r")
		l[i] = x[strings.LastIndexByte(x, '\r')+1:]
	}
	if cut && len(l) > 1 {
		l[0] = "..."
	}
	return strings.TrimRight(strings.Join(l, "\n"), "\n ")
}

// ---- programs ----

// Cmd is an exec.Cmd that is recorded.
type Cmd struct {
	*exec.Cmd
	Input string // a script that it gets on its standard input, to show it too

	ctx context.Context
	run *Run
}

// Command is exec.CommandContext.
func Command(ctx context.Context, name string, args ...string) *Cmd {
	return Wrap(ctx, exec.CommandContext(ctx, name, args...))
}

// Plain is exec.Command: the program goes on when ctx ends.
func Plain(ctx context.Context, name string, args ...string) *Cmd {
	return Wrap(ctx, exec.Command(name, args...))
}

func Wrap(ctx context.Context, c *exec.Cmd) *Cmd { return &Cmd{Cmd: c, ctx: ctx} }

// Trace is where output goes that the caller reads itself. It is nil without a
// task or before Start.
func (c *Cmd) Trace() *Run { return c.run }

func (c *Cmd) begin() {
	c.run = Begin(c.ctx, withInput(Quote(c.Args), c.Input))
}

func (c *Cmd) Start() error {
	c.begin()
	err := c.Cmd.Start()
	if err != nil {
		c.run.End(err)
	}
	return err
}

func (c *Cmd) Wait() error {
	err := c.Cmd.Wait()
	c.collect()
	c.run.End(err)
	return err
}

// collect takes what the caller has buffered for itself.
func (c *Cmd) collect() {
	if c.run == nil {
		return
	}
	for _, w := range []io.Writer{c.Stdout, c.Stderr} {
		switch b := w.(type) {
		case *bytes.Buffer:
			c.run.Write(b.Bytes())
		case *strings.Builder:
			c.run.Write([]byte(b.String()))
		}
		if c.Stdout == c.Stderr {
			break
		}
	}
}

func (c *Cmd) Run() error {
	c.begin()
	// Nobody wants the output but us. It goes through a file, because a pipe
	// would make Wait wait for services that the command leaves behind.
	var file *os.File
	if c.run != nil && c.Stdout == nil && c.Stderr == nil {
		if file, _ = os.CreateTemp("", "trace"); file != nil {
			c.Stdout, c.Stderr = file, file
			defer func() { file.Close(); os.Remove(file.Name()) }()
		}
	}
	err := c.Cmd.Run()
	if file != nil {
		n, _ := file.Seek(0, io.SeekEnd)
		file.Seek(max(0, n-MaxOutput), io.SeekStart)
		io.Copy(c.run, io.LimitReader(file, MaxOutput))
	} else {
		c.collect()
	}
	c.run.End(err)
	return err
}

func (c *Cmd) Output() ([]byte, error) {
	c.begin()
	out, err := c.Cmd.Output()
	c.run.Write(out)
	if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
		c.run.Write(ee.Stderr)
	}
	c.run.End(err)
	return out, err
}

func (c *Cmd) CombinedOutput() ([]byte, error) {
	c.begin()
	out, err := c.Cmd.CombinedOutput()
	c.run.Write(out)
	c.run.End(err)
	return out, err
}

var plainRE = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./\\-]+$`)

// Quote writes a command the way somebody would type it in a shell.
func Quote(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		if out[i] = a; !plainRE.MatchString(a) || strings.Contains(a, `\`) {
			out[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(out, " ")
}

// ---- secrets ----

// Hidden stands in the place of a secret.
const Hidden = "•••••"

var secretREs = []struct {
	re *regexp.Regexp
	to string
}{
	{regexp.MustCompile(`(?i)((?:password|passwd|passphrase|passwort|secret|token|credential|psk|api[_-]?key)["']?\s*[=:]\s*)("[^"]*"|'[^']*'|[^\s,;&"']+)`), "${1}" + Hidden},
	{regexp.MustCompile(`(?i)(\b(?:Bearer|Basic)\s+)[A-Za-z0-9+/=._-]{8,}`), "${1}" + Hidden},
	{regexp.MustCompile(`\b\d{6}(?:-\d{6}){7}\b`), Hidden},                       // BitLocker
	{regexp.MustCompile(`\b[A-Z0-9]{5}(?:-[A-Z0-9]{5}){4}\b`), Hidden},           // Windows
	{regexp.MustCompile(`(://[^/\s:@]+:)[^/\s@]+(@)`), "${1}" + Hidden + "${2}"}, // in an address
	{regexp.MustCompile(`(/(?:iso|start|linux|windows|windows/agent|linux/agent|template)/)[0-9a-f]{16,}`), "${1}" + Hidden},
	{regexp.MustCompile(`\$(?:6|y|2[aby]|5|1)\$[./A-Za-z0-9$=,]{10,}`), Hidden}, // password hashes
}

// Mask replaces the given secrets, and everything that looks like one.
func Mask(s string, secrets []string) string {
	if s == "" {
		return s
	}
	// The longest first, because one can be part of another.
	l := slices.DeleteFunc(slices.Clone(secrets), func(x string) bool { return len(x) < 3 })
	slices.SortFunc(l, func(a, b string) int { return len(b) - len(a) })
	for _, x := range l {
		s = strings.ReplaceAll(s, x, Hidden)
		if q := strings.ReplaceAll(x, "'", `'\''`); q != x {
			s = strings.ReplaceAll(s, q, Hidden)
			s = strings.ReplaceAll(s, strings.ReplaceAll(x, "'", "''"), Hidden) // PowerShell
		}
	}
	for _, x := range secretREs {
		s = x.re.ReplaceAllString(s, x.to)
	}
	return s
}
