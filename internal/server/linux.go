package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/debinst"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// Installing Linux on a client's own drive:
//
//  1. handleLinux saves the request, and the client's boot file leads here.
//  2. handleLinuxBoot starts the Debian installer over the network, once.
//  3. The installer runs without questions. Our program in it picks the
//     confirmed drive and reports to handleLinuxReport.
//  4. In the end the drive becomes the client's choice for every start.

// LinuxInstall is the Linux part of a Deploy.
type LinuxInstall struct {
	System   string       `json:"system"` // of linuxSystems
	ISO      proto.ISORef `json:"iso"`
	Profile  string       `json:"profile,omitempty"` // that the choices came from
	Hostname string       `json:"hostname"`
	Address  string       `json:"address,omitempty"` // fixed, or empty for DHCP
	LinuxChoices

	// The drive as it was confirmed.
	Bytes  uint64 `json:"bytes"`
	Serial string `json:"serial"`

	Log   string `json:"log,omitempty"`   // the installer's last lines, after a failure
	Tries int    `json:"tries,omitempty"` // starts of the client that did not reach the installer

	// Not saved: the save area is a USB drive, and this changes all the time.
	Step    string `json:"step,omitempty"`
	Percent int    `json:"percent,omitempty"`
}

func (d *Deploy) linux() bool { return d != nil && d.Linux != nil }

// netboot says that the client itself starts the installer.
func (d *Deploy) netboot() bool { return d.linux() && d.VM == nil }

// system names what an installation installs, for messages.
func (d *Deploy) system() string {
	if d.linux() {
		return "Linux"
	}
	return "Windows"
}

// forget removes the passwords of an installation that has ended.
func (l *LinuxInstall) forget() {
	if l != nil {
		l.PasswordHash, l.GrubPassword = "", ""
	}
}

// shown is the installation as the web interface gets it.
func (s *Server) shownDeploy(id int, d *Deploy) *Deploy {
	if d == nil {
		return nil
	}
	x := *d
	x.Token, x.Server, x.Before = "", nil, nil
	if d.Linux != nil {
		l := *d.Linux
		l.forget()
		if p := s.linuxRuns.get(id, d.ID); p != nil && d.Stage == DeployInstalling {
			l.Step, l.Percent = p.Step, p.Percent
		}
		x.Linux = &l
	}
	return &x
}

// linuxProgress keeps the last report of each running installation.
type linuxProgress struct {
	mu sync.Mutex
	m  map[int]linuxRun
}

type linuxRun struct {
	deploy string
	at     time.Time
	proto.LinuxReport
}

func (p *linuxProgress) set(id int, r linuxRun) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[int]linuxRun{}
	}
	p.m[id] = r
}

func (p *linuxProgress) get(id int, deploy string) *linuxRun {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r, ok := p.m[id]; ok && r.deploy == deploy {
		return &r
	}
	return nil
}

const (
	minLinuxDrive  = 20e9       // as the installer's own description asks for
	minLinuxMemory = 2800 << 20 // the disc is in memory twice for a moment
	// The installer reports every few seconds.
	linuxLost = 15 * time.Minute
)

type linuxRequest struct {
	System   string       `json:"system"`
	ISO      proto.ISORef `json:"iso"`
	Disk     string       `json:"disk"`
	Bytes    uint64       `json:"bytes"` // of the drive, as the administrator confirmed it
	Hostname string       `json:"hostname"`
	Address  string       `json:"address"`
	Profile  string       `json:"profile"` // instead of the choices below
	VM       *DeployVM    `json:"vm"`      // instead of Disk and Bytes
	linuxChoicesInput
}

func (r *linuxRequest) check() error {
	r.Hostname = strings.ToLower(strings.TrimSpace(r.Hostname))
	if linuxSystemByID(r.System) == nil {
		return errors.New("choose the Linux to install")
	}
	return debinst.CheckHostname(r.Hostname)
}

// linuxDrive finds the drive of a request and says why it can't be used.
func (c *Client) linuxDrive(r *linuxRequest) (*proto.Disk, error) {
	if c.Inventory == nil {
		return nil, errors.New("this client has no hardware inventory yet")
	}
	d := c.disk(r.Disk)
	switch {
	case r.Disk == "" || d == nil:
		return nil, errors.New("choose the drive to install Linux on")
	case d.BootDrive:
		return nil, errors.New("Linux can't be installed on the client's iPXE drive")
	case d.Transport == "usb":
		return nil, errors.New("this Linux turns USB drives off as part of its hardening, so it could not start from one")
	case d.SizeBytes < minLinuxDrive:
		return nil, errors.New("the drive needs at least 20 GB")
	case d.SizeBytes != r.Bytes:
		return nil, errors.New("the drive changed since you confirmed it. Look at it again")
	case c.Inventory.MemoryBytes < minLinuxMemory:
		return nil, errors.New("the installer needs a client with at least 3 GB of memory")
	}
	return d, nil
}

