package agent

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// program is what shows one terminal.
type program struct {
	args  []string // the first is its path. Without any, the X server does it alone
	env   []string
	input string   // it gets this on a pipe, so that no password is in the list of processes
	fd3   bool     // as file 3, and not as its usual input
	x     []string // arguments of the X server, in place of xLocal
	wm    bool     // it has windows that somebody has to arrange

	connected func(line string) bool // one of its lines tells that it is
	stuck     func(line string) bool // one of its lines tells that it only shows an error now
	mark      string                 // or this file appears
	look      func(display string) bool
	patience  time.Duration // how long that may take, 0 for as long as it runs
	sized     func(*place)  // changes args once the size of the monitor is known
	up        func()        // it is connected
	end       func(ended) endResult
	stop      []func() // what has to be cleaned up, the last one first
}

func (p *program) cleanUp() {
	for _, f := range slices.Backward(p.stop) {
		f()
	}
}

// ended is how a program ended.
type ended struct {
	code      int
	lines     []string // the last ones of what it printed
	connected bool
	late      bool // it took longer than patience
}

func (e ended) says(words ...string) bool {
	all := strings.Join(e.lines, "\n")
	return slices.ContainsFunc(words, func(w string) bool { return strings.Contains(all, w) })
}

// place is the folder of one session and the user that its programs run as.
type place struct {
	home string
	cred *syscall.Credential
	w, h int // of the first monitor, known once X runs
}

// file writes something that only this user can read.
func (p *place) file(name, text string) (string, error) {
	f := filepath.Join(p.home, name)
	if err := os.WriteFile(f, []byte(text), 0o600); err != nil {
		return "", err
	}
	return f, os.Chown(f, int(p.cred.Uid), int(p.cred.Gid))
}

func (p *place) env(more ...string) []string {
	return append([]string{"HOME=" + p.home, "PATH=/usr/bin:/bin", "LANG=C.UTF-8", "SHELL=/bin/sh", "XDG_RUNTIME_DIR=" + p.home, "FONTCONFIG_PATH=/usr/share/orchestration/fonts"}, more...)
}

// start runs a program as the user of the terminals, in a group of its own. kill
// ends the whole group and waits for the program.
func (p *place) start(cmd *trace.Cmd) (kill func(), done chan struct{}, err error) {
	cmd.Dir = p.home
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Credential: p.cred}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	done = make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	pid := cmd.Process.Pid
	return func() {
		syscall.Kill(-pid, syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(4 * time.Second):
		}
		syscall.Kill(-pid, syscall.SIGKILL) // also what it has left behind
		<-done
	}, done, nil
}

