package agent

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// Host runs containers on the server itself, for its services. It is the same
// code as on a client, without VMs, a monitor and USB devices.
type Host struct{ m *ctManager }

// NewHost expects the bridge br0 (HostBridge) at the adapter with this address.
// changed is called whenever Status gives another answer.
func NewHost(mac string, changed func()) *Host {
	return &Host{&ctManager{vm: &vmSet{first: newVMManager(ctBase, mac, "")}, host: true, bootMAC: mac, notify: changed, list: map[string]*container{}, ops: map[string]*keyLock{}}}
}

// HostBridge is where the containers are plugged in.
const HostBridge = bootBridge

// Recover finds the containers that were started before. Until then they count
// as stopped.
func (h *Host) Recover() { h.m.recover() }

// Run watches the containers.
func (h *Host) Run(ctx context.Context) { h.m.loop(ctx) }

// Recovered tells which containers run that this program did not start. It can
// be asked before Recover.
func (h *Host) Recovered() []string { return h.m.left() }

func (h *Host) Start(ctx context.Context, in proto.StartCT) error    { return h.m.start(ctx, in) }
func (h *Host) Stop(ctx context.Context, id string, kill bool) error { return h.m.stop(ctx, id, kill) }
func (h *Host) Status() []proto.CTStatus                             { return h.m.status() }

// Running tells whether a container runs right now.
func (h *Host) Running(id string) bool {
	c := h.m.get(id)
	return c != nil && c.pid() != 0
}

var errNotRunning = errors.New("the container is not running")

// Script runs a shell script as root in the container. It goes in as input, so
// that what is in it shows in no list of processes. line gets the output. The
// error is what the script said after FAILED, if it did.
func (h *Host) Script(ctx context.Context, id, script string, line func(string)) error {
	c := h.m.get(id)
	if c == nil || c.pid() == 0 {
		return errNotRunning
	}
	cmd := c.attach(ctx, nil, "/bin/sh", "-s")
	cmd.Stdin, cmd.Input = strings.NewReader(script), script
	out := &lastLine{f: line}
	both := io.MultiWriter(out, later(func(b []byte) { cmd.Trace().Write(b) }))
	cmd.Stdout, cmd.Stderr = both, both
	cmd.WaitDelay = 5 * time.Second // a service that it started can keep the output open
	err := cmd.Run()
	switch {
	case err == nil || errors.Is(err, context.Canceled) && ctx.Err() == nil:
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	case out.why != "":
		return errors.New(out.why)
	case c.pid() == 0:
		return errors.New("the container stopped in the middle of it")
	}
	return errors.New("the setup in the container ended with an error: " + out.last)
}

type later func([]byte)

func (f later) Write(b []byte) (int, error) { f(b); return len(b), nil }

// Ready waits until the system in the container has started.
func (h *Host) Ready(ctx context.Context, id string, patience time.Duration) error {
	c := h.m.get(id)
	for end := time.Now().Add(patience); ; {
		if c == nil || c.pid() == 0 {
			return errNotRunning
		}
		out, _ := c.attach(trace.Off(ctx), nil, "systemctl", "is-system-running").Output()
		switch strings.TrimSpace(string(out)) {
		case "running", "degraded":
			return nil
		}
		if time.Now().After(end) {
			return errors.New("the system in the container did not start in time")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// Put writes a file for root in a running container. name is an absolute path.
func (h *Host) Put(ctx context.Context, id, name string, r io.Reader) error {
	c := h.m.get(id)
	if c == nil || c.pid() == 0 {
		return errNotRunning
	}
	cmd := c.attach(ctx, []string{"TO=" + name}, "/bin/sh", "-c", `umask 077; cat > "$TO"`)
	cmd.Stdin = r
	if out, err := cmd.CombinedOutput(); err != nil {
		if s := strings.TrimSpace(string(out)); s != "" {
			err = errors.New(s)
		}
		return err
	}
	return nil
}

// Get reads a file as root from a running container. name is an absolute path.
func (h *Host) Get(ctx context.Context, id, name string, w io.Writer) error {
	c := h.m.get(id)
	if c == nil || c.pid() == 0 {
		return errNotRunning
	}
	cmd := c.attach(ctx, nil, "/bin/cat", "--", name)
	cmd.Stdout = w
	return cmd.Run()
}

// Pipe runs a program as root in the container, without a record in the task.
func (h *Host) Pipe(ctx context.Context, id string, in io.Reader, out io.Writer, name string, args ...string) error {
	c := h.m.get(id)
	if c == nil || c.pid() == 0 {
		return errNotRunning
	}
	cmd := c.attach(trace.Off(ctx), nil, append([]string{name}, args...)...)
	cmd.Stdin, cmd.Stdout = in, out
	cmd.WaitDelay = time.Second
	return cmd.Run()
}

// Shell opens a terminal as root, see container.shell.
func (h *Host) Shell(id string) (net.Conn, error) {
	c := h.m.get(id)
	if c == nil || c.pid() == 0 {
		return nil, errNotRunning
	}
	return c.shell()
}

// CanRun says why this machine can't run containers.
func CanRun() error {
	if _, err := os.Stat("/usr/bin/lxc-start"); err != nil {
		return errors.New("this server has no LXC. Update it to the current version")
	}
	return nil
}
