package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Linux containers of the clients. A client can run several at once, also
// beside its VM. Some come from a profile that many clients share, like VMs do.

// choiceCT and the ID of a container is a boot choice: the hypervisor starts,
// and with it this container.
const choiceCT = "ct:"

const maxContainers = 30 // for one client

type ClientCT struct {
	ID      string         `json:"id"`
	Name    string         `json:"name"`
	Profile bool           `json:"profile,omitempty"` // it follows the profile with this ID
	Screen  string         `json:"screen,omitempty"`  // this client's own size in place of the profile's
	Config  proto.CTConfig `json:"config"`
}

type CTProfile struct {
	ID     string         `json:"id"`
	Name   string         `json:"name"`
	Config proto.CTConfig `json:"config"`
}

var (
	ctProfileIDRE = regexp.MustCompile(`^q[0-9a-f]{8}$`)
	ctIDRE        = regexp.MustCompile(`^[cq][0-9a-f]{8}$`)
	ctUserRE      = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,30}$`)
	aptNameRE     = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]+$`)
)

// fileName is part of the names of its backups.
func (x *ClientCT) fileName() string {
	return "ct-" + strings.Trim(fileNameRE.ReplaceAllString(x.Name, "-")+"-"+x.ID, "-")
}

func (c *Client) container(id string) *ClientCT {
	if c != nil {
		for _, x := range c.Containers {
			if x.ID == id {
				return x
			}
		}
	}
	return nil
}

// ctOf is the container that a boot choice starts, or nil.
func (c *Client) ctOf(choice string) *ClientCT {
	if id, ok := strings.CutPrefix(choice, choiceCT); ok {
		return c.container(id)
	}
	return nil
}

func (s *State) ctProfile(id string) *CTProfile {
	for _, p := range s.CTProfiles {
		if p.ID == id {
			return p
		}
	}
	return nil
}

// checkContainers is for settings that come from a backup.
func (s *State) checkContainers() error {
	if err := s.checkTemplates(); err != nil {
		return err
	}
	ids := map[string]bool{}
	for _, p := range s.CTProfiles {
		if p == nil || !ctProfileIDRE.MatchString(p.ID) || ids[p.ID] {
			return errors.New("its list of container profiles is damaged")
		}
		ids[p.ID] = true
	}
	for _, c := range s.Clients {
		ids := map[string]bool{}
		for _, x := range c.Containers {
			if x == nil || !ctIDRE.MatchString(x.ID) || ids[x.ID] || x.Profile && s.ctProfile(x.ID) == nil {
				return errors.New("its list of containers is damaged")
			}
			ids[x.ID] = true
		}
	}
	return nil
}

func ctName(n string) (string, error) {
	n = strings.Join(strings.Fields(n), " ")
	if n == "" || len(n) > 40 || unsafeText.MatchString(n) {
		return "", errors.New("give the container a name of up to 40 letters, digits and spaces")
	}
	return n, nil
}

func (c *Client) checkCTName(id, n string) error {
	for _, x := range c.Containers {
		if x.ID != id && strings.EqualFold(x.Name, n) {
			return fmt.Errorf("%s already has a container with the name %s", c.Name, n)
		}
	}
	return nil
}

// ctHost is the name that a container has for itself and on the network.
func ctHost(c *Client, name string) string {
	h := strings.Trim(regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(strings.ToLower(name), "-"), "-") + "-" + c.Name
	return strings.Trim(h[:min(len(h), 63)], "-")
}