func (r *terminalManager) session(ctx context.Context, c *proto.Terminal, step func(string)) endResult {
	fail := func(err error) endResult { return endResult{err: err, again: true} }
	if err := r.prepare(ctx, c.Type() == proto.TerminalWeb, step); err != nil {
		return fail(err)
	}
	step("Connecting, please wait...")
	u, err := user.Lookup(terminalUser)
	if err != nil {
		return fail(err)
	}
	p := &place{home: filepath.Join(r.dir, "home"), cred: credential(u)}
	os.RemoveAll(p.home)
	if err := os.MkdirAll(p.home, 0o700); err != nil {
		return fail(err)
	}
	defer os.RemoveAll(p.home)
	if err := os.Chown(p.home, int(p.cred.Uid), int(p.cred.Gid)); err != nil {
		return fail(err)
	}
	if c.Sound || c.Microphone {
		if _, err := p.file(".asoundrc", soundConf(ctx)); err != nil {
			return fail(err)
		}
	}
	prog := &program{env: p.env(), x: xLocal}
	defer prog.cleanUp()
	if res := r.plan(ctx, c, p, prog); res != nil {
		return *res
	}

	select { // a container or a VM may just be leaving the monitor
	case monitorFree <- struct{}{}:
		defer func() { <-monitorFree }()
	case <-ctx.Done():
		return fail(context.Cause(ctx))
	case <-time.After(20 * time.Second):
		return fail(errors.New("something else is on the monitor"))
	}
	x, err := r.startX(ctx, graphics(ctx, c.Display.Simple), prog.x)
	if err != nil {
		return endResult{err: err}
	}
	defer x.stop()
	prog.env = append(prog.env, "DISPLAY="+x.display)
	r.arrangeX(ctx, c, p, x.display)
	if prog.sized != nil {
		prog.sized(p)
	}
	watch, unwatch := context.WithCancel(ctx)
	defer unwatch()
	go r.hotkey(watch)
	if prog.wm {
		stopWM, err := p.windows(ctx, prog.env)
		if err != nil {
			return fail(err)
		}
		defer stopWM()
	}
	kill, done, lines := x.stop, x.ended, make(chan string)
	code := func() int { return 0 }
	if len(prog.args) > 0 {
		var cmd *trace.Cmd
		if kill, done, cmd, err = prog.run(ctx, p, lines); err != nil {
			return fail(err)
		}
		defer kill()
		code = func() int { return cmd.ProcessState.ExitCode() }
	}
	e := r.await(ctx, c, prog, x.display, kill, done, lines)
	e.code = code()
	res := prog.end(e)
	if res.err != nil && ctx.Err() == nil {
		log.Printf("%s: exit code %d", filepath.Base(strings.Join(prog.args[:min(1, len(prog.args))], "")), e.code)
		for _, l := range e.lines[max(0, len(e.lines)-12):] {
			log.Print("terminal: ", l)
		}
	}
	return res
}

// run starts the program. lines gets what it prints, until that is closed.
func (prog *program) run(ctx context.Context, p *place, lines chan string) (kill func(), done chan struct{}, cmd *trace.Cmd, err error) {
	out, outW, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, err
	}
	defer outW.Close()
	cmd = trace.Plain(ctx, prog.args[0], prog.args[1:]...)
	cmd.Env, cmd.Stdout, cmd.Stderr = prog.env, outW, outW
	var in, inW *os.File
	if prog.input != "" {
		if in, inW, err = os.Pipe(); err != nil {
			out.Close()
			return nil, nil, nil, err
		}
		defer in.Close()
		if prog.fd3 {
			cmd.ExtraFiles = []*os.File{in}
		} else {
			cmd.Stdin = in
		}
	}
	kill, done, err = p.start(cmd)
	if err != nil {
		out.Close()
		if inW != nil {
			inW.Close()
		}
		return nil, nil, nil, err
	}
	if inW != nil {
		go func() {
			io.WriteString(inW, prog.input)
			inW.Close()
		}()
	}
	go func() { // what the program leaves behind must not keep this open
		<-done
		time.Sleep(300 * time.Millisecond)
		out.Close()
	}()
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(out)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			lines <- strings.TrimSpace(sc.Text())
		}
		io.Copy(io.Discard, out)
	}()
	return kill, done, cmd, nil
}

// await follows the program until it has ended.
func (r *terminalManager) await(ctx context.Context, c *proto.Terminal, prog *program, display string, kill func(), done chan struct{}, lines chan string) (e ended) {
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	began, stopped := time.Now(), ctx.Done()
	up := func() {
		e.connected = true
		r.mu.Lock()
		r.st.State, r.since = proto.TerminalConnected, time.Now()
		r.mu.Unlock()
		r.changed()
		if prog.up != nil {
			prog.up()
		}
	}
	add := func(l string) {
		if e.lines = append(e.lines, l); len(e.lines) > 60 {
			e.lines = e.lines[1:]
		}
		if !e.connected && prog.connected != nil && prog.connected(l) {
			up()
		}
		if prog.stuck != nil && prog.stuck(l) {
			go kill()
		}
	}
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				lines = nil
				continue
			}
			add(l)
		case <-done:
			if len(prog.args) > 0 && lines != nil {
				for l := range lines {
					add(l)
				}
			}
			return e
		case <-stopped:
			stopped = nil
			go kill()
		case <-tick.C:
			if e.connected {
				continue
			}
			if _, err := os.Stat(prog.mark); prog.mark != "" && err == nil || prog.look != nil && prog.look(display) {
				up()
			} else if prog.patience > 0 && !e.late && time.Since(began) > prog.patience {
				e.late = true
				go kill()
			}
		}
	}
}

