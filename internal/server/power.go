package server

import (
	"context"
	"errors"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Restarts and shutdowns that first wait for VMs. They can take minutes, so they
// run in the background as a task, which the administrator can stop.

// aboutVM, aboutCT and aboutService name what a task is about, see Task.Guest.
func aboutVM(id string) string      { return "vm:" + id }
func aboutCT(id string) string      { return "ct:" + id }
func aboutService(id string) string { return "svc:" + id }

// about says that the tasks begun with ctx are about one VM, container or service.
func about(ctx context.Context, guest string) context.Context {
	o := originOf(ctx)
	o.guest = guest
	return context.WithValue(ctx, originKey{}, o)
}

var errLeaving = errors.New("a restart or shutdown is already under way. The task list shows how it goes")

// inBackground runs f as a task of a client and returns the task's ID. Of two
// with the same key, the second one is refused.
func (s *Server) inBackground(from context.Context, id int, key vmKey, what string, f func(ctx context.Context, step func(string)) error) (string, error) {
	if _, busy := s.leaving.LoadOrStore(key, true); busy {
		return "", errLeaving
	}
	ctx, cancel := context.WithCancel(values(s.ctx, from))
	ctx, t := s.events.begin(ctx, id, what)
	t.stopWith(cancel)
	go func() {
		defer cancel()
		defer s.leaving.Delete(key)
		err := f(ctx, func(x string) { t.progress(0, x) })
		if err != nil && ctx.Err() != nil && s.ctx.Err() == nil {
			err = errCanceledTask
		}
		t.end(err)
	}()
	return t.id, nil
}

// restartVM shuts a VM down properly and starts it again.
func (s *Server) restartVM(ctx context.Context, id int, vm string) (string, error) {
	c, a := s.store.Get().client(id), s.hub.get(id)
	switch {
	case c.vm(vm) == nil:
		return "", errors.New("that VM does not exist any more")
	case a == nil:
		return "", errOffline
	case s.held(id):
		return "", errHeld // it could not start again
	case a.runs(vm) == nil:
		return "", errors.New("the VM is not running")
	}
	return s.inBackground(about(ctx, aboutVM(vm)), id, vmKey{id, vm}, c.vmTask("Restart VM", vm), func(ctx context.Context, step func(string)) error {
		if err := s.vmDown(ctx, id, false, step, vm); err != nil {
			return err
		}
		step("Starting the VM")
		return s.startVMByID(ctx, id, vm)
	})
}

// powerClient restarts a client or turns it off, after its VMs have shut down.
// Only with force, a VM that takes too long is stopped.
func (s *Server) powerClient(ctx context.Context, id int, restart, force bool) (string, error) {
	a := s.hub.get(id)
	if a == nil {
		return "", errOffline
	}
	if s.held(id) {
		return "", errHeld
	}
	if err := a.occupied(); err != nil {
		return "", err
	}
	if err := s.lending(id); err != nil && !force {
		return "", err
	}
	what := "Shut down client"
	if restart {
		what = "Restart client"
	}
	return s.inBackground(ctx, id, vmKey{id, "-"}, what, func(ctx context.Context, step func(string)) error {
		if a.mode == proto.ModeHypervisor && len(a.running()) > 0 {
			if err := s.vmDown(ctx, id, force, step); err != nil {
				return err
			}
		}
		if restart {
			step("Restarting")
			return s.command(ctx, id, "Restart", proto.CmdReboot, nil, 30*time.Second)
		}
		step("Turning off")
		return s.command(ctx, id, "Turn off", proto.CmdPowerOff, nil, 30*time.Second)
	})
}
