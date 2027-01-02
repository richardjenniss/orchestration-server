package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// The disks of the VMs: what they may be, how a client reaches them, and that
// only one client writes to one at a time.

// DiskUse is a disk that a running VM or container of a client writes to. It is saved
// before the VM starts, so that nobody else gets the disk, also after a restart
// of this server.
type DiskUse struct {
	Key     string `json:"key"` // the same for everybody who would use this disk
	Label   string `json:"label"`
	Storage string `json:"storage,omitempty"`
	File    string `json:"file,omitempty"`
	VM      string `json:"vm,omitempty"`  // its UUID, or ctOwner of a container
	Via     string `json:"via,omitempty"` // how the client writes to a storage of this server: nfs or smb
	// A volume of a thin storage of this server. Via is iscsi or nvme then.
	Pool     string `json:"pool,omitempty"`
	ReadOnly bool   `json:"readOnly,omitempty"`
	// A disk that another client lends for one of its VMs, see away.go.
	Lender int         `json:"lender,omitempty"`
	LendVM string      `json:"lendVm,omitempty"`
	Lend   *proto.Lend `json:"lend,omitempty"`
}

const (
	maxDisks    = 16
	maxSATA     = 11 // twelve ports, one for the CD with an answer file
	minDiskSize = 1 << 20
	maxDiskSize = 64 << 40
)

var (
	discFiles = []string{".iso"}
	diskFiles = map[string]string{".qcow2": "qcow2", ".vhdx": "vhdx", ".raw": "raw", ".img": "raw"}
)

func (c *Client) usesDisk(f func(*proto.VMDisk) bool) bool {
	for _, r := range c.VMs {
		for i := range r.Config.Disks {
			if f(&r.Config.Disks[i]) {
				return true
			}
		}
	}
	return slices.ContainsFunc(c.Containers, func(x *ClientCT) bool { return f(&x.Config.Disk) })
}

// usesFile tells that a VM of this client has a file of a storage, or with p
// empty any file of it.
func (c *Client) usesFile(storage, p string) bool {
	return c.usesDisk(func(d *proto.VMDisk) bool {
		if d.Kind != proto.DiskFile || d.Storage != storage {
			return false
		}
		f, err := c.expand(d.File)
		return p == "" || err != nil || f == p
	}) || slices.ContainsFunc(c.Uses, func(u DiskUse) bool { return u.Storage == storage && (p == "" || u.File == p) })
}

// partition finds a file system on a client's own drives.
func (c *Client) partition(p string) (*proto.Disk, *proto.Partition) {
	if c.Inventory != nil {
		for i := range c.Inventory.Disks {
			d := &c.Inventory.Disks[i]
			for j := range d.Partitions {
				if d.Partitions[j].Path == p {
					return d, &d.Partitions[j]
				}
			}
		}
	}
	return nil, nil
}

// ---- checking the settings ----

func validateDisks(st *State, c *Client, v *proto.VMConfig) error {
	if len(v.Disks) > maxDisks {
		return fmt.Errorf("at most %d drives are supported", maxDisks)
	}
	sata := 0
	ids, seen, whole := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i := range v.Disks {
		d := &v.Disks[i]
		if d.ID != "" && (!diskIDRE.MatchString(d.ID) || ids[d.ID]) {
			return errors.New("the list of drives is damaged")
		}
		ids[d.ID] = true
		if d.CDROM {
			d.Bus, d.Format, d.Bytes = "", "", 0
		} else if d.Bus != "sata" && d.Bus != "virtio" {
			return errors.New("unknown drive connection type")
		}
		if d.CDROM || d.Bus == "sata" {
			sata++
		}
		if err := validateDisk(st, c, d); err != nil {
			return err
		}
		if k := strings.Join([]string{d.Kind, d.Path, d.Storage, d.File, d.Connection}, "|"); !d.CDROM && d.Kind != proto.DiskClone {
			if seen[k] {
				return errors.New("a drive is listed twice")
			}
			seen[k] = true
		}
		if d.Kind == proto.DiskDrive {
			whole[d.Path] = true
		}
	}
	for _, d := range v.Disks {
		if d.Kind == proto.DiskLocal {
			if x, _ := c.partition(d.Path); x != nil && whole[x.Path] {
				return fmt.Errorf("the VM can't have the whole drive %s and also use a file on it", driveName(x))
			}
		}
	}
	if sata > maxSATA {
		return fmt.Errorf("at most %d SATA and CD/DVD drives are supported. Use VirtIO for the others", maxSATA)
	}
	v.SetIDs()
	return nil
}

var diskIDRE = regexp.MustCompile(`^(disk|cd)[0-9]{1,3}$`)

