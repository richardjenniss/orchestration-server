package server

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// JobRecord is the last hardware test or drive backup of a client.
type JobRecord struct {
	proto.JobStatus
	At       time.Time `json:"at"` // by the server's clock
	Thorough bool      `json:"thorough,omitempty"`
	Drive    string    `json:"drive,omitempty"`  // backup: name of the drive
	Target   string    `json:"target,omitempty"` // backup: name of the target
	File     string    `json:"file,omitempty"`
	Storage  string    `json:"storage,omitempty"` // backup through this server: the storage it writes to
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

func (c *Client) job(kind string) **JobRecord {
	if kind == proto.JobBackup {
		return &c.Backup
	}
	return &c.Test
}

// busy says why a client should not be restarted now.
func (s *Server) busy(id int) error {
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
	case a.status.VM.State != proto.VMStopped:
		return errors.New("the VM is still running on this client")
	case a.status.SAN.Connected() > 0:
		return errors.New("other computers are connected to this client's drives over iSCSI")
	case a.status.Job.Running():
		return errors.New("a hardware test or a backup is still running on this client")
	}
	return nil
}

// startJob sends a job to a client and remembers it.
func (s *Server) startJob(id int, cmd, what string, data any, rec *JobRecord) error {
	if err := s.command(id, what, cmd, data, 60*time.Second); err != nil {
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
	for _, kind := range []string{proto.JobTest, proto.JobBackup} {
		r := *c.job(kind)
		if r == nil || r.State != proto.JobRunning {
			continue
		}
		end := *r
		if j != nil && j.ID == r.ID {
			if j.Running() {
				if r.Storage != "" {
					s.reopenShare(id, r.Storage) // after a restart of this server
				}
				continue
			}
			end.JobStatus = *j
		} else if time.Since(r.At) < 10*time.Second {
			continue // this status is from just before the start
		} else {
			// The client started again and knows nothing of it.
			end.State, end.Error = proto.JobFailed, "the client restarted before this was finished"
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
			}
			return nil
		})
		if err != nil {
			continue // the next status message tries again
		}
		s.logJob(id, &end)
		if end.Storage != "" {
			s.shares.adopt(id, end.Storage)
			go s.closeShare(id)
		}
	}
}

func (s *Server) logJob(id int, r *JobRecord) {
	what := "Hardware test"
	if r.Kind == proto.JobBackup {
		what = "Backup of " + r.Drive
	}
	switch r.State {
	case proto.JobCanceled:
		s.events.add(id, what+" canceled", nil)
	case proto.JobFailed:
		s.events.add(id, what, errors.New(r.Error))
	default:
		s.events.add(id, what+" finished", nil)
	}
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
	if err := s.startJob(id, proto.CmdTest, "Start hardware test", req, rec); err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// ---- drive backup ----

// BackupPlan is what the administrator used last, offered again next time.
type BackupPlan struct {
	Drive   string `json:"drive"`
	Target  string `json:"target"`
	Command string `json:"command"` // with {source} and {target} in place of the paths
}

// BackupTarget is a place that a client can write a backup to.
type BackupTarget struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Dir     string `json:"dir"`             // where the client mounts it
	Drive   string `json:"drive,omitempty"` // the client's own drive that it is on
	Free    uint64 `json:"free"`            // 0 when unknown
	Size    uint64 `json:"size"`
	FSType  string `json:"fsType"`
	Problem string `json:"problem,omitempty"`

	storage *Storage
	device  string
}

const minTarget = 1 << 30 // smaller partitions are system partitions, not backup space

var notSlug = regexp.MustCompile(`[^a-z0-9]+`)

