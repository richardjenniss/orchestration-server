package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Several VMs of one client can run at the same time once Client.Several is on.

// running lists the VMs that run on the client now.
func (a *agentConn) running() []proto.VMStatus {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.status.Running()
}

// vmRuns tells whether any VM runs.
func (a *agentConn) vmRuns() bool { return len(a.running()) > 0 }

// runs returns the state of one VM, or nil when it is off.
func (a *agentConn) runs(vm string) *proto.VMStatus {
	l := a.running()
	if i := slices.IndexFunc(l, func(x proto.VMStatus) bool { return x.VMID == vm }); i >= 0 {
		return &l[i]
	}
	return nil
}

// noVM is the ID of no VM at all.
const noVM = "-"

// pickVM is the VM that a request is for: ?vm=, or else the one that is shown.
func (s *Server) pickVM(id int, r *http.Request) string {
	c := s.store.Get().client(id)
	if q := r.URL.Query(); q.Has("vm") {
		return c.runsAs(q.Get("vm"))
	}
	if c != nil {
		if c.setupRuns() {
			return proto.InstallVM
		}
		if r := c.shownVM(s.hub.get(id)); r != nil {
			return r.ID
		}
	}
	return noVM
}

// setupRuns tells that an installer runs in a temporary VM on the client now.
func (c *Client) setupRuns() bool {
	return c != nil && c.Deploy != nil && c.Deploy.Stage == DeployInstalling && (c.Deploy.VM != nil || !c.Deploy.linux())
}

// runsAs is the ID by which the client knows a VM: while its disk gets a new
// system, the temporary VM of the installer stands for it.
func (c *Client) runsAs(vm string) string {
	if c.setupRuns() && c.Deploy.VM != nil && c.Deploy.VM.ID == vm {
		return proto.InstallVM
	}
	return vm
}

// vmTask names what is done with a VM for the log. The name matters once a client has more than one.
func (c *Client) vmTask(what, vm string) string {
	if c == nil {
		return what
	}
	if r := c.vm(vm); r != nil && len(c.VMs) > 1 {
		return what + " (" + r.Name + ")"
	}
	return what
}

// vmCommand sends a command that only needs to know the VM.
func (s *Server) vmCommand(ctx context.Context, id int, vm, what, cmd string) error {
	if c := s.store.Get().client(id); c != nil {
		what = c.vmTask(what, vm)
	}
	return s.command(about(ctx, aboutVM(vm)), id, what, cmd, proto.VMAction{VM: vm}, 30*time.Second)
}

// console is what the client gets: the settings, and the VM for its monitor.
func (s *State) console(c *Client, a *agentConn) proto.Console {
	x := c.Console
	if c.ID == hostID { // its screen is the server's own
		x.NoScreen, x.NoSound = true, true
		return x
	}
	x.Own = s.ownScreen(c)
	if c.onMonitor(a) != "" {
		x.NoScreen = c.Picked == nil
	} else if r := c.localVM(); r != nil {
		x.Monitor = r.ID
	} else if c.Picked == nil {
		x.NoScreen = true
	}
	if c.Picked != nil { // whoever sits there wants to see it
		x.Monitor = *c.Picked
	}
	if c.setupRuns() { // the installer is shown in any case
		x.NoScreen, x.Monitor = false, ""
	}
	return x
}

// sendConsole tells the client about changed settings, if it runs the hypervisor.
func (s *Server) sendConsole(ctx context.Context, id int) error {
	st, a := s.store.Get(), s.hub.get(id)
	c := st.client(id)
	if c == nil || a == nil || a.mode != proto.ModeHypervisor {
		return nil
	}
	return s.command(ctx, id, "Apply console settings", proto.CmdConsole, st.console(c, a), 20*time.Second)
}

// seen remembers the size of the client's monitor for starts when it is off.
func (c *Client) seen(inv *proto.Inventory) {
	if inv != nil && len(inv.Monitors) > 0 {
		c.LastMonitor = inv.Monitors[0].Size()
	}
}

// memoryError is a refusal that the administrator can overrule.
type memoryError struct{ error }

