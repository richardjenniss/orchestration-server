package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// A client has any number of VMs and runs one of them at a time, or several, see
// several.go. Some of them come from a profile that many clients share.

// choiceVM and the ID of a VM is what a client boots for that VM. For every
// start, a client has OrchHypervisor, and VMs start with it that have AutoStart.
const choiceVM = "vm:"

// ClientVM is a VM of a client. Before version 2 of the saved state one of them
// was apart from the others and had no ID. It still has an empty one.
type ClientVM struct {
	ID      string         `json:"id"`
	Name    string         `json:"name"`
	Profile bool           `json:"profile,omitempty"` // it follows the profile with this ID
	Local   bool           `json:"local,omitempty"`   // it is shown on the client's own monitor. At most one VM of a client is
	Screen  string         `json:"screen,omitempty"`  // this client's own size in place of the profile's
	Config  proto.VMConfig `json:"config"`

	NVRAM       []byte `json:"nvram,omitempty"`
	SecureNVRAM []byte `json:"secureNvram,omitempty"` // the same with Secure Boot, which has its own
	TPM         []byte `json:"tpmData,omitempty"`     // encrypted

	Windows *WinPC `json:"windows,omitempty"` // the system in it, when our agent runs there

	// Of a VM that came from another client, see away.go.
	Home     *VMHome                 `json:"home,omitempty"` // it is a guest
	Move     *vmMove                 `json:"move,omitempty"`
	SANNames map[string]*clientNames `json:"sanNames,omitempty"` // by connection, once it was kept
}

// Profile is a VM that many clients can have. Its configuration is copied to
// each of them, see derive.
type Profile struct {
	ID     string         `json:"id"`
	Name   string         `json:"name"`
	Config proto.VMConfig `json:"config"`
}

// Network adapters in a profile, which has to fit different clients.
const (
	nicBoot  = "boot"  // the one that the client starts from
	nicOther = "other" // the next one of the others, for each adapter with this
)

func (r *ClientVM) choice() string { return choiceVM + r.ID }

// vm finds a VM by its ID.
func (c *Client) vm(id string) *ClientVM {
	for _, r := range c.VMs {
		if r.ID == id {
			return r
		}
	}
	return nil
}

// vmOf is the VM that a boot choice names, or nil.
func (c *Client) vmOf(choice string) *ClientVM {
	if id, ok := strings.CutPrefix(choice, choiceVM); ok {
		return c.vm(id)
	}
	return nil
}

// localVM is the one for the client's own monitor, or nil.
func (c *Client) localVM() *ClientVM {
	for _, r := range c.VMs {
		if r.Local {
			return r
		}
	}
	return nil
}

// showLocally puts a VM on the client's own monitor in place of any other. Without one, r is nil.
func (c *Client) showLocally(r *ClientVM) {
	for _, x := range c.VMs {
		x.Local = x == r
	}
	c.Picked, c.Terminal = nil, ""
}

// startWithPC sets whether a VM starts with its client. Where only one VM runs
// at a time, no other one does then.
func (c *Client) startWithPC(r *ClientVM, on bool) {
	if on && !c.Several {
		for _, x := range c.VMs {
			x.Config.AutoStart = false
		}
	}
	r.Config.AutoStart = on
}

// startsWith are the VMs that start with the client.
func (c *Client) startsWith() (l []*ClientVM) {
	for _, r := range c.VMs {
		if r.Config.AutoStart {
			l = append(l, r)
		}
	}
	slices.SortStableFunc(l, func(a, b *ClientVM) int { // the one on the monitor first
		return cmp.Compare(btoi(b.Local), btoi(a.Local))
	})
	return l
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// usualVM is the one that "start the VM" means. It is nil for a client without VMs.
func (c *Client) usualVM() *ClientVM {
	if l := c.startsWith(); len(l) > 0 {
		return l[0]
	}
	if r := c.localVM(); r != nil {
		return r
	}
	if len(c.VMs) > 0 {
		return c.VMs[0]
	}
	return nil
}

var errNoVM = errors.New("this client has no VM yet. Create one first")

// shownVM is the one that runs, or else the usual one. Of several, it is the one
// on the monitor.
func (c *Client) shownVM(a *agentConn) *ClientVM {
	if a != nil {
		if id, runs := a.vmID(); runs {
			if r := c.vm(id); r != nil {
				return r
			}
		}
	}
	return c.usualVM()
}

// vmID is the VM that runs on the client now.
func (a *agentConn) vmID() (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.status.Running()) == 0 {
		return "", false
	}
	return a.status.VM.VMID, true
}