func validateDisk(st *State, c *Client, d *proto.VMDisk) error {
	keep := proto.VMDisk{ID: d.ID, CDROM: d.CDROM, Kind: d.Kind, Bus: d.Bus}
	file := func() error {
		keep.File = d.File
		if err := checkPlaceholders(d.File); err != nil {
			return err
		}
		if err := checkFilePath(d.File); err != nil {
			return err
		}
		if d.CDROM {
			return nil
		}
		keep.Format, keep.Bytes = d.Format, d.Bytes
		if !slices.Contains(proto.DiskFormats, d.Format) {
			return errors.New("unknown format of a disk file")
		}
		if d.Bytes != 0 {
			return checkDiskSize(d.Bytes)
		}
		return nil
	}
	switch d.Kind {
	case "":
		if !d.CDROM {
			return errors.New("a drive has no disk")
		}
	case proto.DiskDrive:
		if d.CDROM {
			return errors.New("a CD/DVD drive needs an ISO file")
		}
		x := c.disk(d.Path)
		if x == nil {
			return fmt.Errorf("drive %s is not in this client's inventory", d.Path)
		}
		if x.BootDrive && c.ID == hostID {
			return errors.New("the server runs from this drive, or a storage uses it")
		}
		if x.BootDrive {
			return errors.New("the client's iPXE drive can't be given to the VM")
		}
		keep.Path = d.Path
	case proto.DiskFile:
		x := st.storage(d.Storage)
		if x == nil {
			return errors.New("the storage of a disk file is not there any more")
		}
		if !x.forFiles() {
			return fmt.Errorf("storage %q is only for backups", x.Name)
		}
		keep.Storage = d.Storage
		if err := file(); err != nil {
			return err
		}
		if what := st.ownVolume(d.Storage, d.File); what != "" {
			return fmt.Errorf("that file is %s. Add a copy of a root image instead", what)
		}
	case proto.DiskLocal:
		x, p := c.partition(d.Path)
		if c.ID == hostID {
			return errors.New("add this drive under Storage of the server first. Then choose a file on that storage")
		}
		if p == nil {
			return errors.New("the drive with a disk file is not in this client any more")
		}
		if x.BootDrive {
			return errors.New("the client's iPXE drive can't hold files for the VM")
		}
		if !storageFS[p.FSType] {
			return errors.New("the client can't use the file system on that partition")
		}
		keep.Path = d.Path
		if err := file(); err != nil {
			return err
		}
	case proto.DiskSAN:
		if d.CDROM {
			return errors.New("a CD/DVD drive needs an ISO file")
		}
		if st.connection(d.Connection) == nil {
			return errors.New("the connection of a drive is not there any more")
		}
		keep.Connection = d.Connection
	case proto.DiskClone:
		if err := st.validateClone(d); err != nil {
			return err
		}
		keep.Image, keep.Place, keep.Via, keep.Answer, keep.Computer = d.Image, d.Place, d.Via, d.Answer, d.Computer
	default:
		return errors.New("unknown kind of drive")
	}
	*d = keep
	return nil
}

func checkDiskSize(n uint64) error {
	if n < minDiskSize || n > maxDiskSize || n%512 != 0 {
		return errors.New("the size of a disk must be between 1 MB and 64 TB")
	}
	return nil
}

// ---- opening disks ----

// diskPlan is a VM's disk after everything about it was looked up.
type diskPlan struct {
	disk   proto.VMDisk
	source *proto.DiskSource // not complete for files on a storage, see planShare
	use    *DiskUse          // nil when it is only read
	file   string
}