// memoryFor checks whether a VM fits beside those that run.
func (c *Client) memoryFor(running []proto.VMStatus, cfg *proto.VMConfig) error {
	if c.Inventory == nil || len(running) == 0 && c.ID != hostID {
		return nil
	}
	used := 0
	for _, x := range running {
		if x.Config != nil {
			used += x.Config.MemoryMB
		} else if r := c.vm(x.VMID); r != nil {
			used += r.Config.MemoryMB
		}
	}
	free := c.maxMemory() - used
	if c.ID == hostID && cfg.MemoryMB > free { // the server itself must not run out of memory
		return fmt.Errorf("not enough memory: this VM wants %s, and %s are left besides the VMs that run, the services and the server itself. Give the VMs less memory under Hardware",
			memoryText(cfg.MemoryMB), memoryText(max(0, free)))
	}
	if cfg.MemoryMB > free {
		return memoryError{fmt.Errorf("not enough memory: this VM wants %s, and the VMs that run leave %s. Give the VMs less memory under Hardware",
			memoryText(cfg.MemoryMB), memoryText(max(0, free)))}
	}
	return nil
}

func memoryText(mb int) string {
	if mb >= 1024 {
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(mb)/1024), ".0") + " GB"
	}
	return fmt.Sprintf("%d MB", mb)
}

// drivesFree makes sure that no other running VM has one of the client's own
// drives. Files on the same drive may belong to different VMs.
func (c *Client) drivesFree(running []proto.VMStatus, vm string, cfg *proto.VMConfig) error {
	whole := func(d *proto.VMDisk) string {
		if x, _ := c.partition(d.Path); d.Kind == proto.DiskLocal && x != nil {
			return x.Path
		}
		return d.Path
	}
	for _, x := range running {
		r, have := c.vm(x.VMID), x.Config
		if x.VMID == vm || r == nil {
			continue
		}
		if have == nil {
			have = &r.Config
		}
		for _, d := range cfg.Disks {
			for _, t := range have.Disks {
				if d.Path == "" || t.Path == "" || whole(&d) != whole(&t) {
					continue
				}
				if d.Kind == proto.DiskDrive || t.Kind == proto.DiskDrive {
					name := whole(&d)
					if y := c.disk(name); y != nil {
						name = driveName(y)
					}
					return fmt.Errorf("the drive %s is in use by the VM %s, which runs now. A drive of the client belongs to one running VM", name, r.Name)
				}
				if !(d.CDROM && t.CDROM) && d.Path == t.Path && strings.EqualFold(d.File, t.File) {
					return fmt.Errorf("the disk file %s is in use by the VM %s, which runs now", d.File, r.Name)
				}
			}
		}
	}
	return nil
}

// startOthers starts the VMs besides one that start with the client, one after the other.
func (s *Server) startOthers(ctx context.Context, id int, except string) {
	c := s.store.Get().client(id)
	if c == nil {
		return
	}
	for _, r := range c.startsWith() {
		if r.ID != except && !s.away(id, r.ID) && s.hub.get(id) != nil && s.hub.get(id).runs(r.ID) == nil {
			s.startVMByID(ctx, id, r.ID) // the log has the reason if it fails
			if !c.Several {
				return
			}
		}
	}
}

// autoStart starts what a client runs by itself after its own start. A VM that
// was chosen for this start comes first, and where only one runs it is the only one.
func (s *Server) autoStart(ctx context.Context, c *Client, choice string) {
	first := noVM
	if r := c.vmOf(choice); r != nil {
		first = r.ID
		if !s.away(c.ID, r.ID) {
			s.startVMByID(ctx, c.ID, r.ID)
		}
		if !c.Several {
			return
		}
	}
	s.startOthers(ctx, c.ID, first)
}

// diskOwners are those of a client's DiskUse that are in use now. Besides them,
// only a job can have disks.
func (s *Server) diskOwners(id int) func(owner string) bool {
	c, l := s.store.Get().client(id), s.hub.get(id).running()
	return func(owner string) bool {
		if isCTOwner(owner) {
			return true // see ctReport
		}
		if owner == jobOwner {
			return c != nil && (c.usesVMDisk() || c.copying() || c.moving())
		}
		return slices.ContainsFunc(l, func(x proto.VMStatus) bool {
			if x.Config != nil && x.Config.UUID == owner {
				return true
			}
			r := c.vm(x.VMID)
			return r != nil && r.Config.UUID == owner
		})
	}
}

