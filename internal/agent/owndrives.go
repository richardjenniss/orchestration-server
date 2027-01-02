package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Local does for the server itself what the agent does on a client: tests, scans,
// backups, restores and shares of its own drives, and its own VMs.
type Local struct {
	a       *Agent
	changed chan struct{}
	// Definitions puts ClamAV's files into a folder.
	Definitions func(ctx context.Context, dir string) error
	trace       func(*proto.Trace)
}

// LocalHooks are what the server does differently from a client.
type LocalHooks struct {
	Definitions func(ctx context.Context, dir string) error
	// Mount returns the folder of a partition that the server has mounted
	// already, or an empty one.
	Mount func(p proto.Partition, write bool) (dir string, done func(), err error)
	// Samba adds these sections to the server's own configuration.
	Samba func(ctx context.Context, sections string, guests bool, closed []string) error
	// Trace gets the commands of jobs, for the task list.
	Trace func(*proto.Trace)
	// Server is the address at which the server reaches itself, and Token the key
	// of its own client. VMs need them for the console, files and installations.
	Server, Token string
	// Fingerprint is that of the server's certificate, which a restored backup changes.
	Fingerprint func() string
	// Adapters are the network adapters that the server itself uses. The first is
	// that of the client network, whose bridge is HostBridge.
	Adapters func() []string
}

func NewLocal(runDir string, h LocalHooks) (*Local, error) {
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return nil, err
	}
	client := http.DefaultClient
	if h.Fingerprint != nil {
		client = pinned(h.Fingerprint)
	}
	a := newAgent(Boot{Mode: proto.ModeHypervisor, Server: h.Server, Token: h.Token}, runDir, filepath.Join(runDir, "no-screen"), client)
	l := &Local{a: a, changed: a.vm.changed, Definitions: h.Definitions, trace: h.Trace}
	a.local = l
	// VMs of the server have no monitor, which is the server's own screen.
	a.vm.tty, a.vm.monitorSize, a.vm.own, a.vm.adapters = "", nil, true, h.Adapters
	a.shares.mount, a.shares.samba = h.Mount, h.Samba
	return l, nil
}

// Recover finds the VMs that kept running while the server's program restarted.
// Status is not right before that.
func (l *Local) Recover() { l.a.vms.recover() }

// Run keeps the shares and VMs going until ctx ends.
func (l *Local) Run(ctx context.Context) {
	l.a.life = ctx
	l.a.shares.clearOld()
	go l.a.vms.loop(ctx)
	go reports.Run(ctx, func(t *proto.Trace) error { l.trace(t); return nil })
	l.a.shares.loop(ctx)
}

// Do carries out a command in the form that clients get.
func (l *Local) Do(ctx context.Context, name string, data json.RawMessage) (json.RawMessage, error) {
	return l.a.answer(ctx, proto.Message{Type: proto.MsgCommand, Name: name, Data: data})
}

// Status is what a client would report.
func (l *Local) Status() proto.Status {
	a := l.a
	st := proto.Status{Host: a.stats.host(), Job: a.jobs.status(), Shares: a.shares.status(), NetTest: a.nets.status(), Install: a.vm.installStatus()}
	a.vms.fill(&st)
	return st
}

// Stores returns what the server has to save for its VMs before it looks at the next Status.
func (l *Local) Stores() (out []*proto.VMStore) {
	for _, v := range l.a.vms.all() {
		if x := v.takeStore(); x != nil {
			out = append(out, x)
		}
	}
	return out
}

// Changed gets a value when something in the status has changed.
func (l *Local) Changed() <-chan struct{} { return l.changed }

// Rescanned gets a value when a job changed the partitions of a drive.
func (l *Local) Rescanned() <-chan struct{} { return l.a.rescan }
