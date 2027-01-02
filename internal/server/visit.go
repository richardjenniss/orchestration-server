package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// A scheduled job visits a client: it turns the client on or restarts it into
// the hypervisor if necessary, shuts its VMs down, works with the drives, and
// leaves everything as it was. While a visit lasts, the client is held, so that
// nothing else starts its VM or sends it back.

// Visit is what has to be undone in the end. It is saved with the run.
type Visit struct {
	Woke bool     `json:"woke,omitempty"` // it was off
	VMs  []string `json:"vms,omitempty"`  // the VMs that were shut down. Empty is the first one
	// Older versions could only have one.
	StoppedVM bool   `json:"stoppedVm,omitempty"`
	VM        string `json:"vm,omitempty"`
	// The containers that were stopped and do not run again yet.
	Containers []string `json:"containers,omitempty"`
	Left       bool     `json:"left,omitempty"` // the visit is over
}

type holds struct {
	mu sync.Mutex
	m  map[int]string // client: who holds it
}

func (h *holds) take(id int, who string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if x := h.m[id]; x != "" && x != who {
		return false
	}
	if h.m == nil {
		h.m = map[int]string{}
	}
	h.m[id] = who
	return true
}

func (h *holds) drop(id int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.m, id)
}

func (h *holds) by(id int) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.m[id]
}

// held says whether a scheduled job uses the client now.
func (s *Server) held(id int) bool { return s.visits.by(id) != "" }

// heldFor is held for the start of a VM. A scan of some drives doesn't hold up a
// VM that has none of them.
func (s *Server) heldFor(id int, cfg *proto.VMConfig) bool {
	by := s.visits.by(id)
	if by == "" {
		return false
	}
	st := s.store.Get()
	if r := st.run(by); r != nil && r.Plan != nil && len(r.Plan.OnlyDrives) > 0 {
		return slices.ContainsFunc(st.client(id).drivesIn(cfg), func(p string) bool { return slices.Contains(r.Plan.OnlyDrives, p) })
	}
	return true
}

var errHeld = errors.New("a scheduled job uses this client now. Wait for it or cancel it under Schedules")

// Limits of a visit. Variables, so that tests don't take hours.
var (
	visitPoll     = 2 * time.Second
	wakeLimit     = 10 * time.Minute
	vmStopLimit   = 10 * time.Minute
	ctStopLimit   = time.Minute // after the client said that it has ended
	visitBusy     = 4 * time.Hour
	lostLimit     = 30 * time.Minute // a client that stopped answering during a job
	intoHypLimit  = time.Hour        // Windows may install updates while it restarts
	wakeAgainTime = time.Minute
)

// wait looks again and again until f is done, gives up, or time is over.
func (s *Server) wait(ctx context.Context, limit time.Duration, late error, f func() (bool, error)) error {
	end := time.Now().Add(limit)
	for {
		if done, err := f(); done || err != nil {
			return err
		}
		if time.Now().After(end) {
			return late
		}
		select {
		case <-ctx.Done():
			return errRunCanceled
		case <-time.After(visitPoll):
		}
	}
}

var errRunCanceled = errors.New("canceled")

type visitOptions struct {
	wake   bool
	signed time.Duration // how long to wait for people to sign out
	note   func(string)  // what it waits for, for the web interface
}

// signedIn lists who uses the Windows or Linux of a client, also in its VM.
func (s *Server) signedIn(id int) []string {
	if c := s.win.pc(id); c != nil {
		if st := c.last(); st != nil {
			return st.Users
		}
	}
	return nil
}

func (s *Server) waitSignedOut(ctx context.Context, id int, o visitOptions) error {
	return s.wait(ctx, o.signed, fmt.Errorf("somebody was still signed in after %s", durationText(o.signed)), func() (bool, error) {
		l := s.signedIn(id)
		if len(l) > 0 {
			o.note("Waits until nobody is signed in (" + strings.Join(l, ", ") + ")")
		}
		return len(l) == 0, nil
	})
}