// hashPassword makes what /etc/shadow holds. The password goes in over a pipe,
// so that no list of processes shows it.
func hashPassword(p string) (string, error) {
	cmd := exec.Command("openssl", "passwd", "-6", "-stdin")
	cmd.Stdin = strings.NewReader(p + "\n")
	out, err := cmd.Output()
	if err != nil {
		return "", errors.New("the password could not be prepared")
	}
	return strings.TrimSpace(string(out)), nil
}

func (s *Server) handleLinux(w http.ResponseWriter, r *http.Request) {
	id, found := s.pathClient(w, r)
	if !found {
		return
	}
	var in linuxRequest
	if !readJSON(w, r, &in) {
		return
	}
	refuse := func(err error) { httpError(w, http.StatusConflict, err) }
	if err := in.check(); err != nil {
		refuse(err)
		return
	}
	if _, err := s.store.Get().linuxTarget(s.trial(s.store.Get().client(id)), &in); err != nil {
		refuse(err)
		return
	}
	if err := s.deployFree(id, in.VM); err != nil {
		refuse(err)
		return
	}
	if err := s.withISO(in.ISO, debinst.Check); err != nil {
		refuse(err)
		return
	}
	if _, _, err := s.agentProgram(true); err != nil {
		refuse(err)
		return
	}
	var choices *LinuxChoices
	if in.Profile == "" {
		var err error
		if choices, err = in.choices(nil); err != nil {
			refuse(err)
			return
		}
	}
	if !s.save(w, func(st *State) error {
		c := st.client(id)
		if c == nil {
			return errors.New("no such client")
		}
		if c.Deploy.active() {
			return errors.New("an installation is already under way on this client")
		}
		if c.Waiting != nil {
			return errors.New("this client is about to start a backup or restore")
		}
		d, err := st.linuxTarget(c, &in)
		if err != nil {
			return err
		}
		sys := linuxSystemByID(in.System)
		if in.Profile != "" {
			p := st.linuxProfile(in.Profile)
			if p == nil {
				return errors.New("this profile was removed. Choose another")
			}
			if p.System != sys.ID {
				return errors.New("this profile is for another Linux")
			}
			choices = &p.LinuxChoices
		}
		if in.Address, err = st.fixedAddress(c, choices.Fixed, in.Address); err != nil {
			return err
		}
		c.Deploy = &Deploy{ID: randomHex(8), Token: randomHex(16), Name: sys.Name, Edition: sys.Short, Disk: d.Path,
			DiskName: strings.TrimSpace(d.Name + " " + d.Model), VM: in.VM, Started: time.Now(),
			Linux: &LinuxInstall{System: sys.ID, ISO: in.ISO, Profile: in.Profile, Hostname: in.Hostname, Address: in.Address, LinuxChoices: *choices,
				Bytes: d.SizeBytes, Serial: d.Serial}}
		at := c.system(c.Deploy.target())
		c.Deploy.Before, *at = *at, nil
		if choices.Agent {
			*at = &WinPC{Token: randomHex(16), Linux: true}
		}
		c.Deploy.stage(DeployWaiting)
		c.Next = nil
		return nil
	}) {
		return
	}
	s.win.forget(sysID{id, s.store.Get().client(id).Deploy.target()}) // an agent of the old system has to introduce itself again
	ctx, t := s.beginDeploy(r.Context(), id)
	t.hide(in.Password, in.GrubPassword)
	if in.VM != nil {
		if a := s.hub.get(id); a != nil {
			s.deployOnConnect(s.store.Get().client(id), a.mode, false)
		}
	} else if s.hub.get(id) != nil {
		go s.command(ctx, id, "Restart client to start the Linux installer", proto.CmdReboot, nil, 20*time.Second)
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// linuxDeploy finds the client whose installation has this key.
func (s *State) linuxDeploy(token string) *Client {
	for _, c := range s.machines() {
		if d := c.Deploy; tokenRE.MatchString(token) && d.linux() && d.Token == token {
			return c
		}
	}
	return nil
}

func (s *Server) failLinux(id int, deploy string, err error, log string) {
	if s.updateDeploy(id, deploy, func(_ *Client, d *Deploy) error {
		if !d.active() {
			return errors.New("it has ended already")
		}
		d.fail(err)
		d.Linux.Log = log
		return nil
	}) == nil {
		s.events.add(s.ofDeploy(id), id, stepLinux, err)
		s.endDeploy(id)
	}
}

// linuxStart is the boot file of a client that is about to get Linux.
func (c *Client) linuxStart(ip, fallback string) string {
	return fmt.Sprintf("#!ipxe\n%s# Client %d: Linux installation\nchain --autofree --timeout 20000 http://%s/linux/%s/boot ||\n%s",
		generated, c.ID, ip, c.Deploy.Token, strings.TrimPrefix(fallback, "#!ipxe\n"))
}

// handleLinuxBoot starts the installer. It does so once: a client that starts
// again in the middle of an installation must not erase anything by itself.
func (s *Server) handleLinuxBoot(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	c := s.store.Get().linuxDeploy(token)
	if c == nil || c.Deploy.VM != nil {
		http.NotFound(w, r)
		return
	}
	d := c.Deploy
	if d.Stage == DeployInstalling {
		s.failLinux(c.ID, d.ID, errors.New("the client restarted before the installation was finished"), "")
	}
	if d.Stage != DeployWaiting {
		http.Error(w, "this installation has ended", http.StatusConflict)
		return
	}
	if err := s.withISO(d.Linux.ISO, debinst.Check); err != nil {
		s.failLinux(c.ID, d.ID, err, "")
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err := s.updateDeploy(c.ID, d.ID, func(_ *Client, d *Deploy) error {
		if d.Stage != DeployWaiting {
			return errors.New("already started")
		}
		d.stage(DeployInstalling)
		return nil
	}); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	s.linuxRuns.set(c.ID, linuxRun{deploy: d.ID, at: time.Now(), LinuxReport: proto.LinuxReport{Step: "Loading the installer"}})
	script := linuxInstallerScript(c.ID, s.store.Get().Settings.IP(), token)
	ctx, _ := s.events.begin(s.ofDeploy(c.ID), c.ID, stepLinux) // linuxDone or failLinux end it
	trace.Note(trace.Where(ctx, "iPXE"), strings.TrimSpace(script), "", nil)
	w.Header().Set("Content-Type", "text/plain")
	io.WriteString(w, script)
}

// linuxKernelArgs are for the installer, which uses the adapter bootif. Without
// rootfstype the kernel limits the first file system to half of the memory, too
// little for the disc.
func linuxKernelArgs(bootif string) string {
	return "rootfstype=ramfs auto=true priority=critical locale=en_US.UTF-8 keymap=us BOOTIF=" + bootif + " vga=788"
}

// linuxInstallerScript loads everything into memory.
func linuxInstallerScript(id int, ip, token string) string {
	at := "http://" + ip + "/linux/" + token
	return fmt.Sprintf(`#!ipxe
%s# Client %d: Linux installer
imgfree
echo Loading the Linux installer, about 800 MB
kernel %[3]s/vmlinuz initrd=initrd.magic %[4]s --- quiet
initrd %[3]s/initrd.gz
initrd %[3]s/disc.cpio
initrd %[3]s/answers.cpio
boot
`, generated, id, at, linuxKernelArgs("01-${netX/mac:hexhyp}"))
}

// handleLinuxFile hands out the parts of the installer while it is started.
func (s *Server) handleLinuxFile(w http.ResponseWriter, r *http.Request) {
	st := s.store.Get()
	c := st.linuxDeploy(r.PathValue("token"))
	if c == nil || c.Deploy.Stage != DeployInstalling {
		http.NotFound(w, r)
		return
	}
	file, started := r.PathValue("file"), false
	send := func(l []debinst.Entry) error {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(debinst.CpioSize(l), 10))
		started = true
		if r.Method == http.MethodHead {
			return nil
		}
		return debinst.WriteCpio(w, l)
	}
	err := s.withISO(c.Deploy.Linux.ISO, func(dir string) error {
		switch file {
		case "vmlinuz", "initrd.gz":
			w.Header().Set("Content-Type", "application/octet-stream")
			started = true
			http.ServeFile(w, r, filepath.Join(dir, "install.amd", file))
			return nil
		case "disc.cpio":
			l, err := debinst.Disc(dir)
			if err != nil {
				return err
			}
			return send(l)
		case "answers.cpio":
			l, err := s.linuxAnswers(st, c, dir)
			if err != nil {
				return err
			}
			return send(l)
		}
		return os.ErrNotExist
	})
	if err == nil {
		return
	}
	if !started {
		http.Error(w, err.Error(), http.StatusNotFound)
	}
	if !errors.Is(err, os.ErrNotExist) {
		s.events.add(s.ofDeploy(c.ID), c.ID, "Send the Linux installer to the client", err)
	}
}

func (s *Server) linuxAnswers(st *State, c *Client, dir string) ([]debinst.Entry, error) {
	disc, err := os.ReadFile(filepath.Join(dir, "preseed.cfg"))
	if err != nil {
		return nil, err
	}
	program, _, err := s.agentProgram(true)
	if err != nil {
		return nil, err
	}
	d, l := c.Deploy, c.Deploy.Linux
	base := s.winConfig(st, "")
	setup := &proto.LinuxSetup{Server: base.Server, Fingerprint: base.Fingerprint, Token: d.Token, Disk: d.Disk, Serial: l.Serial, Bytes: l.Bytes, Only: d.VM != nil}
	if x := c.disk(d.Disk); x != nil {
		setup.Name = x.Name
	}
	if w := c.win(d.target()); l.Agent && w != nil {
		a := s.winConfig(st, w.Token)
		setup.Agent = &a
	}
	dns := l.DNS
	if len(dns) == 0 {
		dns = c.DNS.Servers
	}
	if len(dns) == 0 {
		dns = st.Settings.nameServers()
	}
	o := &debinst.Options{Hostname: l.Hostname, Domain: st.Settings.Domain, DNS: dns, User: l.User, PasswordHash: l.PasswordHash, GrubPassword: l.GrubPassword, Removable: d.VM != nil}
	if l.Address != "" {
		n := st.Settings.lanOf(l.Address)
		if n == nil {
			return nil, fmt.Errorf("the fixed address %s is not in a network of this server", l.Address)
		}
		o.Address, o.Gateway = fmt.Sprintf("%s/%d", l.Address, n.prefix.Bits()), n.router
	}
	return debinst.Answers(string(disc), o, setup, program)
}

// handleLinuxReport is called by our program in the installer.
func (s *Server) handleLinuxReport(w http.ResponseWriter, r *http.Request) {
	c := s.store.Get().linuxDeploy(bearer(r))
	if c == nil {
		http.Error(w, "unknown key", http.StatusForbidden)
		return
	}
	var in proto.LinuxReport
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in) != nil {
		http.Error(w, "not a report", http.StatusBadRequest)
		return
	}
	d := c.Deploy
	if d.Stage == DeployCanceled {
		http.Error(w, "this installation was canceled", http.StatusGone) // the installer stops and restarts the client
		return
	}
	if d.Stage != DeployInstalling {
		w.WriteHeader(http.StatusNoContent) // it asks again when it did not get the answer
		return
	}
	s.events.heard("Client, installer", &proto.Trace{Key: "deploy:" + d.ID, Commands: in.Commands})
	in.Commands = nil
	in.Step, in.Percent = clip(in.Step, 100), max(0, min(in.Percent, 100))
	switch in.State {
	case proto.InstallFailed:
		s.failLinux(c.ID, d.ID, errors.New(clip(in.Error, 1000)), clip(in.Log, 20000))
	case proto.InstallDone:
		if err := s.linuxDone(c.ID, d, in.Disk); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if in.BootOrder != "" {
			s.events.add(s.ofDeploy(c.ID), c.ID, "Keep the network first in the UEFI boot order", errors.New(clip(in.BootOrder, 200)+". Set it in the client's BIOS"))
		}
	default:
		in.Log = ""
		s.linuxRuns.set(c.ID, linuxRun{deploy: d.ID, at: time.Now(), LinuxReport: in})
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) linuxDone(id int, d *Deploy, disk *proto.Disk) error {
	err := s.updateDeploy(id, d.ID, func(c *Client, d *Deploy) error {
		if d.Stage != DeployInstalling {
			return errors.New("it has ended already")
		}
		d.Linux.forget()
		if d.VM != nil { // installReport goes on when its VM has ended
			d.VM.Done = true
			return nil
		}
		d.stage(DeployStarting)
		// The boot file names the new partitions, and the client starts from it
		// before it can send its hardware again.
		if x := c.disk(d.Disk); x != nil && disk != nil && ipxeID(disk.TableID) != "" {
			x.Table, x.TableID, x.BIOSBoot = clip(disk.Table, 8), strings.ToLower(disk.TableID), disk.BIOSBoot
			x.Partitions = []proto.Partition{}
			for _, p := range disk.Partitions[:min(len(disk.Partitions), 128)] {
				if p.ID != "" && ipxeID(p.ID) == "" {
					continue
				}
				x.Partitions = append(x.Partitions, p)
			}
		}
		c.Orchestration, c.Next = choiceDrive+d.Disk, nil
		return nil
	})
	if err == nil && d.VM != nil {
		s.linuxRuns.set(id, linuxRun{deploy: d.ID, at: time.Now(), LinuxReport: proto.LinuxReport{Step: "Restarting the VM", Percent: 100}})
	} else if err == nil {
		ctx := s.ofDeploy(id)
		s.events.add(ctx, id, stepLinux, nil)
		if d.Linux.Agent {
			s.events.begin(ctx, id, stepFirst) // deployReady ends it
		}
	}
	return err
}

// linuxStarted is called when a client starts its own drive. Without the agent
// that is the last thing this server hears of the new system.
func (c *Client) linuxStarted(choice string) {
	if d := c.Deploy; d.linux() && !d.Linux.Agent && d.Stage == DeployStarting && choice == choiceDrive+d.Disk {
		d.stage(DeployReady)
	}
}

// linuxOnConnect continues when a client shows up that should be installing.
func (s *Server) linuxOnConnect(c *Client, firstBoot bool) {
	d := c.Deploy
	switch {
	case d.Stage == DeployInstalling && firstBoot:
		s.failLinux(c.ID, d.ID, errors.New("the client restarted before the installation was finished"), "")
	case d.Stage == DeployWaiting && d.Linux.Tries >= 2:
		s.failLinux(c.ID, d.ID, errors.New("the client started the hypervisor instead of the installer. Its BIOS must start from the network or the iPXE drive first"), "")
	case d.Stage == DeployWaiting:
		s.updateDeploy(c.ID, d.ID, func(_ *Client, d *Deploy) error { d.Linux.Tries++; return nil })
		go s.command(s.ofDeploy(c.ID), c.ID, "Restart client to start the Linux installer", proto.CmdReboot, nil, 20*time.Second)
	}
}

// watchLinux notices an installer that went silent, for example because the
// client lost its power.
func (s *Server) watchLinux() {
	began := time.Now()
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		for _, c := range s.store.Get().machines() {
			if d := c.Deploy; d.linux() && d.Stage == DeployInstalling {
				last := began // this server may have restarted
				if r := s.linuxRuns.get(c.ID, d.ID); r != nil {
					last = r.at
				}
				if time.Since(last) > linuxLost {
					s.failLinux(c.ID, d.ID, errors.New("the installer did not report for 15 minutes. Look at the client's own screen, or restart it"), "")
				}
			}
		}
	}
}

// ---- the ISO ----

// withISO opens an ISO on a storage while fn runs.
func (s *Server) withISO(ref proto.ISORef, fn func(dir string) error) error {
	l := s.storage.Live(ref.Storage)
	if !slices.ContainsFunc(l.ISOs, func(f ISOFile) bool { return f.Path == ref.Path }) { // also keeps out paths that lead elsewhere
		return errors.New("the ISO " + path.Base(ref.Path) + " is not available now. Check the storage that holds it")
	}
	dir, err := os.MkdirTemp("", "orch-iso-")
	if err != nil {
		return err
	}
	defer os.Remove(dir)
	iso := filepath.Join(s.cfg.StorageDir, ref.Storage, filepath.FromSlash(ref.Path))
	if err := s.mountISO(iso, dir); err != nil {
		return err
	}
	defer exec.Command("umount", "-l", dir).Run() // the mount ends with the last reader
	return fn(dir)
}

func mountISO(iso, dir string) error {
	if out, err := exec.Command("mount", "-t", "udf,iso9660", "-o", "ro,loop,nosuid,nodev,noexec", "--", iso, dir).CombinedOutput(); err != nil {
		return fmt.Errorf("the ISO %s can't be opened: %s", path.Base(iso), strings.TrimSpace(string(out)))
	}
	return nil
}

func (s *Server) linuxRoutes(mux *http.ServeMux) {
	s.linuxProfileRoutes(mux)
	s.linuxPCRoutes(mux)
	s.diagRoutes(mux)
	mux.HandleFunc("POST /api/clients/{id}/linux", s.handleLinux)
	s.linuxISORoutes(mux)
}
