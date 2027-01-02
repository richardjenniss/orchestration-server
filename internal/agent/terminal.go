package agent

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// A terminal makes the client a thin client: it shows the desktop, the text
// console or a page of another computer. The program for that runs on an X server
// that has nothing else. They are not part of the client's system: the first
// terminal loads them from the server. terminal_session.go runs one connection, terminal_kinds.go knows the
// programs, and terminal_rdp.go FreeRDP.

// terminalUser runs these programs, which read what another computer sends.
const terminalUser = "orchrdp"

// terminalDir has more space than /run, and terminalUser can go through it.
const terminalDir = "/var/lib/orch-rdp"

type terminalManager struct {
	dir     string
	tty     string
	mon     *monitor
	load    func(ctx context.Context, pack, file string) error
	begin   func(func()) error // runs it if no VM on the monitor and no job is in the way
	changed func()
	certs   chan terminalCerts // for the server

	packs map[string]bool // those that are over /usr. Only the one session at a time uses it

	mu     sync.Mutex
	home   *proto.Terminal // offered whenever the client has nothing else to do
	sign   *signIn         // what the monitor shows
	st     *proto.TerminalStatus
	since  time.Time
	cancel context.CancelCauseFunc
}

// terminalCerts are certificates that a connection has seen for the first time.
type terminalCerts struct {
	id  string // of the connection
	pem map[string]string
}

func (r *terminalManager) status() *proto.TerminalStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.st == nil {
		return nil
	}
	s := *r.st
	if s.State == proto.TerminalConnected {
		s.Seconds = int64(time.Since(r.since).Seconds())
	}
	return &s
}

func (r *terminalManager) set(f func(*proto.TerminalStatus)) {
	r.mu.Lock()
	if r.st != nil {
		f(r.st)
	}
	r.mu.Unlock()
	r.changed()
}

var errTerminalBusy = errors.New("somebody uses a remote terminal on this client. Disconnect it first")

func (r *terminalManager) busy() error {
	if r.status().Busy() {
		return errTerminalBusy
	}
	return nil
}

// setHome changes what the client offers by itself. One that is in use goes on.
func (r *terminalManager) setHome(c *proto.Terminal) {
	r.mu.Lock()
	old, sign := r.home, r.sign
	r.home = c
	busy, atHome := r.st.Busy(), sign == nil || !sign.back
	r.mu.Unlock()
	if c != nil && old != nil && sameTerminal(*c, *old) {
		r.mon.editSign(func(s *signIn) {
			if s == sign && atHome {
				s.conn.Certs = c.Certs // all that is different, if anything
			}
		})
		return
	}
	if busy || !atHome {
		return
	}
	if c == nil {
		if old != nil {
			r.show(nil, false)
		}
		return
	}
	// Only the first time it connects by itself. After a change somebody may
	// be there and about to type.
	r.show(c, old == nil || old.ID != c.ID)
}

// sameTerminal leaves out the certificates, which are added all the time.
func sameTerminal(a, b proto.Terminal) bool {
	a.Certs, b.Certs = nil, nil
	return reflect.DeepEqual(a, b)
}

// start is for a connection that was chosen in the menu.
func (r *terminalManager) start(c *proto.Terminal) error {
	if err := r.busy(); err != nil {
		return err
	}
	r.show(c, true)
	r.mu.Lock()
	sign := r.sign
	r.mu.Unlock()
	r.mon.editSign(func(s *signIn) {
		if s == sign {
			s.back = true
		}
	})
	return nil
}

// show puts a connection on the monitor, or with nil takes it off.
func (r *terminalManager) show(c *proto.Terminal, now bool) {
	var s *signIn
	var st *proto.TerminalStatus
	if c != nil {
		s, st = newSignIn(*c), &proto.TerminalStatus{ID: c.ID, Name: c.Name, State: proto.TerminalWaiting}
		s.connect = func(c proto.Terminal) { r.connect(s, c) }
		s.leave = func() { go r.goHome() }
		if now && len(s.fields) == 0 {
			s.next = time.Now()
		}
		if err := setKeyboard(r.tty, c.Layout); err != nil && r.tty != "" {
			log.Print("keyboard: ", err)
		}
	}
	r.mu.Lock()
	r.sign, r.st = s, st
	r.mu.Unlock()
	r.mon.setSign(s)
	r.changed()
}

// goHome leaves a connection that was chosen in the menu.
func (r *terminalManager) goHome() {
	r.mu.Lock()
	home := r.home
	r.mu.Unlock()
	r.show(home, false)
}

