package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/agent"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// The server tests, scans, backs up, restores and shares its own drives with the
// same code as its clients do. For that it has a client of its own, State.Host,
// with a number that no real client has. It can do nothing else besides VMs, see
// hostvms.go: pathClient refuses everything but hostPatterns.

const hostID = -1

// hostPatterns are the requests that work for the server's own drives too.
var hostPatterns = map[string]bool{
	"POST /api/clients/{id}/test": true, "POST /api/clients/{id}/scan": true,
	"POST /api/clients/{id}/backup": true, "GET /api/clients/{id}/backups": true, "POST /api/clients/{id}/restore": true,
	"POST /api/clients/{id}/shares": true, "DELETE /api/clients/{id}/shares/{share}": true,
	"GET /api/clients/{id}/usage": true, "POST /api/clients/{id}/folders": true,
	"PUT /api/clients/{id}/bitlocker": true, "POST /api/clients/{id}/cancel": true,
	"POST /api/clients/{id}/nettest": true,
	// Its VMs.
	"GET /api/clients/{id}/history": true, "GET /api/clients/{id}/console": true, "PUT /api/clients/{id}/console": true,
	"PATCH /api/clients/{id}": true, "POST /api/clients/{id}/action": true, "PUT /api/clients/{id}/vm-options": true,
	"POST /api/clients/{id}/vms": true, "PUT /api/clients/{id}/vms/{vm...}": true, "DELETE /api/clients/{id}/vms/{vm...}": true, "PUT /api/clients/{id}/vms/{vm}/screen": true,
	"PUT /api/clients/{id}/media/{disk}": true, "PUT /api/clients/{id}/storage-key": true,
	"POST /api/clients/{id}/type": true, "DELETE /api/clients/{id}/type": true,
	"POST /api/clients/{id}/windows": true, "POST /api/clients/{id}/linux": true, "DELETE /api/clients/{id}/deploy": true,
	"POST /api/clients/{id}/windows/continue": true, "POST /api/clients/{id}/windows/virtio": true, "POST /api/clients/{id}/windows/roles": true, "POST /api/clients/{id}/windows/template": true,
	"GET /api/clients/{id}/windows/template/{template}": true, "GET /api/clients/{id}/windows/jobs/{job}": true, "DELETE /api/clients/{id}/windows/jobs/{job}": true,
	"GET /api/screens/{id}": true, "POST /api/clients/{id}/record": true, "POST /api/clients/{id}/glpi": true, // for its VMs only
	// Files to and from its VMs.
	"GET /api/clients/{id}/files": true, "GET /api/clients/{id}/files/get": true, "GET /api/clients/{id}/files/list": true, "POST /api/clients/{id}/files/check": true, "POST /api/clients/{id}/files/drive": true,
	"POST /api/clients/{id}/transfers": true, "PUT /api/clients/{id}/transfers/{transfer}": true, "POST /api/clients/{id}/transfers/{transfer}/end": true, "POST /api/clients/{id}/transfers/{transfer}/folder": true,
}

func newHost() *Client { return &Client{ID: hostID, Name: "server"} }

// startLocal connects the server with its own drives.
func (s *Server) startLocal() error {
	l, err := agent.NewLocal(filepath.Join(s.cfg.Root, localDir), agent.LocalHooks{Definitions: s.copyDefinitions, Mount: s.storageFolder, Samba: s.hostSamba,
		Trace:  func(t *proto.Trace) { s.events.heard("Server", t) },
		Server: "127.0.0.1" + s.cfg.HTTPSAddr[strings.LastIndex(s.cfg.HTTPSAddr, ":"):], Token: s.store.Get().Host.Token, Fingerprint: s.fingerprint,
		Adapters: func() []string { c := s.store.Get().Settings; return []string{c.Interface, c.Uplink.Interface} }})
	if err != nil {
		return err
	}
	l.Recover()
	s.addLocal(l)
	go l.Run(s.ctx)
	go s.startHostVMs()
	go func() {
		select {
		case <-s.ctx.Done():
		case <-time.After(15 * time.Second): // the storages are connected by then
			s.sendShares(s.ctx, hostID, "")
		}
	}()
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-t.C:
			case <-l.Changed():
			case <-l.Rescanned():
				s.host.inventory()
				continue
			}
			s.localStatus()
		}
	}()
	return nil
}