// bootsVM tells that a choice starts the hypervisor, for a VM or a container.
func bootsVM(choice string) bool {
	return choice == OrchHypervisor || strings.HasPrefix(choice, choiceVM) || strings.HasPrefix(choice, choiceCT)
}

// vmNICs are the network adapters of all VMs and containers.
func (c *Client) vmNICs() []proto.VMNIC {
	var l []proto.VMNIC
	for _, r := range c.VMs {
		l = append(l, r.Config.NICs...)
	}
	return append(l, c.ctNICs()...)
}

// macFree checks an address for a VM, or for a container when vm is its boot choice.
func (s *State) macFree(client int, vm, mac string) error {
	for _, x := range s.machines() {
		for _, r := range x.VMs {
			if (x.ID != client || r.ID != vm) && r.Home == nil && slices.ContainsFunc(r.Config.NICs, func(n proto.VMNIC) bool { return n.MAC == mac }) {
				return fmt.Errorf("MAC address %s is already used by the VM %s on %s", mac, r.Name, x.who())
			}
		}
		for _, r := range x.Containers {
			if (x.ID != client || choiceCT+r.ID != vm) && slices.ContainsFunc(r.Config.NICs, func(n proto.CTNIC) bool { return n.MAC == mac }) {
				return fmt.Errorf("MAC address %s is already used by the container %s on %s", mac, r.Name, x.who())
			}
		}
	}
	return nil
}

func vmName(n string) (string, error) {
	n = strings.Join(strings.Fields(n), " ")
	if n == "" || len(n) > 40 || unsafeText.MatchString(n) {
		return "", errors.New("give the VM a name of up to 40 letters, digits and spaces")
	}
	return n, nil
}

func (c *Client) checkVMName(id, n string) error {
	for _, r := range c.VMs {
		if r.ID != id && strings.EqualFold(r.Name, n) {
			return fmt.Errorf("%s already has a VM with the name %s", c.Name, n)
		}
	}
	return nil
}

const maxVMs = 20 // for one client

// dropVM takes a VM off a client.
func (c *Client) dropVM(id string) {
	c.VMs = slices.DeleteFunc(c.VMs, func(v *ClientVM) bool { return v.ID == id })
	gone := choiceVM + id
	if c.Next != nil && c.Next.Choice == gone {
		c.Next = nil
	}
	if c.Back != nil && c.Back.Choice == gone {
		c.Back.Choice = OrchHypervisor
	}
	if c.Picked != nil && *c.Picked == id {
		c.Picked = nil
	}
}

// ---- profiles ----

var profileIDRE = regexp.MustCompile(`^p[0-9a-f]{8}$`)

// checkVMs is for settings that come from a backup.
func (s *State) checkVMs() error {
	ids := map[string]bool{}
	for _, p := range s.Profiles {
		if p == nil || !profileIDRE.MatchString(p.ID) || ids[p.ID] {
			return errors.New("its list of VM profiles is damaged")
		}
		ids[p.ID] = true
	}
	for _, c := range s.machines() {
		ids, local := map[string]bool{}, 0
		for _, v := range c.VMs {
			if v == nil || ids[v.ID] || v.Profile && s.profile(v.ID) == nil {
				return errors.New("its list of VMs is damaged")
			}
			ids[v.ID], local = true, local+btoi(v.Local)
		}
		if local > 1 {
			return errors.New("its list of VMs is damaged")
		}
	}
	return s.checkGuests()
}

func (s *State) profile(id string) *Profile {
	for _, p := range s.Profiles {
		if p.ID == id {
			return p
		}
	}
	return nil
}

// derive makes the configuration of one client from a profile. What belongs to
// the client alone stays: its identifiers and whether the VM starts by itself.
// With keepDiscs, so does what somebody put into the CD/DVD drives meanwhile.
func (c *Client) derive(p *Profile, old *proto.VMConfig, keepDiscs bool) proto.VMConfig {
	b, _ := json.Marshal(p.Config)
	var v proto.VMConfig
	json.Unmarshal(b, &v)
	v.UUID, v.AutoStart = cmp.Or(old.UUID, newUUID()), old.AutoStart
	for i := range v.Disks {
		if o := old.Disk(v.Disks[i].ID); keepDiscs && o != nil && o.CDROM && v.Disks[i].CDROM {
			v.Disks[i] = *o
		}
	}
	var other []string
	if inv := c.Inventory; inv != nil {
		v.Cores = min(v.Cores, max(1, inv.Threads))
		v.MemoryMB = min(v.MemoryMB, c.goodMemory())
		for _, n := range inv.NICs {
			if n.MAC != c.BootMAC {
				other = append(other, n.MAC)
			}
		}
	}
	nics := []proto.VMNIC{}
	for _, n := range v.NICs {
		if n.Adapter == nicOther {
			if len(other) == 0 {
				continue // this client has no such adapter
			}
			n.Adapter, other = other[0], other[1:]
		} else {
			n.Adapter = c.BootMAC
		}
		if n.MAC = newMAC(); len(nics) < len(old.NICs) {
			n.MAC = old.NICs[len(nics)].MAC
		}
		nics = append(nics, n)
	}
	v.NICs = nics
	return v
}

