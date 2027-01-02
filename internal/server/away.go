package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// A VM that is off can run on another client. It is a guest there: a ClientVM
// with Home, whose settings follow the VM at home, see followGuests. The VM at
// home can't start meanwhile. Drives that only its own client has are lent to the
// other client over the network, see internal/agent/lend.go. In the end the VM returns, or it
// is kept: then its local drives are copied and the VM at home goes away.

// VMHome is the VM that a guest comes from.
type VMHome struct {
	Client int    `json:"client"`
	VM     string `json:"vm,omitempty"`
}

// vmMove copies the local drives of a guest to where it stays.
type vmMove struct {
	Place movePlace               `json:"place"`
	Job   string                  `json:"job,omitempty"`
	Disk  string                  `json:"disk,omitempty"` // that is copied now
	To    *proto.VMDisk           `json:"to,omitempty"`   // its new place
	Done  map[string]proto.VMDisk `json:"done,omitempty"`
	Start bool                    `json:"start,omitempty"` // the VM afterwards
	Undo  bool                    `json:"undo,omitempty"`  // without a copy, the VM stays at home
	At    time.Time               `json:"at"`
}

// movePlace is a storage, or a partition of the client.
type movePlace struct {
	Storage string `json:"storage,omitempty"`
	Path    string `json:"path,omitempty"`
}

// clientNames are what placeholders stand for on one client. A VM that was kept
// on another client still uses the block storage that its old client's name leads to.
type clientNames struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	UUID       string `json:"uuid"`
	StorageKey string `json:"storageKey"`
	BootMAC    string `json:"bootMac"`
	Serial     string `json:"serial,omitempty"`
}

func (n *clientNames) client() *Client {
	return &Client{ID: n.ID, Name: n.Name, UUID: n.UUID, StorageKey: n.StorageKey, BootMAC: n.BootMAC, Inventory: &proto.Inventory{Serial: n.Serial}}
}

func (c *Client) more(id string) *ClientVM {
	for _, v := range c.MoreVMs {
		if v.ID == id {
			return v
		}
	}
	return nil
}

// guestOf finds where a VM of a client is a guest now.
func (s *State) guestOf(client int, vm string) (*Client, *ClientVM) {
	for _, c := range s.Clients {
		for _, v := range c.MoreVMs {
			if v.Home != nil && v.Home.Client == client && v.Home.VM == vm {
				return c, v
			}
		}
	}
	return nil, nil
}

// origin is where a VM belongs: for a guest its home, otherwise where it is.
func (s *State) origin(c *Client, vm string) (*Client, string) {
	if v := c.more(vm); v != nil && v.Home != nil {
		if h := s.client(v.Home.Client); h != nil && h.vm(v.Home.VM) != nil {
			return h, v.Home.VM
		}
	}
	return c, vm
}

// namesFor is the client whose names a VM uses for a connection.
func (s *State) namesFor(c *Client, vm, connection string) *Client {
	c, vm = s.origin(c, vm)
	if v := c.more(vm); v != nil && v.SANNames[connection] != nil {
		return v.SANNames[connection].client()
	}
	return c
}

func (s *State) namesByUUID(c *Client, uuid, connection string) *Client {
	if r := c.vmByUUID(uuid); r != nil {
		return s.namesFor(c, r.ID, connection)
	}
	return c
}

// localDisks are those that only the VM's own client can reach.
func localDisks(cfg *proto.VMConfig) []proto.VMDisk {
	var l []proto.VMDisk
	for _, d := range cfg.Disks {
		if d.Kind == proto.DiskDrive || d.Kind == proto.DiskLocal {
			l = append(l, d)
		}
	}
	return l
}

func lentDisks(cfg *proto.VMConfig) []proto.VMDisk {
	var l []proto.VMDisk
	for _, d := range cfg.Disks {
		if d.Kind == proto.DiskLent {
			l = append(l, d)
		}
	}
	return l
}

