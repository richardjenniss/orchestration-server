package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// JobRecord is the last hardware test, drive backup or drive restore of a client.
type JobRecord struct {
	proto.JobStatus
	At        time.Time `json:"at"` // by the server's clock
	Thorough  bool      `json:"thorough,omitempty"`
	Drive     string    `json:"drive,omitempty"`  // backup and restore: name of the drive
	Path      string    `json:"path,omitempty"`   // and how requests call it
	Target    string    `json:"target,omitempty"` // and of the place where the backup is
	File      string    `json:"file,omitempty"`
	Method    string    `json:"method,omitempty"`
	Storage   string    `json:"storage,omitempty"`   // through this server: the storage it uses
	VMDisk    bool      `json:"vmDisk,omitempty"`    // Drive is a disk of the VM that is a file or block storage
	Writes    bool      `json:"writes,omitempty"`    // it may write to Storage, besides a backup
	Container string    `json:"container,omitempty"` // the same for the disk of this container
}

// live is the record with the client's current numbers.
func (r *JobRecord) live(j *proto.JobStatus) *JobRecord {
	if r == nil || j == nil || r.ID != j.ID {
		return r
	}
	x := *r
	x.JobStatus = *j
	return &x
}

// writes tells that the job needs its storage for writing.
func (r *JobRecord) writes() bool { return r.Kind == proto.JobBackup || r.Writes }

func (c *Client) job(kind string) **JobRecord {
	switch kind {
	case proto.JobBackup:
		return &c.Backup
	case proto.JobRestore:
		return &c.Restore
	case proto.JobCopy:
		return &c.Copy
	case proto.JobBackupTest:
		return &c.BackupTest
	case proto.JobScan:
		return &c.Scan
	case proto.JobFirmware:
		return &c.FirmwareJob
	}
	return &c.Test
}

// usesVMDisk tells that a job works with a disk of the VM while the VM is off.
func (c *Client) usesVMDisk() bool {
	for _, r := range []*JobRecord{c.Backup, c.Restore} {
		if r != nil && r.VMDisk && r.State == proto.JobRunning {
			return true
		}
	}
	return false
}

// copiesCT tells that a job works with the disk of a container.
func (c *Client) copiesCT(id string) bool {
	return c != nil && slices.ContainsFunc([]*JobRecord{c.Backup, c.Restore}, func(r *JobRecord) bool {
		return r != nil && r.Container == id && r.State == proto.JobRunning
	})
}

// busy says why a client should not be restarted now.
func (s *Server) busy(id int) error {
	err := cmp.Or(s.busyWith(id, true), s.desktopBusy(id))
	if err == nil && len(s.hub.get(id).shareUsers("")) > 0 {
		err = errors.New("other computers are connected to the drives that this client shares")
	}
	if err == nil {
		err = s.lending(id)
	}
	return err
}

func (s *Server) busyWith(id int, vm bool) error {
	a := s.hub.get(id)
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.status == nil:
		return nil
	case a.status.Install != nil && a.status.Install.State == proto.InstallRunning:
		return errors.New("Windows is being installed on this client")
	case vm && len(a.status.Running()) > 1:
		return errors.New("VMs are still running on this client")
	case vm && len(a.status.Running()) == 1:
		return errors.New("the VM is still running on this client")
	case a.status.SAN.Connected() > 0:
		return errors.New("other computers are connected to this client's drives over iSCSI")
	case a.status.NetTest.Running():
		return errors.New("a network test is running on this client")
	case a.status.Job.Running():
		return errors.New("a hardware test, a virus scan, a backup, a restore, a copy or the test of a backup is still running on this client")
	}
	return nil
}

// startJob sends a job to a client and remembers it. Its task goes on until
// trackJob has the outcome.
func (s *Server) startJob(ctx context.Context, id int, cmd, what string, data any, rec *JobRecord) error {
	ctx, t := s.events.begin(apart(ctx), id, what)
	t.follow("job:" + rec.ID)
	if err := s.send(ctx, id, cmd, data, 60*time.Second); err != nil {
		t.end(err)
		return err
	}
	rec.State, rec.At = proto.JobRunning, time.Now()
	return s.store.Update(func(st *State) error {
		if c := st.client(id); c != nil {
			*c.job(rec.Kind) = rec
		}
		return nil
	})
}