func durationText(d time.Duration) string {
	if d >= time.Hour {
		return fmt.Sprintf("%d hours", int(d.Hours()))
	}
	return fmt.Sprintf("%d minutes", int(d.Minutes()))
}

// arrive brings a client into our Linux with no VM running. It can be called
// again after a restart of this server. save keeps v.
func (s *Server) arrive(ctx context.Context, id int, v *Visit, save func(), o visitOptions) error {
	if err := s.reach(ctx, id, v, save, o); err != nil {
		return err
	}
	return s.freeDrives(ctx, id, v, save, o)
}

// awaitIdle waits for other work on the client. Its VM can run.
func (s *Server) awaitIdle(ctx context.Context, id int, o visitOptions) error {
	return s.wait(ctx, visitBusy, errors.New("the client was busy for hours"), func() (bool, error) {
		a := s.hub.get(id)
		if a == nil {
			return false, nil
		}
		a.mu.Lock()
		known := a.status != nil
		a.mu.Unlock()
		if a.mode == proto.ModeStorage {
			return false, errors.New("the client runs as iSCSI storage, so it has no VM")
		}
		err := s.busyWith(id, false)
		if err != nil {
			o.note("Waits, because " + err.Error())
		}
		return known && err == nil, nil
	})
}

// reach brings a client into our Linux. Its VM goes on if it runs there.
func (s *Server) reach(ctx context.Context, id int, v *Visit, save func(), o visitOptions) error {
	c := s.store.Get().client(id)
	if c == nil {
		return errors.New("the client was deleted")
	}
	if s.hub.get(id) == nil && !s.windowsOnline(id) {
		// After a restart of this server its clients need a moment to come back.
		s.wait(ctx, min(20*time.Second, wakeLimit), nil, func() (bool, error) { return s.hub.get(id) != nil || s.windowsOnline(id), nil })
	}
	if s.hub.get(id) == nil && !s.windowsOnline(id) {
		if !o.wake && !v.Woke {
			return errors.New("the client is off")
		}
		if err := s.wakeIntoHypervisor(ctx, id, v, save, o); err != nil {
			return err
		}
	}
	if s.hub.get(id) == nil {
		if err := s.waitSignedOut(ctx, id, o); err != nil {
			return err
		}
		if err := s.leaveSystem(ctx, id, o); err != nil {
			return err
		}
	}
	return s.awaitIdle(ctx, id, o)
}

