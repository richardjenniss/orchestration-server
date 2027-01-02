package agent

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/coder/websocket"
	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// What happens inside of containers: their network settings, passwords, the
// desktop, terminals, and saving one as a template. Whoever is root there can
// put links anywhere, so files are only touched through os.Root or from inside.

//go:embed ctsetup.sh
var ctSetupScript string

const (
	desktopSocket = "run/orch-desktop/vnc" // in the container
	setupLimit    = time.Hour
)

// prepareRoot changes files before the container starts.
func (c *container) prepareRoot(fresh bool) error {
	root, err := os.OpenRoot(c.file("root"))
	if err != nil {
		return err
	}
	defer root.Close()
	first := c.record().FirstID
	put := func(name, text string) error {
		root.Remove(name)
		f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		defer f.Close()
		if _, err := f.WriteString(text); err != nil {
			return err
		}
		return errors.Join(f.Chmod(0o644), f.Chown(first, first))
	}
	exists := func(name string) bool { _, err := root.Lstat(name); return err == nil }
	if !exists("sbin/init") && !exists("usr/sbin/init") {
		return errors.New("the template has no system to start (no /sbin/init)")
	}
	if err := put("etc/hostname", c.in.Host+"\n"); err != nil {
		return err
	}
	if c.in.Config.Desktop {
		if err := put("etc/orch-desktop.conf", fmt.Sprintf("SIZE=%s\nLAYOUT='%s'\n", c.screenSize(), xLayout(c.in.Layout))); err != nil {
			return err
		}
	}
	if !fresh {
		return nil
	}
	if err := put("etc/hosts", "127.0.0.1 localhost\n127.0.1.1 "+c.in.Host+"\n::1 localhost ip6-localhost ip6-loopback\n"); err != nil {
		return err
	}
	// Two containers with the same ID would also look the same in other ways.
	id := make([]byte, 16)
	binary.NativeEndian.PutUint64(id, rand.Uint64())
	binary.NativeEndian.PutUint64(id[8:], rand.Uint64())
	if err := put("etc/machine-id", hex.EncodeToString(id)+"\n"); err != nil {
		return err
	}
	return dhcpInside(root, len(c.in.Config.NICs), put)
}

// xLayout gives the name of a keyboard layout as X11 has it, with its variant.
func xLayout(id string) string {
	switch id {
	case "chfr":
		return "ch fr"
	case "":
		return "us"
	}
	return id
}

func (c *container) screenSize() string {
	size := c.in.Monitor
	if f := c.disks.monitorSize; f != nil {
		size = cmp.Or(f(), size)
	}
	w, h := proto.ScreenSize(c.in.Config.Screen, size)
	return fmt.Sprintf("%dx%d", w, h)
}