func (s *Server) planDisk(st *State, c *Client, vm string, d proto.VMDisk) (*diskPlan, error) {
	p := &diskPlan{disk: d}
	if d.Empty() {
		return p, nil
	}
	if d.Kind == proto.DiskClone {
		return s.planClone(st, c, vm, d)
	}
	if d.Kind == proto.DiskLent {
		return st.planLent(c, vm, d)
	}
	if d.Kind == proto.DiskDrive || d.Kind == proto.DiskLocal {
		// Only VMs of this client can reach it, see drivesFree.
		if d.Kind == proto.DiskDrive {
			return p, nil
		}
		x, part := c.partition(d.Path)
		if part == nil {
			return nil, errors.New("the client's drive with a disk file is missing")
		}
		f, err := c.expand(d.File)
		if err != nil {
			return nil, err
		}
		p.file = f
		p.source = &proto.DiskSource{Label: f + " on " + driveName(x), Device: d.Path, File: f, Format: d.Format, ReadOnly: d.CDROM}
		if strings.Contains(d.File, "{") && !c.made(d.Path, f) {
			p.source.Create = d.Bytes
		}
		return p, nil
	}
	if d.Kind == proto.DiskSAN {
		x := st.connection(d.Connection)
		if x == nil {
			return nil, errors.New("the connection of a drive was removed. Change it under Hardware of the VM")
		}
		n, err := x.check(st.namesFor(c, vm, d.Connection))
		if err != nil {
			return nil, err
		}
		p.source = &proto.DiskSource{Label: x.Name + ": " + sanPlace(n), SAN: n}
		p.use = &DiskUse{Key: sanKey(n), Label: p.source.Label}
		return p, nil
	}
	x := st.storage(d.Storage)
	if x == nil {
		return nil, errors.New("the storage of a drive was removed. Change it under Hardware of the VM")
	}
	f, err := c.expand(d.File)
	if err == nil {
		err = checkFilePath(f)
	}
	if err != nil {
		return nil, err
	}
	p.file = f
	p.source = &proto.DiskSource{Label: f + " on " + x.Name, File: f, Format: d.Format, ReadOnly: d.CDROM}
	if d.CDROM {
		return p, s.isoFor(st, c, p.source, &proto.ISORef{Storage: d.Storage, Path: f})
	}
	p.use = &DiskUse{Key: "file|" + x.ID + "|" + strings.ToLower(f), Label: p.source.Label, Storage: x.ID, File: f, Via: s.writeVia(c, x)}
	return p, nil
}

const (
	viaNFS = "nfs"
	viaSMB = "smb"
	viaOwn = "own" // it is a drive of this server, and so is the VM
)

// writeVia tells how a client writes to a storage. Empty is directly, to a NAS.
func (s *Server) writeVia(c *Client, x *Storage) string {
	if c.ID == hostID {
		if x.Kind == "usb" {
			return viaOwn
		}
		return ""
	}
	if x.Relay || s.storage.Live(x.ID).ViaServer { // NFS can't pass on every file system
		return viaSMB
	}
	if x.Kind == "usb" {
		return viaNFS
	}
	return ""
}

// isoFor says where a machine reads an ISO file.
func (s *Server) isoFor(st *State, c *Client, src *proto.DiskSource, ref *proto.ISORef) (err error) {
	x := st.storage(ref.Storage)
	if c.ID != hostID || x == nil {
		src.Share, err = s.storage.isoSource(st, ref)
		return err
	}
	if x.Kind == "usb" {
		if l := s.storage.Live(x.ID); !l.Online {
			return fmt.Errorf("storage %q is not available: %s", x.Name, l.Error)
		}
		src.Local = filepath.Join(s.cfg.StorageDir, x.ID)
		return nil
	}
	nas := MountSource(x)
	nas.Path = ref.Path
	src.Share = &nas
	return nil
}

// complete fills in the share of a file that the client writes to.
func (s *Server) complete(st *State, p *diskPlan) {
	if p.use != nil && p.use.Lend != nil {
		if h := st.client(p.use.Lender); h != nil {
			p.source.NBD = &proto.NBDDisk{Host: h.LastIP, Port: p.use.Lend.Port, Key: p.use.Lend.Key}
		}
		return
	}
	if p.use == nil || p.use.Storage == "" {
		return
	}
	x := st.storage(p.use.Storage)
	switch p.use.Via {
	case viaSMB:
		p.source.Share = &proto.ISOSource{Kind: "cifs", Server: st.Settings.IP(), Share: x.ID, User: smbUser, Password: smbPassword(st.Secret)}
	case viaOwn:
		p.source.Local = filepath.Join(s.cfg.StorageDir, x.ID)
	case viaNFS:
		p.source.Share = &proto.ISOSource{Kind: "nfs", Server: st.Settings.IP(), Share: filepath.Join(s.cfg.StorageDir, x.ID)}
	default:
		src := MountSource(x)
		p.source.Share = &src
	}
}

// made tells that a disk file with a placeholder in its name was made before.
// When such a file is gone, a new empty one must not take its place.
func (c *Client) made(place, file string) bool {
	return slices.Contains(c.MadeDisks, place+"|"+file)
}

// diskFree tells who else writes to a disk. owner is the VM or container that wants it.
func (s *State) diskFree(client int, owner, key string) error {
	for _, c := range s.machines() {
		for _, u := range c.Uses {
			if u.Key != key || u.ReadOnly || c.ID == client && u.VM == owner {
				continue
			}
			if isCTOwner(u.VM) {
				return fmt.Errorf("%s is in use by a container of %s", u.Label, c.who())
			}
			if r := c.vmByUUID(u.VM); r != nil && len(c.VMs) > 1 {
				return fmt.Errorf("%s is in use by the VM %s of %s", u.Label, r.Name, c.who())
			}
			return fmt.Errorf("%s is in use by the VM of %s", u.Label, c.who())
		}
	}
	return nil
}