// checkCT checks what a container and a profile have in common. old is what was
// saved before, or nil. A new password comes as plain text.
func checkCT(st *State, c *Client, v, old *proto.CTConfig, password string) error {
	t := st.template(v.Template)
	if t == nil {
		return errors.New("choose a template")
	}
	if v.Cores < 0 || v.Cores > 512 {
		return errors.New("processors must be between 1 and 512, or 0 for no limit")
	}
	if v.MemoryMB != 0 && (v.MemoryMB < 64 || v.MemoryMB > 4<<20) {
		return errors.New("memory must be 64 MB or more, or 0 for no limit")
	}
	d := &v.Disk
	if d.Kind == "" {
		*d = proto.VMDisk{}
	} else {
		if d.CDROM || d.Kind == proto.DiskDrive || d.Kind == proto.DiskClone {
			return errors.New("a container can't use a whole drive or a root image. Use a file")
		}
		d.ID, d.Bus = "disk0", "virtio"
		if err := validateDisk(st, c, d); err != nil {
			return err
		}
	}
	if v.NICs == nil {
		v.NICs = []proto.CTNIC{}
	}
	if len(v.NICs) > 8 {
		return errors.New("at most eight network adapters are supported")
	}
	for i := range v.NICs {
		if err := checkVLAN(v.NICs[i].VLAN, &v.NICs[i].Switch); err != nil {
			return err
		}
	}
	if err := validateUSB(v.USB); err != nil {
		return err
	}
	if v.Packages = strings.Join(strings.Fields(strings.ReplaceAll(v.Packages, ",", " ")), " "); len(v.Packages) > 2000 {
		return errors.New("that are too many packages")
	}
	for _, p := range strings.Fields(v.Packages) {
		if !aptNameRE.MatchString(p) {
			return fmt.Errorf("%q is not the name of a package", p)
		}
	}
	if (v.Desktop || v.Packages != "") && !t.Apt {
		return errors.New("a desktop and extra packages need a template with Debian or Ubuntu")
	}
	size := proto.ScreenAuto
	if old != nil {
		size = cmp.Or(old.Screen, proto.DefaultScreen)
	}
	if v.Screen = cmp.Or(v.Screen, size); !proto.ValidScreen(v.Screen) {
		return errors.New("unknown screen size")
	}
	if v.User = cmp.Or(v.User, "user"); !ctUserRE.MatchString(v.User) || v.User == "root" {
		return errors.New("the user name can have small letters, digits, dashes and underscores, and can't be root")
	}
	v.Password = ""
	if old != nil {
		v.Password = old.Password
	}
	if password != "" {
		if len(password) > 72 || strings.ContainsFunc(password, func(r rune) bool { return r < 32 || r == 127 }) {
			return errors.New("the password can have up to 72 characters")
		}
		h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err != nil {
			return err
		}
		v.Password = string(h)
	}
	return nil
}

func (s *State) validateContainer(c *Client, id string, v, old *proto.CTConfig, password string) error {
	if c.Inventory == nil {
		return errors.New("this client has no hardware inventory yet")
	}
	if err := checkCT(s, c, v, old, password); err != nil {
		return err
	}
	seen := map[string]bool{}
	for i := range v.NICs {
		n := &v.NICs[i]
		if !slices.ContainsFunc(c.Inventory.NICs, func(x proto.NIC) bool { return x.MAC == n.Adapter }) {
			return errors.New("a network adapter is not in this client's inventory")
		}
		if n.MAC = strings.ToLower(strings.TrimSpace(n.MAC)); n.MAC == "" {
			n.MAC = newMAC()
		}
		if !macRE.MatchString(n.MAC) || strings.ContainsRune("13579bdf", rune(n.MAC[1])) {
			return fmt.Errorf("%q is not a valid MAC address for a container", n.MAC)
		}
		if seen[n.MAC] || slices.Contains(c.MACs, n.MAC) {
			return errors.New("each network adapter needs its own MAC address")
		}
		seen[n.MAC] = true
		if err := s.macFree(c.ID, choiceCT+id, n.MAC); err != nil {
			return err
		}
	}
	return nil
}

// ctNICs are the network adapters of the containers.
func (c *Client) ctNICs() []proto.VMNIC {
	var l []proto.VMNIC
	for _, x := range c.Containers {
		for _, n := range x.Config.NICs {
			l = append(l, proto.VMNIC{Adapter: n.Adapter, MAC: n.MAC, VLAN: n.VLAN, Switch: n.Switch})
		}
	}
	return l
}