// dhcpInside makes the adapters ask for an address, if the template doesn't do that itself.
func dhcpInside(root *os.Root, nics int, put func(name, text string) error) error {
	dir := func(name string) bool { fi, err := root.Stat(name); return err == nil && fi.IsDir() }
	files := func(name, suffix string) int {
		d, err := root.Open(name)
		if err != nil {
			return 0
		}
		defer d.Close()
		l, _ := d.Readdirnames(-1)
		n := 0
		for _, x := range l {
			if strings.HasSuffix(x, suffix) {
				n++
			}
		}
		return n
	}
	switch {
	case dir("etc/network"):
		b, _ := root.ReadFile("etc/network/interfaces")
		text := string(b)
		if !strings.Contains(text, "iface lo ") {
			text += "\nauto lo\niface lo inet loopback\n"
		}
		for i := range nics {
			if n := fmt.Sprintf("eth%d", i); !strings.Contains(text, "iface "+n+" ") {
				text += "\nauto " + n + "\niface " + n + " inet dhcp\n"
			}
		}
		if text != string(b) {
			return put("etc/network/interfaces", strings.TrimLeft(text, "\n"))
		}
	case files("etc/netplan", ".yaml") > 0 || dir("etc/NetworkManager"):
	case files("etc/systemd/network", ".network") == 0 && dir("etc/systemd/network"):
		if err := put("etc/systemd/network/80-orchestration.network", "[Match]\nName=eth*\n\n[Network]\nDHCP=yes\n"); err != nil {
			return err
		}
		const want = "etc/systemd/system/multi-user.target.wants"
		root.MkdirAll(want, 0o755)
		if err := root.Symlink("/usr/lib/systemd/system/systemd-networkd.service", want+"/systemd-networkd.service"); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return nil
}

// attach runs a program in the container as root.
func (c *container) attach(ctx context.Context, env []string, args ...string) *trace.Cmd {
	a := []string{"-P", ctLXC, "-n", c.in.ID, "--clear-env", "-v", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "-v", "HOME=/root", "-v", "USER=root", "-v", "TERM=xterm-256color"}
	for _, e := range env {
		a = append(a, "-v", e)
	}
	return trace.Command(ctx, "lxc-attach", append(append(a, "--"), args...)...)
}

func (c *container) setupKey() string {
	cfg := &c.in.Config
	if !cfg.Desktop && cfg.Packages == "" {
		return ""
	}
	return fmt.Sprintf("1|%v|%s|%s", cfg.Desktop, cfg.User, cfg.Packages)
}

// prepare brings the system in the container up to what was asked for: the
// password, the desktop and the packages.
func (m *ctManager) prepare(c *container) {
	defer guard("container")
	ctx, cancel := context.WithTimeout(context.Background(), setupLimit)
	defer cancel()
	set := func(state, step, why string) {
		m.mu.Lock()
		c.setup, c.step, c.why = state, step, why
		m.mu.Unlock()
		m.notify()
	}
	rec, cfg, key := c.record(), &c.in.Config, c.setupKey()
	if rec.Setup == key && rec.Password == cfg.Password {
		if key != "" {
			set(proto.CTSetupDone, "", "")
		}
		return
	}
	if key != "" {
		set(proto.CTSetupRunning, "Waiting for the container", "")
	}
	// Its system needs a moment before programs can be started in it.
	for i := 0; i < 60 && c.attach(ctx, nil, "/bin/sh", "-c", "test -d /run -a -r /etc/passwd").Run() != nil; i++ {
		if c.pid() == 0 {
			return
		}
		time.Sleep(time.Second)
	}
	var in strings.Builder
	in.WriteString(ctSetupScript)
	env := []string{"DESKTOP=" + map[bool]string{true: "1"}[cfg.Desktop], "DUSER=" + cfg.User, "PACKAGES=" + cfg.Packages, "PWHASH=" + cfg.Password, "INSTALL=" + map[bool]string{true: "1"}[rec.Setup != key]}
	cmd := c.attach(reports.With(ctx, "ct:"+c.in.ID, nil), env, "/bin/sh", "-s")
	cmd.Input = in.String()
	cmd.Stdin = strings.NewReader(in.String())
	out := &lastLine{f: func(l string) {
		cmd.Trace().Line(l)
		if l, ok := strings.CutPrefix(l, "STEP "); ok && key != "" {
			set(proto.CTSetupRunning, l, "")
		}
	}}
	err := cmd.Start()
	if err == nil {
		err = cmd.Wait()
	}
	if c.pid() == 0 {
		return
	}
	if err != nil {
		why := out.why
		if ctx.Err() != nil {
			why = "it took longer than an hour"
		}
		if why == "" {
			why = "the setup in the container ended with an error: " + out.last
		}
		set(proto.CTSetupFailed, "", why)
		return
	}
	rec = c.record()
	rec.Setup, rec.Password = key, cfg.Password
	if err := c.setRecord(rec); err != nil {
		set(proto.CTSetupFailed, "", err.Error())
		return
	}
	if key != "" {
		set(proto.CTSetupDone, "", "")
	}
}

func (m *ctManager) again(id string) error {
	c := m.get(id)
	if c == nil || c.pid() == 0 {
		return errors.New("the container is not running")
	}
	m.mu.Lock()
	busy := c.setup == proto.CTSetupRunning
	if !busy {
		c.setup = proto.CTSetupRunning
	}
	m.mu.Unlock()
	if busy {
		return errors.New("the setup is running already")
	}
	go m.prepare(c)
	return nil
}

// lastLine reads the output of the setup line by line.
type lastLine struct {
	f         func(string)
	rest      []byte
	last, why string
}

func (l *lastLine) Write(b []byte) (int, error) {
	l.rest = append(l.rest, b...)
	for {
		i := bytes.IndexAny(l.rest, "\r\n")
		if i < 0 {
			if len(l.rest) > 4096 {
				l.rest = l.rest[:0]
			}
			return len(b), nil
		}
		s := strings.TrimSpace(string(l.rest[:i]))
		l.rest = l.rest[i+1:]
		if s == "" {
			continue
		}
		if r := []rune(strings.ToValidUTF8(s, "")); len(r) > 200 {
			s = string(r[:200])
		}
		if w, ok := strings.CutPrefix(s, "FAILED "); ok {
			l.why = w
		} else {
			l.last = s
		}
		l.f(s)
	}
}

// listens looks for a socket in the kernel's list (/proc/net/unix). Connecting
// only to see whether it works would count as a failed sign-in there.
func listens(list, name string) bool {
	for _, l := range strings.Split(list, "\n") {
		if f := strings.Fields(l); len(f) == 8 && f[3] == "00010000" && f[7] == name {
			return true
		}
	}
	return false
}

// dialInside connects to a socket in the files of a container.
func dialInside(init int, name string) (net.Conn, error) {
	if init <= 0 {
		return nil, errors.New("the container is not running")
	}
	root, err := unix.Open(fmt.Sprintf("/proc/%d/root", init), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(root)
	// A link in the container must not lead to a socket of the client.
	fd, err := unix.Openat2(root, name, &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS})
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	return net.DialTimeout("unix", fmt.Sprintf("/proc/self/fd/%d", fd), 3*time.Second)
}

func (m *ctManager) dialDesktop(c *container) (net.Conn, error) {
	m.mu.Lock()
	init := c.init
	m.mu.Unlock()
	x, err := dialInside(init, desktopSocket)
	if err != nil {
		return nil, errors.New("the desktop of this container is not ready")
	}
	return x, nil
}

// ---- terminals ----

const shellLine = `cd; if command -v bash >/dev/null 2>&1; then exec bash -l; else exec sh -l; fi`

// shell opens a terminal as root in the container. What is read from it is the
// output; the input is in frames, see proto.TermData.
func (c *container) shell() (net.Conn, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}
	var n uint32
	var zero int32
	err = ioctl(master, unix.TIOCGPTN, uintptr(unsafe.Pointer(&n)))
	if err == nil {
		err = ioctl(master, unix.TIOCSPTLCK, uintptr(unsafe.Pointer(&zero)))
	}
	var tty *os.File
	if err == nil {
		tty, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	}
	if err != nil {
		master.Close()
		return nil, err
	}
	defer tty.Close()
	cmd := c.attach(context.Background(), []string{"LANG=C.UTF-8"}, "/bin/sh", "-c", shellLine)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	t := &terminal{f: master, cmd: cmd.Cmd}
	t.size(80, 24)
	if err := cmd.Start(); err != nil {
		master.Close()
		return nil, err
	}
	go cmd.Wait()
	return t, nil
}