// guestConfig fits the settings of a VM to another client. old is what it has there now.
func guestConfig(home *Client, cfg *proto.VMConfig, c *Client, old *proto.VMConfig) proto.VMConfig {
	b, _ := json.Marshal(cfg)
	var v proto.VMConfig
	json.Unmarshal(b, &v)
	v.AutoStart, v.GPU = false, nil
	if v.TPM == proto.TPMHost {
		v.TPM = proto.TPMVirtual
	}
	adapters := map[string]string{home.BootMAC: c.BootMAC}
	if inv := c.Inventory; inv != nil {
		v.Cores = min(v.Cores, max(1, inv.Threads))
		v.MemoryMB = min(v.MemoryMB, goodVMMemory(inv))
		var other []string
		for _, n := range inv.NICs {
			if n.MAC != c.BootMAC {
				other = append(other, n.MAC)
			}
		}
		for _, n := range v.NICs {
			if _, known := adapters[n.Adapter]; !known && len(other) > 0 {
				adapters[n.Adapter], other = other[0], other[1:]
			}
		}
	}
	nics := []proto.VMNIC{}
	for _, n := range v.NICs {
		if a := adapters[n.Adapter]; a != "" {
			n.Adapter = a
			nics = append(nics, n)
		}
	}
	v.NICs = nics
	for i := range v.Disks {
		d := &v.Disks[i]
		local := d.Kind == proto.DiskDrive || d.Kind == proto.DiskLocal
		if o := old.Disk(d.ID); d.CDROM && o != nil && o.CDROM && (o.Kind != proto.DiskLent || local) {
			*d = *o // a disc that was changed there stays
			continue
		}
		if local {
			*d = proto.VMDisk{ID: d.ID, CDROM: d.CDROM, Bus: d.Bus, Kind: proto.DiskLent}
			if !d.CDROM {
				d.Format = "raw"
			}
		} else if f, err := home.expand(d.File); d.Kind == proto.DiskFile && err == nil {
			d.File = f
			if d.Bytes = 0; d.CDROM {
				d.Format = ""
			}
		}
	}
	return v
}

// followGuests brings the guests up to date with their VMs at home and with the
// client that they are on.
func (s *State) followGuests() {
	for _, c := range s.Clients {
		for _, v := range c.MoreVMs {
			if v.Home == nil {
				continue
			}
			h := s.client(v.Home.Client)
			if h == nil || h.vm(v.Home.VM) == nil {
				continue
			}
			r := h.vm(v.Home.VM)
			v.Name, v.Config = c.guestName(v.ID, r.Name, h.Name), guestConfig(h, r.Config, c, &v.Config)
			v.Config.Screen = cmp.Or(r.Screen, v.Config.Screen)
		}
	}
}

func (c *Client) guestName(id, name, from string) string {
	if c.checkVMName(id, name) == nil {
		return name
	}
	end := " of " + from
	n := strings.TrimSpace(name[:min(len(name), max(1, 40-len(end)))]) + end
	for i := 2; c.checkVMName(id, n) != nil && i < 100; i++ {
		n = fmt.Sprintf("%s %d", strings.TrimSpace(name[:min(len(name), 30)]), i)
	}
	return n
}

// fitNotes tell what differs for a VM on another client.
func fitNotes(home *Client, cfg *proto.VMConfig, c *Client) []string {
	g, l := guestConfig(home, cfg, c, &proto.VMConfig{}), []string{}
	if cfg.GPU != nil {
		l = append(l, "It runs without its graphics card")
	}
	if cfg.TPM == proto.TPMHost {
		l = append(l, "It gets a virtual TPM in place of the client's own. BitLocker in the VM asks for its recovery key")
	}
	if g.MemoryMB < cfg.MemoryMB {
		l = append(l, fmt.Sprintf("It gets %s of memory in place of %s", memoryText(g.MemoryMB), memoryText(cfg.MemoryMB)))
	}
	if g.Cores < cfg.Cores {
		l = append(l, fmt.Sprintf("It gets %d processors in place of %d", g.Cores, cfg.Cores))
	}
	if n := len(cfg.NICs) - len(g.NICs); n > 0 {
		are := "are"
		if n == 1 {
			are = "is"
		}
		l = append(l, fmt.Sprintf("%d of its %d network adapters %s missing, because this client has fewer", n, len(cfg.NICs), are))
	}
	return l
}

// settled refuses to change where a VM is while something works with it.
func (s *Server) settled(st *State, c *Client, vm string) error {
	r := c.vm(vm)
	if r == nil {
		return errors.New("that VM does not exist any more")
	}
	if g, _ := st.guestOf(c.ID, vm); g != nil {
		return fmt.Errorf("this VM is on %s now. Return it first", g.Name)
	}
	if v := c.more(vm); v != nil && v.Home != nil {
		return fmt.Errorf("this VM belongs to %s. Return it or keep it here first", st.clientName(v.Home.Client))
	}
	return s.still(st, c, vm)
}