// dropCT takes a container off a client.
func (c *Client) dropCT(id string) {
	c.Containers = slices.DeleteFunc(c.Containers, func(x *ClientCT) bool { return x.ID == id })
	gone := choiceCT + id
	if c.Orchestration == gone {
		c.Orchestration = OrchHypervisor
	}
	if c.Next != nil && c.Next.Choice == gone {
		c.Next = nil
	}
	if c.Back != nil && c.Back.Choice == gone {
		c.Back.Choice = OrchHypervisor
	}
}

// ---- profiles ----

// deriveCT makes the configuration of one client from a profile. Only the
// addresses of the network adapters are its own.
func (c *Client) deriveCT(p *CTProfile, old *proto.CTConfig) proto.CTConfig {
	b, _ := json.Marshal(p.Config)
	var v proto.CTConfig
	json.Unmarshal(b, &v)
	var other []string
	if c.Inventory != nil {
		for _, n := range c.Inventory.NICs {
			if n.MAC != c.BootMAC {
				other = append(other, n.MAC)
			}
		}
	}
	nics := []proto.CTNIC{}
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

// addCTProfile gives a client the container of a profile, unless it has it.
func (s *State) addCTProfile(c *Client, id string) error {
	p := s.ctProfile(id)
	if p == nil {
		return errors.New("that container profile does not exist any more")
	}
	if c.container(id) != nil {
		return nil
	}
	if c.Inventory == nil {
		return fmt.Errorf("%s has no hardware inventory yet", c.Name)
	}
	if len(c.Containers) >= maxContainers {
		return fmt.Errorf("a client can have at most %d containers", maxContainers)
	}
	if err := c.checkCTName(id, p.Name); err != nil {
		return err
	}
	c.Containers = append(c.Containers, &ClientCT{ID: p.ID, Name: p.Name, Profile: true, Config: c.deriveCT(p, &proto.CTConfig{})})
	return nil
}

func (s *State) putCTProfile(p *CTProfile, password string) error {
	n, err := ctName(p.Name)
	if err != nil {
		return err
	}
	p.Name = n
	var old *proto.CTConfig
	if x := s.ctProfile(p.ID); x != nil {
		old = &x.Config
	}
	if p.Config.Disk.Kind == proto.DiskLocal {
		return errors.New("a profile can't use drives of a client, because they differ. Use a storage or a connection")
	}
	if err := checkCT(s, &Client{Inventory: &proto.Inventory{}}, &p.Config, old, password); err != nil {
		return err
	}
	for i := range p.Config.NICs {
		x := &p.Config.NICs[i]
		if x.Adapter != nicBoot && x.Adapter != nicOther {
			return errors.New("unknown network adapter")
		}
		x.MAC = ""
	}
	for _, x := range s.CTProfiles {
		if x.ID != p.ID && strings.EqualFold(x.Name, p.Name) {
			return errors.New("another container profile already has that name")
		}
	}
	for _, c := range s.Clients {
		if c.container(p.ID) != nil {
			if err := c.checkCTName(p.ID, p.Name); err != nil {
				return err
			}
		}
	}
	if i := slices.IndexFunc(s.CTProfiles, func(x *CTProfile) bool { return x.ID == p.ID }); i >= 0 {
		s.CTProfiles[i] = p
	} else {
		s.CTProfiles = append(s.CTProfiles, p)
	}
	for _, c := range s.Clients {
		s.followCTProfiles(c)
	}
	return nil
}

// followCTProfiles brings the containers of a client up to date with their profiles and its hardware.
func (s *State) followCTProfiles(c *Client) {
	for _, x := range c.Containers {
		if p := s.ctProfile(x.ID); x.Profile && p != nil {
			x.Name, x.Config = p.Name, c.deriveCT(p, &x.Config)
			x.Config.Screen = cmp.Or(x.Screen, x.Config.Screen)
		}
	}
}

// ---- running them ----

// ctOwner marks the disks that a container uses, see DiskUse.VM.
func ctOwner(id string) string { return choiceCT + id }

func isCTOwner(vm string) bool { return strings.HasPrefix(vm, choiceCT) }

// containers is what the client reported about its containers.
func (a *agentConn) containers() []proto.CTStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.status == nil {
		return nil
	}
	return slices.Clone(a.status.Containers)
}

