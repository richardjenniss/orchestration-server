package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Local does for the server's own drives what the agent does on a client: tests,
// scans, backups, restores and shares. It has no VMs.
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
}

func NewLocal(runDir string, h LocalHooks) (*Local, error) {
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return nil, err
	}
	a := newAgent(Boot{Mode: proto.ModeHypervisor}, runDir, filepath.Join(runDir, "no-screen"), http.DefaultClient)
	l := &Local{a: a, changed: a.vm.changed, Definitions: h.Definitions, trace: h.Trace}
	a.local = l
	a.shares.mount, a.shares.samba = h.Mount, h.Samba
	return l, nil
}

// Run keeps the shares going until ctx ends.
func (l *Local) Run(ctx context.Context) {
	l.a.shares.clearOld()
	go reports.Run(ctx, func(t *proto.Trace) error { l.trace(t); return nil })
	l.a.shares.loop(ctx)
}

// Do carries out a command in the form that clients get.
func (l *Local) Do(ctx context.Context, name string, data json.RawMessage) (json.RawMessage, error) {
	return l.a.answer(ctx, proto.Message{Type: proto.MsgCommand, Name: name, Data: data})
}

// Status is what a client would report. The load of the machine is not in it.
func (l *Local) Status() proto.Status {
	return proto.Status{Job: l.a.jobs.status(), Shares: l.a.shares.status(), NetTest: l.a.nets.status(), VM: proto.VMStatus{State: proto.VMStopped}}
}

// Changed gets a value when something in the status has changed.
func (l *Local) Changed() <-chan struct{} { return l.changed }

// Rescanned gets a value when a job changed the partitions of a drive.
func (l *Local) Rescanned() <-chan struct{} { return l.a.rescan }