func (s *Server) still(st *State, c *Client, vm string) error {
	r := c.vm(vm)
	if s.runsVM(c.ID, vm) || slices.ContainsFunc(c.Uses, func(u DiskUse) bool { return u.VM == r.Config.UUID }) {
		return errors.New("this VM is running, or its client was not shut down properly. Shut the VM down first")
	}
	switch {
	case c.Deploy.active() && c.Deploy.VM != nil && c.Deploy.vmID() == vm:
		return errors.New("a system is being installed on this VM")
	case c.copying():
		return errors.New("a disk is being copied on " + c.Name)
	case c.usesVMDisk():
		return errors.New("a backup or restore works with a disk of a VM on " + c.Name)
	case s.held(c.ID):
		return errHeld
	}
	for _, x := range st.Images {
		for _, v := range x.Versions {
			if v.Client == c.ID && v.VM == vm && (v.State == imageWaits || v.State == imageCopies) {
				return errors.New("a root image is being made from this VM")
			}
		}
	}
	return nil
}

func (s *State) clientName(id int) string {
	if c := s.client(id); c != nil {
		return c.Name
	}
	return "a client that is gone"
}

// canLeave says why a VM can't run on any other client.
func (s *Server) canLeave(st *State, c *Client, vm string) error {
	if err := s.settled(st, c, vm); err != nil {
		return err
	}
	cfg := c.vm(vm).Config
	for _, d := range cfg.Disks {
		switch {
		case d.Kind == proto.DiskClone:
			if k := st.copyOf(c.ID, vm, d.ID); k == nil || k.State != imageReady || !k.Prepared && s.toPrepare(st, k) {
				return errors.New("start this VM once on its own client first, so that it gets its copy of the root image")
			}
		case d.Kind != "" && !c.hasDisk(&d):
			return errors.New("start this VM once on its own client first, which makes its disks")
		case d.Kind == proto.DiskDrive && c.disk(d.Path) == nil:
			return errors.New("a drive of this VM is not in its client any more")
		case d.Kind == proto.DiskLocal:
			if _, p := c.partition(d.Path); p == nil {
				return errors.New("the client's drive with a disk file is missing")
			}
		}
	}
	return nil
}

func (s *Server) toPrepare(st *State, k *DiskCopy) bool {
	x := st.image(k.Image)
	return x != nil && x.version(k.Version) != nil && x.version(k.Version).Sysprep
}

// takes says why a client can't have this VM.
func (s *Server) takes(st *State, home *Client, vm string, c *Client) error {
	switch {
	case c.ID == home.ID:
		return errors.New("it is the VM's own client")
	case c.Inventory == nil:
		return errors.New("it has no hardware inventory yet")
	case len(c.MoreVMs)+1 >= maxVMs:
		return fmt.Errorf("it has %d VMs already", maxVMs)
	case c.Deploy.active():
		return errors.New("a system is being installed on it")
	}
	return nil
}

// addGuest puts a VM on another client and returns its ID there.
func (s *Server) addGuest(st *State, id int, vm string, to int) (string, error) {
	c, g := st.client(id), st.client(to)
	if c == nil || g == nil || to == hostID {
		return "", errors.New("that client does not exist any more")
	}
	if err := s.canLeave(st, c, vm); err != nil {
		return "", err
	}
	if err := s.takes(st, c, vm, g); err != nil {
		return "", fmt.Errorf("%s can't run this VM: %w", g.Name, err)
	}
	r := c.vm(vm)
	v := &ClientVM{ID: "v" + randomHex(4), Home: &VMHome{Client: id, VM: vm}, NVRAM: *r.NVRAM, SecureNVRAM: *r.SecureNVRAM}
	if r.Config.TPM == proto.TPMVirtual {
		v.TPM = *r.TPM
	}
	g.MoreVMs = append(g.MoreVMs, v)
	return v.ID, nil
}

// returnGuest ends the stay of a guest. What it changed in its firmware and TPM goes home with it.
func (s *Server) returnGuest(st *State, id int, vm string) error {
	c := st.client(id)
	if c == nil || c.more(vm) == nil || c.more(vm).Home == nil {
		return errors.New("that VM is not a guest here any more")
	}
	if err := s.still(st, c, vm); err != nil {
		return err
	}
	v := c.more(vm)
	if v.Move != nil {
		return errors.New("the disks of this VM are being copied to this client. Cancel that first")
	}
	if h, hv := st.origin(c, vm); h != c {
		r := h.vm(hv)
		*r.NVRAM, *r.SecureNVRAM = v.NVRAM, v.SecureNVRAM
		if r.Config.TPM == proto.TPMVirtual {
			*r.TPM = v.TPM
		}
		if !r.Profile {
			for i := range r.Config.Disks {
				d := &r.Config.Disks[i]
				if x := v.Config.Disk(d.ID); x != nil && d.CDROM && (x.Kind == "" || x.Kind == proto.DiskFile) {
					*d = *x
				}
			}
		}
	}
	c.dropVM(vm)
	return nil
}

