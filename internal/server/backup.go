package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/image"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// ---- drive backup ----

// BackupPlan is what the administrator used last, offered again next time.
type BackupPlan struct {
	Drive    string            `json:"drive"`
	Target   string            `json:"target"`
	Method   string            `json:"method"`
	Commands map[string]string `json:"commands"` // by method, with {source} and {target} in place of the paths

	Command string `json:"command,omitempty"` // up to version 1.2, always for qemu-img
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

// diskName is how the administrator knows a drive.
func diskName(d proto.Disk) string {
	if d.Model != "" {
		return d.Name + " (" + d.Model + ")"
	}
	return d.Name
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
		Method  string `json:"method"`
		Command string `json:"command"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if err := s.startBackup(id, in.Drive, in.Target, in.File, in.Method, strings.TrimSpace(in.Command)); err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) startBackup(id int, drive, target, file, method, command string) error {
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
	case !image.Known(method):
		return errors.New("choose how to copy the drive")
	case command == "" || len(command) > 4000:
		return errors.New("enter the backup command")
	}
	if s.hub.get(id) == nil {
		return errOffline
	}
	if err := s.busy(id); err != nil {
		return fmt.Errorf("%w. A backup needs the drive to itself", err)
	}
	req := proto.StartBackup{ID: randomHex(8), Source: drive, Device: t.device, Dir: t.Dir, File: file, Command: command,
		Method: method, Client: c.Name, Drive: diskName(disk), Time: time.Now()}
	name := diskName(disk)
	rec := &JobRecord{JobStatus: proto.JobStatus{ID: req.ID, Kind: proto.JobBackup}, Drive: name, Target: t.Name, File: file, Method: method}
	var err error
	if req.Share, rec.Storage, err = s.shareFor(id, t.storage, true); err != nil {
		return err
	}
	if err := s.startJob(id, proto.CmdBackup, "Start backup of "+name, req, rec); err != nil {
		s.closeShare(id)
		return err
	}
	tmpl := strings.ReplaceAll(strings.ReplaceAll(command, t.Dir+"/"+file, "{target}"), drive, "{source}")
	if strings.Contains(tmpl, "{target}") && strings.Contains(tmpl, "{source}") {
		s.store.Update(func(st *State) error {
			if c := st.client(id); c != nil {
				p := &BackupPlan{Drive: drive, Target: target, Method: method, Commands: map[string]string{}}
				if old := c.BackupPlan; old != nil {
					if old.Command != "" {
						p.Commands[image.QemuImg] = old.Command
					}
					maps.Copy(p.Commands, old.Commands)
				}
				p.Commands[method] = tmpl
				c.BackupPlan = p
			}
			return nil
		})
	}
	return nil
}

// shareFor lets a client reach a storage. The second result is the storage's ID
// when this server shares it for the time of the job. Without a storage, the
// backup is on a drive of the client itself.
func (s *Server) shareFor(id int, x *Storage, write bool) (*proto.ISOSource, string, error) {
	if x == nil {
		return nil, "", nil
	}
	if x.Kind == "usb" || x.Relay {
		src, err := s.openShare(id, x.ID, write)
		if err != nil {
			return nil, "", err
		}
		return src, x.ID, nil
	}
	src := MountSource(x)
	return &src, "", nil
}

// ---- drive restore ----

func (s *Server) backupRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/clients/{id}/backup", s.handleBackup)
	mux.HandleFunc("GET /api/clients/{id}/backups", s.handleListBackups)
	mux.HandleFunc("POST /api/clients/{id}/restore", s.handleRestoreDrive)
}

// handleListBackups looks for backups in one place that the client can restore from.
func (s *Server) handleListBackups(w http.ResponseWriter, r *http.Request) {
	id, found := s.pathClient(w, r)
	if !found {
		return
	}
	st := s.store.Get()
	targets := s.backupTargets(st, st.client(id))
	k := slices.IndexFunc(targets, func(t BackupTarget) bool { return t.ID == r.URL.Query().Get("from") })
	if k < 0 {
		httpError(w, http.StatusNotFound, errors.New("that storage is not there any more"))
		return
	}
	l, err := s.findBackups(id, targets[k])
	if err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, l)
}

func (s *Server) findBackups(id int, t BackupTarget) ([]image.Found, error) {
	if t.Problem != "" {
		return nil, errors.New(t.Problem)
	}
	type result struct {
		l   []image.Found
		err error
	}
	ch := make(chan result, 1) // a NAS that hangs must not hold up the web interface
	go func() {
		var r result
		if t.storage != nil {
			r.l, r.err = image.List(filepath.Join(s.cfg.StorageDir, t.storage.ID))
		} else if a := s.hub.get(id); a == nil {
			r.err = errOffline
		} else {
			ctx, cancel := context.WithTimeout(s.ctx, 40*time.Second)
			defer cancel()
			var b json.RawMessage
			if b, r.err = a.ask(ctx, proto.CmdBackups, proto.ListBackups{Device: t.device}); r.err == nil {
				r.err = json.Unmarshal(b, &r.l)
			}
		}
		ch <- r
	}()
	select {
	case r := <-ch:
		return r.l, r.err
	case <-time.After(45 * time.Second):
		return nil, errors.New("the storage stopped answering")
	}
}

type restoreRequest struct {
	From       string `json:"from"` // a BackupTarget
	File       string `json:"file"`
	Method     string `json:"method"`
	Drive      string `json:"drive"`
	DriveBytes uint64 `json:"driveBytes"` // what the administrator saw and confirmed
	DriveModel string `json:"driveModel"`
	Command    string `json:"command"`
}

func (s *Server) handleRestoreDrive(w http.ResponseWriter, r *http.Request) {
	id, found := s.pathClient(w, r)
	if !found {
		return
	}
	var in restoreRequest
	if !readJSON(w, r, &in) {
		return
	}
	if err := s.startRestore(id, in); err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) startRestore(id int, in restoreRequest) error {
	in.Command = strings.TrimSpace(in.Command)
	st := s.store.Get()
	c := st.client(id)
	if c == nil || c.Inventory == nil {
		return errors.New("this client has no hardware inventory yet")
	}
	i := slices.IndexFunc(c.Inventory.Disks, func(d proto.Disk) bool { return d.Path == in.Drive && !d.BootDrive })
	if i < 0 {
		return errors.New("choose the drive to restore to. Refresh the hardware if it is missing")
	}
	disk := c.Inventory.Disks[i]
	if disk.SizeBytes != in.DriveBytes || disk.Model != in.DriveModel {
		return errors.New("another drive is connected in that place now. Choose the drive again")
	}
	targets := s.backupTargets(st, c)
	k := slices.IndexFunc(targets, func(t BackupTarget) bool { return t.ID == in.From })
	if k < 0 {
		return errors.New("choose where the backup is")
	}
	t := targets[k]
	switch {
	case t.Drive == in.Drive:
		return errors.New("the backup is on that drive itself. Choose another drive to restore to")
	case !filepath.IsLocal(in.File) || len(in.File) > 1000 || strings.ContainsAny(in.File, "\n\r\x00"):
		return errors.New("choose a backup")
	case !image.Known(in.Method):
		return errors.New("the kind of backup is unknown")
	case in.Command == "" || len(in.Command) > 4000:
		return errors.New("enter the restore command")
	}
	if s.hub.get(id) == nil {
		return errOffline
	}
	if err := s.busy(id); err != nil {
		return fmt.Errorf("%w. A restore needs the drive to itself", err)
	}
	req := proto.StartRestore{ID: randomHex(8), Target: in.Drive, TargetLen: in.DriveBytes, Device: t.device, Dir: t.Dir, File: in.File, Command: in.Command}
	rec := &JobRecord{JobStatus: proto.JobStatus{ID: req.ID, Kind: proto.JobRestore}, Drive: diskName(disk), Target: t.Name, File: in.File, Method: in.Method}
	var err error
	if req.Share, rec.Storage, err = s.shareFor(id, t.storage, false); err != nil {
		return err
	}
	if err := s.startJob(id, proto.CmdRestore, "Start restore of "+in.File+" to "+rec.Drive, req, rec); err != nil {
		s.closeShare(id)
		return err
	}
	return nil
}