// addProfile gives a client the VM of a profile, unless it has it, and returns
// the boot choice that starts it.
func (s *State) addProfile(c *Client, id string) (string, error) {
	p := s.profile(id)
	if p == nil {
		return "", errors.New("that VM profile does not exist any more")
	}
	if c.vm(id) == nil {
		if c.Inventory == nil {
			return "", fmt.Errorf("%s has no hardware inventory yet", c.Name)
		}
		if len(c.VMs) >= maxVMs {
			return "", fmt.Errorf("a client can have at most %d VMs", maxVMs)
		}
		if err := c.checkVMName(id, p.Name); err != nil {
			return "", err
		}
		c.VMs = append(c.VMs, &ClientVM{ID: p.ID, Name: p.Name, Profile: true, Config: c.derive(p, &proto.VMConfig{}, false)})
	}
	return choiceVM + id, nil
}

// followProfiles brings the VMs of a client up to date with their profiles and its hardware.
func (s *State) followProfiles(c *Client, keepDiscs bool) {
	for _, v := range c.VMs {
		if p := s.profile(v.ID); v.Profile && p != nil {
			v.Name, v.Config = p.Name, c.derive(p, &v.Config, keepDiscs)
			v.Config.Screen = cmp.Or(v.Screen, v.Config.Screen)
			if v.Config.Firmware == "bios" {
				v.NVRAM, v.SecureNVRAM = nil, nil
			}
		}
	}
}

// profileScreen is the size of a profile's screen when a request leaves it out.
func (s *State) profileScreen(id string) string {
	if p := s.profile(id); p != nil {
		return cmp.Or(p.Config.Screen, proto.DefaultScreen)
	}
	return proto.ScreenAuto
}

func (s *State) putProfile(p *Profile) error {
	n, err := vmName(p.Name)
	if err != nil {
		return err
	}
	p.Name = n
	v := &p.Config
	v.UUID, v.AutoStart = "", false
	if v.Cores < 1 || v.Cores > 512 {
		return errors.New("processors must be between 1 and 512")
	}
	if v.MemoryMB < 128 || v.MemoryMB > 4<<20 {
		return errors.New("memory must be 128 MB or more")
	}
	if v.Firmware != "bios" && v.Firmware != "uefi" {
		return errors.New("firmware must be BIOS or UEFI")
	}
	if v.Screen = cmp.Or(v.Screen, s.profileScreen(p.ID)); !proto.ValidScreen(v.Screen) {
		return errors.New("unknown screen size")
	}
	if err := cmp.Or(s.checkSecurity(nil, v), checkGPU(nil, v)); err != nil {
		return err
	}
	if v.Disks == nil {
		v.Disks = []proto.VMDisk{}
	}
	for _, d := range v.Disks {
		if d.Kind == proto.DiskDrive || d.Kind == proto.DiskLocal {
			return errors.New("a profile can't use drives of a client, because they differ. Use a storage or a connection")
		}
	}
	if err := validateDisks(s, &Client{Inventory: &proto.Inventory{}}, v); err != nil {
		return err
	}
	if err := validateUSB(v.USB); err != nil {
		return err
	}
	if v.NICs == nil {
		v.NICs = []proto.VMNIC{}
	}
	if len(v.NICs) > 8 {
		return errors.New("at most eight network adapters are supported")
	}
	for i := range v.NICs {
		x := &v.NICs[i]
		if x.Adapter != nicBoot && x.Adapter != nicOther {
			return errors.New("unknown network adapter")
		}
		if x.Model != "e1000e" && x.Model != "virtio" {
			return errors.New("unknown network adapter model")
		}
		if err := checkVLAN(x.VLAN, &x.Switch); err != nil {
			return err
		}
		x.MAC = ""
	}
	for _, x := range s.Profiles {
		if x.ID != p.ID && strings.EqualFold(x.Name, p.Name) {
			return errors.New("another profile already has that name")
		}
	}
	for _, c := range s.machines() {
		if c.vm(p.ID) != nil {
			if err := c.checkVMName(p.ID, p.Name); err != nil {
				return err
			}
		}
	}
	if i := slices.IndexFunc(s.Profiles, func(x *Profile) bool { return x.ID == p.ID }); i >= 0 {
		s.Profiles[i] = p
	} else {
		s.Profiles = append(s.Profiles, p)
	}
	for _, c := range s.machines() {
		s.followProfiles(c, false)
	}
	return nil
}

