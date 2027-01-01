package agent

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/keyboard"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// A remote desktop makes the client a thin client. FreeRDP shows it on an X
// server that has nothing else. Both are not part of the client's system: the
// first remote desktop loads them from the server.

// rdpUser runs FreeRDP, which reads what another computer sends.
const rdpUser = "orchrdp"

// rdpDir has more space than /run, and rdpUser can go through it.
const rdpDir = "/var/lib/orch-rdp"

type rdpManager struct {
	dir     string
	tty     string
	mon     *monitor
	load    func(ctx context.Context, file string) error
	begin   func(func()) error // runs it if no VM and no job is in the way
	changed func()
	certs   chan rdpCerts // for the server

	mu     sync.Mutex
	home   *proto.RDP // offered whenever the client has nothing else to do
	sign   *signIn    // what the monitor shows
	st     *proto.RDPStatus
	since  time.Time
	cancel context.CancelCauseFunc
}

// rdpCerts are certificates that a connection has seen for the first time.
type rdpCerts struct {
	id  string // of the connection
	pem map[string]string
}

func (r *rdpManager) status() *proto.RDPStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.st == nil {
		return nil
	}
	s := *r.st
	if s.State == proto.RDPConnected {
		s.Seconds = int64(time.Since(r.since).Seconds())
	}
	return &s
}

func (r *rdpManager) set(f func(*proto.RDPStatus)) {
	r.mu.Lock()
	if r.st != nil {
		f(r.st)
	}
	r.mu.Unlock()
	r.changed()
}

var errRDPBusy = errors.New("somebody uses a remote desktop on this client. Disconnect it first")

func (r *rdpManager) busy() error {
	if r.status().Busy() {
		return errRDPBusy
	}
	return nil
}