// keepGuest makes a guest a VM of the client that it is on. Its local disks were copied.
func (s *Server) keepGuest(st *State, id int, vm string) error {
	c := st.client(id)
	if c == nil || c.more(vm) == nil || c.more(vm).Home == nil {
		return errors.New("that VM is not a guest here any more")
	}
	v := c.more(vm)
	h, hv := st.origin(c, vm)
	if h == c {
		return errors.New("the VM at home does not exist any more")
	}
	names := map[string]*clientNames{}
	for i := range v.Config.Disks {
		d := &v.Config.Disks[i]
		if x := cmp.Or(d.Connection, d.Place); st.connection(x) != nil {
			n := st.namesFor(c, vm, x)
			names[x] = &clientNames{ID: n.ID, Name: n.Name, UUID: n.UUID, StorageKey: n.StorageKey, BootMAC: n.BootMAC}
			if n.Inventory != nil {
				names[x].Serial = n.Inventory.Serial
			}
		}
		if d.Kind != proto.DiskLent {
			continue
		}
		if d.CDROM {
			*d = proto.VMDisk{ID: d.ID, CDROM: true}
			continue
		}
		if v.Move == nil || v.Move.Done[d.ID].Kind == "" {
			return errors.New("a disk of this VM is still on " + h.Name)
		}
		*d = v.Move.Done[d.ID]
	}
	uuid := v.Config.UUID
	for _, k := range st.Copies {
		if k.Client == h.ID && k.VM == hv {
			k.Client, k.Name, k.VM = c.ID, c.Name, vm
		}
	}
	// The system in the VM, with its agent, belongs to this client now.
	if w := h.Windows; w != nil && strings.EqualFold(w.VM, uuid) {
		if h.Windows = nil; c.Windows == nil {
			c.Windows = w
		}
	}
	v.Home, v.Move, v.SANNames = nil, nil, names
	if hv != "" {
		h.dropVM(hv)
		return nil
	}
	h.VMName, h.NVRAM, h.SecureNVRAM, h.TPM = "", nil, nil, nil
	if h.Inventory != nil {
		h.VM = defaultVM(h)
	} else {
		h.VM = proto.VMConfig{UUID: newUUID(), Disks: []proto.VMDisk{}, NICs: []proto.VMNIC{}}
	}
	return nil
}

// ---- copying the local disks of a guest ----