// localMachine is the part of agent.Local that the server needs. Tests have their own.
type localMachine interface {
	Do(ctx context.Context, name string, data json.RawMessage) (json.RawMessage, error)
	Status() proto.Status
}

func (s *Server) addLocal(l localMachine) {
	s.hub.mu.Lock()
	s.hub.conns[hostID] = &agentConn{local: l, mode: proto.ModeHypervisor, version: Version, since: time.Now(), pending: map[string]chan proto.Message{}}
	s.hub.mu.Unlock()
	s.localStatus()
}

func (s *Server) localStatus() {
	a := s.hub.get(hostID)
	if a == nil {
		return
	}
	vms, _ := a.local.(interface {
		Stores() []*proto.VMStore
	})
	if vms != nil {
		for _, x := range vms.Stores() {
			s.saveVMStore(hostID, x)
		}
	}
	st := a.local.Status()
	s.trackNet(hostID, st.NetTest)
	st.NetTest = st.NetTest.Short()
	a.mu.Lock()
	before := a.status
	a.status = &st
	a.mu.Unlock()
	if vms != nil {
		s.unlockReport(hostID, before, &st)
		s.vmReport(hostID, &st)
		s.hub.record(hostID, &st)
		s.installReport(hostID, st.Install)
		s.stopCanceled(hostID, st.Install)
	}
	s.trackJob(hostID, st.Job)
}

func (s *Server) copyDefinitions(_ context.Context, dir string) error {
	l := s.definitionFiles()
	if !complete(l) {
		return errors.New("the server has no virus definitions")
	}
	for _, n := range l {
		in, err := os.Open(filepath.Join(s.clamDir(), n))
		if err != nil {
			return err
		}
		out, err := os.Create(filepath.Join(dir, n))
		if err == nil {
			_, err = io.Copy(out, in)
			err = errors.Join(err, out.Close())
		}
		in.Close()
		if err != nil {
			return fmt.Errorf("the virus definitions could not be loaded: %w", err)
		}
	}
	return nil
}

// ---- which drives ----

// hostDrives tells what the drives of the last inventory are used for.
func (s *Server) hostDrives() []ServerDrive {
	s.host.mu.Lock()
	b := s.host.drives
	s.host.mu.Unlock()
	if b == nil {
		return nil
	}
	l, err := parseDrives(b, s.cfg.StorageDir, s.store.Get().Storages)
	if err != nil {
		log.Print("drives: ", err)
	}
	return l
}

func (s *Server) hostDrive(name string) *ServerDrive {
	l := s.hostDrives()
	if i := slices.IndexFunc(l, func(d ServerDrive) bool { return d.Device == name }); i >= 0 {
		return &l[i]
	}
	return nil
}

// storages and pools that are on the drive.
func (d *ServerDrive) holds() (storages, pools []string) {
	for _, p := range d.Parts {
		if p.StorageID != "" {
			storages = append(storages, p.StorageID)
		}
		if p.PoolID != "" {
			pools = append(pools, p.PoolID)
		}
	}
	return
}

// What a drive of the server may be needed for.
const (
	driveRead  = "read"  // all of it, for a backup
	driveWrite = "write" // all of it, for a restore
	driveShare = "share" // all of it, over the network
)

// hostDriveFree says why a whole drive of the server can't be used.
func (s *Server) hostDriveFree(path, what string) error {
	st := s.store.Get()
	x := st.Host.disk(path)
	if x == nil {
		return errors.New("that drive is not in the server any more")
	}
	d := s.hostDrive(x.Name)
	if d == nil {
		return errors.New("that drive is not in the server any more")
	}
	if d.System {
		return errors.New("the server runs from this drive")
	}
	if d.Blocked != "" {
		return errors.New("this drive can't be used for that. " + d.Blocked)
	}
	storages, pools := d.holds()
	for _, id := range pools {
		if p := st.pool(id); p != nil {
			return fmt.Errorf("the thin storage %s is on this drive", p.Name)
		}
		return errors.New("a thin storage is on this drive")
	}
	if what != driveRead {
		for _, id := range storages {
			return fmt.Errorf("the storage %s is on this drive. Remove it under Storage first. Its files stay", st.storage(id).Name)
		}
	}
	return nil
}

