package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/unattend"
	"github.com/richardjenniss/orchestration-server/internal/winserver"
)

// Answer is a saved set of choices from the wizard. The autounattend.xml is
// made from it when it is needed.
type Answer struct {
	ID      string           `json:"id"`
	Name    string           `json:"name"`
	Options unattend.Options `json:"options"`
	Updated time.Time        `json:"updated"`
	Draft   bool             `json:"draft,omitempty"` // the wizard was left before the end, so nothing is checked yet
}

// Stages of a deployment.
const (
	DeployWaiting    = "waiting"    // starts when the client connects as a hypervisor
	DeployInstalling = "installing" // Setup copies Windows, in the VM
	DeployStarting   = "starting"   // the client starts from its own drive and Windows finishes
	DeployFinishing  = "finishing"  // Windows runs, and gets its updates and software
	DeployReady      = "ready"      // somebody, or the automatic sign-in, reached the desktop
	DeployFailed     = "failed"
	DeployCanceled   = "canceled" // by the administrator, see cancel.go
)

// Deploy is a client's last installation of Windows or Linux on its own drive.
type Deploy struct {
	ID        string    `json:"id"`
	Token     string    `json:"token,omitempty"` // lets the new Windows report back
	Answer    string    `json:"answer"`
	Name      string    `json:"name"`    // of the answer file
	Edition   string    `json:"edition"` // Windows 11 Pro
	Disk      string    `json:"disk"`
	DiskName  string    `json:"diskName"`
	Stage     string    `json:"stage"`
	Error     string    `json:"error,omitempty"`
	At        string    `json:"at,omitempty"`     // the stage in which it was canceled
	Erased    bool      `json:"erased,omitempty"` // and whether the drive had to be given up
	Started   time.Time `json:"started"`
	Changed   time.Time `json:"changed"`
	ESP       string    `json:"esp,omitempty"`
	BIOSDrive string    `json:"biosDrive,omitempty"`
	Software  string    `json:"software,omitempty"` // package list to install in the end
	// UpdateFiles are packages with updates from a storage. They come first,
	// then Windows Update if Updates is set, then the software.
	UpdateFiles []string                `json:"updateFiles,omitempty"`
	Updates     *proto.WinUpdateOptions `json:"updates,omitempty"`
	Notes       []string                `json:"notes,omitempty"`   // what went wrong with updates and software
	SignsIn     bool                    `json:"signsIn,omitempty"` // it signs in once by itself, and reports when that is done

	VirtIO      bool                 `json:"virtio,omitempty"`      // it gets the VirtIO drivers, so a VM can use its drive that way
	Paused      bool                 `json:"paused,omitempty"`      // Setup waits before it erases the drive
	MoreDrivers []unattend.DriverSet `json:"moreDrivers,omitempty"` // chosen in the pause
	VMD         []string             `json:"vmd,omitempty"`         // Intel controllers that the drivers of the answer file know
	Drivers     int                  `json:"drivers,omitempty"`     // how many were added

	Server *ServerSetup `json:"server,omitempty"` // what a Windows Server gets afterwards
	InVM   bool         `json:"inVm,omitempty"`   // it then runs in the client's VM, and not on the machine itself

	VM *DeployVM `json:"vm,omitempty"` // it goes on a VM's own disk, see deployvm.go. Disk is empty then

	Before *WinPC `json:"before,omitempty"` // the system until now, which stays if this is canceled early enough

	Linux *LinuxInstall `json:"linux,omitempty"` // it installs Linux, see linux.go
}

func (d *Deploy) active() bool {
	return d != nil && (d.Stage == DeployWaiting || d.Stage == DeployInstalling)
}

// installed says whether this Windows is on the drive.
func (d *Deploy) installed() bool {
	if d == nil {
		return false
	}
	at := d.Stage
	if at == DeployCanceled {
		at = d.At // the drive has it all the same
	}
	return at == DeployStarting || at == DeployFinishing || at == DeployReady
}

func (d *Deploy) stage(s string) {
	if d.Stage, d.Error, d.Changed = s, "", time.Now(); !d.active() {
		d.Before = nil
	}
}

func (d *Deploy) fail(err error) {
	d.Stage, d.Error, d.Changed = DeployFailed, err.Error(), time.Now()
	d.Linux.forget()
	d.Server, d.Before = nil, nil
}