// moveNext copies the next disk of a guest that stays, or makes it a VM of this
// client when all are here.
func (s *Server) moveNext(ctx context.Context, id int, vm string) error {
	st := s.store.Get()
	c := st.client(id)
	if c == nil || c.more(vm) == nil || c.more(vm).Move == nil {
		return errors.New("that VM is not a guest here any more")
	}
	v := c.more(vm)
	m := v.Move
	var d *proto.VMDisk
	for _, x := range lentDisks(&v.Config) {
		if !x.CDROM && m.Done[x.ID].Kind == "" {
			d = &x
			break
		}
	}
	if d == nil {
		return s.kept(ctx, id, vm)
	}
	a := s.hub.get(id)
	if a == nil {
		return errOffline
	}
	if s.held(id) {
		return errHeld
	}
	if err := s.busyWith(id, true); err != nil {
		return fmt.Errorf("%w. A copy needs the client for itself", err)
	}
	if err := s.lendable(ctx, id, vm); err != nil {
		return err
	}
	from, err := s.planDisk(st, c, vm, *d)
	if err != nil {
		return err
	}
	done := false
	defer func() {
		if !done {
			s.releaseUses(id, jobOwner)
		}
	}()
	if err := s.reserve(id, jobOwner, []*diskPlan{from}); err != nil {
		return err
	}
	s.complete(s.store.Get(), from)
	bytes, err := s.diskBytes(ctx, id, from)
	if err != nil {
		return err
	}
	bytes = (bytes + 511) / 512 * 512
	name := strings.Trim(notVolume.ReplaceAllString(v.Name, "-"), "-")
	to := proto.VMDisk{ID: d.ID, Bus: d.Bus, Format: "qcow2", File: cmp.Or(name, "VM") + "-" + d.ID + "-" + randomHex(4) + ".qcow2"}
	if m.Place.Storage != "" {
		to.Kind, to.Storage = proto.DiskFile, m.Place.Storage
		if err := s.makeDisk(to.Storage, to.File, to.Format, bytes); err != nil {
			return err
		}
	} else {
		to.Kind, to.Path = proto.DiskLocal, m.Place.Path
	}
	err = func() error {
		target, err := s.planDisk(s.store.Get(), c, vm, to)
		if err != nil {
			return err
		}
		if to.Kind == proto.DiskLocal {
			target.source.Create = bytes
		}
		if err := s.reserve(id, jobOwner, []*diskPlan{from, target}); err != nil {
			return err
		}
		s.complete(s.store.Get(), target)
		req := proto.CopyDisk{ID: randomHex(8), From: from.disk, Read: *from.source, To: *target.source, Bytes: bytes, Blank: true, Plain: true}
		if err := s.store.Update(func(st *State) error {
			c := st.client(id)
			if c == nil || c.more(vm) == nil || c.more(vm).Move == nil {
				return errors.New("that VM is not a guest here any more")
			}
			m := c.more(vm).Move
			m.Job, m.Disk, m.To, m.At = req.ID, d.ID, &to, time.Now()
			return nil
		}); err != nil {
			return err
		}
		what := "Copy a disk of the VM " + v.Name + " to " + target.source.Label
		rec := &JobRecord{JobStatus: proto.JobStatus{ID: req.ID, Kind: proto.JobCopy}, File: what, Target: target.source.Label}
		return s.startJob(ctx, id, proto.CmdDiskCopy, what, req, rec)
	}()
	if err != nil && to.Storage != "" {
		s.deleteFile(to.Storage, to.File)
	}
	done = err == nil
	return err
}

// kept ends a move whose disks are all here.
func (s *Server) kept(ctx context.Context, id int, vm string) error {
	var name string
	start, from := false, 0
	before := s.store.Get()
	err := s.store.Update(func(st *State) error {
		v := st.client(id).more(vm)
		if v == nil || v.Home == nil {
			return errors.New("that VM is not a guest here any more")
		}
		name, from, start = v.Name, v.Home.Client, v.Move != nil && v.Move.Start
		return s.keepGuest(st, id, vm)
	})
	s.events.add(ctx, id, "VM "+name+" from "+before.clientName(from)+" stays here", err)
	if err != nil {
		return err
	}
	if b := before.client(from); b != nil && b.Windows != nil && s.store.Get().client(from).Windows == nil {
		s.win.forget(from) // its agent comes back to the client where it is now
	}
	s.changeVLANs(ctx, before)
	s.changed()
	s.menuChanged(0)
	if start {
		s.startVMByID(ctx, id, vm)
	}
	return nil
}

// moveDone goes on after the copy of a disk. It is false for other copies.
func (s *Server) moveDone(id int, j *proto.JobStatus) bool {
	c := s.store.Get().client(id)
	if c == nil {
		return false
	}
	i := slices.IndexFunc(c.MoreVMs, func(v *ClientVM) bool { return v.Move != nil && v.Move.Job == j.ID })
	if i < 0 {
		return false
	}
	vm := c.MoreVMs[i].ID
	if j.State == proto.JobPassed {
		err := s.store.Update(func(st *State) error {
			c := st.client(id)
			if c == nil || c.more(vm) == nil || c.more(vm).Move == nil {
				return errors.New("that VM is not a guest here any more")
			}
			m := c.more(vm).Move
			if m.Done == nil {
				m.Done = map[string]proto.VMDisk{}
			}
			m.Done[m.Disk], m.Job, m.To = *m.To, "", nil
			return nil
		})
		if err == nil {
			err = s.moveNext(s.ctx, id, vm)
		}
		if err == nil {
			return true
		}
		s.events.add(s.ctx, id, "Keep the VM "+c.MoreVMs[i].Name+" here", err)
	}
	s.moveFailed(id, vm)
	return true
}

