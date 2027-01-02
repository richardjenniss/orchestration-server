package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// A backup or a restore needs the hypervisor. A PC that runs Windows with our
// agent is restarted into it first, does the work, and returns to Windows:
//
//  1. throughRestart saves the request, sets the next start and restarts Windows.
//  2. driveJobOnConnect starts it when the PC is back as the hypervisor.
//  3. goBack restarts the PC once the job has ended.

// driveRequest is what the administrator asked for: one of the two.
type driveRequest struct {
	Backup  *backupRequest  `json:"backup,omitempty"`
	Restore *restoreRequest `json:"restore,omitempty"`
}

// driveJob is a checked request.
type driveJob struct {
	cmd, what string
	storage   *Storage // nil when it is on a drive of the client
	write     bool
	rec       *JobRecord
	data      func(share *proto.ISOSource) any
	vmDisk    *proto.VMDiskJob // a disk of the VM in place of a drive
	tpm       *tpmBack         // for the VM after a restore
	plan      string           // of a backup: the command to offer again
	drives    []string         // of the client, that nothing else may use meanwhile
}

// WaitingJob is a request that waits for the PC to restart.
type WaitingJob struct {
	driveRequest
	ID   string    `json:"id"` // of its JobRecord, which shows it in the web interface
	Next string    `json:"next"`
	At   time.Time `json:"at"`
}

// WayBack is what a PC starts again after a backup or restore.
type WayBack struct {
	Choice string `json:"choice"`
	// A restore was not finished, so the drive can't be trusted to start.
	// Only a finished one leads back.
	Broken bool `json:"broken,omitempty"`
}

const (
	// Windows may install updates while it restarts, which can take long.
	// After this time nobody expects the restart any more.
	waitLimit = time.Hour
	// By then Windows has at least ended our agent.
	restartLimit = 10 * time.Minute
)

func (s *Server) planDriveJob(id int, r driveRequest) (*driveJob, error) {
	switch {
	case r.Backup != nil:
		return s.planBackup(id, r.Backup)
	case r.Restore != nil:
		return s.planRestore(id, r.Restore)
	}
	return nil, errors.New("nothing to do")
}

func (s *Server) startDriveJob(ctx context.Context, id int, r driveRequest) error {
	if s.held(id) {
		return errHeld
	}
	j, err := s.planDriveJob(id, r)
	if err != nil {
		return err
	}
	if s.hub.get(id) == nil && s.windowsOnline(id) {
		return s.throughRestart(ctx, id, j, r)
	}
	return s.runDriveJob(ctx, id, j, r)
}

// runDriveJob hands the job to the client, which runs the hypervisor.
func (s *Server) runDriveJob(ctx context.Context, id int, j *driveJob, r driveRequest) error {
	if s.hub.get(id) == nil {
		return errOffline
	}
	ct := j.rec.Container
	// VMs can go on beside the disk of a VM or container.
	if err := s.drivesBusy(id, j.drives); err != nil {
		what := j.rec.Kind
		if what == proto.JobBackupTest {
			what = "test of a backup"
		}
		return fmt.Errorf("%w. A %s needs the drive to itself", err, what)
	}
	back := func() {}
	if id == hostID {
		err := error(nil)
		if j.rec.Kind == proto.JobRestore {
			err = s.hostDriveFree(j.drives[0], driveWrite)
		} else if err = s.hostDriveFree(j.drives[0], driveRead); err == nil {
			back, err = s.pauseDrive(ctx, j.drives[0])
		}
		if err != nil {
			return err
		}
	}
	if err := s.desktopBusy(id); err != nil && j.rec.Kind == proto.JobRestore && len(j.drives) == 0 {
		return err
	}
	vm := ""
	if j.vmDisk != nil && ct == "" {
		vm, _, _ = splitVMDisk(j.vmDisk.Drive)
		ctx = about(ctx, aboutVM(vm))
		if j.vmDisk.VM = vm; j.rec.Kind == proto.JobRestore && s.hub.get(id).runs(vm) != nil {
			return errors.New("the VM is running. Shut it down first, because a restore needs the disk to itself")
		}
	}
	if ct != "" {
		ctx = about(ctx, aboutCT(ct))
		done, err := s.openCTDisk(id, ct, j)
		if err != nil {
			return err
		}
		defer done()
	}
	if a := s.hub.get(id); j.vmDisk != nil && ct == "" && a != nil && a.runs(vm) == nil {
		if c := s.store.Get().client(id); c != nil && !c.hasDisk(&j.vmDisk.Disk) {
			return errors.New("this disk is made when the VM starts for the first time. Start it once")
		}
		// Reserves the disk, so that no other VM writes to it.
		s.setStarting(id, true)
		defer s.setStarting(id, false)
		src, err := s.openDisks(id, vm, &proto.VMConfig{Disks: []proto.VMDisk{j.vmDisk.Disk}})
		if err != nil {
			return err
		}
		j.vmDisk.Source = src[j.vmDisk.Disk.ID]
		if j.vmDisk.Source != nil {
			j.vmDisk.Source.Prepare = nil // only for the first start of a copy
		}
		if d := j.vmDisk.Disk; d.Kind == proto.DiskClone && j.rec.Kind == proto.JobRestore {
			s.store.Update(func(st *State) error { // what comes back has its name already
				if k := st.copyOf(id, vm, d.ID); k != nil {
					k.Prepared = true
				}
				return nil
			})
		}
	}
	share, storage, err := s.shareFor(id, j.storage, j.write)
	if err != nil {
		back()
		return err
	}
	j.rec.Storage, j.rec.Drives = storage, j.drives
	if j.tpm != nil {
		if err := s.store.Update(func(st *State) error {
			if c := st.client(id); c != nil {
				c.TPMBack = j.tpm
			}
			return nil
		}); err != nil {
			s.closeShare(id)
			back()
			return err
		}
	}
	if err := s.startJob(ctx, id, j.cmd, j.what, j.data(share), j.rec); err != nil {
		s.closeShare(id)
		back()
		return err
	}
	if id == hostID {
		s.resumeAfter(j.rec.ID, back)
	}
	if r.Backup != nil {
		s.rememberBackup(id, r.Backup, j.plan)
	}
	return nil
}