// ctRuns tells whether a container runs on the client now.
func (a *agentConn) ctRuns(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.status.RunsCT(id)
}

// ctStarting notes that a container is about to start, until the result is
// called. Until then the client still reports that it doesn't run.
func (s *Server) ctStarting(client int, id string) func() {
	key := fmt.Sprint(client, "/", id)
	s.startMu.Lock()
	defer s.startMu.Unlock()
	s.startingCT[key]++
	return func() {
		s.startMu.Lock()
		defer s.startMu.Unlock()
		if s.startingCT[key]--; s.startingCT[key] <= 0 {
			delete(s.startingCT, key)
		}
	}
}

func (s *Server) ctIsStarting(client int, id string) bool {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	return s.startingCT[fmt.Sprint(client, "/", id)] > 0
}

// runsCT tells that a container runs, or is about to. A client that disappeared
// may still run the ones whose disks are reserved.
func (s *Server) runsCT(client int, id string) bool {
	if s.ctIsStarting(client, id) {
		return true
	}
	if a := s.hub.get(client); a != nil {
		return a.ctRuns(id)
	}
	c := s.store.Get().client(client)
	return c != nil && slices.ContainsFunc(c.Uses, func(u DiskUse) bool { return u.VM == ctOwner(id) })
}

// openContainer reserves the disk and the template of a container and returns
// what the client needs to start it. The caller releases them, see releaseUses.
func (s *Server) openContainer(id int, x *ClientCT) (*proto.StartCT, error) {
	st := s.store.Get()
	c, t := st.client(id), st.template(x.Config.Template)
	if c == nil {
		return nil, errors.New("no such client")
	}
	if t == nil {
		return nil, errors.New("its template was deleted. Choose another one")
	}
	store := st.storage(t.Storage)
	if store == nil {
		return nil, errors.New("the storage of its template was removed")
	}
	if l := s.storage.Live(t.Storage); !l.Online {
		return nil, fmt.Errorf("storage %q with the template is not available: %s", store.Name, l.Error)
	}
	use := DiskUse{Key: "template|" + t.ID, Label: "template " + t.Name, Storage: t.Storage, File: t.File, VM: ctOwner(x.ID), Via: s.writeVia(c, store), ReadOnly: true}
	var disks []proto.VMDisk
	if x.Config.Disk.Kind != "" {
		disks = append(disks, x.Config.Disk)
	}
	src, err := s.openDisks(id, "", &proto.VMConfig{UUID: ctOwner(x.ID), Disks: disks}, use)
	if err != nil {
		return nil, err
	}
	p := diskPlan{use: &use, source: &proto.DiskSource{Label: t.Name, File: t.File, ReadOnly: true}}
	s.complete(st, &p)
	return &proto.StartCT{ID: x.ID, Name: x.Name, Host: ctHost(c, x.Name), Config: x.Config, Template: p.source, Source: src[x.Config.Disk.ID], Layout: c.Console.Layout, Monitor: cmp.Or(c.Own.Size, c.LastMonitor)}, nil
}

func (s *Server) startContainer(ctx context.Context, id int, ct string) error {
	ctx = about(ctx, aboutCT(ct))
	if s.held(id) {
		what := "Start container"
		if x := s.store.Get().client(id).container(ct); x != nil {
			what += " " + x.Name
		}
		s.events.add(ctx, id, what, errHeld)
		return errHeld
	}
	return s.runContainer(ctx, id, ct)
}

var errCopiesCT = errors.New("its disk is being backed up or restored")