// hostDriveIdle makes sure that no share and no job uses a drive that is about to
// be formatted.
func (s *Server) hostDriveIdle(device string) error {
	h, a := s.store.Get().Host, s.hub.get(hostID)
	if h == nil || h.Inventory == nil {
		return nil
	}
	for _, d := range h.Inventory.Disks {
		if d.Name != device {
			continue
		}
		if h.shared(d.Path) != nil {
			return errors.New("this drive is shared over the network. Stop sharing it first, under Hardware of the server")
		}
		if a != nil && a.occupied() != nil {
			return errors.New("a test, a scan, a backup or a restore is running on the server. Wait for it or cancel it first")
		}
	}
	return nil
}

// updateHost follows the hardware of the server.
func (s *Server) updateHost(inv *proto.Inventory) {
	x := *inv
	x.Disks = slices.Clone(inv.Disks)
	for i := range x.Disks {
		// What the server runs from counts like the iPXE drive of a client.
		d := s.hostDrive(x.Disks[i].Name)
		x.Disks[i].BootDrive = x.Disks[i].BootDrive || d == nil || d.System || d.Blocked != ""
	}
	a, _ := json.Marshal(&x)
	if h := s.store.Get().Host; h != nil {
		if b, _ := json.Marshal(h.Inventory); string(a) == string(b) {
			return
		}
	}
	s.store.Update(func(st *State) error {
		if st.Host == nil {
			st.Host = newHost()
		}
		st.Host.Inventory, st.Host.InventoryAt = &x, time.Now()
		return nil
	})
}

// storageFolder is where a partition is mounted that is a storage. Whoever
// writes to it holds it until done is called.
func (s *Server) storageFolder(p proto.Partition, write bool) (string, func(), error) {
	for _, d := range s.hostDrives() {
		for _, x := range d.Parts {
			if x.Device != p.Name {
				continue
			}
			if x.System || x.PoolID != "" {
				return "", nil, errors.New("this partition belongs to the server")
			}
			st := s.store.Get().storage(x.StorageID)
			if st == nil {
				return "", nil, nil
			}
			if l := s.storage.Live(st.ID); !l.Online {
				s.storage.Kick()
				return "", nil, fmt.Errorf("the storage %s is not available now", st.Name)
			}
			dir := filepath.Join(s.cfg.StorageDir, st.ID)
			if !write {
				return dir, func() {}, nil
			}
			if err := s.storage.hold(st); err != nil {
				return "", nil, err
			}
			return dir, func() {
				if err := s.storage.release(st); err != nil {
					s.events.add(s.ctx, 0, "Close the storage "+st.Name, err)
				}
				s.storage.Kick()
			}, nil
		}
	}
	return "", nil, nil
}

// storageIdle makes sure that nobody reads from a storage on a drive.
func (s *Server) storageIdle(st *State, id string) error {
	if n := s.sharedFrom(st, id); n != "" {
		return fmt.Errorf("the folder %s on this drive is shared over the network. Stop sharing first", n)
	}
	return s.storageUnused(st, id)
}

// storageUnused is storageIdle without the shares, which can wait for a job.
func (s *Server) storageUnused(st *State, id string) error {
	if s.shareOpen(id) {
		return errWriting
	}
	for _, c := range st.machines() {
		if a := s.hub.get(c.ID); a.vmRuns() && c.usesFile(id, "") || slices.ContainsFunc(c.Uses, func(u DiskUse) bool { return u.Storage == id }) {
			return fmt.Errorf("a VM or container of %s uses a file on this drive. Shut it down first", c.who())
		}
	}
	return nil
}

// sharedFrom is the name of a shared folder that is on a storage, or empty.
func (s *Server) sharedFrom(st *State, storage string) string {
	return s.sharedPart(st, func(p ServerPart) bool { return p.StorageID == storage })
}

func (s *Server) sharedPart(st *State, is func(ServerPart) bool) string {
	if st.Host == nil || len(st.Host.Shares) == 0 {
		return ""
	}
	for _, d := range s.hostDrives() {
		for _, p := range d.Parts {
			if !is(p) {
				continue
			}
			for _, x := range st.Host.Shares {
				if q := st.Host.disk(x.Drive); q != nil && x.What == proto.ShareFiles {
					for _, y := range q.Partitions {
						if y.Path == x.Partition && y.Name == p.Device {
							return x.Name
						}
					}
				}
			}
		}
	}
	return ""
}