// openCTDisk reserves the disk of a container, which must not run, for a job.
// Until the result is called, the container counts as starting.
func (s *Server) openCTDisk(id int, ct string, j *driveJob) (func(), error) {
	if s.runsCT(id, ct) {
		return nil, errors.New("the container is running. Stop it first")
	}
	if a := s.hub.get(id); a != nil && a.version != Version { // it would take it for a disk of the VM
		return nil, fmt.Errorf("this client still runs version %s. Restart it, so that it loads the one of this server", a.version)
	}
	c := s.store.Get().client(id)
	if c != nil && !c.hasDisk(&j.vmDisk.Disk) {
		return nil, errors.New("this disk is made when the container starts for the first time. Start it once")
	}
	done := s.ctStarting(id, ct)
	src, err := s.openDisks(id, "", &proto.VMConfig{UUID: ctOwner(ct), Disks: []proto.VMDisk{j.vmDisk.Disk}})
	if err != nil {
		done()
		return nil, err
	}
	j.vmDisk.Source = src[j.vmDisk.Disk.ID]
	return done, nil
}

// ctOfDrive is the container whose disk a request names, or empty.
func ctOfDrive(drive string) string {
	ct, _ := strings.CutPrefix(drive, choiceCT)
	if ct == drive {
		return ""
	}
	return ct
}

// ---- from Windows into the hypervisor ----

// wayBack is what the PC would return to: what it was told to start last.
func (c *Client) wayBack() string {
	switch {
	case c.Next != nil && bootMode(c.Next.Choice) != proto.ModeHypervisor:
		return c.Next.Choice
	case c.LastStart != nil && !c.LastStart.Failed && bootsLocally(c.LastStart.Choice):
		return c.LastStart.Choice
	case c.startsLocally():
		return c.Orchestration
	}
	return ""
}

func (s *Server) throughRestart(ctx context.Context, id int, j *driveJob, r driveRequest) error {
	if w := s.win.pc(id); w != nil {
		if st := w.last(); st != nil && st.Setup {
			return errors.New(s.runs(id) + " is still being set up on this PC")
		}
	}
	w := &WaitingJob{driveRequest: r, ID: j.rec.ID, At: time.Now()}
	var before Client
	err := s.store.Update(func(st *State) error {
		c := st.client(id)
		if c == nil {
			return errors.New("no such client")
		}
		if c.Waiting != nil {
			return errors.New("a backup or restore already waits for this PC to restart")
		}
		if c.Deploy != nil && (c.Deploy.Stage == DeployStarting || c.Deploy.Stage == DeployFinishing) {
			return errors.New(s.runs(id) + " is still being set up on this PC")
		}
		before = *c
		back := c.wayBack()
		if err := c.setNext(OrchHypervisor); err != nil {
			return err
		}
		c.Back = nil
		if back != "" {
			c.Back = &WayBack{Choice: back}
		}
		w.Next = c.Next.ID
		c.Waiting = w
		rec := *j.rec
		rec.State, rec.At = proto.JobWaiting, w.At
		*c.job(rec.Kind) = &rec
		return nil
	})
	if err != nil {
		return err
	}
	s.changed()
	if err := s.windowsPower(ctx, pcOf(id), true, false); err != nil {
		s.store.Update(func(st *State) error {
			if c := st.client(id); c != nil && c.Waiting != nil && c.Waiting.ID == w.ID {
				c.Waiting, c.Next, c.Back = nil, before.Next, before.Back
				*c.job(j.rec.Kind) = *before.job(j.rec.Kind)
			}
			return nil
		})
		s.changed()
		return err
	}
	s.watch(id, w)
	return nil
}