// ---- the X server ----

// arrangeX sets the monitors, the keyboard and the saver of the X server.
func (r *terminalManager) arrangeX(ctx context.Context, c *proto.Terminal, p *place, display string) {
	env := p.env("DISPLAY=" + display)
	do := func(args ...string) string {
		cmd := trace.Command(ctx, args[0], args[1:]...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			log.Printf("%s: %v: %s", args[0], err, out)
		}
		return string(out)
	}
	if l := layoutArgs(do("xrandr"), c.Monitors, c.Display.Reversed); len(l) > 0 {
		do(append([]string{"xrandr"}, l...)...)
	}
	p.w, p.h = firstSize(do("xrandr"))
	if c.Type() != proto.TerminalRDP { // FreeRDP does that itself
		layout, variant := xkbLayout(c.Layout)
		do("setxkbmap", "-model", "pc105", "-layout", layout, "-variant", variant)
	}
	if c.Type() == proto.TerminalWeb { // a dashboard has to stay there without anybody using it
		do("xset", "s", "off", "-dpms")
	}
}

var sizeRE = regexp.MustCompile(`(?m)^\S+ connected (primary )?(\d+)x(\d+)\+`)

// firstSize is the size of the first monitor in xrandr's list.
func firstSize(list string) (w, h int) {
	w, h = 1024, 768
	for i, m := range sizeRE.FindAllStringSubmatch(list, -1) {
		if i == 0 || m[1] != "" {
			w, _ = strconv.Atoi(m[2])
			h, _ = strconv.Atoi(m[3])
		}
	}
	return w, h
}

// xkbLayout is what X calls one of our keyboard layouts.
func xkbLayout(id string) (layout, variant string) {
	switch id {
	case "":
		return "us", ""
	case "chfr":
		return "ch", "fr"
	}
	return id, ""
}

// windowRules makes windows as large as the monitor and leaves dialogs as they
// are. Alt+Tab changes between them, and there is no menu.
const windowRules = `<?xml version="1.0" encoding="UTF-8"?>
<openbox_config xmlns="http://openbox.org/3.4/rc">
  <focus><focusNew>yes</focusNew></focus>
  <desktops><number>1</number><popupTime>0</popupTime></desktops>
  <keyboard>
    <keybind key="A-Tab"><action name="NextWindow"/></keybind>
    <keybind key="A-F4"><action name="Close"/></keybind>
  </keyboard>
  <mouse>
    <context name="Client"><mousebind button="Left" action="Press"><action name="Focus"/><action name="Raise"/></mousebind></context>
    <context name="Titlebar">
      <mousebind button="Left" action="Drag"><action name="Move"/></mousebind>
      <mousebind button="Left" action="Press"><action name="Focus"/><action name="Raise"/></mousebind>
    </context>
    <context name="Close"><mousebind button="Left" action="Click"><action name="Close"/></mousebind></context>
  </mouse>
  <applications><application type="normal"><decor>no</decor><maximized>yes</maximized></application></applications>
</openbox_config>
`

// windows starts the program that arranges windows.
func (p *place) windows(ctx context.Context, env []string) (stop func(), err error) {
	rules, err := p.file("openbox.xml", windowRules)
	if err != nil {
		return nil, err
	}
	ready := filepath.Join(p.home, "windows")
	cmd := trace.Plain(ctx, "/usr/bin/openbox", "--sm-disable", "--config-file", rules, "--startup", "touch "+ready)
	cmd.Env = env
	kill, done, err := p.start(cmd)
	if err != nil {
		return nil, err
	}
	for range 50 {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		select {
		case <-done:
			return nil, errors.New("the window manager did not start")
		case <-time.After(100 * time.Millisecond):
		}
	}
	return kill, nil
}