// pauseDrive unmounts the storages on a drive of the server, so that a backup
// copies all of it at one moment. They come back when the result is called.
func (s *Server) pauseDrive(ctx context.Context, path string) (func(), error) {
	st := s.store.Get()
	x := st.Host.disk(path)
	if x == nil {
		return func() {}, nil
	}
	d := s.hostDrive(x.Name)
	if d == nil {
		return func() {}, nil
	}
	l, _ := d.holds()
	if len(l) == 0 {
		return func() {}, nil
	}
	files := slices.ContainsFunc(st.Host.Shares, func(x *Share) bool { return x.Drive == path })
	back := func() {
		for _, id := range l {
			s.storage.resume(id)
		}
		s.storage.Kick()
		if files {
			for i := 0; i < 20 && slices.ContainsFunc(l, func(id string) bool { return !s.storage.Live(id).Online }); i++ {
				time.Sleep(500 * time.Millisecond)
			}
			s.holdShares(ctx, path, false)
		}
	}
	if files { // they are folders of the storages
		for _, x := range st.Host.Shares {
			if x.Drive == path && len(s.hub.get(hostID).shareUsers(x.ID)) > 0 {
				return nil, fmt.Errorf("somebody is connected to the folder %s on this drive. Stop sharing first", x.Name)
			}
		}
		if err := s.holdShares(ctx, path, true); err != nil {
			back()
			return nil, err
		}
	}
	for _, id := range l { // a folder that others may write to counts as in use
		if err := s.storageUnused(st, id); err != nil {
			back()
			return nil, err
		}
		if !s.storage.pause(id, "the drive is being backed up") {
			back()
			return nil, errWriting
		}
		if err := s.unmountStorage(ctx, id, st); err != nil {
			back()
			return nil, err
		}
	}
	return back, nil
}

// holdShares takes the shares of a drive away for a while, or brings them back.
func (s *Server) holdShares(ctx context.Context, drive string, hold bool) error {
	s.shares.mu.Lock()
	if s.shares.held == nil {
		s.shares.held = map[string]bool{}
	}
	s.shares.held[drive] = hold
	s.shares.mu.Unlock()
	return s.sendShares(ctx, hostID, "")
}

func (s *Server) unmountStorage(ctx context.Context, id string, st *State) error {
	sys := s.sys.with(ctx)
	dir := filepath.Join(s.cfg.StorageDir, id)
	s.storage.unexport(dir, st.Settings)
	sys.run("exportfs", "-f")
	if _, err := sys.run("mountpoint", "-q", dir); err == nil {
		if _, err := sys.run("umount", dir); err != nil {
			return errors.New("a client still reads from this drive. Try again in a minute")
		}
	}
	return nil
}

// resumeAfter brings the storages back when the job of the server has ended.
func (s *Server) resumeAfter(job string, back func()) {
	go func() {
		defer back()
		for s.ctx.Err() == nil {
			time.Sleep(time.Second)
			if h := s.store.Get().Host; h == nil || h.Backup == nil || h.Backup.ID != job || h.Backup.State != proto.JobRunning {
				return
			}
		}
	}()
}

// ---- web interface ----

// hostClientView is the server's own client, without what only real ones have.
func (s *Server) hostClientView(st *State) clientView {
	h := st.Host
	if h == nil {
		h = newHost()
	}
	v := clientView{ID: hostID, Name: "This server", Test: h.Test, Backup: h.Backup, Restore: h.Restore, Scan: h.Scan, BackupPlan: h.BackupPlan, InventoryAt: h.InventoryAt,
		Inventory: h.Inventory, BackupTargets: s.backupTargets(st, h), BitLockerKeys: st.bitLockerKeys(h), VMDisks: s.vmDiskViews(st, h), VMs: s.vmViews(st, h), Several: true, Console: h.Console, StorageKey: h.StorageKey, BootMAC: h.BootMAC, DiskNames: map[string]string{}, Uses: shownUses(h.Uses), Deploy: s.shownDeploy(hostID, h.Deploy), Copy: h.Copy, Containers: []ctView{}, Desktops: []DesktopRef{}, VMProblem: errText(s.hostVMProblem(st)), IP: st.Settings.IP(), USB: h.USB, Shares: h.shareViews(), Backups: h.Backups}
	if a := s.hub.get(hostID); a != nil {
		v.Online, v.Mode = true, a.mode
		a.mu.Lock()
		v.Status = h.shownStatus(a.status)
		a.mu.Unlock()
		v.Version = a.version
		if v.Status != nil {
			j := v.Status.Job
			v.Copy = h.Copy.live(j)
			v.Test, v.Backup, v.Restore, v.Scan = h.Test.live(j), h.Backup.live(j), h.Restore.live(j), h.Scan.live(j)
		}
	}
	if r := h.shownVM(s.hub.get(hostID)); r != nil {
		v.VM, v.VMID, v.HasNVRAM, v.DiskNames = &r.Config, r.ID, len(*r.vars(r.Config.SecureBoot)) > 0, st.diskLabels(h, &r.Config)
	}
	if h.Inventory != nil {
		v.MaxMemoryMB, v.GoodMemoryMB = h.maxMemory(), h.goodMemory()
	}
	return v
}