type profileView struct {
	*Profile
	Clients []int `json:"clients"`
	// Shared are the disks that all clients would share, because their names have no placeholder.
	Shared []string `json:"shared"`
}

func (s *State) profileViews() []profileView {
	out := []profileView{}
	for _, p := range s.Profiles {
		v := profileView{Profile: p, Clients: []int{}, Shared: []string{}}
		for _, c := range s.machines() {
			if c.vm(p.ID) != nil {
				v.Clients = append(v.Clients, c.ID)
			}
		}
		for _, d := range p.Config.Disks {
			if d.CDROM {
				continue
			}
			if d.Kind == proto.DiskFile && !strings.Contains(d.File, "{") {
				v.Shared = append(v.Shared, d.File)
			} else if x := s.connection(d.Connection); d.Kind == proto.DiskSAN && x != nil && !strings.Contains(x.Target+x.Image, "{") && len(x.Exceptions) == 0 {
				v.Shared = append(v.Shared, x.Name)
			}
		}
		out = append(out, v)
	}
	return out
}

// ---- web interface ----

type vmView struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Profile   bool              `json:"profile"`
	Local     bool              `json:"local"` // it belongs on the client's own monitor
	Choice    string            `json:"choice"`
	Config    proto.VMConfig    `json:"config"`
	DiskNames map[string]string `json:"diskNames"`
	HasNVRAM  bool              `json:"hasNvram"`
	OwnScreen string            `json:"ownScreen"` // see ClientVM.Screen
	Windows   *winView          `json:"windows"`   // the system in it

	Home  *vmPlace `json:"home"`  // where a guest belongs, see away.go
	Away  *vmPlace `json:"away"`  // where the VM is a guest now
	Lent  []string `json:"lent"`  // disks of a guest that are still at home
	Moves bool     `json:"moves"` // they are being copied
	Notes []string `json:"notes"` // what a guest lacks here
}

// vmViews are all VMs of a client, with what their agents say.
func (s *Server) vmViews(st *State, c *Client) []vmView {
	out := st.vmViews(c)
	for i, r := range c.VMs {
		out[i].Windows = s.winView(sysID{c.ID, r.ID}, r.Windows)
	}
	return out
}

func (s *State) vmViews(c *Client) []vmView {
	out := []vmView{}
	for _, r := range c.VMs {
		out = append(out, vmView{ID: r.ID, Name: r.Name, Profile: r.Profile, Local: r.Local, Choice: r.choice(), Config: r.Config, DiskNames: s.diskLabels(c, &r.Config),
			HasNVRAM: len(*r.vars(r.Config.SecureBoot)) > 0, OwnScreen: r.Screen, Lent: []string{}, Notes: []string{}})
		s.placeView(c, &out[len(out)-1])
	}
	return out
}

// shownStatus is what a client reports, for the web interface: an installer
// belongs to the VM whose disk it writes.
func (c *Client) shownStatus(st *proto.Status) *proto.Status {
	if st == nil || !c.Deploy.vmDisk() {
		return st
	}
	x := *st
	x.VMs = slices.Clone(st.VMs)
	for i := range x.VMs {
		if x.VMs[i].VMID == proto.InstallVM {
			x.VMs[i].VMID = c.Deploy.VM.ID
		}
	}
	if x.VM.VMID == proto.InstallVM {
		x.VM.VMID = c.Deploy.VM.ID
	}
	return &x
}

// runsVM tells that a client runs this VM now, or is about to start one. A client
// that disappeared may still run the one whose disks are reserved.
func (s *Server) runsVM(client int, vm string) bool {
	if g, v := s.store.Get().guestOf(client, vm); g != nil && s.runsVM(g.ID, v.ID) {
		return true
	}
	if s.isStarting(client) {
		return true
	}
	a := s.hub.get(client)
	if a == nil {
		c := s.store.Get().client(client)
		if c == nil || c.vm(vm) == nil {
			return false
		}
		return slices.ContainsFunc(c.Uses, func(u DiskUse) bool { return u.VM == jobOwner || u.VM == c.vm(vm).Config.UUID })
	}
	return a.runs(vm) != nil
}

