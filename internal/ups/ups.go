// Package ups reads uninterruptible power supplies. The drivers of Network UPS Tools
// do the work. Each one runs as a process of ours and is asked over its own socket, so
// neither upsd nor upsmon is needed.
package ups

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

//go:embed known.txt
var knownList string // made of the udev rules of Network UPS Tools

// Model is a USB device that is a UPS.
type Model struct{ Driver, Maker string }

var known = func() map[string]Model {
	m := map[string]Model{}
	for l := range strings.Lines(knownList) {
		if f := strings.SplitN(strings.TrimSpace(l), " ", 3); len(f) == 3 {
			m[f[0]] = Model{f[1], f[2]}
		}
	}
	return m
}()

// Known finds a USB device by maker and product, such as 0764:0601.
func Known(kind string) (Model, bool) { m, ok := known[kind]; return m, ok }

const keepChanges = 50

// Reader reads any number of UPSs.
type Reader struct {
	Dir     string // for the files of the drivers, on a RAM disk
	Drivers string // where they are, /lib/nut
	User    string // that they run as

	mu      sync.Mutex
	units   map[string]*unit
	Changed chan struct{} // gets a value after each change
}

func New(dir string) *Reader {
	return &Reader{Dir: dir, Drivers: "/lib/nut", User: "nut", units: map[string]*unit{}, Changed: make(chan struct{}, 1)}
}

type unit struct {
	r      *Reader
	cfg    proto.UPSConfig
	cancel context.CancelFunc
	done   chan struct{}

	mu      sync.Mutex
	conn    net.Conn
	run     string
	up      bool
	err     string
	vars    map[string]string
	cmds    map[string]bool
	changes []change
	seq     int
	waiting map[string]chan string // commands, by their number
}

type change struct {
	proto.UPSChange
	at time.Time
}

// Set says what to read. Those with the same settings go on.
func (r *Reader) Set(ctx context.Context, l []proto.UPSConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, u := range r.units {
		if !slices.ContainsFunc(l, func(c proto.UPSConfig) bool {
			return c.ID == id && c.Driver == u.cfg.Driver && maps.Equal(c.Options, u.cfg.Options)
		}) {
			u.cancel()
			<-u.done
			delete(r.units, id)
		}
	}
	for _, c := range l {
		if r.units[c.ID] != nil {
			continue
		}
		b := make([]byte, 6)
		rand.Read(b)
		uctx, cancel := context.WithCancel(ctx)
		u := &unit{r: r, cfg: c, cancel: cancel, done: make(chan struct{}), run: hex.EncodeToString(b), vars: map[string]string{}, cmds: map[string]bool{}, waiting: map[string]chan string{}}
		r.units[c.ID] = u
		go u.keep(uctx)
	}
}

// Reports lists them all.
func (r *Reader) Reports() []proto.UPSReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []proto.UPSReport{}
	now := time.Now()
	for _, id := range slices.Sorted(maps.Keys(r.units)) {
		u := r.units[id]
		u.mu.Lock()
		x := proto.UPSReport{ID: id, Run: u.run, Up: u.up, Error: u.err, Vars: maps.Clone(u.vars), Commands: slices.Sorted(maps.Keys(u.cmds)), Changes: []proto.UPSChange{}}
		for _, c := range u.changes {
			c.AgoMs = now.Sub(c.at).Milliseconds()
			x.Changes = append(x.Changes, c.UPSChange)
		}
		u.mu.Unlock()
		out = append(out, x)
	}
	return out
}

// Do sends a command and waits until the driver has done it.
func (r *Reader) Do(ctx context.Context, d proto.UPSDo) error {
	r.mu.Lock()
	u := r.units[d.ID]
	r.mu.Unlock()
	if u == nil {
		return errors.New("this UPS is not read here")
	}
	u.mu.Lock()
	conn, can := u.conn, u.cmds[d.Command]
	n := strconv.FormatInt(time.Now().UnixNano(), 36)
	ch := make(chan string, 1)
	u.waiting[n] = ch
	u.mu.Unlock()
	defer func() { u.mu.Lock(); delete(u.waiting, n); u.mu.Unlock() }()
	switch {
	case conn == nil:
		return errors.New("the UPS can't be reached at the moment")
	case !can:
		return errors.New("this UPS does not know that command")
	}
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(conn, "INSTCMD %s TRACKING %s\n", d.Command, n); err != nil {
		return errors.New("the UPS can't be reached at the moment")
	}
	select {
	case s := <-ch:
		if s != "0" {
			return errors.New("the UPS refused the command")
		}
		return nil
	case <-ctx.Done():
		return errors.New("the UPS did not answer in time")
	}
}