// jobOwner has the disks that a job of the client works with while their VM is off.
const jobOwner = ""

// reserve makes sure that nobody else writes to these disks, and opens the
// storages for the client. releaseUses undoes it. owner is the UUID of the VM,
// ctOwner of a container or jobOwner, more is what else it needs meanwhile.
func (s *Server) reserve(id int, owner string, plans []*diskPlan, more ...DiskUse) error {
	st := s.store.Get()
	uses := slices.Clone(more)
	for _, p := range plans {
		if p.use == nil {
			continue
		}
		if p.use.Storage != "" {
			if l := s.storage.Live(p.use.Storage); !l.Online {
				return fmt.Errorf("storage %q is not available: %s", st.placeName(p.use.Storage), l.Error)
			}
		}
		if slices.ContainsFunc(uses, func(u DiskUse) bool { return u.Key == p.use.Key }) {
			return fmt.Errorf("two drives are the same disk: %s", p.use.Label)
		}
		p.use.VM = owner
		uses = append(uses, *p.use)
	}
	inUse := s.diskOwners(id)
	if err := s.store.Update(func(st *State) error {
		if c := st.client(id); c != nil && !isCTOwner(owner) { // what an earlier VM had is free again
			c.Uses = slices.DeleteFunc(c.Uses, func(u DiskUse) bool { return u.VM != owner && !inUse(u.VM) })
		}
		for _, u := range uses {
			if err := st.diskFree(id, owner, u.Key); err != nil {
				return err
			}
		}
		c := st.client(id)
		if c == nil {
			return errors.New("no such client")
		}
		c.Uses = slices.DeleteFunc(c.Uses, func(u DiskUse) bool { return u.VM == owner })
		st.lendPorts(uses)
		c.Uses = append(c.Uses, uses...)
		return nil
	}); err != nil {
		return err
	}
	for _, p := range plans {
		for _, u := range uses {
			if p.use != nil && u.Lend != nil && u.Key == p.use.Key {
				p.use.Lend = u.Lend
			}
		}
	}
	if err := cmp.Or(s.syncVMShares(), s.syncLenders(uses)); err != nil {
		s.releaseUses(id, owner)
		return err
	}
	return nil
}

// openDisks reserves the disks of a VM, makes files that are missing, and
// returns what the client needs to open them.
func (s *Server) openDisks(id int, vm string, cfg *proto.VMConfig, more ...DiskUse) (map[string]*proto.DiskSource, error) {
	st := s.store.Get()
	c := st.client(id)
	if c == nil {
		return nil, errors.New("no such client")
	}
	var plans []*diskPlan
	for _, d := range cfg.Disks {
		p, err := s.planDisk(st, c, vm, d)
		if err != nil {
			return nil, err
		}
		plans = append(plans, p)
	}
	err := s.reserve(id, cfg.UUID, plans, more...)
	if err != nil {
		return nil, err
	}
	out := map[string]*proto.DiskSource{}
	var made []string
	for _, p := range plans {
		if err != nil {
			break
		}
		if p.source == nil {
			continue
		}
		s.complete(st, p)
		if p.disk.Kind == proto.DiskFile && p.use != nil {
			if strings.Contains(p.disk.File, "{") && !c.made(p.disk.Storage, p.file) {
				if p.disk.Bytes > 0 {
					if err = s.makeDisk(p.disk.Storage, p.file, p.disk.Format, p.disk.Bytes); errors.Is(err, errFileExists) {
						err = nil
					}
				}
				made = append(made, p.disk.Storage+"|"+p.file)
			}
		}
		if p.source.Create > 0 {
			made = append(made, p.disk.Path+"|"+p.file)
		}
		out[p.disk.ID] = p.source
	}
	if err != nil {
		s.releaseUses(id, cfg.UUID)
		return nil, err
	}
	if len(made) > 0 {
		if err := s.store.Update(func(st *State) error {
			if c := st.client(id); c != nil {
				c.MadeDisks = append(c.MadeDisks, made...)
			}
			return nil
		}); err != nil {
			s.releaseUses(id, cfg.UUID)
			return nil, err
		}
	}
	return out, nil
}

// releaseAll is for a client that has started anew or is gone.
func (s *Server) releaseAll(id int) {
	s.release(id, func(DiskUse) bool { return true })
}

// releaseUses gives back what one VM or container of a client had, or its job.
func (s *Server) releaseUses(id int, owner string) {
	s.release(id, func(u DiskUse) bool { return u.VM == owner })
}