func (r *terminalManager) end() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancel == nil {
		return errors.New("no remote terminal is connected on this client")
	}
	r.cancel(errTerminalEnded)
	return nil
}

var errTerminalEnded = errors.New("the administrator has disconnected this remote terminal")

const terminalRetry = 15 * time.Second

// connect runs one session and returns when it is over.
func (r *terminalManager) connect(s *signIn, c proto.Terminal) {
	defer guard("remote terminal")
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	err := r.begin(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.sign == s {
			r.cancel = cancel
			*r.st = proto.TerminalStatus{ID: c.ID, Name: c.Name, State: proto.TerminalConnecting, Host: c.Where(), User: c.User}
		}
	})
	res := endResult{err: err, again: true} // what is in the way may be gone by then
	if err == nil {
		r.changed()
		res = r.session(ctx, &c, func(step string) { r.mon.editSign(func(x *signIn) { x.busy = step }) })
		if e := context.Cause(ctx); e != nil {
			res = endResult{err: e}
		}
		log.Printf("remote terminal %s on %s ended: %v", c.Name, c.Where(), res.err)
	}
	r.mu.Lock()
	r.cancel = nil
	r.st.State = proto.TerminalWaiting
	r.st.LastError = ""
	if res.err != nil {
		r.st.LastError = res.err.Error()
	}
	home := r.home
	r.mu.Unlock()
	r.changed()
	r.mon.rearrange()             // a VM may have waited for the monitor
	if res.err == nil && s.back { // signed out, so the next person chooses again
		r.goHome()
		return
	}
	if home != nil && !s.back && !sameTerminal(*home, s.conn) { // it was changed in the meantime
		if r.show(home, home.ID != s.conn.ID); home.ID != s.conn.ID {
			return // the error is not about this one
		}
	} else if home == nil && !s.back {
		r.show(nil, false)
		return
	}
	r.mon.editSign(func(x *signIn) {
		x.busy, x.note, x.next, x.aside = "", "", time.Time{}, nil
		x.clear(res.err == nil)
		if res.err != nil {
			x.note = sentence(res.err.Error())
		}
		if res.again && len(x.fields) == 0 {
			x.next = time.Now().Add(terminalRetry)
		}
	})
}

func sentence(s string) string {
	if s == "" {
		return ""
	}
	s = strings.ToUpper(s[:1]) + s[1:]
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}

// endResult says why a session ended. Without an error, the person ended it.
type endResult struct {
	err   error
	again bool // it may work a moment later
}

// The programs come in packs. The one for web pages is large, so it is only
// loaded for those.
const (
	packTerminals = "remote-desktop"
	packWeb       = "web-page"
)