func (s *Server) severalRoutes(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/clients/{id}/several", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		var in struct {
			On *bool `json:"on"`
		}
		if !found || !readJSON(w, r, &in) {
			return
		}
		what := ""
		if !s.save(w, func(st *State) error {
			c := st.client(id)
			if c == nil {
				return errors.New("no such client")
			}
			if in.On == nil {
				return errors.New("unknown setting")
			}
			what = "Only one VM runs at a time"
			if c.Several = *in.On; c.Several {
				what = "Several VMs may run at the same time"
			} else if l := c.startsWith(); len(l) > 1 {
				c.startWithPC(l[0], true)
			}
			return nil
		}) {
			return
		}
		s.events.add(r.Context(), id, what, nil)
		writeJSON(w, map[string]bool{"ok": true})
	})
	// What a VM does on its client, also when its hardware comes from a profile.
	mux.HandleFunc("PUT /api/clients/{id}/vm-options", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		var in struct {
			VM        string `json:"vm"`
			Local     *bool  `json:"local"`     // show it on the client's own monitor, in place of any other VM
			AutoStart *bool  `json:"autoStart"` // start it with the client
		}
		if !found || !readJSON(w, r, &in) {
			return
		}
		var what []string
		if !s.save(w, func(st *State) error {
			c := st.client(id)
			if c == nil || c.vm(in.VM) == nil {
				return errors.New("that VM does not exist any more")
			}
			v := c.vm(in.VM)
			if in.Local != nil && *in.Local && id == hostID {
				return errors.New("VMs of this server can't be displayed locally")
			}
			if in.Local != nil && (*in.Local != v.Local || *in.Local && c.onMonitor(s.hub.get(id)) != "") {
				if *in.Local {
					c.displayLocally(v, "", s.hub.get(id))
					what = append(what, v.Name+" is displayed locally")
				} else {
					c.showLocally(nil)
					what = append(what, v.Name+" is not displayed locally any more")
				}
			}
			if in.AutoStart != nil && *in.AutoStart != v.Config.AutoStart {
				if v.Home != nil {
					return errGuestVM
				}
				c.startWithPC(v, *in.AutoStart)
				if what = append(what, v.Name+" starts with the PC"); !*in.AutoStart {
					what[len(what)-1] = v.Name + " does not start with the PC any more"
				}
			}
			return nil
		}) {
			return
		}
		for _, x := range what {
			s.events.add(about(r.Context(), aboutVM(in.VM)), id, x, nil)
		}
		s.menuChanged(id)
		if in.Local != nil {
			if err := s.displayChanged(r.Context(), id); err != nil {
				httpError(w, http.StatusConflict, fmt.Errorf("the setting is saved, but the client could not apply it: %w", err))
				return
			}
		}
		writeJSON(w, map[string]bool{"ok": true})
	})

	// One client's own screen size, for a VM or container that follows a profile.
	own := func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		var in struct {
			Screen string `json:"screen"` // empty for that of the profile
		}
		if !found || !readJSON(w, r, &in) {
			return
		}
		name := ""
		if s.save(w, func(st *State) error {
			c := st.client(id)
			if c == nil {
				return errors.New("no such client")
			}
			if in.Screen != "" && !proto.ValidScreen(in.Screen) {
				return errors.New("unknown screen size")
			}
			for _, v := range c.VMs {
				if v.ID == r.PathValue("vm") && v.Profile {
					name, v.Screen = v.Name, in.Screen
				}
			}
			for _, x := range c.Containers {
				if x.ID == r.PathValue("ct") && x.Profile {
					name, x.Screen = x.Name, in.Screen
				}
			}
			if name == "" {
				return errors.New("only what comes from a profile has this setting")
			}
			st.followProfiles(c, true)
			st.followCTProfiles(c)
			return nil
		}) {
			s.events.add(r.Context(), id, "Screen size of "+name+" changed", nil)
			writeJSON(w, map[string]bool{"ok": true})
		}
	}
	mux.HandleFunc("PUT /api/clients/{id}/vms/{vm}/screen", own)
	mux.HandleFunc("PUT /api/clients/{id}/containers/{ct}/screen", own)
}

// takeStart lets one start at a time go on. With several VMs, the next one waits.
func (s *Server) takeStart(ctx context.Context, c *Client) error {
	if s.tryStarting(c.ID) {
		return nil
	}
	if c.Several {
		if ok, _ := s.until(ctx, 3*time.Minute, func() bool { return s.tryStarting(c.ID) }); ok {
			return nil
		}
	}
	return errors.New("a VM is already starting on this client")
}