func (s *Server) release(id int, which func(DiskUse) bool) {
	c := s.store.Get().client(id)
	if c == nil || !slices.ContainsFunc(c.Uses, which) {
		return
	}
	lent := slices.Clone(c.Uses)
	s.store.Update(func(st *State) error {
		if c := st.client(id); c != nil {
			c.Uses = slices.DeleteFunc(c.Uses, which)
		}
		return nil
	})
	if err := s.syncVMShares(); err != nil {
		s.events.add(s.ctx, 0, "Close the storage of a VM", err)
	}
	s.storage.Kick()
	go s.syncLenders(lent)
}

// starting tells that a VM is about to start. Until then the client still
// reports that none runs.
func (s *Server) setStarting(id int, on bool) {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if on {
		s.startingVM[id]++
	} else if s.startingVM[id]--; s.startingVM[id] <= 0 {
		delete(s.startingVM, id)
	}
}

// tryStarting is setStarting for one that must be the only one.
func (s *Server) tryStarting(id int) bool {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if s.startingVM[id] > 0 {
		return false
	}
	s.startingVM[id]++
	return true
}

func (s *Server) isStarting(id int) bool {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	return s.startingVM[id] > 0
}

// vmReport releases the disks of VMs that a client does not run any more.
func (s *Server) vmReport(id int, st *proto.Status) {
	s.ctReport(id, st)
	if c := s.store.Get().client(id); c == nil || c.usesVMDisk() || c.copying() || s.isStarting(id) || c.Deploy.vmDisk() {
		return
	}
	inUse := s.diskOwners(id)
	s.release(id, func(u DiskUse) bool { return !inUse(u.VM) })
}

// ---- storages that VMs write to ----

// syncVMShares opens the storages of this server for the clients whose VMs
// write to them, and closes the others. It can be repeated at any time.
func (s *Server) syncVMShares() error {
	s.vmShareMu.Lock()
	defer s.vmShareMu.Unlock()
	st := s.store.Get()
	nfs, smb := map[string][]string{}, map[shareKey]shareUse{}
	for _, c := range st.machines() {
		for _, u := range c.Uses {
			if st.storage(u.Storage) == nil {
				continue
			}
			switch u.Via {
			case viaNFS, viaOwn:
				if u.ReadOnly { // everybody may read it anyway
					continue
				}
				ip := c.LastIP
				if u.Via == viaOwn {
					ip = "" // only held open for writing
				}
				if !slices.Contains(nfs[u.Storage], ip) {
					nfs[u.Storage] = append(nfs[u.Storage], ip)
				}
			case viaSMB:
				k := shareKey{c.ID, u.Storage}
				smb[k] = shareUse{u.Storage, !u.ReadOnly || smb[k].write}
			}
		}
	}
	return errors.Join(s.storage.setWriters(st, nfs), s.setVMShares(st, smb), s.syncVolumes(st))
}

// setVMShares is the same for the storages that go through Samba.
func (s *Server) setVMShares(st *State, want map[shareKey]shareUse) error {
	s.shares.mu.Lock()
	defer s.shares.mu.Unlock()
	before, old := s.shares.uses(), maps.Clone(s.shares.open)
	changed := false
	for k := range s.shares.open {
		if _, keep := want[k]; k.storage != "" && !keep {
			delete(s.shares.open, k)
			changed = true
		}
	}
	for k, u := range want {
		if s.shares.open[k] == u {
			continue
		}
		if l := s.storage.Live(u.id); !l.Online {
			return errStorageAway // tried again later
		}
		s.shares.open[k] = u
		changed = true
	}
	if !changed {
		return nil
	}
	if err := s.applyShares(st, before); err != nil {
		tried := s.shares.uses()
		s.shares.open = old
		s.applyShares(st, tried)
		return err
	}
	return nil
}

var errStorageAway = errors.New("the storage is not available")