// ownFiles are the disk files on storages that belong to one VM of a client.
func (s *State) ownFiles(c *Client, cfg *proto.VMConfig) []DiskUse {
	var l []DiskUse
	for _, d := range cfg.Disks {
		if f, err := c.expand(d.File); !d.CDROM && d.Kind == proto.DiskFile && err == nil {
			l = append(l, DiskUse{Storage: d.Storage, File: f})
		}
	}
	return l
}

// deleteDisks deletes files that no VM needs any more. It is called after the VMs are gone.
func (s *Server) deleteDisks(client int, l []DiskUse) error {
	var failed []string
	for _, f := range l {
		err := s.deleteFile(f.Storage, f.File)
		if errors.Is(err, errNoFile) {
			err = nil // it was never made
		} else {
			s.events.add(s.ctx, client, "Deleted "+f.File, err)
		}
		if err != nil {
			failed = append(failed, f.File+": "+err.Error())
		}
	}
	s.store.Update(func(st *State) error {
		for _, c := range st.machines() { // a file that is made again later must not look lost
			c.MadeDisks = slices.DeleteFunc(c.MadeDisks, func(m string) bool {
				return slices.ContainsFunc(l, func(f DiskUse) bool { return m == f.Storage+"|"+f.File })
			})
		}
		return nil
	})
	if len(failed) > 0 {
		return errors.New("not every disk could be deleted. " + strings.Join(failed, ". "))
	}
	return nil
}

// dropProfileCopies deletes the copies of root images that clients had for a
// profile which they don't have any more.
func (s *Server) dropProfileCopies(profile string) error {
	_, err := s.freshCopies(func(k *DiskCopy) bool {
		c := s.store.Get().client(k.Client)
		return k.VM == profile && (c == nil || c.vm(profile) == nil)
	})
	return err
}