// terminal is a net.Conn only as far as proto.Pipe needs it.
type terminal struct {
	net.Conn
	f    *os.File
	cmd  *exec.Cmd
	rest []byte
}

func (t *terminal) size(cols, rows uint16) {
	s := [4]uint16{rows, cols}
	ioctl(t.f, unix.TIOCSWINSZ, uintptr(unsafe.Pointer(&s)))
}

func (t *terminal) Read(b []byte) (int, error) { return t.f.Read(b) }

func (t *terminal) Close() error {
	t.cmd.Process.Signal(syscall.SIGHUP)
	return t.f.Close()
}

func (t *terminal) Write(b []byte) (int, error) {
	t.rest = append(t.rest, b...)
	for len(t.rest) >= 3 {
		n := int(binary.BigEndian.Uint16(t.rest[1:]))
		if len(t.rest) < 3+n {
			break
		}
		kind, data := t.rest[0], t.rest[3:3+n]
		switch {
		case kind == proto.TermData:
			if _, err := t.f.Write(data); err != nil {
				return 0, err
			}
		case kind == proto.TermSize && n == 4:
			t.size(binary.BigEndian.Uint16(data), binary.BigEndian.Uint16(data[2:]))
		}
		t.rest = t.rest[3+n:]
	}
	return len(b), nil
}