// moveFailed gives up. The VM still has its disks at home.
func (s *Server) moveFailed(id int, vm string) {
	var drop []proto.VMDisk
	s.store.Update(func(st *State) error {
		c := st.client(id)
		if c == nil || c.more(vm) == nil || c.more(vm).Move == nil {
			return nil
		}
		v := c.more(vm)
		m := v.Move
		if v.Move = nil; m.To != nil {
			drop = append(drop, *m.To)
		}
		for _, d := range m.Done {
			drop = append(drop, d)
		}
		if m.Undo {
			c.dropVM(vm)
		}
		return nil
	})
	s.changed()
	for _, d := range drop {
		if d.Storage != "" {
			if err := s.deleteFile(d.Storage, d.File); err != nil && !errors.Is(err, errNoFile) {
				s.events.add(s.ctx, id, "Delete the unfinished copy "+d.File, err)
			}
		}
	}
}

// moving tells that disks are being copied to this client, also before and between the copies.
func (c *Client) moving() bool {
	return slices.ContainsFunc(c.MoreVMs, func(v *ClientVM) bool { return v.Move != nil })
}

// staleMoves ends those whose copy never started, such as after a power cut of this server.
func (s *Server) staleMoves() {
	for _, c := range s.store.Get().Clients {
		for _, v := range c.MoreVMs {
			if v.Move != nil && !c.copying() && time.Since(v.Move.At) > 5*time.Minute {
				s.events.add(s.ctx, c.ID, "Keep the VM "+v.Name+" here", errors.New("the copy of its disks was interrupted"))
				s.moveFailed(c.ID, v.ID)
			}
		}
	}
}

// ---- lending the disks ----

// lentTo names the VMs that use drives of this client on another one.
func (s *State) lentTo(id int) (l []string) {
	for _, c := range s.Clients {
		for _, u := range c.Uses {
			if u.Lender == id {
				if n := c.Name; !slices.Contains(l, n) {
					l = append(l, n)
				}
			}
		}
	}
	return l
}

// lending says why a client has to stay on now.
func (s *Server) lending(id int) error {
	if l := s.store.Get().lentTo(id); len(l) > 0 {
		return fmt.Errorf("a VM of this client runs on %s and uses its drive. Shut that VM down first", strings.Join(l, " and "))
	}
	return nil
}

// lentVMs stand for the VMs of a client that run elsewhere with its drives.
func (s *State) lentVMs(c *Client) []proto.VMStatus {
	var l []proto.VMStatus
	for _, x := range s.Clients {
		for _, u := range x.Uses {
			if u.Lender != c.ID || u.Lend == nil {
				continue
			}
			i := slices.IndexFunc(l, func(v proto.VMStatus) bool { return v.VMID == u.LendVM })
			if i < 0 {
				i, l = len(l), append(l, proto.VMStatus{VMID: u.LendVM, State: proto.VMRunning, Config: &proto.VMConfig{}})
			}
			l[i].Config.Disks = append(l[i].Config.Disks, u.Lend.Disk)
		}
	}
	return l
}

const firstLendPort = 10900

// planLent plans a disk that is on the client that a guest comes from.
func (s *State) planLent(c *Client, vm string, d proto.VMDisk) (*diskPlan, error) {
	h, hv := s.origin(c, vm)
	if h == c {
		return nil, errors.New("the client with a disk of this VM does not exist any more")
	}
	x := h.vm(hv).Config.Disk(d.ID)
	if x == nil || x.Kind != proto.DiskDrive && x.Kind != proto.DiskLocal {
		return nil, fmt.Errorf("the disk %s was changed on %s. Start the VM again", d.ID, h.Name)
	}
	l := &proto.Lend{ID: randomHex(6), Disk: *x, Key: randomHex(32)}
	l.Disk.File = ""
	key := "lent|" + fmt.Sprint(h.ID) + "|" + x.Path
	if x.Kind == proto.DiskDrive {
		y := h.disk(x.Path)
		if y == nil {
			return nil, fmt.Errorf("the drive of this VM is not in %s any more", h.Name)
		}
		l.Source.Label = driveName(y) + " of " + h.Name
	} else {
		y, part := h.partition(x.Path)
		if part == nil {
			return nil, fmt.Errorf("the drive with a disk file is missing in %s", h.Name)
		}
		f, err := h.expand(x.File)
		if err != nil {
			return nil, err
		}
		l.Disk.File = f
		l.Source = proto.DiskSource{Label: f + " on " + driveName(y) + " of " + h.Name, Device: x.Path, File: f, Format: x.Format, ReadOnly: d.CDROM}
		key += "|" + strings.ToLower(f)
	}
	p := &diskPlan{disk: d, source: &proto.DiskSource{Label: l.Source.Label, Format: "raw", ReadOnly: d.CDROM}}
	p.use = &DiskUse{Key: key, Label: l.Source.Label, Lender: h.ID, LendVM: hv, Lend: l, ReadOnly: d.CDROM}
	return p, nil
}