func (s *Server) backupTargets(st *State, c *Client) []BackupTarget {
	out := []BackupTarget{}
	used := map[string]bool{}
	add := func(t BackupTarget, name string) {
		slug := strings.Trim(notSlug.ReplaceAllString(strings.ToLower(name), "-"), "-")
		slug = strings.Trim(slug[:min(len(slug), 32)], "-")
		if slug == "" {
			slug = "backup"
		}
		dir := "/mnt/" + slug
		for i := 2; used[dir]; i++ {
			dir = fmt.Sprintf("/mnt/%s-%d", slug, i)
		}
		used[dir] = true
		t.Dir = dir
		out = append(out, t)
	}
	for _, x := range st.Storages {
		l := s.storage.Live(x.ID)
		t := BackupTarget{ID: "storage:" + x.ID, Name: x.Name, Free: l.Free, Size: l.Total, storage: x}
		if !l.Online {
			t.Problem = l.Error
			if t.Problem == "" {
				t.Problem = "not checked yet"
			}
		}
		add(t, x.Name)
	}
	if c.Inventory == nil {
		return out
	}
	for _, d := range c.Inventory.Disks {
		for _, p := range d.Partitions {
			if d.BootDrive || !storageFS[p.FSType] || p.SizeBytes < minTarget || p.Path == "" {
				continue
			}
			model := d.Model
			if model == "" {
				model = "drive"
			}
			name := p.Name + ": " + model
			if p.Label != "" {
				name = fmt.Sprintf("%s: %q on %s", p.Name, p.Label, model)
			}
			label := p.Label
			if notSlug.ReplaceAllString(strings.ToLower(label), "") == "" {
				label = p.Name
			}
			add(BackupTarget{ID: "drive:" + p.Path, Name: name, Drive: d.Path, Size: p.SizeBytes, FSType: p.FSType, device: p.Path}, label)
		}
	}
	return out
}

var backupFileRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,150}$`)

func (s *Server) handleBackup(w http.ResponseWriter, r *http.Request) {
	id, found := s.pathClient(w, r)
	if !found {
		return
	}
	var in struct {
		Drive   string `json:"drive"`
		Target  string `json:"target"`
		File    string `json:"file"`
		Command string `json:"command"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if err := s.startBackup(id, in.Drive, in.Target, in.File, strings.TrimSpace(in.Command)); err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) startBackup(id int, drive, target, file, command string) error {
	st := s.store.Get()
	c := st.client(id)
	if c == nil || c.Inventory == nil {
		return errors.New("this client has no hardware inventory yet")
	}
	i := slices.IndexFunc(c.Inventory.Disks, func(d proto.Disk) bool { return d.Path == drive && !d.BootDrive })
	if i < 0 {
		return errors.New("choose a drive to back up. Refresh the hardware if it is missing")
	}
	disk := c.Inventory.Disks[i]
	targets := s.backupTargets(st, c)
	k := slices.IndexFunc(targets, func(t BackupTarget) bool { return t.ID == target })
	if k < 0 {
		return errors.New("choose where to write the backup")
	}
	t := targets[k]
	switch {
	case t.Drive == drive:
		return errors.New("a drive can't be backed up to itself")
	case !backupFileRE.MatchString(file):
		return errors.New("the file name can use letters, digits, dots, dashes and underscores")
	case command == "" || len(command) > 4000:
		return errors.New("enter the backup command")
	}
	if s.hub.get(id) == nil {
		return errOffline
	}
	if err := s.busy(id); err != nil {
		return fmt.Errorf("%w. A backup needs the drive to itself", err)
	}
	req := proto.StartBackup{ID: randomHex(8), Source: drive, Device: t.device, Dir: t.Dir, File: file, Command: command}
	name := disk.Name
	if disk.Model != "" {
		name += " (" + disk.Model + ")"
	}
	rec := &JobRecord{JobStatus: proto.JobStatus{ID: req.ID, Kind: proto.JobBackup}, Drive: name, Target: t.Name, File: file}
	if x := t.storage; x != nil {
		if x.Kind == "usb" || x.Relay {
			// Clients can only read those. This server shares it for writing meanwhile.
			src, err := s.openShare(id, x.ID)
			if err != nil {
				return err
			}
			req.Share, rec.Storage = src, x.ID
		} else {
			src := MountSource(x)
			req.Share = &src
		}
	}
	if err := s.startJob(id, proto.CmdBackup, "Start backup of "+name, req, rec); err != nil {
		s.closeShare(id)
		return err
	}
	tmpl := strings.ReplaceAll(strings.ReplaceAll(command, t.Dir+"/"+file, "{target}"), drive, "{source}")
	if strings.Contains(tmpl, "{target}") && strings.Contains(tmpl, "{source}") {
		s.store.Update(func(st *State) error {
			if c := st.client(id); c != nil {
				c.BackupPlan = &BackupPlan{Drive: drive, Target: target, Command: tmpl}
			}
			return nil
		})
	}
	return nil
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
		return nil
	})
	if err != nil {
		return
	}
	for _, x := range came {
		s.events.add(id, "Plugged in: "+x, nil)
	}
	for _, x := range went {
		s.events.add(id, "Unplugged: "+x, nil)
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