func (s *Server) wakeIntoHypervisor(ctx context.Context, id int, v *Visit, save func(), o visitOptions) error {
	err := s.store.Update(func(st *State) error {
		c := st.client(id)
		if c == nil {
			return errors.New("the client was deleted")
		}
		if c.Next == nil && c.Orchestration != OrchHypervisor {
			return c.setNext(OrchHypervisor)
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.changed()
	v.Woke = true
	save()
	o.note("Turning the client on")
	last := time.Time{}
	late := errors.New("the client is off and could not be turned on. Wake-on-LAN must be allowed in its BIOS setup")
	err = s.wait(ctx, wakeLimit, late, func() (bool, error) {
		if time.Since(last) > wakeAgainTime {
			last = time.Now()
			st := s.store.Get()
			c := st.client(id)
			if c == nil {
				return false, errors.New("the client was deleted")
			}
			_, err := s.wake(ctx, c)
			if err != nil {
				return false, fmt.Errorf("the client could not be turned on: %w", err)
			}
		}
		return s.hub.get(id) != nil || s.windowsOnline(id), nil
	})
	if err != nil {
		v.Woke = false // nothing to turn off
		save()
		s.dropNext(id)
	}
	return err
}

// dropNext removes a choice for the next start that was not used.
func (s *Server) dropNext(id int) {
	s.store.Update(func(st *State) error {
		if c := st.client(id); c != nil && c.Next != nil && c.Next.Choice == OrchHypervisor {
			c.Next = nil
		}
		return nil
	})
	s.changed()
}

// leaveSystem restarts a PC from its own Windows or Linux into the hypervisor.
// Client.Back leads it back later.
func (s *Server) leaveSystem(ctx context.Context, id int, o visitOptions) error {
	name := s.runs(id)
	err := s.store.Update(func(st *State) error {
		c := st.client(id)
		switch {
		case c == nil:
			return errors.New("the client was deleted")
		case c.Waiting != nil:
			return errors.New("a backup or restore already waits for this PC to restart")
		case c.Deploy != nil && (c.Deploy.Stage == DeployStarting || c.Deploy.Stage == DeployFinishing):
			return errors.New(name + " is still being set up on this PC")
		}
		back := c.wayBack()
		if c.Back != nil {
			back = c.Back.Choice
		}
		if err := c.setNext(OrchHypervisor); err != nil {
			return err
		}
		c.Back = nil
		if back != "" && back != OrchHypervisor {
			c.Back = &WayBack{Choice: back}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.changed()
	o.note("Restarting into the hypervisor")
	asked := time.Now()
	if err = s.windowsPower(ctx, pcOf(id), true, false); err == nil {
		err = s.wait(ctx, intoHypLimit, errors.New("the PC did not start the hypervisor within an hour"), func() (bool, error) {
			if s.hub.get(id) != nil {
				return true, nil
			}
			if w := s.win.pc(id); w != nil {
				if st := w.last(); st != nil && time.Now().Add(-time.Duration(st.UptimeSec)*time.Second).After(asked.Add(5*time.Second)) {
					return false, errors.New("the PC started " + name + " again instead of the hypervisor. Its BIOS must start from the network or the iPXE drive first")
				}
				if time.Since(asked) > restartLimit {
					return false, errors.New(name + " did not restart")
				}
			}
			return false, nil
		})
	}
	if err != nil && s.hub.get(id) == nil {
		s.dropNext(id)
		s.store.Update(func(st *State) error {
			if c := st.client(id); c != nil {
				c.Back = nil
			}
			return nil
		})
	}
	return err
}

func (c *Client) containers() []*ClientCT {
	if c == nil {
		return nil
	}
	return c.Containers
}

// pauseContainer stops a container if it runs. resumeContainer starts it again.
func (s *Server) pauseContainer(ctx context.Context, id int, ct string, v *Visit, save func(), o visitOptions) error {
	x := s.store.Get().client(id).container(ct)
	if x == nil || !s.runsCT(id, ct) {
		return nil
	}
	o.note("Stopping the container " + x.Name)
	if !slices.Contains(v.Containers, ct) {
		v.Containers = append(slices.Clone(v.Containers), ct)
		save()
	}
	err := s.stopContainer(ctx, id, ct, false)
	if err == nil {
		err = s.wait(ctx, ctStopLimit, errors.New("it did not stop"), func() (bool, error) { return !s.runsCT(id, ct), nil })
	}
	if err != nil && !errors.Is(err, errRunCanceled) {
		err = fmt.Errorf("the container %s could not be stopped: %w", x.Name, err)
	}
	return err
}

func (s *Server) resumeContainer(ctx context.Context, id int, ct string, v *Visit, save func()) {
	if !slices.Contains(v.Containers, ct) || s.hub.get(id) == nil {
		return // giveBack tries again
	}
	if x := s.store.Get().client(id).container(ct); x != nil && !s.runsCT(id, ct) && s.runContainer(ctx, id, ct) != nil {
		return
	}
	v.Containers = slices.DeleteFunc(slices.Clone(v.Containers), func(x string) bool { return x == ct })
	save()
}

// freeDrives waits for other work on the client and shuts its VMs down.
func (s *Server) freeDrives(ctx context.Context, id int, v *Visit, save func(), o visitOptions) error {
	asked := map[string]time.Time{}
	return s.wait(ctx, visitBusy, errors.New("the client was busy for hours"), func() (bool, error) {
		a := s.hub.get(id)
		if a == nil {
			return false, nil
		}
		a.mu.Lock()
		st := a.status
		a.mu.Unlock()
		switch {
		case st == nil:
			return false, nil
		case a.mode == proto.ModeStorage:
			return false, errors.New("the client runs as iSCSI storage, so its drives are not free")
		case len(st.Running()) == 0:
			err := s.busyWith(id, true)
			if err != nil {
				o.note("Waits, because " + err.Error())
				return false, nil
			}
			// A container with its disk in a file on a drive keeps that drive busy.
			for _, x := range s.store.Get().client(id).containers() {
				if x.Config.Disk.Kind == proto.DiskLocal {
					if err := s.pauseContainer(ctx, id, x.ID, v, save, o); err != nil {
						return false, err
					}
				}
			}
			return true, nil
		case st.Install != nil && st.Install.State == proto.InstallRunning:
			o.note("Waits for the Windows installation")
			return false, nil
		}
		for _, x := range st.Running() {
			if x.State == proto.VMPaused && asked[x.VMID].IsZero() {
				return false, errors.New("a VM is paused, so it can't be shut down")
			}
		}
		if len(asked) == 0 {
			if err := s.waitSignedOut(ctx, id, o); err != nil {
				return false, err
			}
			o.note("Shutting down the VM")
		}
		for _, x := range st.Running() {
			vms := slices.DeleteFunc(slices.Clone(v.VMs), func(y string) bool { return y == x.VMID })
			if at := asked[x.VMID]; at.IsZero() {
				if err := s.vmCommand(ctx, id, x.VMID, "Shut down VM", proto.CmdVMShutdown); err != nil {
					return false, err
				}
				asked[x.VMID], v.VMs = time.Now(), append(vms, x.VMID)
				save()
			} else if time.Since(at) > vmStopLimit {
				v.VMs = vms // it still runs
				save()
				return false, fmt.Errorf("the VM did not shut down within %s", durationText(vmStopLimit))
			}
		}
		return false, nil
	})
}

// giveBack puts a client back into the state from before the visit.
func (s *Server) giveBack(ctx context.Context, id int, v *Visit, save func()) {
	if v.Left {
		return
	}
	v.Left = true
	save()
	s.visits.drop(id)
	c, online := s.store.Get().client(id), s.hub.get(id) != nil
	switch {
	case c == nil:
	case v.Woke:
		if online {
			if err := s.busy(id); err != nil {
				s.events.add(ctx, id, "Turn the client off again", err)
				return
			}
			s.store.Update(func(st *State) error {
				if c := st.client(id); c != nil {
					c.Back = nil
				}
				return nil
			})
			s.command(ctx, id, "Power off client", proto.CmdPowerOff, nil, 30*time.Second)
		} else if s.windowsOnline(id) && len(s.signedIn(id)) == 0 {
			s.windowsPower(ctx, pcOf(id), false, false)
		}
	case c.Back != nil && online:
		s.goBack(id, nil)
	case online:
		if v.StoppedVM {
			s.startVMByID(ctx, id, v.VM)
		}
		for _, vm := range v.VMs {
			s.startVMByID(ctx, id, vm)
		}
		for _, ct := range slices.Clone(v.Containers) {
			s.resumeContainer(ctx, id, ct, v, save)
		}
	}
}

// drivesOf lists a client's own drives that a scheduled job is for.
func (c *Client) drivesOf(which string) []proto.Disk {
	if c.Inventory == nil || which == DrivesNone {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(c.Inventory.Disks), func(d proto.Disk) bool {
		return d.BootDrive || d.Transport == "usb" || d.Path == "" || len(d.Partitions) == 0 || which == DrivesSystem && c.systemOn(&d) == ""
	})
}