// runContainer starts a container also while a scheduled job has the client.
func (s *Server) runContainer(ctx context.Context, id int, ct string) error {
	ctx = about(ctx, aboutCT(ct))
	c := s.store.Get().client(id)
	x := c.container(ct)
	what := "Start container"
	if x != nil {
		what += " " + x.Name
	}
	ctx, t := s.events.begin(ctx, id, what)
	err := func() error {
		if x == nil {
			return errors.New("that container does not exist any more")
		}
		a := s.hub.get(id)
		switch {
		case a == nil:
			return errOffline
		case c.copiesCT(ct):
			return errCopiesCT
		case a.mode != proto.ModeHypervisor:
			return errors.New("this client is not running the QEMU hypervisor, which also runs containers. Assign it and restart the client")
		case a.version != Version:
			return fmt.Errorf("this client still runs version %s. Restart it, so that it loads the one of this server", a.version)
		case a.ctRuns(ct):
			return errors.New("the container is running already")
		case s.ctIsStarting(id, ct):
			return errors.New("the container is starting already")
		}
		defer s.ctStarting(id, ct)()
		req, err := s.openContainer(id, x)
		if err != nil {
			return err
		}
		s.ctUsers.Store(ctRef(id, ct), originOf(ctx).user)
		if err := s.askClient(ctx, id, proto.CmdCTStart, req, 4*time.Minute, nil); err != nil {
			if a := s.hub.get(id); a != nil && !a.ctRuns(ct) {
				s.releaseUses(id, ctOwner(ct))
			}
			return err
		}
		return nil
	}()
	t.end(err)
	return err
}

func (s *Server) stopContainer(ctx context.Context, id int, ct string, kill bool) error {
	what := "Stop container"
	if kill {
		what = "Stop container at once"
	}
	if x := s.store.Get().client(id).container(ct); x != nil {
		what += " " + x.Name
	}
	return s.command(about(ctx, aboutCT(ct)), id, what, proto.CmdCTStop, proto.CTAction{ID: ct, Kill: kill}, 2*time.Minute)
}