// trackJob saves the outcome of a job once the client reports it.
func (s *Server) trackJob(id int, j *proto.JobStatus) {
	c := s.store.Get().client(id)
	if c == nil {
		return
	}
	for _, kind := range []string{proto.JobTest, proto.JobBackup, proto.JobRestore, proto.JobScan, proto.JobCopy, proto.JobFirmware, proto.JobBackupTest} {
		r := *c.job(kind)
		if r == nil || r.State != proto.JobRunning {
			continue
		}
		end := *r
		if j != nil && j.ID == r.ID {
			if j.Running() {
				s.jobSteps(j)
				if r.Storage != "" {
					s.reopenShare(id, r.Storage, r.writes()) // after a restart of this server
				}
				continue
			}
			end.JobStatus = *j
		} else if time.Since(r.At) < 10*time.Second {
			continue // this status is from just before the start
		} else {
			// The client started again and knows nothing of it.
			end.State, end.Error, end.Untouched = proto.JobFailed, "the client restarted before this was finished", false
			if id == hostID {
				end.Error = "the server restarted before this was finished"
			}
			for i := range end.Tests {
				t := &end.Tests[i]
				switch t.State {
				case proto.JobRunning:
					t.State, t.Detail = proto.JobFailed, "The client crashed or restarted during this test"
				case proto.JobWaiting:
					t.State = proto.JobCanceled
				}
			}
		}
		err := s.store.Update(func(st *State) error {
			if c := st.client(id); c != nil {
				*c.job(kind) = &end
				if kind == proto.JobBackup && end.State == proto.JobPassed {
					c.backedUp(&end)
				}
				c.restoreTPM(&end)
			}
			return nil
		})
		if err != nil {
			continue // the next status message tries again
		}
		s.jobSteps(&end.JobStatus)
		s.logJob(id, &end)
		if kind == proto.JobFirmware && end.State == proto.JobPassed {
			s.checkAgain(id, true)
		}
		if end.Storage != "" {
			s.shares.adopt(s.storage, id, end.Storage, r.writes())
			go s.closeShare(id)
		}
		if kind == proto.JobCopy {
			go s.copyDone(id, &end.JobStatus)
		} else if (kind == proto.JobBackup || kind == proto.JobRestore) && !s.held(id) {
			go s.goBack(id, &end)
		}
	}
}

// LastBackup is the newest good backup of one drive.
type LastBackup struct {
	At     time.Time `json:"at"`
	Target string    `json:"target"`
	File   string    `json:"file"`
}

const maxLastBackups = 50

func (c *Client) backedUp(r *JobRecord) {
	if r.Path == "" {
		return
	}
	if c.Backups == nil {
		c.Backups = map[string]LastBackup{}
	}
	c.Backups[r.Path] = LastBackup{r.At, r.Target, r.File}
	for len(c.Backups) > maxLastBackups { // drives that are long gone
		old := r.Path
		for p, b := range c.Backups {
			if b.At.Before(c.Backups[old].At) {
				old = p
			}
		}
		delete(c.Backups, old)
	}
}

func (s *Server) logJob(id int, r *JobRecord) {
	what := "Hardware test"
	switch r.Kind {
	case proto.JobScan:
		what = "Virus scan"
	case proto.JobFirmware:
		what = "Install firmware " + r.File + " for " + r.Drive
	case proto.JobBackup:
		what = "Backup of " + r.Drive
	case proto.JobRestore:
		what = "Restore of " + r.File + " to " + r.Drive
	case proto.JobBackupTest:
		what = "Test of the backup " + r.File
	case proto.JobCopy:
		what = r.File
	}
	err := jobError(r.State, r.Error)
	if !s.events.done("job:"+r.ID, err) {
		s.events.add(s.ctx, id, what, err)
	}
}

// jobError is how a job ended, for the task list.
func jobError(state, text string) error {
	switch state {
	case proto.JobCanceled:
		return errCanceledTask
	case proto.JobFailed:
		return errors.New(cmp.Or(text, "it failed"))
	}
	return nil
}

// jobSteps shows in the task list how far a job is.
func (s *Server) jobSteps(j *proto.JobStatus) {
	_, t, ok := s.events.of(s.ctx, "job:"+j.ID)
	if !ok {
		return
	}
	if len(j.Tests) == 0 {
		t.stepTo(j.Step, j.Percent)
		return
	}
	l := make([]TaskStep, len(j.Tests))
	for i, x := range j.Tests {
		l[i] = TaskStep{Name: x.Name, State: x.State, Note: x.Detail}
		if x.State == proto.JobFailed {
			l[i].Error, l[i].Note = x.Detail, ""
		}
	}
	t.setSteps(l)
	t.progress(j.Percent, j.Step)
}