func (s *State) answer(id string) *Answer {
	for _, a := range s.Answers {
		if a.ID == id {
			return a
		}
	}
	return nil
}

var errDraft = errors.New("this answer file is a draft. Finish it in the wizard first")

type answerView struct {
	ID      string             `json:"id"`
	Name    string             `json:"name"`
	Edition string             `json:"edition"`
	ISO     *proto.ISORef      `json:"iso"`
	KeyMode string             `json:"keyMode"`
	Server  *winserver.Options `json:"server"`
	Updated time.Time          `json:"updated"`
	Draft   bool               `json:"draft"`
}

// saveAnswer checks and stores a wizard result. Every answer file has a name
// of its own, because the administrator picks them by name.
func saveAnswer(st *State, a *Answer) error {
	a.Name = strings.TrimSpace(a.Name)
	if a.Draft {
		return saveDraft(st, a)
	}
	if a.Name == "" || len(a.Name) > 60 || strings.ContainsAny(a.Name, "\r\n\x00") {
		return errors.New("give the answer file a name of up to 60 characters")
	}
	if err := a.Options.Validate(); err != nil {
		return err
	}
	for _, d := range a.Options.Drivers {
		if st.storage(d.ISO.Storage) == nil {
			return errors.New("the storage with the driver ISO was removed. Choose the ISO again")
		}
	}
	if a.Options.Software != "" && st.Software.list(a.Options.Software) == nil {
		return errors.New("the package list was removed. Choose another")
	}
	if l := a.Options.UpdateFiles; len(st.Software.updateFiles(l)) != len(l) {
		return errors.New("an update file was removed from the packages. Choose again")
	}
	for _, x := range st.Answers {
		if x.ID != a.ID && strings.EqualFold(x.Name, a.Name) {
			return errors.New("another answer file already has that name")
		}
	}
	return storeAnswer(st, a)
}

// saveDraft keeps an unfinished answer file. It gets a free name by itself.
func saveDraft(st *State, a *Answer) error {
	if old := st.answer(a.ID); old != nil && !old.Draft {
		return errors.New("this answer file is finished. Changes to it can only be saved as a whole")
	}
	base := clip(strings.Map(func(r rune) rune {
		if r < ' ' {
			return ' '
		}
		return r
	}, a.Name), 50)
	if base == "" {
		base = "Unfinished answer file"
	}
	a.Name = base
	for n := 2; slices.ContainsFunc(st.Answers, func(x *Answer) bool { return x.ID != a.ID && strings.EqualFold(x.Name, a.Name) }); n++ {
		a.Name = fmt.Sprintf("%s (%d)", base, n)
	}
	return storeAnswer(st, a)
}