func (s *Server) hostDriveRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/clients/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		if !s.cancelWaiting(id) {
			if err := s.command(r.Context(), id, "Cancel test, scan, backup or restore", proto.CmdJobCancel, nil, 30*time.Second); err != nil {
				httpError(w, http.StatusConflict, err)
				return
			}
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /api/clients/{id}/scan", s.handleDriveScan)
}

// handleDriveScan scans only the chosen drives of one machine.
func (s *Server) handleDriveScan(w http.ResponseWriter, r *http.Request) {
	id, found := s.pathClient(w, r)
	if !found {
		return
	}
	var in struct {
		Drives   []string `json:"drives"`
		Thorough bool     `json:"thorough"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	c := s.store.Get().client(id)
	err := errors.New("choose a drive")
	if len(in.Drives) > 0 {
		err = nil
	}
	for _, p := range in.Drives {
		if d := c.disk(p); d == nil || id != hostID && d.BootDrive {
			err = errors.New("that drive is not in this machine any more. Refresh the hardware")
		}
	}
	if err == nil && id == hostID {
		err = s.scanMemory()
	}
	if err == nil && s.hub.get(id) != nil {
		err = s.drivesBusy(id, in.Drives)
	}
	run := ""
	if err == nil {
		x := Schedule{Engine: EngineClam, Thorough: in.Thorough, Targets: Targets{Clients: []int{id}}, OnlyDrives: in.Drives, SignedHours: 6}
		run, err = s.startScan(r.Context(), x)
	}
	if err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, map[string]string{"id": run})
}

func (s *Server) scanMemory() error {
	if free := memInfo()["MemAvailable"]; free < 2200<<20 && !s.cfg.Dev {
		return fmt.Errorf("a virus scan needs about 2.2 GB of free memory, and the server has %s", sizeText(free))
	}
	return nil
}

// drivesBusy says which running VM or other job needs one of the drives. Jobs on
// some drives go on beside VMs on others.
func (s *Server) drivesBusy(id int, drives []string) error {
	if err := s.busyWith(id, false); err != nil {
		return err
	}
	c, a := s.store.Get().client(id), s.hub.get(id)
	if c == nil || a == nil {
		return nil
	}
	for _, v := range append(a.running(), s.store.Get().lentVMs(c)...) {
		r, have := c.vm(v.VMID), v.Config
		if have == nil && r != nil {
			have = &r.Config
		}
		if have == nil {
			continue
		}
		for _, p := range c.drivesIn(have) {
			if slices.Contains(drives, p) {
				name := "a VM"
				if r != nil {
					name = "the VM " + r.Name
				}
				return fmt.Errorf("%s runs and uses this drive. Shut it down first", name)
			}
		}
	}
	return nil
}

// drivesIn lists the client's own drives that a VM has, also for files on them.
func (c *Client) drivesIn(cfg *proto.VMConfig) []string {
	var out []string
	for _, d := range cfg.Disks {
		if d.Path == "" {
			continue
		}
		p := d.Path
		if x, _ := c.partition(p); x != nil {
			p = x.Path
		}
		out = append(out, p)
	}
	return out
}

// jobFree says why a VM can't start beside the job that runs on the client.
func (c *Client) jobFree(a *agentConn, cfg *proto.VMConfig) error {
	err := a.occupied()
	if err == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	j := a.status.Job
	if !j.Running() || len(j.Drives) == 0 || a.status.Install != nil && a.status.Install.State == proto.InstallRunning {
		return err
	}
	for _, p := range c.drivesIn(cfg) {
		for _, d := range j.Drives {
			if x, _ := c.partition(d); d == p || x != nil && x.Path == p {
				return errors.New(strings.Replace(err.Error(), "on it", "on a drive of this VM", 1))
			}
		}
	}
	return nil
}