// keepJob saves how far a job was when the connection ended. A client that
// stays away doesn't need its writable storage any more.
func (s *Server) keepJob(id int, j *proto.JobStatus) {
	time.AfterFunc(15*time.Minute, func() {
		if s.hub.get(id) == nil {
			s.closeShare(id)
		}
	})
	s.store.Update(func(st *State) error {
		if c := st.client(id); c != nil {
			if r := *c.job(j.Kind); r != nil && r.ID == j.ID && r.State == proto.JobRunning {
				r.JobStatus = *j
			}
		}
		return nil
	})
}

// ---- hardware tests ----

func (s *Server) handleTest(w http.ResponseWriter, r *http.Request) {
	id, found := s.pathClient(w, r)
	if !found {
		return
	}
	var in struct {
		Tests    []string `json:"tests"`
		Thorough bool     `json:"thorough"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if len(in.Tests) == 0 || len(in.Tests) > 100 {
		httpError(w, http.StatusBadRequest, errors.New("choose at least one test"))
		return
	}
	req := proto.StartTest{ID: randomHex(8), Tests: in.Tests, Thorough: in.Thorough}
	rec := &JobRecord{JobStatus: proto.JobStatus{ID: req.ID, Kind: proto.JobTest}, Thorough: in.Thorough}
	for _, t := range in.Tests {
		if p, ok := strings.CutPrefix(t, "disk:"); ok {
			rec.Drives = append(rec.Drives, p)
		}
	}
	if req.Beside = len(rec.Drives) == len(in.Tests); !req.Beside {
		rec.Drives = nil
		if id == hostID {
			httpError(w, http.StatusBadRequest, errors.New("only the drives of the server can be tested while it runs"))
			return
		}
	} else if err := s.drivesBusy(id, rec.Drives); err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	if err := s.startJob(r.Context(), id, proto.CmdTest, "Hardware test", req, rec); err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// ---- hardware changes ----

// updateInventory saves changed hardware and logs what came and went.
func (s *Server) updateInventory(id int, inv *proto.Inventory) {
	var came, went []string
	err := s.store.Update(func(st *State) error {
		c := st.client(id)
		if c == nil {
			return errors.New("no such client")
		}
		if c.Inventory != nil {
			came, went = hardwareDiff(c.Inventory, inv), hardwareDiff(inv, c.Inventory)
		}
		c.Inventory, c.InventoryAt = inv, time.Now()
		c.seen(inv)
		st.followProfiles(c, true)
		st.followCTProfiles(c)
		return nil
	})
	if err != nil {
		return
	}
	for _, x := range came {
		s.events.add(s.ctx, id, "Plugged in: "+x, nil)
	}
	for _, x := range went {
		s.events.add(s.ctx, id, "Unplugged: "+x, nil)
	}
}

// hardwareDiff names the hardware that b has and a lacks.
func hardwareDiff(a, b *proto.Inventory) []string {
	names := func(inv *proto.Inventory) (keys []string, name map[string]string) {
		name = map[string]string{}
		add := func(k, n string) {
			if name[k] == "" {
				keys = append(keys, k)
			}
			name[k] = n
		}
		for _, d := range inv.Disks {
			model := d.Model
			if model == "" {
				model = "drive"
			}
			add("disk "+d.Path+d.Serial, fmt.Sprintf("%s, %s (%s)", model, sizeText(d.SizeBytes), d.Name))
		}
		for _, n := range inv.NICs {
			add("net "+n.MAC, strings.TrimSpace(n.Model+" network adapter ("+n.Name+")"))
		}
		for _, d := range inv.Devices {
			// Drives and network adapters are above already.
			if d.Bus != "usb" || d.Class == "Storage" || d.Class == "Hub" || strings.Contains(d.Class, "Communication") {
				continue
			}
			add("usb "+d.ID+d.Name, d.Name)
		}
		return
	}
	_, old := names(a)
	keys, now := names(b)
	var out []string
	for _, k := range keys {
		if old[k] == "" {
			out = append(out, now[k])
		}
	}
	return out
}

func sizeText(n uint64) string {
	switch {
	case n >= 1<<40:
		return fmt.Sprintf("%.1f TB", float64(n)/(1<<40))
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	}
	return fmt.Sprintf("%d MB", n>>20)
}