func (r *Reader) notify() {
	select {
	case r.Changed <- struct{}{}:
	default:
	}
}

// state notes a change, if it is one. It needs no lock.
func (u *unit) state(up bool, err string) {
	u.mu.Lock()
	status := u.vars["ups.status"]
	c := proto.UPSChange{Up: up, Status: status, Volts: u.vars["input.voltage"], Charge: u.vars["battery.charge"]}
	n := len(u.changes)
	differs := n == 0 || u.changes[n-1].Up != up
	if !differs && up {
		old := u.changes[n-1]
		differs = old.Status != status || proto.OnBattery(old.Status, old.Volts) != proto.OnBattery(status, c.Volts)
	}
	if differs && (up || n > 0) { // before the first success there is nothing to tell
		u.seq++
		c.Seq = u.seq
		u.changes = append(u.changes, change{c, time.Now()})
		if len(u.changes) > keepChanges {
			u.changes = slices.Clone(u.changes[1:])
		}
	}
	differs = differs || u.err != err
	u.up, u.err = up, err
	u.mu.Unlock()
	if differs {
		u.r.notify()
	}
}

// keep runs the driver again whenever it ends.
func (u *unit) keep(ctx context.Context) {
	defer close(u.done)
	wait := 5 * time.Second
	for {
		began := time.Now()
		err := u.once(ctx)
		if ctx.Err() != nil {
			os.RemoveAll(filepath.Join(u.r.Dir, u.cfg.ID))
			return
		}
		u.state(false, err.Error())
		if time.Since(began) > 2*time.Minute {
			wait = 5 * time.Second
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		wait = min(2*wait, time.Minute)
	}
}

// conf is the driver's part of ups.conf.
func conf(c proto.UPSConfig) []byte {
	var b bytes.Buffer
	// The driver settles for less than the default of 3 tries, which take 5 seconds each.
	fmt.Fprintf(&b, "maxretry = 1\n[%s]\n driver = %s\n", c.ID, c.Driver)
	esc := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	for _, k := range slices.Sorted(maps.Keys(c.Options)) {
		if v := c.Options[k]; v == "" {
			fmt.Fprintf(&b, " %s\n", k)
		} else {
			fmt.Fprintf(&b, " %s = \"%s\"\n", k, esc.Replace(v))
		}
	}
	return b.Bytes()
}

// once runs the driver until it or the connection to it ends.
func (u *unit) once(ctx context.Context) error {
	dir := filepath.Join(u.r.Dir, u.cfg.ID)
	os.RemoveAll(dir)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil { // the driver's user goes through this one
		return err
	}
	if err := os.Mkdir(dir, 0o750); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "ups.conf"), conf(u.cfg), 0o640); err != nil { // it can hold a password
		return err
	}
	args := []string{"-a", u.cfg.ID, "-F"}
	if os.Geteuid() == 0 {
		usr, err := user.Lookup(u.r.User)
		if err != nil {
			return errors.New("Network UPS Tools is not installed on this machine")
		}
		uid, _ := strconv.Atoi(usr.Uid)
		gid, _ := strconv.Atoi(usr.Gid)
		for _, p := range []string{dir, filepath.Join(dir, "ups.conf")} {
			if err := os.Chown(p, uid, gid); err != nil {
				return err
			}
		}
		args = append(args, "-u", u.r.User)
	}
	cmd := exec.Command(filepath.Join(u.r.Drivers, u.cfg.Driver), args...)
	cmd.Env = append(os.Environ(), "NUT_CONFPATH="+dir, "NUT_STATEPATH="+dir, "NUT_ALTPIDPATH="+dir, "NUT_PIDPATH="+dir, "NUT_QUIET_INIT_UPSNOTIFY=true")
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	said := &tail{}
	cmd.Stdout, cmd.Stderr = said, said
	started := make(chan error, 1)
	over := make(chan struct{})
	go func() { // Pdeathsig belongs to the thread that starts the process, so that one stays
		runtime.LockOSThread()
		err := cmd.Start()
		started <- err
		if err == nil {
			cmd.Wait()
		}
		close(over)
	}()
	if err := <-started; err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errors.New("Network UPS Tools is not installed on this machine")
		}
		return err
	}
	defer func() {
		cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-over:
		case <-time.After(5 * time.Second):
			cmd.Process.Kill()
			<-over
		}
	}()

	sock := filepath.Join(dir, u.cfg.Driver+"-"+u.cfg.ID)
	var conn net.Conn
	for end := time.Now().Add(2 * time.Minute); conn == nil; {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-over:
			return errors.New(said.reason())
		case <-time.After(200 * time.Millisecond):
		}
		if c, err := net.Dial("unix", sock); err == nil {
			conn = c
		} else if time.Now().After(end) {
			return errors.New(cmp.Or(said.reason(), "the UPS does not answer"))
		}
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	u.mu.Lock()
	u.vars, u.cmds = map[string]string{}, map[string]bool{}
	u.mu.Unlock()
	defer func() { u.mu.Lock(); u.conn = nil; u.mu.Unlock() }()
	if _, err := conn.Write([]byte("DUMPALL\n")); err != nil {
		return err
	}
	go func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-over:
				return
			case <-t.C:
				conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
				if _, err := conn.Write([]byte("PING\n")); err != nil {
					return
				}
			}
		}
	}()
	full, fresh := false, false
	in := bufio.NewScanner(conn)
	for {
		conn.SetReadDeadline(time.Now().Add(45 * time.Second))
		if !in.Scan() {
			select {
			case <-over:
			case <-time.After(300 * time.Millisecond):
			}
			if in.Err() == nil {
				return errors.New(cmp.Or(said.reason(), "the driver of the UPS ended"))
			}
			return errors.New("the driver of the UPS does not answer")
		}
		f := words(in.Text())
		if len(f) == 0 {
			continue
		}
		u.mu.Lock()
		switch {
		case f[0] == "SETINFO" && len(f) >= 3:
			u.vars[f[1]] = f[2]
		case f[0] == "DELINFO" && len(f) >= 2:
			delete(u.vars, f[1])
		case f[0] == "ADDCMD" && len(f) >= 2:
			u.cmds[f[1]] = true
		case f[0] == "DELCMD" && len(f) >= 2:
			delete(u.cmds, f[1])
		case f[0] == "TRACKING" && len(f) >= 3:
			if ch := u.waiting[f[1]]; ch != nil {
				ch <- f[2]
				delete(u.waiting, f[1])
			}
		case f[0] == "DATAOK":
			fresh = true
		case f[0] == "DATASTALE":
			fresh = false
		case f[0] == "DUMPDONE":
			full, u.conn = true, conn
		}
		ready := full && u.vars["ups.status"] != "" && u.vars["ups.status"] != "WAIT"
		u.mu.Unlock()
		if !full || f[0] != "DUMPDONE" && f[0] != "DATAOK" && f[0] != "DATASTALE" && f[len(f)-1] != "quiet" && (len(f) < 2 || f[1] != "ups.status" && f[1] != "input.voltage") {
			continue
		}
		if fresh && ready {
			u.state(true, "")
		} else {
			u.state(false, "the UPS does not answer")
		}
	}
}

