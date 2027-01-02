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
// VirtIO drive. To prepare it, it runs in its VM as before, gets the
// drivers, and tries them with a small extra drive. Then the VM is changed.

const virtioJob = "virtio"

var errProfileVM = errors.New("this VM comes from a profile. Change it there")

//go:embed data/virtio.ps1
var virtioScript string

// sataDrives counts the drives of the VM that could use VirtIO.
func (r *ClientVM) sataDrives() (n int) {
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
	id, found := s.pathSystem(w, r)
	if !found {
		return
	}
	err := func() error {
		v, sys := s.store.Get().client(id.Client).vm(id.VM), s.system(id)
		if v == nil || sys == nil || sys.Linux {
			return errors.New("the Windows in this VM has no agent yet. Get it on the Software page")
		}
		if v.sataDrives() == 0 {
			return errors.New("the drives of this VM use VirtIO already")
		} else if v.Profile {
			return errProfileVM
		}
		if sys.VirtIO {
			s.events.add(id.about(r.Context()), id.Client, "VM drives changed to VirtIO", s.useVirtIO(id))
			return nil
		}
		if s.win.get(id) == nil || s.hub.get(id.Client) == nil {
			return errors.New("start this VM first, with its drive on SATA")
		}
		if ref, _ := s.virtio(); ref == nil {
			return errNoVirtIO
		}
		if slices.ContainsFunc(sys.Jobs, func(r *WinRecord) bool { return r.open() && r.Job.Builtin == virtioJob }) {
			return errors.New("this is already running")
		}
		return s.queueWindows(r.Context(), []sysID{id}, "Prepare for VirtIO", proto.WinJob{Kind: proto.WinCommand, Builtin: virtioJob, VirtIO: true, Minutes: 30})
	}()
	if err != nil {
		httpError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) testDrive(ctx context.Context, id sysID, on bool) error {
	name := "Add a VirtIO test drive"
	if !on {
		name = "Remove the VirtIO test drive"
	}
	return s.command(id.about(ctx), id.Client, name, proto.CmdVMTestDrive, proto.VMTestDrive{VM: id.VM, On: on}, 40*time.Second)
}

func (s *Server) virtioPrepared(id sysID, ok bool) {
	s.testDrive(s.ctx, id, false)
	if ok {
		s.events.add(id.about(s.ctx), id.Client, "VM drives changed to VirtIO. This counts from the next start of the VM", s.useVirtIO(id))
	}
}

// useVirtIO changes the drives of the VM. It counts from its next start.
func (s *Server) useVirtIO(id sysID) error {
	return s.store.Update(func(st *State) error {
		c := st.client(id.Client)
		if c == nil || c.vm(id.VM) == nil {
			return errors.New("the VM was removed")
		}
		v := c.vm(id.VM)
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
