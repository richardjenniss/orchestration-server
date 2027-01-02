package server

import (
	"errors"
	"net/http"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Canceling an installation is possible at every stage:
//
//	waiting      nothing was erased, and nothing changes
//	installing   Setup stops. The drive has no working system any more
//	starting     the server stops waiting, and our Linux starts next time
//	finishing    the step that runs is finished, and the others are left out

// cancelDeploy changes the records. What has to happen on the client follows.
func (c *Client) cancelDeploy() error {
	d := c.Deploy
	if d == nil || d.Stage != DeployWaiting && d.Stage != DeployInstalling && d.Stage != DeployStarting && d.Stage != DeployFinishing {
		return errors.New("no installation is under way on this client")
	}
	d.At = d.Stage
	d.Erased = d.At != DeployWaiting && !(d.At == DeployInstalling && d.Paused)
	if !d.Erased {
		*c.system(d.target()) = d.Before
	}
	d.stage(DeployCanceled)
	d.Linux.forget()
	d.Server, d.Paused = nil, false
	switch d.At {
	case DeployInstalling, DeployStarting:
		if d.Erased && c.startsLocally() {
			c.Orchestration, c.Next = OrchHypervisor, nil
		}
		if d.At == DeployStarting && d.VM != nil {
			if r := c.vm(d.vmID()); r != nil {
				r.Config.AutoStart = false
			}
		}
	case DeployFinishing:
		w := c.win(d.target())
		if w == nil {
			break
		}
		for _, r := range w.Jobs {
			if r.Deploy != d.ID || !r.open() {
				continue
			}
			r.Last = true
			if r.Status.State == proto.JobWaiting {
				r.Status.State, r.Finished = proto.JobCanceled, time.Now()
			}
		}
		w.forgetSetup()
	}
	return nil
}

func (s *Server) handleCancelDeploy(w http.ResponseWriter, r *http.Request) {
	id, found := s.pathClient(w, r)
	if !found {
		return
	}
	// The administrator confirmed what happens at this stage, which may have passed.
	seen := r.URL.Query().Get("stage")
	var d Deploy
	if err := s.store.Update(func(st *State) error {
		c := st.client(id)
		if c == nil {
			return errors.New("no such client")
		}
		if c.Deploy != nil && seen != "" && c.Deploy.Stage != seen {
			return errors.New("the installation has just gone on to its next step. Look at it again")
		}
		if err := c.cancelDeploy(); err != nil {
			return err
		}
		d = *c.Deploy
		return nil
	}); err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	s.changed()
	s.events.add(r.Context(), id, d.system()+" installation canceled", nil)
	s.endDeploy(id)
	switch {
	case d.At == DeployInstalling && !d.netboot(), d.At == DeployStarting && d.VM != nil:
		if s.hub.get(id) != nil { // otherwise stopCanceled does it later
			vm := proto.InstallVM
			if d.At == DeployStarting {
				vm = d.vmID()
			}
			go s.vmCommand(r.Context(), id, vm, "Stop "+d.system()+" Setup", proto.CmdVMStop)
		}
	case d.At == DeployStarting && s.windowsOnline(id):
		go s.windowsPower(r.Context(), pcOf(id), true, true)
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// stopCanceled stops a Setup that the client still runs, because it was not
// connected or just starting when the installation was canceled.
func (s *Server) stopCanceled(id int, in *proto.InstallStatus) {
	if in == nil || in.State != proto.InstallRunning {
		return
	}
	c := s.store.Get().client(id)
	if c == nil || c.Deploy == nil || c.Deploy.ID != in.ID || c.Deploy.Stage != DeployCanceled || time.Since(c.Deploy.Changed) < 5*time.Second || !s.stopping.take(id, randomHex(4)) {
		return
	}
	go func() {
		defer s.stopping.drop(id)
		s.vmCommand(s.ctx, id, proto.InstallVM, "Stop "+c.Deploy.system()+" Setup", proto.CmdVMStop)
	}()
}