// openCT connects a terminal or the desktop of a container with the server.
func (a *Agent) openCT(in *proto.CTOpen) error {
	c := a.ct.get(in.ID)
	if c == nil || c.pid() == 0 {
		return errors.New("the container is not running")
	}
	var local net.Conn
	var err error
	if in.Kind == proto.CTScreen {
		local, err = a.ct.dialDesktop(c)
	} else {
		local, err = c.shell()
	}
	if err != nil {
		return err
	}
	go func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		dctx, dc := context.WithTimeout(ctx, 15*time.Second)
		defer dc()
		ws, err := a.dial(dctx, "/agent/tunnel?id="+url.QueryEscape(in.Tunnel))
		if err != nil {
			local.Close()
			return
		}
		ws.SetReadLimit(-1)
		proto.Pipe(local, websocket.NetConn(ctx, ws, websocket.MessageBinary))
	}()
	return nil
}

// ---- saving as a template ----

// exportCT sends the files of a stopped container to the server.
func (a *Agent) exportCT(ctx context.Context, in *proto.CTExport) error {
	if !ctIDRE.MatchString(in.Start.ID) || in.Start.Template == nil || !strings.HasPrefix(in.Path, "/agent/") {
		return errors.New("the server sent an incomplete container")
	}
	defer a.ct.lock(in.Start.ID)()
	if c := a.ct.get(in.Start.ID); c != nil && c.state != proto.CTStopped {
		return errors.New("the container is running. Stop it first")
	}
	c := a.ct.newContainer(in.Start)
	c.cleanup(ctx)
	if err := os.MkdirAll(c.dir, 0o711); err != nil {
		return err
	}
	defer c.cleanup(ctx)
	if _, err := a.ct.open(ctx, c, false); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := trace.Command(ctx, "tar", "--create", "--directory="+c.file("root"), "--numeric-owner", "--format=pax", "--xattrs", "--xattrs-include=*", "--sort=none", "--warning=no-file-ignored", ".")
	var msg bytes.Buffer
	cmd.Stderr = &msg
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	r, w := io.Pipe()
	go func() {
		err := neutralTar(w, out, c.record().FirstID)
		if werr := cmd.Wait(); err == nil && werr != nil {
			err = fmt.Errorf("the files could not be read: %s", strings.TrimSpace(msg.String()))
		}
		w.CloseWithError(err) // the server drops what is not complete
	}()
	req, err := http.NewRequestWithContext(ctx, "PUT", "https://"+a.boot.Server+in.Path, r)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.boot.Token)
	res, err := a.http.Do(req)
	r.Close()
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1000))
		return errors.New(strings.TrimSpace(string(b)))
	}
	return nil
}

// ownFiles belong to one machine alone, so a template must not have them.
func ownFile(p string) bool {
	p = path.Clean("/" + p)
	ok, _ := path.Match("/etc/ssh/ssh_host_*", p)
	return ok || p == "/etc/machine-id" || p == "/var/lib/dbus/machine-id" || strings.HasPrefix(p, "/var/lib/systemd/random-seed") ||
		strings.HasPrefix(p, "/var/lib/dhcp/dhclient") || strings.HasPrefix(p, "/var/log/journal/") || strings.HasPrefix(p, "/tmp/") || strings.HasPrefix(p, "/run/")
}

const capXattr = "SCHILY.xattr.security.capability"

// neutralTar takes the user IDs of one container out of an archive.
func neutralTar(w io.Writer, r io.Reader, first int) error {
	in, out := tar.NewReader(r), tar.NewWriter(w)
	for {
		h, err := in.Next()
		if err == io.EOF {
			return out.Close()
		}
		if err != nil {
			return err
		}
		if ownFile(h.Name) {
			continue
		}
		if first > 0 {
			if h.Uid -= first; h.Uid < 0 || h.Uid >= idRange {
				h.Uid = 0
			}
			if h.Gid -= first; h.Gid < 0 || h.Gid >= idRange {
				h.Gid = 0
			}
		}
		// A capability that was given in a container names the root user of that container.
		if b := []byte(h.PAXRecords[capXattr]); len(b) == 24 {
			b = b[:20]
			b[3] = 2 // the version without that name
			h.PAXRecords[capXattr] = string(b)
		}
		h.Xattrs = nil // the same again, and it would win
		h.Format = tar.FormatPAX
		if err := out.WriteHeader(h); err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			return err
		}
	}
}