// watch gives up when the PC does not come back.
func (s *Server) watch(id int, w *WaitingJob) {
	time.AfterFunc(time.Until(w.At.Add(waitLimit)), func() {
		s.endWaiting(id, w.ID, proto.JobFailed, "the PC did not start the hypervisor within an hour")
	})
}

// watchWaiting goes on after a restart of this server.
func (s *Server) watchWaiting() {
	stuck := false
	for _, c := range s.store.Get().Clients {
		if c.Waiting != nil {
			s.watch(c.ID, c.Waiting)
		}
		for _, r := range []*JobRecord{c.Backup, c.Restore} {
			stuck = stuck || r != nil && r.State == proto.JobWaiting && (c.Waiting == nil || c.Waiting.ID != r.ID)
		}
	}
	if stuck {
		s.store.Update(func(st *State) error {
			for _, c := range st.Clients {
				c.failWaiting("the server restarted before this could start")
			}
			return nil
		})
	}
}

// failWaiting ends every record that waits without a request behind it.
func (c *Client) failWaiting(why string) {
	for _, r := range []*JobRecord{c.Backup, c.Restore} {
		if r != nil && r.State == proto.JobWaiting && (c.Waiting == nil || c.Waiting.ID != r.ID) {
			r.State, r.Error = proto.JobFailed, why
		}
	}
}

// forgetWaiting makes sure that an old request never erases a drive.
func forgetWaiting(in *State, why string) {
	for _, c := range in.Clients {
		if w := c.Waiting; w != nil && c.Next != nil && c.Next.ID == w.Next {
			c.Next = nil
		}
		c.Waiting, c.Back = nil, nil
		c.failWaiting(why)
	}
}

// endWaiting ends a request that did not start. It returns nil when that
// request is not waiting any more.
func (s *Server) endWaiting(id int, job, state, why string) *JobRecord {
	var rec *JobRecord
	err := s.store.Update(func(st *State) error {
		c := st.client(id)
		if c == nil || c.Waiting == nil || c.Waiting.ID != job {
			return errors.New("not waiting")
		}
		if c.Next != nil && c.Next.ID == c.Waiting.Next {
			c.Next = nil
		}
		c.Waiting = nil
		if state == proto.JobCanceled && c.Back != nil && c.Back.Choice != c.Orchestration && s.hub.get(id) == nil {
			c.setNext(c.Back.Choice) // the restart can't be stopped any more
		}
		for _, r := range []*JobRecord{c.Backup, c.Restore} {
			if r != nil && r.ID == job {
				r.State, r.Error = state, why
				rec = r
			}
		}
		return nil
	})
	if err != nil || rec == nil {
		return nil
	}
	s.changed()
	s.logJob(id, rec)
	return rec
}

// cancelWaiting ends a request that waits for the restart, if there is one.
func (s *Server) cancelWaiting(id int) bool {
	c := s.store.Get().client(id)
	if c == nil || c.Waiting == nil {
		return false
	}
	rec := s.endWaiting(id, c.Waiting.ID, proto.JobCanceled, "")
	if rec != nil && s.hub.get(id) != nil { // otherwise driveJobOnConnect sends it back
		go s.goBack(id, nil)
	}
	return rec != nil
}

// windowsSeen notices a PC that runs Windows although it should not.
func (s *Server) windowsSeen(id int, uptime time.Duration) {
	c := s.store.Get().client(id)
	if c == nil || s.hub.get(id) != nil {
		return // this Windows runs in the client's own VM
	}
	s.trackJob(id, nil) // the PC restarted in the middle of a job
	w := c.Waiting
	switch {
	case w == nil:
		if c.Back != nil && !s.held(id) {
			s.store.Update(func(st *State) error {
				if c := st.client(id); c != nil && c.Waiting == nil {
					c.Back = nil
				}
				return nil
			})
		}
	case time.Now().Add(-uptime).After(w.At.Add(5 * time.Second)):
		s.endWaiting(id, w.ID, proto.JobFailed, "the PC started "+c.Windows.system()+" again instead of the hypervisor. Its BIOS must start from the network or the iPXE drive first")
	case time.Since(w.At) > restartLimit:
		s.endWaiting(id, w.ID, proto.JobFailed, c.Windows.system()+" did not restart")
	}
}

