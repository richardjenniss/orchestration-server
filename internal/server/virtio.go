package server

import (
	"context"
	_ "embed"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// A Windows that was installed without the VirtIO drivers can't start from a
// VirtIO drive. To prepare it, it runs in the client's VM as before, gets the
// drivers, and tries them with a small extra drive. Then the VM is changed.

const virtioJob = "virtio"

var errProfileVM = errors.New("this VM comes from a profile. Change it there")

//go:embed data/virtio.ps1
var virtioScript string

// windowsVM is the VM in which the client's Windows was seen last. One that
// only ran on the machine itself belongs to the first VM.
func (c *Client) windowsVM() *vmRef {
	if c.Windows != nil && c.Windows.VM != "" {
		for _, r := range c.vms() {
			if r.Config.UUID == c.Windows.VM {
				return &r
			}
		}
	}
	return c.vm("")
}

// sataDrives counts the drives of the VM that could use VirtIO.
func (r *vmRef) sataDrives() (n int) {
	for _, d := range r.Config.Disks {
		if !d.CDROM && d.Bus != "virtio" {
			n++
		}
	}
	return n
}

// handlePrepareVirtIO starts the preparation, or only changes the VM when its
// Windows has the drivers already.
func (s *Server) handlePrepareVirtIO(w http.ResponseWriter, r *http.Request) {
	id, found := s.pathClient(w, r)
	if !found {
		return
	}
	err := func() error {
		c := s.store.Get().client(id)
		if c.Windows == nil || c.Windows.Linux {
			return errors.New("the Windows on this client has no agent yet. Get it on the Software page")
		}
		if v := c.windowsVM(); v.sataDrives() == 0 {
			return errors.New("the drives of this VM use VirtIO already")
		} else if v.Profile {
			return errProfileVM
		}
		if c.Windows.VirtIO {
			s.events.add(r.Context(), id, "VM drives changed to VirtIO", s.useVirtIO(id))
			return nil
		}
		if s.win.get(id) == nil || s.hub.get(id) == nil {
			return errors.New("start this Windows in the client's VM first, with its drive on SATA")
		}
		if ref, _ := s.virtio(); ref == nil {
			return errNoVirtIO
		}
		if slices.ContainsFunc(c.Windows.Jobs, func(r *WinRecord) bool { return r.open() && r.Job.Builtin == virtioJob }) {
			return errors.New("this is already running")
		}
		return s.queueWindows(r.Context(), []int{id}, "Prepare for VirtIO", proto.WinJob{Kind: proto.WinCommand, Builtin: virtioJob, VirtIO: true, Minutes: 30})
	}()
	if err != nil {
		httpError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) testDrive(ctx context.Context, id int, on bool) error {
	name := "Add a VirtIO test drive"
	if !on {
		name = "Remove the VirtIO test drive"
	}
	vm := ""
	if c := s.store.Get().client(id); c != nil {
		vm = c.windowsVM().ID
	}
	return s.command(ctx, id, name, proto.CmdVMTestDrive, proto.VMTestDrive{VM: vm, On: on}, 40*time.Second)
}

func (s *Server) virtioPrepared(id int, ok bool) {
	s.testDrive(s.ctx, id, false)
	if ok {
		s.events.add(s.ctx, id, "VM drives changed to VirtIO. This counts from the next start of the VM", s.useVirtIO(id))
	}
}

// useVirtIO changes the drives of the VM. It counts from its next start.
func (s *Server) useVirtIO(id int) error {
	return s.store.Update(func(st *State) error {
		c := st.client(id)
		if c == nil {
			return errors.New("the client was removed")
		}
		v := c.windowsVM()
		if v.Profile {
			return errProfileVM
		}
		for i := range v.Config.Disks {
			if !v.Config.Disks[i].CDROM {
				v.Config.Disks[i].Bus = "virtio"
			}
		}
		return nil
	})
}