// watchVMShares opens the storages again after a restart of this server, once
// their drives are there.
func (s *Server) watchVMShares() {
	for {
		s.syncVMShares()
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

// setWriters lets these clients, by storage, write over NFS. An empty address
// stands for this server itself.
func (g *storageManager) setWriters(s *State, want map[string][]string) error {
	g.mu.Lock()
	have := g.writers
	g.mu.Unlock()
	next := map[string][]string{}
	var errs []error
	for id, ips := range want {
		st := s.storage(id)
		if len(have[id]) == 0 {
			if !g.Live(id).Online {
				errs = append(errs, errStorageAway)
				continue
			}
			if err := g.hold(st); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		slices.Sort(ips)
		next[id] = ips
	}
	g.mu.Lock()
	g.writers = next
	g.mu.Unlock()
	for id, ips := range next {
		if !slices.Equal(ips, have[id]) {
			for _, ip := range ips {
				if ip == "" {
					continue
				}
				if err := g.exportTo(ip, id); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}
	for id, ips := range have {
		for _, ip := range ips {
			if ip != "" && !slices.Contains(next[id], ip) {
				g.sys.run("exportfs", "-u", ip+":"+filepath.Join(g.base, id))
			}
		}
		if len(next[id]) == 0 {
			if st := s.storage(id); st != nil {
				if err := g.release(st); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}
	return errors.Join(errs...)
}

func (g *storageManager) writersOf(id string) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.writers[id]
}

// ---- new disk files ----

func (s *Server) makeDisk(storage, p, format string, size uint64) error {
	if err := checkDiskSize(size); err != nil {
		return err
	}
	if !slices.Contains(proto.DiskFormats, format) {
		return errors.New("unknown format of a disk file")
	}
	w, err := s.createFile(storage, p, 0, false)
	if err != nil {
		return err
	}
	defer w.Abort()
	if size > maxFAT && isFAT(w.root.Name()) {
		return errors.New("this drive has the FAT32 format, which can't hold files of 4 GB or more")
	}
	// The file is complete before it gets its name.
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()
	out, err := trace.Command(ctx, "qemu-img", "create", "-q", "-f", format, filepath.Join(w.root.Name(), w.tmp), fmt.Sprint(size)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("the disk file could not be made: %s", strings.TrimSpace(string(out)))
	}
	return w.Commit()
}

// ---- web interface ----

func (s *Server) diskRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	fail := func(w http.ResponseWriter, err error) { httpError(w, http.StatusConflict, err) }

	mux.HandleFunc("POST /api/storages/{id}/disk", func(w http.ResponseWriter, r *http.Request) {
		var in proto.LocalFile
		if !readJSON(w, r, &in) {
			return
		}
		id := r.PathValue("id")
		if strings.ContainsAny(in.Path, "{}") {
			fail(w, errors.New("a name with a placeholder is made at the first start of the VM"))
			return
		}
		if err := s.makeDisk(id, in.Path, in.Format, in.Bytes); err != nil {
			fail(w, err)
			return
		}
		s.events.add(r.Context(), 0, "Disk "+in.Path+" made", nil)
		writeJSON(w, ok)
	})
	// Files on the client's own drives.
	device := func(w http.ResponseWriter, id int, dev string) bool {
		d, p := s.store.Get().client(id).partition(dev)
		if p == nil || d.BootDrive || !storageFS[p.FSType] {
			fail(w, errors.New("the client can't use that partition for files"))
			return false
		}
		return true
	}
	mux.HandleFunc("GET /api/clients/{id}/local-files", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		dev, p := r.URL.Query().Get("device"), strings.Trim(r.URL.Query().Get("path"), "/")
		if !found || !device(w, id, dev) {
			return
		}
		if p != "" && (!filepath.IsLocal(p) || path.Clean(p) != p || hiddenPath(p)) {
			http.NotFound(w, r)
			return
		}
		l := []proto.FileEntry{}
		if err := s.askClient(r.Context(), id, proto.CmdFiles, proto.LocalFile{Device: dev, Path: p}, 45*time.Second, &l); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]any{"path": p, "entries": l})
	})
	mux.HandleFunc("POST /api/clients/{id}/local-disk", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		var in proto.LocalFile
		if !found || !readJSON(w, r, &in) || !device(w, id, in.Device) {
			return
		}
		err := checkFilePath(in.Path)
		if err == nil {
			err = checkDiskSize(in.Bytes)
		}
		if err == nil && !slices.Contains(proto.DiskFormats, in.Format) {
			err = errors.New("unknown format of a disk file")
		}
		if err == nil {
			err = s.askClient(r.Context(), id, proto.CmdDiskMake, in, time.Minute, nil)
		}
		s.events.add(r.Context(), id, "Make disk "+in.Path, err)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, ok)
	})

	// Changing or ejecting a disc works while the VM runs.
	mux.HandleFunc("PUT /api/clients/{id}/media/{disk}", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		var in proto.VMDisk
		if !found || !readJSON(w, r, &in) {
			return
		}
		in.ID, in.CDROM = r.PathValue("disk"), true
		if err := s.changeMedia(r.Context(), id, s.pickVM(id, r), in); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, ok)
	})

	mux.HandleFunc("PUT /api/clients/{id}/storage-key", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		var in struct {
			Key string `json:"key"`
		}
		if !found || !readJSON(w, r, &in) {
			return
		}
		in.Key = strings.ToLower(strings.TrimSpace(in.Key))
		if in.Key != "" && !storageKeyRE.MatchString(in.Key) {
			httpError(w, http.StatusBadRequest, errors.New("the storage ID can have up to 63 letters, digits and dashes"))
			return
		}
		if s.save(w, func(st *State) error {
			c := st.client(id)
			if c == nil {
				return errors.New("no such client")
			}
			if len(c.Uses) > 0 {
				return errors.New("a VM or container of this client is running. Shut it down first")
			}
			if c.StorageKey = in.Key; in.Key == "" {
				c.setStorageKey()
			}
			return nil
		}) {
			s.events.add(r.Context(), id, "Storage ID changed", nil)
			writeJSON(w, ok)
		}
	})

	// For a client that crashed with a running VM and will not come back soon.
	mux.HandleFunc("DELETE /api/clients/{id}/disk-use", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		if s.hub.get(id) != nil {
			fail(w, errors.New("this client is connected. Stop its VM or container instead"))
			return
		}
		s.releaseAll(id)
		s.events.add(r.Context(), id, "Disks released", nil)
		writeJSON(w, ok)
	})
}