// setHome changes what the client offers by itself. One that is in use goes on.
func (r *rdpManager) setHome(c *proto.RDP) {
	r.mu.Lock()
	old, sign := r.home, r.sign
	r.home = c
	busy, atHome := r.st.Busy(), sign == nil || !sign.back
	r.mu.Unlock()
	if c != nil && old != nil && sameRDP(*c, *old) {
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

// sameRDP leaves out the certificates, which are added all the time.
func sameRDP(a, b proto.RDP) bool {
	a.Certs, b.Certs = nil, nil
	return reflect.DeepEqual(a, b)
}

// start is for a connection that was chosen in the menu.
func (r *rdpManager) start(c *proto.RDP) error {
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
func (r *rdpManager) show(c *proto.RDP, now bool) {
	var s *signIn
	var st *proto.RDPStatus
	if c != nil {
		s, st = newSignIn(*c), &proto.RDPStatus{ID: c.ID, Name: c.Name, State: proto.RDPWaiting}
		s.connect = func(c proto.RDP) { r.connect(s, c) }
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
func (r *rdpManager) goHome() {
	r.mu.Lock()
	home := r.home
	r.mu.Unlock()
	r.show(home, false)
}

func (r *rdpManager) end() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancel == nil {
		return errors.New("no remote desktop is connected on this client")
	}
	r.cancel(errRDPEnded)
	return nil
}

var errRDPEnded = errors.New("the administrator has disconnected this remote desktop")

const rdpRetry = 15 * time.Second

// connect runs one session and returns when it is over.
func (r *rdpManager) connect(s *signIn, c proto.RDP) {
	defer guard("remote desktop")
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	err := r.begin(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.sign == s {
			r.cancel = cancel
			*r.st = proto.RDPStatus{ID: c.ID, Name: c.Name, State: proto.RDPConnecting, Host: c.Host, User: c.User}
		}
	})
	res := rdpResult{err: err}
	if err == nil {
		r.changed()
		res = r.session(ctx, &c, func(step string) { r.mon.editSign(func(x *signIn) { x.busy = step }) })
		if e := context.Cause(ctx); e != nil {
			res = rdpResult{err: e}
		}
		log.Printf("remote desktop %s on %s ended: %v", c.Name, c.Host, res.err)
	}
	r.mu.Lock()
	r.cancel = nil
	r.st.State = proto.RDPWaiting
	r.st.LastError = ""
	if res.err != nil {
		r.st.LastError = res.err.Error()
	}
	home := r.home
	r.mu.Unlock()
	r.changed()
	if res.err == nil && s.back { // signed out, so the next person chooses again
		r.goHome()
		return
	}
	if home != nil && !s.back && !sameRDP(*home, s.conn) { // it was changed in the meantime
		r.show(home, false)
	} else if home == nil && !s.back {
		r.show(nil, false)
		return
	}
	r.mon.editSign(func(x *signIn) {
		x.busy, x.note, x.next = "", "", time.Time{}
		x.clear(res.err == nil)
		if res.err != nil {
			x.note = sentence(res.err.Error())
		}
		if res.again && len(x.fields) == 0 {
			x.next = time.Now().Add(rdpRetry)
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

// rdpResult says why a session ended. Without an error, the person ended it.
type rdpResult struct {
	err   error
	again bool // it may work a moment later
}

// prepare loads the programs and graphics drivers once, and puts them over
// the system's own /usr. Nothing else on the client needs to write there.
func (r *rdpManager) prepare(ctx context.Context, step func(string)) error {
	if _, err := os.Stat("/usr/bin/xfreerdp3"); err == nil {
		return nil
	}
	img, dir := filepath.Join(r.dir, "remote-desktop.squashfs"), filepath.Join(r.dir, "image")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if _, err := os.Stat(img); err != nil {
		step("Loading the remote desktop program from the server...")
		if err := r.load(ctx, img+".part"); err != nil {
			os.Remove(img + ".part")
			return fmt.Errorf("the remote desktop program could not be loaded from the server: %w", err)
		}
		if err := os.Rename(img+".part", img); err != nil {
			return err
		}
	}
	if !isMounted(dir) {
		if err := run(ctx, "mount", "-t", "squashfs", "-o", "loop,ro", img, dir); err != nil {
			os.Remove(img) // a new try loads it again
			return err
		}
	}
	if err := os.Chmod(r.dir, 0o711); err != nil {
		return err
	}
	return run(ctx, "mount", "-t", "overlay", "-o", "lowerdir="+dir+"/usr:/usr,ro", "remote-desktop", "/usr")
}

func (a *Agent) fetchRemoteDesktop(ctx context.Context, file string) error {
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+a.boot.Server+"/agent/remote-desktop", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.boot.Token)
	res, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the server answered %s", res.Status)
	}
	f, err := os.Create(file)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, res.Body)
	return errors.Join(err, f.Close())
}

// ---- the picture ----

// graphics loads the driver of the graphics chip and tells whether a monitor
// is connected to it. Without one, the picture that the firmware made is used.
func graphics(ctx context.Context, simple bool) bool {
	connected := func() bool {
		l, _ := filepath.Glob("/sys/class/drm/card*-*/status")
		return slices.ContainsFunc(l, func(p string) bool { return readFile(p) == "connected" })
	}
	if simple || connected() {
		return !simple
	}
	l, _ := filepath.Glob("/sys/bus/pci/devices/*/class")
	found := false
	for _, p := range l {
		if strings.HasPrefix(readFile(p), "0x03") {
			out, err := exec.CommandContext(ctx, "modprobe", "-b", readFile(filepath.Join(filepath.Dir(p), "modalias"))).CombinedOutput()
			if found = found || err == nil; err != nil {
				log.Printf("graphics driver: %s", strings.TrimSpace(string(out)))
			}
		}
	}
	for range 20 {
		if !found || connected() {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	return connected()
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

// startX returns the name of the display.
func (r *rdpManager) startX(ctx context.Context, kms bool) (string, func(), error) {
	driver := "fbdev"
	if kms {
		driver = "modesetting"
	}
	conf := filepath.Join(r.dir, "xorg.conf")
	if err := os.WriteFile(conf, fmt.Appendf(nil, xorgConf, driver), 0o644); err != nil {
		return "", nil, err
	}
	ready, w, err := os.Pipe()
	if err != nil {
		return "", nil, err
	}
	defer ready.Close()
	logFile := filepath.Join(r.dir, "xorg.log")
	// It listens on a local socket only, and nobody else is on this machine.
	cmd := exec.Command("/usr/lib/xorg/Xorg", "-displayfd", "3", "vt7", "-config", conf, "-logfile", logFile, "-nolisten", "tcp", "-ac", "-noreset", "-br")
	cmd.ExtraFiles = []*os.File{w}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = cmd.Start()
	w.Close()
	if err != nil {
		return "", nil, err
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
			return ":" + n, stop, nil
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
	return "", nil, errors.New("this client's graphics can't show a remote desktop. Try the simple picture, in the client's boot menu on the server")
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

// ---- FreeRDP ----

// layoutIDs are Windows' numbers of the keyboard layouts.
var layoutIDs = map[string]string{"us": "0x409", "gb": "0x809", "de": "0x407", "ch": "0x807", "chfr": "0x100c", "fr": "0x40c", "be": "0x813", "es": "0x40a",
	"latam": "0x80a", "it": "0x410", "pt": "0x816", "br": "0x416", "dk": "0x406", "no": "0x414", "se": "0x41d", "pl": "0x415"}

const postScriptDriver = "MS Publisher Imagesetter" // part of Windows

// rdpArgs are handed over on a pipe, one in each line, because they contain the password.
func rdpArgs(c *proto.RDP, usb string, printers []string) ([]string, error) {
	args := []string{"/v:" + c.Host, "/u:" + c.User, "/p:" + c.Password, "/cert:tofu", "/f", "/kbd:layout:" + layoutIDs[cmp.Or(c.Layout, keyboard.Default)],
		"/client-hostname:" + c.Client, "/network:auto", "-toggle-fullscreen", "-clipboard", "+auto-reconnect", "/auto-reconnect-max-retries:10", "/log-level:INFO"}
	if c.Monitors {
		args = append(args, "/multimon")
	}
	if c.Gateway != "" {
		g := "/gateway:g:" + c.Gateway
		if c.GatewayUser != "" {
			g += ",u:" + c.GatewayUser + ",p:" + c.GatewayPassword
		}
		args = append(args, g)
	}
	if c.Sound {
		args = append(args, "/sound:sys:alsa")
	} else {
		args = append(args, "/audio-mode:2") // not at the remote computer either
	}
	if c.Microphone {
		args = append(args, "/microphone:sys:alsa")
	}
	if usb != "" {
		args = append(args, "/drive:USB,"+usb)
	}
	for _, p := range printers {
		args = append(args, "/printer:"+p+","+cmp.Or(c.PrinterDriver, postScriptDriver))
	}
	for _, a := range args {
		if strings.ContainsAny(a, "\r\n\x00") {
			return nil, errors.New("the connection has a character that can't be used")
		}
	}
	return args, nil
}

var errBadLogin = errors.New("the user name or password is wrong")

var hostKeyRE = regexp.MustCompile(`host key for (\S+):(\d+)`)

// changedCert tells whether FreeRDP complains about a certificate that was
// known. Its words don't tell, because it says the same about new ones.
func changedCert(out string, known map[string]string) bool {
	return slices.ContainsFunc(hostKeyRE.FindAllStringSubmatch(out, -1), func(m []string) bool { return known[m[1]+"_"+m[2]+".pem"] != "" })
}

// endOf explains the exit code of FreeRDP.
func endOf(code int, changed, connected bool, host string) rdpResult {
	no := func(format string, a ...any) rdpResult { return rdpResult{err: fmt.Errorf(format, a...)} }
	again := func(format string, a ...any) rdpResult { return rdpResult{fmt.Errorf(format, a...), true} }
	if changed {
		return no("%s shows another certificate than before. It may be a different computer that pretends to be this one. If it was set up again, the administrator can forget the old certificate on the server", host)
	}
	switch code {
	case 0, 1, 2, 11, 12:
		return rdpResult{}
	case 3:
		return no("the session ended because nobody used it")
	case 4:
		return no("the time limit of the session is over")
	case 5:
		return no("somebody else connected to this session from another computer")
	case 7, 9, 144, 155, 156, 158:
		return no("this account may not sign in to %s over remote desktop", host)
	case 132, 134, 154, 159:
		return rdpResult{err: errBadLogin}
	case 135:
		return no("this account is locked. Try again later, or ask the administrator")
	case 148, 149, 152:
		return no("the password has expired. Change it on another computer first")
	case 151, 153, 157:
		return no("this account is disabled or has expired")
	case 139, 140:
		return again("there is no computer with the name %s", host)
	case 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26:
		return no("%s has no license for another remote desktop", host)
	}
	if connected {
		return again("the connection to %s was lost", host)
	}
	if code == 130 || code == 131 || code == 133 || code == 137 || code == 141 || code == 142 || code == 143 || code == 147 || code == 150 {
		return again("%s can't be reached, or remote desktop is off there", host)
	}
	return no("the remote desktop ended unexpectedly (%d)", code)
}

var certFileRE = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,255}_[0-9]{1,5}\.pem$`)

func (r *rdpManager) session(ctx context.Context, c *proto.RDP, step func(string)) rdpResult {
	fail := func(err error) rdpResult { return rdpResult{err: err, again: true} }
	if err := r.prepare(ctx, step); err != nil {
		return fail(err)
	}
	step("Connecting, please wait...")
	u, err := user.Lookup(rdpUser)
	if err != nil {
		return fail(err)
	}
	cred := credential(u)
	home := filepath.Join(r.dir, "home")
	os.RemoveAll(home)
	certs := filepath.Join(home, ".config/freerdp/server")
	if err := os.MkdirAll(certs, 0o700); err != nil {
		return fail(err)
	}
	defer os.RemoveAll(home)
	for n, pem := range c.Certs {
		if certFileRE.MatchString(n) {
			os.WriteFile(filepath.Join(certs, n), []byte(pem), 0o600)
		}
	}
	if c.Sound || c.Microphone {
		os.WriteFile(filepath.Join(home, ".asoundrc"), []byte(soundConf(ctx)), 0o600)
	}
	filepath.Walk(home, func(p string, _ os.FileInfo, err error) error {
		if err == nil {
			err = os.Lchown(p, int(cred.Uid), int(cred.Gid))
		}
		return err
	})
	usb := ""
	if c.USBDrives {
		usb = filepath.Join(r.dir, "usb")
		stop := shareUSB(usb, cred)
		defer stop()
	}
	var printers []string
	var env []string
	if c.Printers {
		names, socket, stop := r.startCUPS(ctx)
		defer stop()
		printers, env = names, append(env, "CUPS_SERVER="+socket)
	}
	args, err := rdpArgs(c, usb, printers)
	if err != nil {
		return rdpResult{err: err}
	}

	select { // a container or a VM may just be leaving the monitor
	case monitorFree <- struct{}{}:
		defer func() { <-monitorFree }()
	case <-ctx.Done():
		return fail(context.Cause(ctx))
	case <-time.After(20 * time.Second):
		return fail(errors.New("something else is on the monitor"))
	}
	display, stopX, err := r.startX(ctx, graphics(ctx, c.Display.Simple))
	if err != nil {
		return rdpResult{err: err}
	}
	defer stopX()
	env = append(env, "DISPLAY="+display, "HOME="+home, "PATH=/usr/bin:/bin", "LANG=C.UTF-8", "XDG_RUNTIME_DIR="+home)
	list := exec.CommandContext(ctx, "xrandr")
	list.Env = env
	if out, err := list.Output(); err == nil {
		if l := layoutArgs(string(out), c.Monitors, c.Display.Reversed); len(l) > 0 {
			set := exec.CommandContext(ctx, "xrandr", l...)
			set.Env = env
			if out, err := set.CombinedOutput(); err != nil {
				log.Printf("monitors: %v: %s", err, out)
			}
		}
	}

	in, w, err := os.Pipe()
	if err != nil {
		return fail(err)
	}
	// Line by line, because what it writes tells when it is connected.
	cmd := exec.Command("/usr/bin/stdbuf", "-oL", "/usr/bin/xfreerdp3", "/args-from:fd:3")
	cmd.Dir, cmd.Env, cmd.ExtraFiles = home, env, []*os.File{in}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Credential: cred}
	out, err := cmd.StdoutPipe()
	if err == nil {
		cmd.Stderr = cmd.Stdout
		err = cmd.Start()
	}
	in.Close()
	if err != nil {
		w.Close()
		return fail(err)
	}
	go func() {
		io.WriteString(w, strings.Join(args, "\n")+"\n")
		w.Close()
	}()
	stop := context.AfterFunc(ctx, func() {
		cmd.Process.Signal(syscall.SIGTERM)
		time.AfterFunc(4*time.Second, func() { cmd.Process.Kill() })
	})
	defer stop()

	connected := false
	var last []string
	sc := bufio.NewScanner(out)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if last = append(last, l); len(last) > 60 {
			last = last[1:]
		}
		if !connected && strings.Contains(l, "Local framebuffer format") {
			connected = true
			r.mu.Lock()
			r.st.State, r.since = proto.RDPConnected, time.Now()
			r.mu.Unlock()
			r.changed()
			r.reportCerts(c.ID, certs, c.Certs)
		}
	}
	io.Copy(io.Discard, out)
	cmd.Wait()
	code := cmd.ProcessState.ExitCode()
	res := endOf(code, changedCert(strings.Join(last, "\n"), c.Certs), connected, c.Host)
	if res.err != nil && ctx.Err() == nil {
		log.Printf("xfreerdp: exit code %d", code)
		for _, l := range last[max(0, len(last)-12):] {
			log.Print("xfreerdp: ", l)
		}
	}
	return res
}

// reportCerts sends the certificates that were not known before.
func (r *rdpManager) reportCerts(id, dir string, known map[string]string) {
	l, _ := os.ReadDir(dir)
	found := map[string]string{}
	for _, e := range l {
		if b, err := os.ReadFile(filepath.Join(dir, e.Name())); err == nil && known[e.Name()] == "" && certFileRE.MatchString(e.Name()) {
			found[e.Name()] = string(b)
		}
	}
	if len(found) > 0 {
		go func() {
			select {
			case r.certs <- rdpCerts{id, found}:
			case <-time.After(time.Minute):
			}
		}()
	}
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

// ---- sound, USB drives, printers ----

// soundConf makes the sound output and input of this client ALSA's default.
func soundConf(ctx context.Context) string {
	l := readFile("/proc/asound/pcm")
	part := func(dir string) string {
		x := pickSound(l, dir)
		if x == nil {
			return "\"null\""
		}
		run(ctx, "alsactl", "init", fmt.Sprint(x.card)) // Linux starts with every output muted
		return fmt.Sprintf("\"plughw:%d,%d\"", x.card, x.device)
	}
	return "pcm.!default {\n  type asym\n  playback.pcm " + part("playback") + "\n  capture.pcm " + part("capture") + "\n}\n"
}

var usbFS = map[string]string{"vfat": "vfat", "exfat": "exfat", "ntfs": "ntfs3"}

// shareUSB keeps the USB drives that are plugged in mounted below dir, for the
// user that runs FreeRDP, until stop is called.
func shareUSB(dir string, cred *syscall.Credential) (stop func()) {
	os.MkdirAll(dir, 0o755)
	mounted := map[string]string{} // folder by partition
	look := func() {
		parts := map[string]proto.Partition{}
		for _, d := range listDisks(blockDevices(), nil) {
			if d.Transport == "usb" && !d.BootDrive {
				for _, p := range d.Partitions {
					if usbFS[p.FSType] != "" {
						parts[p.Name] = p
					}
				}
			}
		}
		for n, to := range mounted {
			if _, ok := parts[n]; !ok {
				if to != "-" {
					closeStore(to)
				}
				delete(mounted, n)
			}
		}
		for n, p := range parts {
			if mounted[n] != "" {
				continue
			}
			to := filepath.Join(dir, folderName(p, n))
			if _, err := os.Stat(to); err == nil {
				to += " " + n
			}
			os.Mkdir(to, 0o755)
			opts := fmt.Sprintf("nosuid,nodev,noexec,noatime,uid=%d,gid=%d,umask=077", cred.Uid, cred.Gid)
			if p.FSType == "vfat" {
				opts += ",utf8,flush" // it may be pulled at any time
			}
			err := run(context.Background(), "mount", "-i", "-t", usbFS[p.FSType], "-o", opts, "--", "/dev/"+n, to)
			if err != nil { // such as NTFS that was not closed properly
				err = run(context.Background(), "mount", "-i", "-t", usbFS[p.FSType], "-o", "ro,"+opts, "--", "/dev/"+n, to)
			}
			if err != nil {
				log.Print("USB drive: ", err)
				os.Remove(to)
				to = "-" // not again until it is plugged in once more
			}
			mounted[n] = to
		}
	}
	quit, done := make(chan struct{}), make(chan struct{})
	look()
	go func() {
		defer close(done)
		for {
			select {
			case <-quit:
				return
			case <-time.After(2 * time.Second):
				look()
			}
		}
	}()
	return func() {
		close(quit)
		<-done
		for _, to := range mounted {
			if to != "-" {
				closeStore(to)
			}
		}
	}
}

func folderName(p proto.Partition, dev string) string {
	n := strings.Map(func(r rune) rune {
		if r < ' ' || strings.ContainsRune(`\/:*?"<>|,`, r) {
			return '_'
		}
		return r
	}, strings.Trim(p.Label, ". "))
	if n == "" {
		return "USB drive " + dev
	}
	return n
}

// printBackend writes a job to a printer as it is. CUPS can do that itself, but
// only with its filters, which are not in the image. A printer can be busy with
// something else for a while.
const printBackend = `#!/bin/sh
[ $# -ge 5 ] || exit 0
to=${DEVICE_URI#orch:}
until [ -c "$to" ] && (: > "$to") 2>/dev/null; do sleep 2; done
exec cat "${6:--}" > "$to"
`

// startCUPS offers the printers that are plugged into this client to FreeRDP.
// They get the data as the driver on the remote computer made it.
func (r *rdpManager) startCUPS(ctx context.Context) (names []string, socket string, stop func()) {
	stop = func() {}
	exec.CommandContext(ctx, "modprobe", "usblp").Run()
	l, _ := filepath.Glob("/dev/usb/lp*")
	if len(l) == 0 {
		return
	}
	dir := filepath.Join(r.dir, "cups")
	os.RemoveAll(dir)
	for _, d := range []string{"spool", "cache", "state"} {
		os.MkdirAll(filepath.Join(dir, d), 0o755)
	}
	os.MkdirAll(filepath.Join(dir, "bin/backend"), 0o755)
	os.Symlink("/usr/lib/cups/daemon", filepath.Join(dir, "bin/daemon"))
	// Only root may run it, so CUPS runs it as root.
	if err := os.WriteFile(filepath.Join(dir, "bin/backend/orch"), []byte(printBackend), 0o700); err != nil {
		return nil, "", stop
	}
	socket = filepath.Join(dir, "sock")
	files := fmt.Sprintf("FileDevice Yes\nSystemGroup root\nServerRoot %[1]s\nServerBin %[1]s/bin\nRequestRoot %[1]s/spool\nCacheDir %[1]s/cache\nStateDir %[1]s/state\nErrorLog %[1]s/error.log\nAccessLog %[1]s/access.log\nPageLog %[1]s/page.log\n", dir)
	conf := "Listen " + socket + "\nBrowsing Off\nDefaultAuthType None\nMaxJobs 50\nPreserveJobHistory No\n<Location />\n  Order allow,deny\n  Allow all\n</Location>\n"
	list := ""
	for _, p := range l {
		n := "Printer-" + strings.TrimPrefix(filepath.Base(p), "lp")
		names = append(names, n)
		list += fmt.Sprintf("<Printer %s>\nInfo %s\nDeviceURI orch:%s\nState Idle\nAccepting Yes\nShared No\nErrorPolicy abort-job\n</Printer>\n", n, n, p)
	}
	for n, text := range map[string]string{"cups-files.conf": files, "cupsd.conf": conf, "printers.conf": list} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(text), 0o644); err != nil {
			return nil, "", stop
		}
	}
	cmd := exec.Command("/usr/sbin/cupsd", "-f", "-c", filepath.Join(dir, "cupsd.conf"), "-s", filepath.Join(dir, "cups-files.conf"))
	if err := cmd.Start(); err != nil {
		log.Print("printers: ", err)
		return nil, "", stop
	}
	stop = func() { cmd.Process.Signal(syscall.SIGTERM); cmd.Wait() }
	for range 40 {
		if _, err := os.Stat(socket); err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	log.Print("printers: cupsd did not start")
	return nil, socket, stop
}