func (s *Server) profileRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	// Further VMs of one client.
	mux.HandleFunc("POST /api/clients/{id}/vms", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		var in struct {
			Name string `json:"name"`
			From string `json:"from"` // a VM of the client to copy the hardware from, "-" for a new one
			// Config is the hardware in place of From.
			Config *proto.VMConfig `json:"config"`
			Local  bool            `json:"local"` // show it on the client's own monitor
		}
		if !found || !readJSON(w, r, &in) {
			return
		}
		vm := ""
		if s.save(w, func(st *State) error {
			c := st.client(id)
			n, err := vmName(in.Name)
			if err != nil {
				return err
			}
			if c == nil || c.Inventory == nil {
				return errors.New("this client has no hardware inventory yet")
			}
			if id == hostID {
				if in.Local {
					return errors.New("VMs of this server can't be displayed locally")
				}
				if err := s.hostVMProblem(st); err != nil {
					return err
				}
			}
			if len(c.VMs) >= maxVMs {
				return fmt.Errorf("a client can have at most %d VMs", maxVMs)
			}
			if err := c.checkVMName("-", n); err != nil {
				return err
			}
			cfg := defaultVM(c)
			vm = "v" + randomHex(4)
			if in.Config != nil {
				if err := validateVM(st, c, &cfg, in.Config); err != nil {
					return err
				}
				for _, n := range in.Config.NICs {
					if err := st.macFree(id, vm, n.MAC); err != nil {
						return err
					}
				}
				cfg = *in.Config
			} else if in.From != "-" {
				o := c.vm(in.From)
				if o == nil {
					return errors.New("that VM does not exist any more")
				}
				if o.Home != nil {
					return errGuestVM
				}
				p := Profile{Config: o.Config}
				b := cfg.UUID
				cfg = p.Config
				cfg.UUID, cfg.AutoStart = b, false
				cfg.Disks, cfg.NICs, cfg.USB = slices.Clone(cfg.Disks), slices.Clone(cfg.NICs), slices.Clone(cfg.USB)
				for i := range cfg.NICs {
					cfg.NICs[i].MAC = newMAC()
				}
			}
			auto := cfg.AutoStart
			cfg.AutoStart = false
			v := &ClientVM{ID: vm, Name: n, Config: cfg}
			if c.VMs = append(c.VMs, v); auto {
				c.startWithPC(v, true)
			}
			if in.Local {
				c.showLocally(v)
			}
			return nil
		}) {
			s.events.add(r.Context(), id, "VM "+in.Name+" added", nil)
			s.menuChanged(id)
			writeJSON(w, map[string]string{"id": vm})
		}
	})
	mux.HandleFunc("PUT /api/clients/{id}/vms/{vm...}", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		var in struct {
			Name string `json:"name"`
		}
		if !found || !readJSON(w, r, &in) {
			return
		}
		if s.save(w, func(st *State) error {
			c, vm := st.client(id), r.PathValue("vm")
			n, err := vmName(in.Name)
			if err != nil {
				return err
			}
			if c == nil || c.vm(vm) == nil {
				return errors.New("that VM does not exist any more")
			}
			if c.vm(vm).Profile {
				return errors.New("this VM comes from a profile. Change the name there")
			}
			if c.vm(vm).Home != nil {
				return errGuestVM
			}
			if err := c.checkVMName(vm, n); err != nil {
				return err
			}
			c.vm(vm).Name = n
			return nil
		}) {
			s.events.add(r.Context(), id, "VM name changed to "+in.Name, nil)
			s.menuChanged(id)
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("DELETE /api/clients/{id}/vms/{vm...}", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		name := ""
		var files []DiskUse
		if !s.save(w, func(st *State) error {
			c, vm := st.client(id), r.PathValue("vm")
			if c == nil || c.vm(vm) == nil {
				return errors.New("that VM does not exist any more")
			}
			if s.runsVM(id, vm) {
				return errors.New("this VM is running, or its client was not shut down properly")
			}
			if err := s.settled(st, c, vm); err != nil {
				return err
			}
			name, files = c.vm(vm).Name, st.ownFiles(c, &c.vm(vm).Config)
			c.dropVM(vm)
			return nil
		}) {
			return
		}
		s.win.forget(sysID{id, r.PathValue("vm")})
		s.events.add(r.Context(), id, "VM "+name+" deleted", nil)
		s.menuChanged(id)
		go s.sendConsole(s.ctx, id)
		if r.URL.Query().Get("disks") != "" {
			err := s.deleteDisks(id, files)
			if _, cerr := s.freshCopies(func(k *DiskCopy) bool { return k.Client == id && k.VM == r.PathValue("vm") }); err == nil {
				err = cerr
			}
			if err != nil {
				httpError(w, http.StatusConflict, fmt.Errorf("the VM is deleted, but %w", err))
				return
			}
		}
		writeJSON(w, ok)
	})

	// Profiles for many clients.
	put := func(w http.ResponseWriter, r *http.Request) {
		var p Profile
		if !readJSON(w, r, &p) {
			return
		}
		before := s.store.Get()
		p.ID = r.PathValue("id")
		isNew := p.ID == ""
		if isNew {
			p.ID = "p" + randomHex(4)
		}
		if s.save(w, func(st *State) error {
			if !isNew && st.profile(p.ID) == nil {
				return errors.New("that VM profile does not exist any more")
			}
			return st.putProfile(&p)
		}) {
			s.events.add(r.Context(), 0, "VM profile "+p.Name+" saved", nil)
			s.changeVLANs(r.Context(), before)
			s.menuChanged(0)
			writeJSON(w, map[string]string{"id": p.ID})
		}
	}
	mux.HandleFunc("POST /api/profiles", put)
	mux.HandleFunc("PUT /api/profiles/{id}", put)
	// drop takes a profile off clients. It returns the files of its disks.
	drop := func(st *State, id string, gone func(int) bool) ([]DiskUse, error) {
		var files []DiskUse
		for _, c := range st.machines() {
			v := c.vm(id)
			if v == nil || !gone(c.ID) {
				continue
			}
			if s.runsVM(c.ID, id) {
				return nil, fmt.Errorf("the VM still runs on %s, or that client was not shut down properly", c.who())
			}
			if g, _ := st.guestOf(c.ID, id); g != nil {
				return nil, fmt.Errorf("the VM of %s is on %s now. Return it first", c.Name, g.who())
			}
			files = append(files, st.ownFiles(c, &v.Config)...)
			c.dropVM(id)
		}
		slices.SortFunc(files, func(a, b DiskUse) int { return strings.Compare(a.Storage+a.File, b.Storage+b.File) })
		return slices.Compact(files), nil
	}
	mux.HandleFunc("PUT /api/profiles/{id}/clients", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Clients []int `json:"clients"` // who has it from now on
			Disks   bool  `json:"disks"`   // delete the disks of the others
		}
		if !readJSON(w, r, &in) {
			return
		}
		var files []DiskUse
		id, name := r.PathValue("id"), ""
		if !s.save(w, func(st *State) (err error) {
			p := st.profile(id)
			if p == nil {
				return errors.New("that VM profile does not exist any more")
			}
			name = p.Name
			if files, err = drop(st, id, func(c int) bool { return !slices.Contains(in.Clients, c) }); err != nil {
				return err
			}
			for _, n := range in.Clients {
				c := st.client(n)
				if c == nil {
					return errors.New("a chosen client does not exist any more")
				}
				if _, err := st.addProfile(c, id); err != nil {
					return err
				}
			}
			return nil
		}) {
			return
		}
		s.events.add(r.Context(), 0, "Clients of the VM profile "+name+" changed", nil)
		s.menuChanged(0)
		if in.Disks {
			if err := errors.Join(s.deleteDisks(0, files), s.dropProfileCopies(id)); err != nil {
				httpError(w, http.StatusConflict, err)
				return
			}
		}
		writeJSON(w, ok)
	})
	mux.HandleFunc("DELETE /api/profiles/{id}", func(w http.ResponseWriter, r *http.Request) {
		var files []DiskUse
		id, name := r.PathValue("id"), ""
		if !s.save(w, func(st *State) (err error) {
			p := st.profile(id)
			if p == nil {
				return errors.New("that VM profile does not exist any more")
			}
			name = p.Name
			if files, err = drop(st, id, func(int) bool { return true }); err != nil {
				return err
			}
			st.Profiles = slices.DeleteFunc(st.Profiles, func(x *Profile) bool { return x.ID == id })
			if st.NewClients == id {
				st.NewClients = ""
			}
			return nil
		}) {
			return
		}
		s.events.add(r.Context(), 0, "VM profile "+name+" deleted", nil)
		s.menuChanged(0)
		if r.URL.Query().Get("disks") != "" {
			if err := errors.Join(s.deleteDisks(0, files), s.dropProfileCopies(id)); err != nil {
				httpError(w, http.StatusConflict, fmt.Errorf("the profile is deleted, but %w", err))
				return
			}
		}
		writeJSON(w, ok)
	})
	mux.HandleFunc("PUT /api/clients/{id}/menu", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		var in LocalMenu
		if !found || !readJSON(w, r, &in) {
			return
		}
		if in.Seconds < 3 || in.Seconds > 600 {
			httpError(w, http.StatusBadRequest, errors.New("the countdown must be between 3 and 600 seconds"))
			return
		}
		if s.save(w, func(st *State) error {
			c := st.client(id)
			if c == nil {
				return errors.New("no such client")
			}
			c.Menu = in
			return nil
		}) {
			s.events.add(r.Context(), id, "Menu on the client's monitor changed", nil)
			go s.sendMenu(id, false, "")
			writeJSON(w, ok)
		}
	})
}