// ---- Ctrl+Alt+F12 ----

// xVT is the screen of Linux on which the X server runs.
const xVT = 7

// hotkey switches between the terminal and our own screen with Ctrl+Alt+F12,
// like for a VM. It only listens, so the terminal gets all keys too.
func (r *terminalManager) hotkey(ctx context.Context) {
	defer guard("hotkey")
	home, err := strconv.Atoi(strings.TrimPrefix(r.tty, "/dev/tty"))
	if err != nil {
		return
	}
	hit := make(chan struct{}, 1)
	devs := map[string]bool{}
	gone := make(chan string)
	look := time.NewTicker(2 * time.Second)
	defer look.Stop()
	aside := false
	for {
		paths, _ := filepath.Glob("/dev/input/event*")
		for _, p := range paths {
			if devs[p] || sensorAt("/sys/class/input/"+filepath.Base(p)) {
				continue
			}
			f, err := os.Open(p)
			if err != nil {
				continue
			}
			devs[p] = true
			stop := context.AfterFunc(ctx, func() { f.Close() })
			go func() {
				defer guard("hotkey")
				listen(f, hit)
				stop()
				f.Close()
				select {
				case gone <- p:
				case <-ctx.Done():
				}
			}()
		}
		select {
		case <-ctx.Done():
			return
		case p := <-gone:
			delete(devs, p)
		case <-look.C:
		case <-hit:
			aside = !aside
			r.mon.editSign(func(s *signIn) {
				if s.aside = nil; aside {
					s.aside = func() { r.end() }
				}
			})
			if aside {
				showVT(home)
			} else {
				showVT(xVT)
			}
		}
	}
}

// listen reads a keyboard until it goes away.
func listen(f *os.File, hit chan struct{}) {
	down := map[uint16]bool{}
	buf := make([]byte, 64*inputEventSize)
	for {
		n, err := f.Read(buf)
		if err != nil {
			return
		}
		for b := buf[:n]; len(b) >= inputEventSize; b = b[inputEventSize:] {
			if binary.NativeEndian.Uint16(b[16:]) != evKey {
				continue
			}
			code, val := binary.NativeEndian.Uint16(b[18:]), binary.NativeEndian.Uint32(b[20:])
			down[code] = val != 0
			if code == keyF12 && val == 1 && (down[keyLeftCtrl] || down[keyRightCtrl]) && (down[keyLeftA] || down[keyRghtA]) {
				select {
				case hit <- struct{}{}:
				default:
				}
			}
		}
	}
}

// ---- what is known of other computers ----

var certFileRE = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,255}_[0-9]{1,5}\.(pem|ssh)$`)

// report sends the certificates and keys that were not known before.
func (r *terminalManager) report(c *proto.Terminal, found map[string]string) {
	l := map[string]string{}
	for n, text := range found {
		if c.Certs[n] == "" && certFileRE.MatchString(n) {
			l[n] = text
		}
	}
	if len(l) > 0 {
		go func() {
			select {
			case r.certs <- terminalCerts{c.ID, l}:
			case <-time.After(time.Minute):
			}
		}()
	}
}

// errOther is for a computer that is not the one it was before.
func errOther(host string) error {
	return fmt.Errorf("%s shows another certificate or key than before. It may be a different computer that pretends to be this one. If it was set up again, the administrator can forget the old one on the server", host)
}

func credential(u *user.User) *syscall.Credential {
	n := func(s string) uint32 { x, _ := strconv.ParseUint(s, 10, 32); return uint32(x) }
	c := &syscall.Credential{Uid: n(u.Uid), Gid: n(u.Gid)}
	ids, _ := u.GroupIds()
	for _, g := range ids { // audio is one of them
		c.Groups = append(c.Groups, n(g))
	}
	return c
}