func storeAnswer(st *State, a *Answer) error {
	a.Updated = time.Now()
	if a.ID == "" {
		a.ID = "a" + randomHex(4)
		st.Answers = append(st.Answers, a)
		return nil
	}
	old := st.answer(a.ID)
	if old == nil {
		return errors.New("no such answer file")
	}
	*old = *a
	return nil
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

func (s *Server) windowsRoutes(mux *http.ServeMux) {
	s.driverRoutes(mux)
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("GET /api/windows/catalog", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(unattend.Catalog())
	})
	mux.HandleFunc("GET /api/windows/images", func(w http.ResponseWriter, r *http.Request) {
		l, err := s.windowsImages(proto.ISORef{Storage: r.URL.Query().Get("storage"), Path: r.URL.Query().Get("path")})
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, l)
	})
	find := func(w http.ResponseWriter, r *http.Request) *Answer {
		a := s.store.Get().answer(r.PathValue("id"))
		if a == nil {
			httpError(w, http.StatusNotFound, errors.New("no such answer file"))
		}
		return a
	}
	mux.HandleFunc("GET /api/windows/answers/{id}", func(w http.ResponseWriter, r *http.Request) {
		if a := find(w, r); a != nil {
			writeJSON(w, a)
		}
	})
	mux.HandleFunc("GET /api/windows/answers/{id}/autounattend.xml", func(w http.ResponseWriter, r *http.Request) {
		a := find(w, r)
		if a == nil {
			return
		}
		if a.Draft {
			httpError(w, http.StatusConflict, errDraft)
			return
		}
		// This copy is for other installation media, so it must not erase a drive without asking.
		b, err := unattend.Render(&a.Options, unattend.Target{AskDisk: true})
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Disposition", `attachment; filename="autounattend.xml"`)
		w.Write(b)
	})
	put := func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name    string           `json:"name"`
			Options unattend.Options `json:"options"`
			Draft   bool             `json:"draft"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		a := &Answer{ID: r.PathValue("id"), Name: in.Name, Options: in.Options, Draft: in.Draft}
		if s.save(w, func(st *State) error { return saveAnswer(st, a) }) {
			what := "Answer file " + a.Name + " saved"
			if a.Draft {
				what += " as a draft"
			}
			s.events.add(r.Context(), 0, what, nil)
			writeJSON(w, map[string]string{"id": a.ID})
		}
	}
	mux.HandleFunc("POST /api/windows/answers", put)
	mux.HandleFunc("PUT /api/windows/answers/{id}", put)
	mux.HandleFunc("DELETE /api/windows/answers/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if s.save(w, func(st *State) error {
			for _, c := range st.Clients {
				if c.Deploy.active() && c.Deploy.Answer == id {
					return fmt.Errorf("%s is being installed with this answer file", c.Name)
				}
			}
			st.Answers = slices.DeleteFunc(st.Answers, func(a *Answer) bool { return a.ID == id })
			return nil
		}) {
			s.events.add(r.Context(), 0, "Answer file removed", nil)
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("POST /api/clients/{id}/windows", s.handleDeploy)
	mux.HandleFunc("DELETE /api/clients/{id}/deploy", s.handleCancelDeploy)
}

// handleDeploy starts an installation, or lets it wait for the client.
func (s *Server) handleDeploy(w http.ResponseWriter, r *http.Request) {
	id, found := s.pathClient(w, r)
	if !found {
		return
	}
	var in struct {
		Answer string    `json:"answer"`
		Disk   string    `json:"disk"`
		InVM   bool      `json:"inVm"`
		VM     *DeployVM `json:"vm"` // instead of Disk
		serverInput
	}
	if !readJSON(w, r, &in) {
		return
	}
	conn := s.hub.get(id)
	if err := s.busy(id); err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	var vmd []string
	if a := s.store.Get().answer(in.Answer); a != nil && !a.Draft {
		picks, err := s.driverPicks(&a.Options)
		if err == nil {
			vmd, err = s.checkDrivers(picks)
		}
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
	}
	if !s.save(w, func(st *State) error {
		c, a := st.client(id), st.answer(in.Answer)
		if c == nil || c.Inventory == nil {
			return errors.New("this client has no hardware inventory yet")
		}
		if a == nil {
			return errors.New("choose an answer file")
		}
		if a.Draft {
			return errDraft
		}
		if c.Deploy.active() {
			return errors.New("an installation is already under way on this client")
		}
		diskName := ""
		if in.VM != nil {
			var err error
			if diskName, err = st.deployTarget(c, in.VM, false, a.Options.VirtIO); err != nil {
				return err
			}
			in.Disk, in.InVM = "", true
		} else {
			d := c.disk(in.Disk)
			if d == nil {
				return errors.New("choose the drive to install Windows on")
			}
			if d.BootDrive {
				return errors.New("Windows can't be installed on the client's iPXE drive")
			}
			if d.Borrowed {
				return errors.New("this drive is plugged into another machine. Windows can't be installed on it")
			}
			diskName = strings.TrimSpace(d.Name + " " + d.Model)
		}
		if maxVMMemory(c.Inventory) < 2048 {
			return errors.New("Windows Setup needs a client with at least 4 GB of memory")
		}
		setup, err := checkServer(st, c, a.Options.Server, &in.serverInput, nil, "")
		if err != nil {
			return err
		}
		if setup != nil {
			if _, _, err := s.winProgram(); err != nil && !setup.Options.Empty() {
				return errors.New("this server has no Windows agent, which sets up the roles")
			}
			setup.Secrets[winserver.SecretAdmin] = a.Options.AdminPassword
		}
		if in.InVM && in.VM == nil && len(c.VM.Disks) > 4 {
			return errors.New("the VM of this client has no room for another drive")
		}
		st.dropDomains(c.ID)
		c.Deploy = &Deploy{ID: randomHex(8), Token: randomHex(16), Answer: a.ID, Name: a.Name, Edition: a.Options.Image.Name,
			Disk: in.Disk, DiskName: diskName, VM: in.VM, Started: time.Now(),
			Software: a.Options.Software, UpdateFiles: a.Options.UpdateFiles, SignsIn: a.Options.Logon != "none", VirtIO: a.Options.VirtIO, Paused: a.Options.Pause, VMD: vmd, Server: setup, InVM: in.InVM}
		if u := a.Options.Updates; u.Install {
			c.Deploy.Updates = &proto.WinUpdateOptions{Optional: u.Optional, Drivers: u.Drivers, Restart: proto.RestartAlways}
		}
		// The new Windows is another one, with a key of its own.
		c.Deploy.Before = c.Windows
		c.Windows = &WinPC{Token: randomHex(16)}
		c.Deploy.stage(DeployWaiting)
		c.Next = nil
		return nil
	}) {
		return
	}
	ctx, _ := s.beginDeploy(r.Context(), id)
	if conn != nil && conn.mode == proto.ModeHypervisor {
		go s.startInstall(ctx, id)
	} else if conn != nil {
		go s.command(ctx, id, "Restart client to start the QEMU hypervisor", proto.CmdReboot, nil, 20*time.Second)
	} else if s.windowsOnline(id) {
		go s.windowsPower(ctx, id, true, true) // the hypervisor then starts and installs the new Windows
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// Steps of an installation in the task list.
const (
	stepSetup   = "Start Windows Setup"
	stepCopy    = "Copy Windows to the client's drive"
	stepLinux   = "Install Linux on the client's drive"
	stepFirst   = "First start of the new system"
	stepRestart = "Restart client to start the new system"
)

// beginDeploy starts the task of a new installation. Everything about it is a
// step of that task, until endDeploy.
func (s *Server) beginDeploy(ctx context.Context, id int) (context.Context, *work) {
	st := s.store.Get()
	c := st.client(id)
	if c == nil || c.Deploy == nil {
		return ctx, nil
	}
	d := c.Deploy
	ctx, t := s.events.begin(apart(ctx), id, "Install "+d.Name+" on "+d.DiskName)
	if d.linux() {
		t.plan(stepLinux)
		if d.Linux.Agent {
			t.plan(stepFirst)
		}
	} else {
		t.plan(stepSetup, stepCopy, stepRestart, stepFirst)
	}
	if jobs, err := d.jobs(st.Software); err == nil {
		jobs, _ = st.splitWazuh(jobs, d.linux())
		for _, j := range jobs {
			t.plan(j.Name)
		}
	}
	t.follow("deploy:" + d.ID)
	return ctx, t
}

// ofDeploy is the context for what happens in an installation.
func (s *Server) ofDeploy(id int) context.Context {
	if c := s.store.Get().client(id); c != nil && c.Deploy != nil {
		ctx, _, _ := s.events.of(s.ctx, "deploy:"+c.Deploy.ID)
		return ctx
	}
	return s.ctx
}

// endDeploy ends the task of an installation that is over.
func (s *Server) endDeploy(id int) {
	st := s.store.Get()
	c := st.client(id)
	if c == nil || c.Deploy == nil {
		return
	}
	ref := "deploy:" + c.Deploy.ID
	if over, err := st.refOver(&Task{Client: id, Ref: ref}); over {
		s.events.done(ref, err)
	}
}

// updateDeploy changes a client's deployment if it is still the one with this ID.
func (s *Server) updateDeploy(id int, deploy string, fn func(*Client, *Deploy) error) error {
	err := s.store.Update(func(st *State) error {
		c := st.client(id)
		if c == nil || c.Deploy == nil || c.Deploy.ID != deploy {
			return errors.New("the installation was replaced")
		}
		return fn(c, c.Deploy)
	})
	if err == nil {
		s.changed()
	}
	return err
}

func (s *Server) startInstall(ctx context.Context, id int) {
	c := s.store.Get().client(id)
	if c == nil || c.Deploy == nil || c.Deploy.netboot() || c.Deploy.Stage != DeployWaiting {
		return
	}
	did := c.Deploy.ID
	// Taking it out of "waiting" first makes sure that it can't start twice.
	if err := s.updateDeploy(id, did, func(_ *Client, d *Deploy) error {
		if d.Stage != DeployWaiting {
			return errors.New("already started")
		}
		d.stage(DeployInstalling)
		return nil
	}); err != nil {
		return
	}
	if c.Deploy.VM != nil {
		s.startVMInstall(ctx, id, did)
		return
	}
	req, err := s.installRequest(id)
	if err == nil {
		err = s.command(ctx, id, stepSetup, proto.CmdVMStart, req, 2*time.Minute)
	} else {
		s.events.add(ctx, id, stepSetup, err)
	}
	if err == nil {
		_, t := s.events.begin(ctx, id, stepCopy) // installReport ends it
		t.note("Windows Setup runs these commands, now and at the first start:\n" + unattend.Commands(req.Install.Answer))
	}
	if err != nil {
		s.updateDeploy(id, did, func(_ *Client, d *Deploy) error {
			if d.Stage == DeployInstalling {
				d.fail(err)
			}
			return nil
		})
		s.endDeploy(id)
	}
}

func (s *Server) installRequest(id int) (*proto.StartVM, error) {
	st := s.store.Get()
	c := st.client(id)
	if c == nil || c.Deploy == nil {
		return nil, errors.New("no such client")
	}
	a := st.answer(c.Deploy.Answer)
	if a == nil {
		return nil, errors.New("the answer file was removed")
	}
	src, err := s.storage.isoSource(st, a.Options.ISO)
	if err != nil {
		return nil, err
	}
	var agent []byte
	if _, _, err := s.winProgram(); err == nil && c.Windows != nil {
		if agent, err = json.Marshal(s.winConfig(st, c.Windows.Token)); err != nil {
			return nil, err
		}
	}
	xml, err := unattend.Render(&a.Options, unattend.Target{ClientName: c.Name, Marker: c.Deploy.ID,
		ReportURL: "http://" + st.Settings.IP() + "/windows/" + c.Deploy.Token + "/ready", Agent: string(agent),
		Drivers: a.Options.VirtIO || len(a.Options.Drivers) > 0, Pause: a.Options.Pause})
	if err != nil {
		return nil, err
	}
	fw := "bios"
	if c.Inventory.Firmware == "uefi" {
		fw = "uefi" // the drive must fit the firmware of the machine itself
	}
	iso := proto.VMDisk{ID: "cd0", CDROM: true, Kind: proto.DiskFile, Storage: a.Options.ISO.Storage, File: a.Options.ISO.Path}
	return &proto.StartVM{Sources: map[string]*proto.DiskSource{"cd0": {Label: a.Options.ISO.Path, Share: src, File: a.Options.ISO.Path, ReadOnly: true}}, Install: &proto.Install{ID: c.Deploy.ID, Answer: xml, WinAgent: agent != nil,
		Drivers: a.Options.VirtIO || len(a.Options.Drivers) > 0, Pause: a.Options.Pause, VMD: c.Deploy.VMD},
		Config: proto.VMConfig{UUID: c.VM.UUID, Cores: min(8, max(1, c.Inventory.Threads)), MemoryMB: min(4096, maxVMMemory(c.Inventory)),
			Firmware: fw, Disks: []proto.VMDisk{iso, {ID: "disk0", Kind: proto.DiskDrive, Path: c.Deploy.Disk, Bus: "sata"}}, NICs: []proto.VMNIC{}}}, nil
}

// installReport handles what the client says about an installation.
func (s *Server) installReport(id int, in *proto.InstallStatus) {
	c := s.store.Get().client(id)
	if in == nil || in.State == proto.InstallRunning || c == nil || c.Deploy == nil || c.Deploy.ID != in.ID || c.Deploy.Stage != DeployInstalling {
		return
	}
	step := c.Deploy.copyStep()
	if c.Deploy.linux() && in.State == proto.InstallDone && !c.Deploy.VM.Done { // what the client can't know
		in = &proto.InstallStatus{ID: in.ID, State: proto.InstallFailed, Error: "the VM ended before the installer was finished"}
	}
	err := s.updateDeploy(id, in.ID, func(c *Client, d *Deploy) error {
		if in.State != proto.InstallDone {
			d.fail(errors.New(in.Error))
			return nil
		}
		d.stage(DeployStarting)
		d.Drivers, d.Paused = in.DriversAdded, false
		if l := in.DriversFailed; len(l) > 0 {
			d.Notes = append(d.Notes, "Windows did not accept "+plural(len(l), "driver")+": "+clip(strings.Join(l, ", "), 500))
			if slices.ContainsFunc(l, func(f string) bool { return strings.EqualFold(f, "viostor.inf") }) {
				d.VirtIO = false
			}
		}
		if partUUIDRE.MatchString(in.ESP) {
			d.ESP = in.ESP
		}
		if biosDriveRE.MatchString(in.BIOSDrive) {
			d.BIOSDrive = in.BIOSDrive
		}
		c.Next = nil
		if d.VM != nil {
			c.startsDeployed(d)
			return nil
		}
		if d.InVM {
			c.Orchestration = OrchHypervisor
			c.VM = installedVM(c, d)
			c.NVRAM, c.SecureNVRAM, c.TPM = nil, nil, nil // a new one finds Windows by itself
			return nil
		}
		c.Orchestration = choiceDrive + d.Disk
		return nil
	})
	if err == nil && in.State != proto.InstallDone {
		err = errors.New(in.Error)
	}
	if c = s.store.Get().client(id); err == nil && c != nil && c.Deploy != nil && c.Deploy.Stage == DeployFailed {
		err = errors.New(c.Deploy.Error)
	}
	ctx := s.ofDeploy(id)
	s.events.add(ctx, id, step, err)
	s.endDeploy(id) // after a failure
	if err == nil {
		// The boot file already points to the drive.
		go func() {
			// Setup made a new partition table, and the boot file names it.
			s.command(ctx, id, "Refresh hardware", proto.CmdRefresh, nil, 40*time.Second)
			c := s.store.Get().client(id)
			if c != nil && c.Deploy != nil && c.Deploy.ID == in.ID && c.Deploy.Stage == DeployCanceled {
				return
			}
			if c != nil && c.Deploy != nil && c.Deploy.VM != nil {
				s.startDeployed(ctx, c)
			} else if c != nil && c.Deploy != nil && c.Deploy.InVM {
				s.events.add(ctx, id, stepRestart, s.startVM(ctx, id))
			} else {
				s.command(ctx, id, stepRestart, proto.CmdReboot, nil, 20*time.Second)
			}
			if c == nil || c.Deploy == nil || c.Deploy.Stage == DeployStarting {
				s.events.begin(ctx, id, stepFirst) // deployReady ends it
			}
		}()
	}
}

// deployOnConnect continues a deployment when the client has connected.
func (s *Server) deployOnConnect(c *Client, mode string, firstBoot bool) {
	d := c.Deploy
	if !d.active() {
		return
	}
	if d.netboot() {
		s.linuxOnConnect(c, firstBoot)
		return
	}
	switch {
	case d.Stage == DeployInstalling && firstBoot:
		if d.VM != nil && d.VM.Done { // the installer had finished already
			go s.installReport(c.ID, &proto.InstallStatus{ID: d.ID, State: proto.InstallDone})
			return
		}
		err := errors.New("the client restarted before " + d.system() + " was copied to its drive")
		if s.updateDeploy(c.ID, d.ID, func(_ *Client, d *Deploy) error { d.fail(err); return nil }) == nil {
			s.events.add(s.ofDeploy(c.ID), c.ID, d.copyStep(), err)
			s.endDeploy(c.ID)
		}
	case d.Stage == DeployWaiting && mode == proto.ModeHypervisor:
		go s.startInstall(s.ofDeploy(c.ID), c.ID)
	case d.Stage == DeployWaiting:
		go s.command(s.ofDeploy(c.ID), c.ID, "Restart client to start the QEMU hypervisor", proto.CmdReboot, nil, 20*time.Second)
	}
}

// handleWindowsReady is called by the new Windows itself.
func (s *Server) handleWindowsReady(w http.ResponseWriter, r *http.Request) {
	t := r.PathValue("token")
	for _, c := range s.store.Get().Clients {
		if d := c.Deploy; tokenRE.MatchString(t) && d != nil && !d.linux() && d.Token == t {
			s.deployReady(c.ID, d.ID)
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	http.NotFound(w, r)
}