// ---- in the hypervisor ----

// driveJobOnConnect takes care of a client that just started because of a
// backup or restore. It returns false when there is none.
func (s *Server) driveJobOnConnect(c *Client, h *proto.Hello) bool {
	if c.Waiting != nil {
		go s.runWaiting(c.ID, c.Waiting, h.Mode)
		return true
	}
	if s.held(c.ID) {
		return true // what comes next is up to the scheduled job
	}
	if c.Back == nil || !h.FirstBoot {
		return false
	}
	for _, r := range []*JobRecord{c.Backup, c.Restore} {
		if r != nil && r.State == proto.JobRunning {
			return true // it restarted in the middle of it, and trackJob ends it
		}
	}
	if h.Mode == proto.ModeHypervisor && h.Once && !h.Fallback && !c.Back.Broken {
		go s.goBack(c.ID, nil) // canceled during the restart
		return true
	}
	s.store.Update(func(st *State) error {
		if c := st.client(c.ID); c != nil {
			c.Back = nil // it has been restarted by other means
		}
		return nil
	})
	return false
}

func (s *Server) runWaiting(id int, w *WaitingJob, mode string) {
	fail := func(err error) {
		if rec := s.endWaiting(id, w.ID, proto.JobFailed, err.Error()); rec != nil {
			s.goBack(id, nil)
		}
	}
	if mode != proto.ModeHypervisor {
		fail(errors.New("the PC did not start the hypervisor"))
		return
	}
	if time.Since(w.At) > waitLimit {
		fail(errors.New("the PC took too long to restart"))
		return
	}
	var j *driveJob
	var err error
	for i := range 10 { // a drive can show up a little later than the client
		if i > 0 {
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
		}
		if c := s.store.Get().client(id); c == nil || c.Waiting == nil || c.Waiting.ID != w.ID {
			return
		}
		if j, err = s.planDriveJob(id, w.driveRequest); err == nil {
			break
		}
	}
	if err != nil {
		fail(err)
		return
	}
	// From here on nothing else can start it a second time.
	if s.store.Update(func(st *State) error {
		c := st.client(id)
		if c == nil || c.Waiting == nil || c.Waiting.ID != w.ID {
			return errors.New("not waiting")
		}
		c.Waiting = nil
		return nil
	}) != nil {
		return
	}
	if err := s.runDriveJob(s.ctx, id, j, w.driveRequest); err != nil {
		j.rec.State, j.rec.Error = proto.JobFailed, err.Error()
		s.store.Update(func(st *State) error {
			if c := st.client(id); c != nil {
				*c.job(j.rec.Kind) = j.rec
			}
			return nil
		})
		s.goBack(id, nil)
	}
}

// goBack restarts a client into what it ran before the backup or restore. Without
// a record, that job never touched a drive.
func (s *Server) goBack(id int, r *JobRecord) {
	c := s.store.Get().client(id)
	if c == nil || c.Back == nil || s.hub.get(id) == nil {
		return
	}
	restored := r != nil && r.Kind == proto.JobRestore
	if restored && r.State == proto.JobPassed {
		// The boot file names the partitions, which are new.
		s.command(s.ctx, id, "Refresh hardware", proto.CmdRefresh, nil, 90*time.Second)
	}
	busy := s.busy(id)
	name, stay := "", ""
	err := s.store.Update(func(st *State) error {
		c := st.client(id)
		if c == nil || c.Back == nil {
			return errors.New("nothing to return to")
		}
		b := *c.Back
		name = c.choiceName(b.Choice)
		if restored && r.State == proto.JobPassed {
			b.Broken = false
		} else if restored && !r.Untouched {
			b.Broken = true
		}
		err := busy
		if err == nil {
			err = c.checkChoice(b.Choice)
		}
		if err == nil && b.Choice != c.Orchestration {
			err = c.setNext(b.Choice)
		}
		switch {
		case b.Broken:
			c.Back = &b
			stay = "the restore was not finished, so its drive may not start"
		case err != nil:
			c.Back = nil
			stay = err.Error()
		default:
			c.Back = nil
		}
		return nil
	})
	if err != nil {
		return
	}
	s.changed()
	if stay != "" {
		s.events.add(s.ctx, id, "Restart into "+name, errors.New("the client stays in the hypervisor: "+stay))
		return
	}
	s.command(s.ctx, id, "Restart into "+name, proto.CmdReboot, nil, 30*time.Second)
}