// restartContainer shuts a container down and starts it again.
func (s *Server) restartContainer(ctx context.Context, id int, ct string) error {
	if s.held(id) { // it could not start again
		return errHeld
	}
	if err := s.stopContainer(ctx, id, ct, false); err != nil {
		return err
	}
	// The answer to the command can be here before the client's new status.
	for range 50 {
		if a := s.hub.get(id); a == nil || !a.ctRuns(ct) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	return s.startContainer(values(s.ctx, ctx), id, ct) // also when the browser is gone meanwhile
}

// startContainers is for a client that has just started. choice is what it booted.
func (s *Server) startContainers(ctx context.Context, c *Client, choice string) {
	for _, x := range c.Containers {
		if x.Config.AutoStart || choiceCT+x.ID == choice {
			s.startContainer(ctx, c.ID, x.ID) // one after the other, as they share the client's drives and network
		}
	}
}

// ctReport releases the disks of containers that have ended.
func (s *Server) ctReport(id int, st *proto.Status) {
	c := s.store.Get().client(id)
	if c == nil {
		return
	}
	for _, u := range c.Uses {
		if ct, ok := strings.CutPrefix(u.VM, choiceCT); ok && !st.RunsCT(ct) && !s.ctIsStarting(id, ct) && !c.copiesCT(ct) {
			s.releaseUses(id, u.VM)
		}
	}
	for _, x := range st.Containers {
		s.ctSetupTask(c, &x)
	}
}

// ctRef names the setup in a container for the task list.
func ctRef(client int, ct string) string { return fmt.Sprintf("ct:%d:%s", client, ct) }

// ctSetupTask keeps the task of what is installed in a container when it starts.
func (s *Server) ctSetupTask(c *Client, x *proto.CTStatus) {
	ref := ctRef(c.ID, x.ID)
	_, t, ok := s.events.of(s.ctx, ref)
	switch x.Setup {
	case proto.CTSetupRunning:
		if !ok {
			what := "Set up container"
			if y := c.container(x.ID); y != nil {
				what += " " + y.Name
			}
			user, _ := s.ctUsers.Load(ref)
			u, _ := user.(string)
			_, t = s.events.begin(about(by(s.ctx, u), aboutCT(x.ID)), c.ID, what)
			t.follow(ref)
		}
		t.progress(0, x.SetupStep)
	case proto.CTSetupDone, proto.CTSetupFailed:
		if !ok {
			return
		}
		var err error
		if x.Setup == proto.CTSetupFailed {
			err = errors.New(cmp.Or(x.SetupError, "it failed"))
		}
		time.AfterFunc(2*time.Second, func() { t.end(err) }) // the last output may still be on its way
	}
}

// ---- web interface ----

type ctView struct {
	OwnScreen   string         `json:"ownScreen"` // see ClientCT.Screen
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Profile     bool           `json:"profile"`
	Choice      string         `json:"choice"`
	Host        string         `json:"host"`
	Config      proto.CTConfig `json:"config"`
	HasPassword bool           `json:"hasPassword"`
	DiskName    string         `json:"diskName"`
}

func (s *State) ctViews(c *Client) []ctView {
	out := []ctView{}
	for _, x := range c.Containers {
		v := ctView{ID: x.ID, Name: x.Name, Profile: x.Profile, Choice: choiceCT + x.ID, Host: ctHost(c, x.Name), Config: x.Config, OwnScreen: x.Screen, HasPassword: x.Config.Password != ""}
		v.Config.Password = ""
		if x.Config.Disk.Kind != "" {
			v.DiskName = s.diskLabels(c, &proto.VMConfig{Disks: []proto.VMDisk{x.Config.Disk}})[x.Config.Disk.ID]
		}
		out = append(out, v)
	}
	return out
}

type ctProfileView struct {
	CTProfile
	HasPassword bool  `json:"hasPassword"`
	Clients     []int `json:"clients"`
	Shared      bool  `json:"shared"` // all clients would use the same disk, because its name has no placeholder
}

func (s *State) ctProfileViews() []ctProfileView {
	out := []ctProfileView{}
	for _, p := range s.CTProfiles {
		v := ctProfileView{CTProfile: *p, HasPassword: p.Config.Password != "", Clients: []int{}}
		v.Config.Password = ""
		for _, c := range s.Clients {
			if c.container(p.ID) != nil {
				v.Clients = append(v.Clients, c.ID)
			}
		}
		d := p.Config.Disk
		if x := s.connection(d.Connection); d.Kind == proto.DiskFile && !strings.Contains(d.File, "{") ||
			d.Kind == proto.DiskSAN && x != nil && !strings.Contains(x.Target+x.Image, "{") && len(x.Exceptions) == 0 {
			v.Shared = true
		}
		out = append(out, v)
	}
	return out
}

// ctInput is a container or profile from the web interface.
type ctInput struct {
	Name     string         `json:"name"`
	Config   proto.CTConfig `json:"config"`
	Password string         `json:"password"` // a new one, or empty to keep it
}

func (s *State) ctFiles(c *Client, x *ClientCT) []DiskUse {
	return s.ownFiles(c, &proto.VMConfig{Disks: []proto.VMDisk{x.Config.Disk}})
}

func (s *Server) containerRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	fail := func(w http.ResponseWriter, err error) { httpError(w, http.StatusConflict, err) }
	put := func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		var in ctInput
		if !found || !readJSON(w, r, &in) {
			return
		}
		before := s.store.Get()
		ct := r.PathValue("ct")
		if s.save(w, func(st *State) error {
			c := st.client(id)
			if c == nil {
				return errors.New("no such client")
			}
			n, err := ctName(in.Name)
			if err != nil {
				return err
			}
			x := c.container(ct)
			if ct == "" {
				if len(c.Containers) >= maxContainers {
					return fmt.Errorf("a client can have at most %d containers", maxContainers)
				}
				ct = "c" + randomHex(4)
				x = &ClientCT{ID: ct}
				c.Containers = append(c.Containers, x)
			}
			if x == nil {
				return errors.New("that container does not exist any more")
			}
			if x.Profile {
				return errors.New("this container comes from a profile. Change it there")
			}
			if err := c.checkCTName(ct, n); err != nil {
				return err
			}
			if err := st.validateContainer(c, ct, &in.Config, &x.Config, in.Password); err != nil {
				return err
			}
			x.Name, x.Config = n, in.Config
			return nil
		}) {
			s.events.add(r.Context(), id, "Container "+in.Name+" saved", nil)
			s.changeVLANs(r.Context(), before)
			s.menuChanged(id)
			writeJSON(w, map[string]string{"id": ct})
		}
	}
	mux.HandleFunc("POST /api/clients/{id}/containers", put)
	mux.HandleFunc("PUT /api/clients/{id}/containers/{ct}", put)
	mux.HandleFunc("DELETE /api/clients/{id}/containers/{ct}", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		name := ""
		var files []DiskUse
		if !s.save(w, func(st *State) error {
			c, ct := st.client(id), r.PathValue("ct")
			x := c.container(ct)
			if x == nil {
				return errors.New("that container does not exist any more")
			}
			if s.runsCT(id, ct) {
				return errors.New("this container is running, or its client was not shut down properly")
			}
			if c.copiesCT(ct) {
				return errCopiesCT
			}
			name, files = x.Name, st.ctFiles(c, x)
			c.dropCT(ct)
			return nil
		}) {
			return
		}
		s.events.add(r.Context(), id, "Container "+name+" deleted", nil)
		s.menuChanged(id)
		if r.URL.Query().Get("disks") != "" {
			if err := s.deleteDisks(id, files); err != nil {
				fail(w, fmt.Errorf("the container is deleted, but %w", err))
				return
			}
		}
		writeJSON(w, ok)
	})
	mux.HandleFunc("POST /api/clients/{id}/containers/{ct}/action", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		var in struct {
			Action string `json:"action"`
		}
		if !found || !readJSON(w, r, &in) {
			return
		}
		ct := r.PathValue("ct")
		err := errors.New("unknown action")
		switch in.Action {
		case "start":
			err = s.startContainer(r.Context(), id, ct)
		case "stop":
			err = s.stopContainer(r.Context(), id, ct, false)
		case "restart":
			err = s.restartContainer(r.Context(), id, ct)
		case "kill":
			err = s.stopContainer(r.Context(), id, ct, true)
		case "front":
			err = s.command(about(r.Context(), aboutCT(ct)), id, "Change what the client's monitor shows", proto.CmdCTFront, proto.CTAction{ID: ct}, 20*time.Second)
		case "setup":
			err = s.command(about(r.Context(), aboutCT(ct)), id, "Set up the container again", proto.CmdCTSetup, proto.CTAction{ID: ct}, 20*time.Second)
		}
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, ok)
	})
	mux.HandleFunc("POST /api/clients/{id}/containers/{ct}/template", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		var in struct{ Name, Storage string }
		if !found || !readJSON(w, r, &in) {
			return
		}
		if err := s.saveContainer(r.Context(), id, r.PathValue("ct"), in.Storage, in.Name); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, ok)
	})
	for _, kind := range []string{proto.CTShell, proto.CTScreen} {
		mux.HandleFunc("GET /api/clients/{id}/containers/{ct}/"+kind, func(w http.ResponseWriter, r *http.Request) {
			s.browserTunnel(w, r, proto.CmdCTOpen, func(tunnel string) any {
				return proto.CTOpen{ID: r.PathValue("ct"), Kind: kind, Tunnel: tunnel}
			})
		})
	}

	// Profiles for many clients.
	putProfile := func(w http.ResponseWriter, r *http.Request) {
		var in ctInput
		if !readJSON(w, r, &in) {
			return
		}
		before := s.store.Get()
		p := CTProfile{ID: r.PathValue("id"), Name: in.Name, Config: in.Config}
		isNew := p.ID == ""
		if isNew {
			p.ID = "q" + randomHex(4)
		}
		if s.save(w, func(st *State) error {
			if !isNew && st.ctProfile(p.ID) == nil {
				return errors.New("that container profile does not exist any more")
			}
			return st.putCTProfile(&p, in.Password)
		}) {
			s.events.add(r.Context(), 0, "Container profile "+p.Name+" saved", nil)
			s.changeVLANs(r.Context(), before)
			s.menuChanged(0)
			writeJSON(w, map[string]string{"id": p.ID})
		}
	}
	mux.HandleFunc("POST /api/ct-profiles", putProfile)
	mux.HandleFunc("PUT /api/ct-profiles/{id}", putProfile)
	// drop takes a profile off clients. It returns the files of its disks.
	drop := func(st *State, id string, gone func(int) bool) ([]DiskUse, error) {
		var files []DiskUse
		for _, c := range st.Clients {
			x := c.container(id)
			if x == nil || !gone(c.ID) {
				continue
			}
			if s.runsCT(c.ID, id) {
				return nil, fmt.Errorf("the container still runs on %s, or that client was not shut down properly", c.Name)
			}
			if c.copiesCT(id) {
				return nil, fmt.Errorf("the container on %s can't be deleted now: %w", c.Name, errCopiesCT)
			}
			files = append(files, st.ctFiles(c, x)...)
			c.dropCT(id)
		}
		slices.SortFunc(files, func(a, b DiskUse) int { return strings.Compare(a.Storage+a.File, b.Storage+b.File) })
		return slices.Compact(files), nil
	}
	mux.HandleFunc("PUT /api/ct-profiles/{id}/clients", func(w http.ResponseWriter, r *http.Request) {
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
			p := st.ctProfile(id)
			if p == nil {
				return errors.New("that container profile does not exist any more")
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
				if err := st.addCTProfile(c, id); err != nil {
					return err
				}
			}
			return nil
		}) {
			return
		}
		s.events.add(r.Context(), 0, "Clients of the container profile "+name+" changed", nil)
		s.menuChanged(0)
		if in.Disks {
			if err := s.deleteDisks(0, files); err != nil {
				fail(w, err)
				return
			}
		}
		writeJSON(w, ok)
	})
	mux.HandleFunc("DELETE /api/ct-profiles/{id}", func(w http.ResponseWriter, r *http.Request) {
		var files []DiskUse
		id, name := r.PathValue("id"), ""
		if !s.save(w, func(st *State) (err error) {
			p := st.ctProfile(id)
			if p == nil {
				return errors.New("that container profile does not exist any more")
			}
			name = p.Name
			if files, err = drop(st, id, func(int) bool { return true }); err != nil {
				return err
			}
			st.CTProfiles = slices.DeleteFunc(st.CTProfiles, func(x *CTProfile) bool { return x.ID == id })
			return nil
		}) {
			return
		}
		s.events.add(r.Context(), 0, "Container profile "+name+" deleted", nil)
		s.menuChanged(0)
		if r.URL.Query().Get("disks") != "" {
			if err := s.deleteDisks(0, files); err != nil {
				fail(w, fmt.Errorf("the profile is deleted, but %w", err))
				return
			}
		}
		writeJSON(w, ok)
	})
}

// templateOn names a template whose file is this one, or with p empty any on the storage.
func (s *State) templateOn(storage, p string) string {
	for _, t := range s.Templates {
		if t.Storage == storage && (p == "" || filepath.Clean(t.File) == p) {
			return t.Name
		}
	}
	return ""
}

// ctDesktop is the container whose desktop can be shown for the whole client:
// the one on its monitor, or else any.
func (a *agentConn) ctDesktop() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := ""
	if a.status != nil {
		for _, c := range a.status.Containers {
			if c.Desktop && c.State == proto.CTRunning && (id == "" || c.Front) {
				id = c.ID
			}
		}
	}
	return id
}