// words splits a line of the driver. Values are in quotes, with a backslash before special characters.
func words(s string) (out []string) {
	var b strings.Builder
	in, quoted := false, false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\' && i+1 < len(s):
			i++
			b.WriteByte(s[i])
			in = true
		case c == '"':
			quoted, in = !quoted, true
		case c == ' ' && !quoted:
			if in {
				out = append(out, strings.ToValidUTF8(b.String(), ""))
				b.Reset()
				in = false
			}
		default:
			b.WriteByte(c)
			in = true
		}
	}
	if in {
		out = append(out, strings.ToValidUTF8(b.String(), ""))
	}
	return out
}

// tail keeps the last lines that a driver wrote.
type tail struct {
	mu sync.Mutex
	b  []byte
}

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.b = append(t.b, b...); len(t.b) > 8192 {
		t.b = slices.Clone(t.b[len(t.b)-4096:])
	}
	return len(b), nil
}

// reason says in plain words why a driver ended.
func (t *tail) reason() string {
	t.mu.Lock()
	s := string(t.b)
	t.mu.Unlock()
	low := strings.ToLower(s)
	has := func(l ...string) bool {
		return slices.ContainsFunc(l, func(x string) bool { return strings.Contains(low, x) })
	}
	switch {
	case has("no matching", "no appropriate hid device", "no supported devices found", "can't open usb"):
		return "the UPS is not plugged in, or something else is using it"
	case has("no supported device detected", "unknown mibs value", "can't autodetect", "mib autodetection"):
		return "the device does not answer over SNMP as a UPS. Check its address and the sign-in"
	case has("insufficient permissions", "access denied", "permission denied"):
		return "this machine may not use the UPS"
	}
	last := ""
	for l := range strings.Lines(s) {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "upsnotify:") && !strings.HasPrefix(l, "Network UPS Tools") && !strings.HasPrefix(l, "WARNING") {
			last = l
		}
	}
	if last == "" {
		return "the driver of the UPS ended"
	}
	return "the driver of the UPS ended: " + last
}