// lendPorts gives every new lent disk a port of its own on its client.
func (s *State) lendPorts(uses []DiskUse) {
	for i := range uses {
		u := &uses[i]
		if u.Lend == nil || u.Lend.Port != 0 {
			continue
		}
		taken := map[int]bool{}
		add := func(l []DiskUse) {
			for _, x := range l {
				if x.Lender == u.Lender && x.Lend != nil {
					taken[x.Lend.Port] = true
				}
			}
		}
		add(uses)
		for _, c := range s.Clients {
			add(c.Uses)
		}
		l := *u.Lend
		for l.Port = firstLendPort; taken[l.Port]; l.Port++ {
		}
		u.Lend = &l
	}
}

// lendable says why the client at home can't lend the disks of a guest now.
func (s *Server) lendable(ctx context.Context, id int, vm string) error {
	st := s.store.Get()
	c := st.client(id)
	h, hv := st.origin(c, vm)
	if h == c {
		return nil
	}
	cfg := *h.vm(hv).Config
	cfg.Disks = localDisks(&cfg)
	cfg.Disks = slices.DeleteFunc(cfg.Disks, func(d proto.VMDisk) bool {
		g := c.vm(vm).Config.Disk(d.ID)
		return g == nil || g.Kind != proto.DiskLent
	})
	if len(cfg.Disks) == 0 {
		return nil
	}
	a := s.hub.get(h.ID)
	switch {
	case a == nil && s.windowsOnline(h.ID):
		return fmt.Errorf("the drive of this VM is in %s, which runs %s of its own now. Restart it into the QEMU hypervisor first", h.Name, s.runs(h.ID))
	case a == nil:
		return errLenderOff
	case a.mode != proto.ModeHypervisor:
		return fmt.Errorf("the drive of this VM is in %s, which doesn't run the QEMU hypervisor now. Restart it into that first", h.Name)
	case a.version != Version:
		return fmt.Errorf("the drive of this VM is in %s, which still runs version %s. Restart it first", h.Name, a.version)
	case s.heldFor(h.ID, &cfg):
		return fmt.Errorf("the drive of this VM is in %s. A scheduled job uses that client now", h.Name)
	}
	if err := h.drivesFree(append(a.running(), st.lentVMs(h)...), hv, &cfg); err != nil {
		return err
	}
	for _, p := range h.drivesIn(&cfg) {
		if x := h.shared(p); x != nil {
			return fmt.Errorf("the drive %s of %s is shared over the network. Stop sharing it first", x.DriveName, h.Name)
		}
	}
	if err := h.jobFree(a, &cfg); err != nil {
		return fmt.Errorf("the drive of this VM is in %s: %w", h.Name, err)
	}
	return nil
}

var errLenderOff = errors.New("the client with the drive of this VM is off")

// wakeLender turns on the client that has a guest's drives, and calls then once it is there.
func (s *Server) wakeLender(ctx context.Context, id int, vm string, then func(context.Context) error) error {
	st := s.store.Get()
	h, _ := st.origin(st.client(id), vm)
	key := fmt.Sprint(id, "/", vm)
	s.lends.mu.Lock()
	again := s.lends.waking[key]
	s.lends.waking[key] = true
	s.lends.mu.Unlock()
	if again {
		return nil // it is on its way
	}
	what := "Turn on " + h.Name + ", which has a drive of the VM " + st.client(id).vm(vm).Name
	tctx, t := s.events.begin(apart(values(s.ctx, ctx)), id, what)
	go func() {
		defer func() {
			s.lends.mu.Lock()
			delete(s.lends.waking, key)
			s.lends.mu.Unlock()
		}()
		var v Visit
		o := visitOptions{wake: true, note: func(n string) { t.stepTo(n, 0) }}
		err := s.wakeIntoHypervisor(tctx, h.ID, &v, func() {}, o)
		if err == nil && s.hub.get(h.ID) == nil {
			err = errors.New(h.Name + " started its own system instead of the QEMU hypervisor")
		}
		if err == nil {
			// Its first status says what it does.
			err = s.wait(tctx, time.Minute, errors.New(h.Name+" did not report in time"), func() (bool, error) {
				a := s.hub.get(h.ID)
				if a == nil {
					return false, nil
				}
				a.mu.Lock()
				defer a.mu.Unlock()
				return a.status != nil, nil
			})
		}
		t.end(err)
		if err == nil {
			err = then(values(s.ctx, ctx))
		}
		if err != nil {
			s.menuNote(id, "The VM was not started: "+err.Error())
		}
	}()
	return nil
}