// changeMedia puts another disc into a CD/DVD drive of a VM, in the settings and while it runs.
func (s *Server) changeMedia(ctx context.Context, id int, vm string, d proto.VMDisk) error {
	st := s.store.Get()
	c := st.client(id)
	ref := c.vm(vm)
	if ref == nil {
		return errors.New("that VM does not exist any more")
	}
	away, _ := st.guestOf(id, vm)
	if have := ref.Config.Disk(d.ID); have == nil || !have.CDROM {
		return errors.New("the VM has no such CD/DVD drive")
	}
	if err := validateDisk(st, c, &d); err != nil {
		return err
	}
	p, err := s.planDisk(st, c, vm, d)
	if err != nil {
		return err
	}
	if a := s.hub.get(id); a != nil && away == nil && s.runsVM(id, vm) {
		what := "Eject disc"
		if p.source != nil {
			what = "Insert " + p.source.Label
		}
		if err := s.command(ctx, id, c.vmTask(what, vm), proto.CmdMedia, proto.ChangeMedia{VM: vm, Disk: d, Source: p.source}, 90*time.Second); err != nil {
			return err
		}
	}
	err = s.store.Update(func(st *State) error {
		if c := st.client(id); c != nil {
			if r := c.vm(vm); r != nil {
				if x := r.Config.Disk(d.ID); x != nil && x.CDROM {
					*x = d
				}
			}
		}
		return nil
	})
	s.changed()
	return err
}

// vmNow is what a VM was started with, or else what it will be started with. It
// is nil for one that does not exist.
func (s *Server) vmNow(c *Client, vm string) *proto.VMConfig {
	if x := s.hub.get(c.ID).runs(vm); x != nil && x.Config != nil {
		return x.Config
	}
	if r := c.vm(vm); r != nil {
		return &r.Config
	}
	return nil
}

// hasDisk is false for a file with a placeholder in its name that was never made.
func (c *Client) hasDisk(d *proto.VMDisk) bool {
	if d.Kind == proto.DiskClone || !strings.Contains(d.File, "{") {
		return true
	}
	f, err := c.expand(d.File)
	return err != nil || c.made(cmp.Or(d.Storage, d.Path), f)
}

// Backups name a disk of a VM like a drive: "vm:disk0" in the first VM of a
// client and "vm:<VM>/disk0" in the others. Old backups of a schedule are found
// by it, so two VMs must never share a name. A container has one disk: "ct:<ID>".
const vmDiskPrefix = "vm:"

func vmDiskPath(vm, disk string) string {
	if vm != "" {
		disk = vm + "/" + disk
	}
	return vmDiskPrefix + disk
}

func splitVMDisk(drive string) (vm, disk string, ok bool) {
	disk, ok = strings.CutPrefix(drive, vmDiskPrefix)
	if a, b, more := strings.Cut(disk, "/"); more {
		vm, disk = a, b
	}
	return vm, disk, ok
}

// copyable lists the disks of a VM that are not a whole drive of the client.
func copyable(cfg *proto.VMConfig) []proto.VMDisk {
	var out []proto.VMDisk
	for _, d := range cfg.Disks {
		if !d.CDROM && d.Kind != proto.DiskDrive && d.Kind != "" {
			out = append(out, d)
		}
	}
	return out
}

