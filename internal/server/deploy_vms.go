package server

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Deploying a VM profile to many clients: each gets the VM, its own copy of the
// root image, and starts it.

// trial is a copy of a client. What is set in it goes nowhere.
func (s *Server) trial(c *Client) *Client {
	x := *c
	x.MoreVMs, x.Containers = nil, slices.Clone(c.Containers)
	for _, v := range c.MoreVMs {
		y := *v
		x.MoreVMs = append(x.MoreVMs, &y)
	}
	return &x
}

func (s *Server) deployPlan(st *State, c *Client, r *bulkRequest) (string, error) {
	vm := strings.TrimPrefix(r.Choice, choiceVM)
	p := st.profile(vm)
	disk := ""
	for _, d := range p.Config.Disks {
		if d.Kind != proto.DiskClone {
			continue
		}
		if x := st.image(d.Image); x == nil || x.newest() == nil {
			return "", errors.New("the root image is not ready")
		}
		k := st.copyOf(c.ID, vm, d.ID)
		switch {
		case k == nil || k.State != imageReady:
			disk = ", with a new copy of the root image"
		case r.Fresh:
			disk = ", with a new copy of the root image. Everything in its old one is lost"
		default:
			disk = ", with the disk that it has already"
		}
	}
	a := s.hub.get(c.ID)
	switch {
	case a == nil && s.win.get(c.ID) != nil:
		if c.Windows.running() != nil {
			return "", errors.New("a job is running on this PC")
		}
		return "Restarts into the hypervisor and starts the VM" + disk, nil
	case a == nil && r.Wake:
		return "Gets a signal to turn on and starts the VM" + disk, nil
	case a == nil:
		return "", errors.New("it is not connected")
	}
	if err := a.occupied(); err != nil {
		return "", err
	}
	if a.mode != proto.ModeHypervisor {
		return "Restarts into the hypervisor and starts the VM" + disk, nil
	}
	if here := a.runs(vm) != nil; here || a.vmRuns() && !c.Several {
		if here && !r.Fresh {
			return "Runs this VM already", nil
		}
		if here {
			return "The VM shuts down, then it starts again" + disk, nil
		}
		return "The VM that runs now shuts down, then this one starts" + disk, nil
	}
	return "Starts the VM" + disk, nil
}

// deployOne does it for a client that runs the hypervisor. For others, done is
// false and they have to restart first.
func (s *Server) deployOne(ctx context.Context, c *Client, a *agentConn, r *bulkRequest, step func(string)) (done bool, err error) {
	vm := strings.TrimPrefix(r.Choice, choiceVM)
	here := a != nil && a.mode == proto.ModeHypervisor
	if here {
		if err := a.occupied(); err != nil {
			return false, err
		}
		if a.runs(vm) != nil && !r.Fresh {
			step("It runs this VM already")
			return true, nil
		}
		var only []string
		if c.Several { // the others go on
			only = []string{vm}
		}
		if a.vmRuns() {
			if err := s.vmDown(ctx, c.ID, r.Force, step, only...); err != nil {
				return false, err
			}
		}
	}
	if r.Fresh {
		step("Deleting its old copy")
		if _, err := s.freshCopies(func(k *DiskCopy) bool { return k.Client == c.ID && k.VM == vm }); err != nil {
			return false, err
		}
	}
	if !here {
		return false, nil // it starts the VM by itself, because that is set
	}
	step("Starting the VM")
	if err := s.startVMByID(ctx, c.ID, vm); err != nil {
		return false, err
	}
	step("VM started")
	if x := s.store.Get().client(c.ID); x != nil && x.copying() {
		step("Its disk is being copied, the VM starts after that")
	}
	return true, nil
}