// ---- the menu on the client's own monitor ----

// LocalMenu lets whoever sits at a client choose what it runs.
type LocalMenu struct {
	On      bool `json:"on"`
	Hidden  bool `json:"afterF12"` // it only comes up after F12
	Seconds int  `json:"seconds"`  // until the usual choice starts
}

const (
	menuRestart  = "restart"
	menuPowerOff = "poweroff"
)

// menuFor lists what can be chosen at the client. Every entry has an ID that
// only the server understands, so new kinds of entries need no change there.
func (s *State) menuFor(c *Client) proto.Menu {
	m := proto.Menu{Hidden: c.Menu.Hidden}
	if !c.Menu.On {
		return m
	}
	for _, r := range c.VMs {
		hint := ""
		for _, d := range r.Config.Disks {
			if !d.Empty() {
				hint = "starts from " + s.diskLabels(c, &r.Config)[d.ID]
				break
			}
		}
		if g, _ := s.guestOf(c.ID, r.ID); g != nil {
			hint = "is on " + g.Name + " now"
		}
		if hint != "" {
			m.Entries = append(m.Entries, proto.MenuEntry{ID: r.choice(), Name: r.Name, Hint: hint})
		}
	}
	for _, d := range c.Desktops {
		m.Entries = append(m.Entries, proto.MenuEntry{ID: choiceRDP + d.ID, Name: d.Name, Hint: terminalHints[cmp.Or(d.Kind, proto.TerminalRDP)]})
	}
	for _, x := range c.Containers {
		m.Entries = append(m.Entries, proto.MenuEntry{ID: choiceCT + x.ID, Name: x.Name, Hint: "Linux container"})
	}
	if own, err := c.mainLocal(); err == nil {
		m.Entries = append(m.Entries, proto.MenuEntry{ID: own, Name: c.choiceName(own), Hint: "restarts this computer, without a VM"})
	}
	m.Entries = append(m.Entries, proto.MenuEntry{ID: menuRestart, Name: "Restart this computer"}, proto.MenuEntry{ID: menuPowerOff, Name: "Turn this computer off"})
	if r := c.usualVM(); r != nil && slices.ContainsFunc(m.Entries, func(e proto.MenuEntry) bool { return e.ID == r.choice() }) {
		m.Default = r.choice()
	}
	if c.Terminal != "" {
		m.Default = choiceRDP + c.Terminal
	}
	if showsDesktop(c.Orchestration) || c.ctOf(c.Orchestration) != nil {
		m.Default = c.Orchestration
	}
	return m
}