// vmDisk finds the disk that a request names, and how to call it. Without the
// prefix it returns nil.
func (s *Server) vmDisk(st *State, c *Client, drive string) (*proto.VMDisk, string, error) {
	if ct, ok := strings.CutPrefix(drive, choiceCT); ok {
		x := c.container(ct)
		if x == nil {
			return nil, "", errors.New("that container does not exist any more")
		}
		if x.Config.Disk.Kind == "" {
			return nil, "", errors.New("the container " + x.Name + " has no disk any more")
		}
		d := x.Config.Disk
		return &d, "Container " + x.Name + ": " + st.diskLabels(c, &proto.VMConfig{Disks: []proto.VMDisk{d}})[d.ID], nil
	}
	vm, id, ok := splitVMDisk(drive)
	if !ok {
		return nil, "", nil
	}
	cfg, r := s.vmNow(c, vm), c.vm(vm)
	if cfg == nil {
		return nil, "", errors.New("that VM does not exist any more")
	}
	if r != nil && r.Home != nil {
		return nil, "", errors.New("this VM belongs to another client, which can back up its disks while the VM is there")
	}
	if g, v := st.guestOf(c.ID, vm); g != nil && (s.runsVM(g.ID, v.ID) || v.Move != nil) {
		return nil, "", fmt.Errorf("this VM runs on %s now", g.who())
	}
	what := "VM disk " + id
	if r != nil && len(c.VMs) > 1 {
		what = r.Name + ", " + what
	}
	for _, d := range copyable(cfg) {
		if d.ID == id {
			return &d, what + ": " + st.diskLabels(c, cfg)[id], nil
		}
	}
	return nil, "", errors.New("the VM has no such disk any more")
}

// diskLabels names the disks of a client's VM for the web interface.
func (s *State) diskLabels(c *Client, cfg *proto.VMConfig) map[string]string {
	out := map[string]string{}
	for _, d := range cfg.Disks {
		label := ""
		switch d.Kind {
		case "":
			label = "Empty"
		case proto.DiskDrive:
			label = filepath.Base(d.Path)
			if x := c.disk(d.Path); x != nil {
				label = driveName(x)
			}
		case proto.DiskLocal, proto.DiskFile:
			f, err := c.expand(d.File)
			if err != nil {
				f = d.File
			}
			where := "a missing drive"
			if x, _ := c.partition(d.Path); d.Kind == proto.DiskLocal && x != nil {
				where = driveName(x)
			} else if x := s.storage(d.Storage); d.Kind == proto.DiskFile && x != nil {
				where = x.Name
			}
			label = f + " on " + where
		case proto.DiskLent:
			label = "a disk that is missing on its client"
			if r := c.vmByUUID(cfg.UUID); r != nil && r.Home != nil {
				if h, hv := s.origin(c, r.ID); h != c {
					label = s.diskLabels(h, &h.vm(hv).Config)[d.ID] + " of " + h.Name
				}
			}
		case proto.DiskClone:
			label = "Copy of a missing root image"
			if x := s.image(d.Image); x != nil {
				label = "Copy of " + x.Name
			}
		case proto.DiskSAN:
			label = "a missing connection"
			if x := s.connection(d.Connection); x != nil {
				label = x.Name
				if n, err := x.disk(s.namesByUUID(c, cfg.UUID, d.Connection)); err == nil {
					label += ": " + sanPlace(n)
				}
			}
		}
		out[d.ID] = label
	}
	return out
}

func mountedRW(dir string) bool {
	b, _ := os.ReadFile("/proc/self/mounts")
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) > 3 && f[1] == dir {
			return f[3] == "rw" || strings.HasPrefix(f[3], "rw,")
		}
	}
	return false
}

type vmDiskView struct {
	Path  string `json:"path"` // for a backup request
	ID    string `json:"id"`
	Label string `json:"label"`
	Live  bool   `json:"live"`                // its VM can go on during a backup
	Made  bool   `json:"made"`                // false for a file that the first start of the VM makes
	CT    string `json:"container,omitempty"` // the container that it belongs to
	VM    string `json:"vm"`                  // or the VM
	TPM   bool   `json:"tpm,omitempty"`       // its VM has a virtual TPM
}

// vmDiskViews lists the disks of all VMs and containers of a client. Those of VMs that run
// come first.
func (s *Server) vmDiskViews(st *State, c *Client) []vmDiskView {
	out := []vmDiskView{}
	a := s.hub.get(c.ID)
	add := func(vm string) {
		for _, d := range copyable(s.vmNow(c, vm)) {
			path := vmDiskPath(vm, d.ID)
			if _, name, err := s.vmDisk(st, c, path); err == nil {
				out = append(out, vmDiskView{path, strings.ReplaceAll(path[len(vmDiskPrefix):], "/", "-"), name, a.runs(vm) != nil, c.hasDisk(&d), "", vm, c.tpmVM(path) != nil})
			}
		}
	}
	l := a.running()
	for _, x := range l {
		if c.vm(x.VMID) != nil {
			add(x.VMID)
		}
	}
	for _, r := range c.VMs {
		if a.runs(r.ID) == nil {
			add(r.ID)
		}
	}
	for _, x := range c.Containers {
		if _, name, err := s.vmDisk(st, c, choiceCT+x.ID); err == nil {
			out = append(out, vmDiskView{choiceCT + x.ID, x.fileName(), name, false, c.hasDisk(&x.Config.Disk), x.ID, "", false})
		}
	}
	return out
}