// lends keeps the clients informed about what they have to lend.
type lends struct {
	mu     sync.Mutex
	waking map[string]bool
	apply  map[int]*sync.Mutex
}

func (l *lends) lock(id int) *sync.Mutex {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.apply[id] == nil {
		l.apply[id] = &sync.Mutex{}
	}
	return l.apply[id]
}

// syncLends tells a client which of its disks it lends, unless it reports just those.
func (s *Server) syncLends(ctx context.Context, id int) error {
	m := s.lends.lock(id)
	m.Lock()
	defer m.Unlock()
	want, ids := []proto.Lend{}, []string{}
	for _, c := range s.store.Get().Clients {
		for _, u := range c.Uses {
			if u.Lender == id && u.Lend != nil {
				want, ids = append(want, *u.Lend), append(ids, u.Lend.ID)
			}
		}
	}
	a := s.hub.get(id)
	if a == nil || a.mode != proto.ModeHypervisor || a.version != Version {
		if len(want) == 0 {
			return nil
		}
		return fmt.Errorf("%s is off, and a drive of the VM is there", s.store.Get().clientName(id))
	}
	a.mu.Lock()
	known, have := a.status != nil, []string{}
	if known {
		have = append(have, a.status.Lends...)
	}
	a.mu.Unlock()
	slices.Sort(ids)
	slices.Sort(have)
	if slices.Equal(ids, have) {
		return nil
	}
	return s.send(ctx, id, proto.CmdLend, want, time.Minute)
}

// syncLenders is syncLends for all clients in uses.
func (s *Server) syncLenders(uses []DiskUse) error {
	var l []int
	for _, u := range uses {
		if u.Lender != 0 && !slices.Contains(l, u.Lender) {
			l = append(l, u.Lender)
		}
	}
	for _, id := range l {
		if err := s.syncLends(s.ctx, id); err != nil {
			return fmt.Errorf("%s could not lend its drive: %w", s.store.Get().clientName(id), err)
		}
	}
	return nil
}

// watchLends repeats it, as after a restart of a client or of this server.
func (s *Server) watchLends() {
	busy := map[int]chan struct{}{}
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
		s.staleMoves()
		for _, c := range s.store.Get().Clients {
			if ch := busy[c.ID]; ch != nil {
				select {
				case <-ch:
				default:
					continue
				}
			}
			ch := make(chan struct{})
			busy[c.ID] = ch
			go func() {
				defer close(ch)
				if err := s.syncLends(s.ctx, c.ID); err != nil && s.hub.get(c.ID) != nil {
					log.Print("lend drives of ", c.Name, ": ", err)
				}
			}()
		}
	}
}

// checkGuests is for settings that come from a backup.
func (s *State) checkGuests() error {
	seen := map[VMHome]bool{}
	for _, c := range s.Clients {
		for _, v := range c.MoreVMs {
			if v.Home == nil {
				continue
			}
			h := s.client(v.Home.Client)
			if h == nil || h == c || h.ID == hostID || h.vm(v.Home.VM) == nil || seen[*v.Home] || v.Profile {
				return errors.New("its list of VMs on other clients is damaged")
			}
			if x := h.more(v.Home.VM); x != nil && x.Home != nil {
				return errors.New("its list of VMs on other clients is damaged")
			}
			seen[*v.Home] = true
		}
	}
	return nil
}

// runsElsewhere finds another client that still has the disks of a VM.
func (s *State) runsElsewhere(id int, uuid string) *Client {
	for _, c := range s.Clients {
		if c.ID != id && slices.ContainsFunc(c.Uses, func(u DiskUse) bool { return u.VM == uuid && uuid != "" }) {
			return c
		}
	}
	return nil
}

// isAway tells that a system with this UUID runs on another client than its own.
func (s *State) isAway(id int, uuid string) bool {
	c := s.client(id)
	if c == nil {
		return false
	}
	r := c.vmByUUID(uuid)
	if r == nil {
		return false
	}
	g, _ := s.guestOf(id, r.ID)
	return g != nil
}

func (s *Server) away(id int, vm string) bool {
	g, _ := s.store.Get().guestOf(id, vm)
	return g != nil
}