// sendMenu brings the menu on the client's monitor up to date. With count, the
// countdown to the usual choice starts.
func (s *Server) sendMenu(id int, count bool, note string) {
	st := s.store.Get()
	c, a := st.client(id), s.hub.get(id)
	if c == nil || a == nil || a.mode != proto.ModeHypervisor {
		return
	}
	m := st.menuFor(c)
	if m.Note = note; count {
		m.Seconds = c.Menu.Seconds
	}
	ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
	defer cancel()
	a.call(ctx, proto.CmdMenu, m)
}

// menuNote tells something to whoever sits at the client, if it shows the menu.
func (s *Server) menuNote(id int, note string) {
	if c := s.store.Get().client(id); c != nil && c.Menu.On {
		s.sendMenu(id, false, note)
	}
}

// menuChanged is sendMenu for one client or, with 0, for all that show a menu.
func (s *Server) menuChanged(id int) {
	for _, c := range s.store.Get().Clients {
		if c.Menu.On && (id == 0 || c.ID == id) {
			go s.sendMenu(c.ID, false, "")
		}
	}
}

// stays says why a client can't restart or turn off now when somebody there wants that.
func (s *Server) stays(id int) error {
	if err := s.lending(id); err != nil {
		return err
	}
	if n := len(s.hub.get(id).running()); n > 0 {
		return errors.New("VMs run on it in the background")
	}
	return nil
}

// menuPicked does what somebody chose at the client.
func (s *Server) menuPicked(id int, entry string) {
	ctx := by(s.ctx, "Person at the client")
	st := s.store.Get()
	c, a := st.client(id), s.hub.get(id)
	if c == nil || !slices.ContainsFunc(st.menuFor(c).Entries, func(e proto.MenuEntry) bool { return e.ID == entry }) {
		s.sendMenu(id, false, "That is not available any more.")
		return
	}
	var err error
	counted := a != nil && a.counted.CompareAndSwap(true, false) // the first choice since the client started
	switch r, x := c.vmOf(entry), c.ctOf(entry); {
	case r != nil:
		s.store.Update(func(st *State) error {
			if c := st.client(id); c != nil { // whoever sits there wants to see it
				if v := c.vm(r.ID); v != nil && (!v.Local || c.onMonitor(a) != "") {
					c.Picked = &r.ID
				} else {
					c.Picked = nil
				}
			}
			return nil
		})
		if err = s.startVMByID(ctx, id, r.ID); err == nil {
			s.sendConsole(ctx, id)
		}
		if counted && c.Several {
			s.startOthers(ctx, id, r.ID)
		}
	case showsDesktop(entry):
		err = s.startDesktop(ctx, id, entry)
		if counted && !showsDesktop(c.runs(a)) { // the others go on behind it
			s.startOthers(ctx, id, noVM)
		}
	case x != nil && s.runsCT(id, x.ID):
		s.command(ctx, id, "Show container "+x.Name+" on the client's monitor", proto.CmdCTFront, proto.CTAction{ID: x.ID}, 20*time.Second)
		s.sendMenu(id, false, x.Name+" is running.")
	case x != nil:
		if err = s.startContainer(ctx, id, x.ID); err == nil {
			s.sendMenu(id, false, x.Name+" is running.")
		}
	case (entry == menuRestart || entry == menuPowerOff) && s.stays(id) != nil:
		s.sendMenu(id, false, "This computer has to stay on: "+s.stays(id).Error())
	case entry == menuRestart:
		err = s.command(ctx, id, "Restart client, chosen at its monitor", proto.CmdReboot, nil, 20*time.Second)
	case entry == menuPowerOff:
		err = s.command(ctx, id, "Turn off client, chosen at its monitor", proto.CmdPowerOff, nil, 20*time.Second)
	case s.stays(id) != nil:
		err = s.stays(id)
	default:
		if err = s.bootOnce(ctx, id, entry); err == nil {
			err = s.command(ctx, id, "Restart client, chosen at its monitor", proto.CmdReboot, nil, 20*time.Second)
		}
	}
	if err != nil {
		s.sendMenu(id, false, "It could not be started: "+err.Error())
	}
}