// prepare loads the programs and graphics drivers once, and puts them over
// the system's own /usr. Nothing else on the client needs to write there.
func (r *terminalManager) prepare(ctx context.Context, web bool, step func(string)) error {
	want := []string{packTerminals}
	if web {
		want = append(want, packWeb)
	}
	if !slices.ContainsFunc(want, func(p string) bool { return !r.packs[p] }) {
		return nil
	}
	// The system's own folder stays reachable, because Linux can't put one such
	// layer over another one. It is private, or the layer would appear there too.
	own := filepath.Join(r.dir, "usr")
	if err := os.MkdirAll(own, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(r.dir, 0o711); err != nil {
		return err
	}
	if !isMounted(own) {
		if err := run(ctx, "mount", "--bind", "--make-private", "/usr", own); err != nil {
			return err
		}
	}
	lower := own
	for _, p := range want {
		dir, err := r.loadPack(ctx, p, step)
		if err != nil {
			return err
		}
		lower = dir + "/usr:" + lower
	}
	if err := run(ctx, "mount", "-t", "overlay", "-o", "lowerdir="+lower+",ro", "remote-terminals", "/usr"); err != nil {
		return err
	}
	if r.packs == nil {
		r.packs = map[string]bool{}
	}
	for _, p := range want {
		r.packs[p] = true
	}
	return nil
}

// loadPack returns the folder in which a pack is mounted.
func (r *terminalManager) loadPack(ctx context.Context, name string, step func(string)) (string, error) {
	img, dir := filepath.Join(r.dir, name+".squashfs"), filepath.Join(r.dir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if isMounted(dir) {
		return dir, nil
	}
	if _, err := os.Stat(img); err != nil {
		step("Loading the program for it from the server...")
		if err := r.load(ctx, name, img+".part"); err != nil {
			os.Remove(img + ".part")
			return "", fmt.Errorf("the program for this remote terminal could not be loaded from the server: %w", err)
		}
		if err := os.Rename(img+".part", img); err != nil {
			return "", err
		}
	}
	if err := run(ctx, "mount", "-t", "squashfs", "-o", "loop,ro", img, dir); err != nil {
		os.Remove(img) // a new try loads it again
		return "", err
	}
	return dir, nil
}

func (a *Agent) fetchPack(ctx context.Context, name, file string) error {
	return a.download(ctx, "/agent/"+name, file)
}

// ---- the picture ----

// graphics loads the driver of the graphics chip and tells whether a monitor
// is connected to it. Without one, the picture that the firmware made is used.
func graphics(ctx context.Context, simple bool) bool {
	if simple || monitorConnected() {
		return !simple
	}
	found := false
	for _, c := range displayChips() {
		mctx, cancel := context.WithTimeout(ctx, 80*time.Second)
		out, err := trace.Command(mctx, "modprobe", "-b", c.modalias).CombinedOutput()
		cancel()
		found = found || err == nil
		if graphicsPacks[c.vendor] == "" || pciDriver(pciRoot, c.addr) != "" { // others have none
			continue
		}
		// A driver that gives the chip up says why only in the kernel's log.
		said, _ := trace.Command(ctx, "dmesg", "--level=emerg,alert,crit,err,warn").Output()
		why := cmp.Or(strings.TrimSpace(string(out)), kernelReason(string(said), c.addr))
		if why == "" && err != nil {
			why = err.Error()
		}
		why = cmp.Or(why, "it gave the chip up without a reason")
		log.Print("graphics driver: ", why)
		driverFailed(why)
	}
	for range 20 {
		if !found || monitorConnected() {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	return monitorConnected()
}

const xorgConf = `Section "ServerFlags"
  Option "DontVTSwitch" "true"
  Option "DontZap" "true"
EndSection
Section "Device"
  Identifier "graphics"
  Driver "%s"
  Option "AccelMethod" "none"
EndSection
`

type xServer struct {
	display string
	ended   chan struct{} // closed when it has
	stop    func()
}

// xLocal is for X servers that only programs on this client use. They listen on
// a local socket, and nobody else is on this machine.
var xLocal = []string{"-nolisten", "tcp", "-ac"}

func (r *terminalManager) startX(ctx context.Context, kms bool, more []string) (*xServer, error) {
	driver := "fbdev"
	if kms {
		driver = "modesetting"
	}
	conf := filepath.Join(r.dir, "xorg.conf")
	if err := os.WriteFile(conf, fmt.Appendf(nil, xorgConf, driver), 0o644); err != nil {
		return nil, err
	}
	ready, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer ready.Close()
	logFile := filepath.Join(r.dir, "xorg.log")
	cmd := trace.Plain(ctx, "/usr/lib/xorg/Xorg", "-displayfd", "3", "vt7", "-config", conf, "-logfile", logFile, "-noreset", "-br")
	cmd.Args = append(cmd.Args, more...)
	cmd.ExtraFiles = []*os.File{w}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = cmd.Start()
	w.Close()
	if err != nil {
		return nil, err
	}
	ended := make(chan struct{})
	go func() { cmd.Wait(); close(ended) }()
	stop := func() {
		cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			cmd.Process.Kill()
			<-ended
		}
	}
	name := make(chan string, 1)
	go func() {
		l, _ := bufio.NewReader(ready).ReadString('\n')
		name <- strings.TrimSpace(l)
	}()
	select {
	case n := <-name:
		if n != "" {
			return &xServer{":" + n, ended, stop}, nil
		}
	case <-time.After(20 * time.Second):
	case <-ctx.Done():
	}
	stop()
	b, _ := os.ReadFile(logFile)
	for _, l := range strings.Split(string(b), "\n") {
		if strings.Contains(l, "(EE)") {
			log.Print("xorg: ", l)
		}
	}
	return nil, errors.New("this client's graphics can't show a remote terminal. Try the simple picture, in the client's boot menu on the server")
}

var outputRE = regexp.MustCompile(`(?m)^(\S+) connected`)

// layoutArgs puts the monitors beside each other for xrandr, or uses only the first.
func layoutArgs(list string, all, reversed bool) []string {
	var args []string
	before := ""
	for _, m := range outputRE.FindAllStringSubmatch(list, -1) {
		args = append(args, "--output", m[1])
		switch {
		case before == "":
			args = append(args, "--auto", "--primary")
		case !all:
			args = append(args, "--off")
			continue
		case reversed:
			args = append(args, "--auto", "--left-of", before)
		default:
			args = append(args, "--auto", "--right-of", before)
		}
		before = m[1]
	}
	return args
}
