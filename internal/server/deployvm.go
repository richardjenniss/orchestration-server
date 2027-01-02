package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/unattend"
)

// Installing a system on a VM's own disk, from the VM's boot menu:
//
//  1. startVMInstall runs the installer in a temporary VM, which has only that
//     disk. Windows Setup reads its CD, and Debian's installer comes from the
//     server, as on a real client.
//  2. The temporary VM ends when the installer wants to restart. The client
//     then reports the outcome to installReport.
//  3. The VM starts from the disk, now and with every start of the client.

// DeployVM is where such an installation goes.
type DeployVM struct {
	ID   string `json:"id"` // of the VM
	Name string `json:"name"`
	Disk string `json:"disk"` // its ID
	// Local shows the VM on the client's own monitor, where no other one is.
	Local bool `json:"local,omitempty"`
	Done  bool `json:"done,omitempty"` // the Linux installer has finished, and its VM ends now
}

// vmID is the VM that an installation in a VM leads to.
func (d *Deploy) vmID() string {
	if d == nil || d.VM == nil {
		return ""
	}
	return d.VM.ID
}

// target is where the new system runs: a VM, or the client itself.
func (d *Deploy) target() string {
	if d == nil || d.VM == nil {
		return sysPC
	}
	return d.VM.ID
}

// vmDisk says that an installer writes to a VM's own disk now.
func (d *Deploy) vmDisk() bool { return d != nil && d.VM != nil && d.Stage == DeployInstalling }

func (d *Deploy) copyStep() string {
	if d.linux() {
		return stepLinux
	}
	return stepCopy
}

// clientNIC is the VM's first adapter in the client network. Only there can a
// new system reach this server.
func (c *Client) clientNIC(v *proto.VMConfig) int {
	return slices.IndexFunc(v.NICs, func(n proto.VMNIC) bool { return n.Adapter == c.BootMAC && n.VLAN == 0 })
}

// deployTarget checks where an installation should go and names the disk.
func (s *State) deployTarget(c *Client, in *DeployVM, linux, virtio bool) (string, error) {
	if c.vm(in.ID) == nil && s.profile(in.ID) != nil { // the client gets the VM of this profile
		if _, err := s.addProfile(c, in.ID); err != nil {
			return "", err
		}
	}
	r := c.vm(in.ID)
	if r == nil {
		return "", errors.New("that VM does not exist any more")
	}
	if g, _ := s.guestOf(c.ID, in.ID); g != nil || r.Home != nil {
		return "", errors.New("this VM is on another client than its own now. Return it first")
	}
	in.Name, in.Done = r.Name, false
	i := slices.IndexFunc(r.Config.Disks, func(d proto.VMDisk) bool { return d.ID == in.Disk && !d.CDROM && in.Disk != "" })
	if i < 0 {
		return "", errors.New("choose the drive to install on")
	}
	d := r.Config.Disks[i]
	least, system := uint64(32<<30), "Windows"
	if linux {
		least, system = minLinuxDrive, "Linux"
	}
	bytes := d.Bytes
	if d.Kind == proto.DiskDrive {
		x := c.disk(d.Path)
		if x == nil {
			return "", errors.New("the drive of this VM is not in the client any more")
		}
		if x.BootDrive || x.Borrowed {
			return "", errors.New("nothing can be installed on that drive of the client")
		}
		bytes = x.SizeBytes
	}
	switch {
	case d.Kind == proto.DiskClone:
		return "", errors.New("this drive is a copy of a root image, which has a system already")
	case bytes > 0 && bytes < least:
		return "", fmt.Errorf("%s needs a drive of at least %d GB", system, least/1e9)
	case c.clientNIC(&r.Config) < 0:
		return "", errors.New("the VM needs a network adapter in the client network, without a VLAN. The new system reports to this server through it")
	}
	if r.Profile { // its settings belong to other clients too, so they stay as they are
		if slices.ContainsFunc(r.Config.Disks[:i], func(x proto.VMDisk) bool { return !x.Empty() }) {
			return "", errors.New("the VM starts from another drive first. Move this one to the top in the VM profile")
		}
		if !linux && d.Bus == "virtio" && !virtio {
			return "", errors.New("this drive uses VirtIO, and the answer file does not add the VirtIO drivers to Windows")
		}
	}
	name := s.diskLabels(c, &r.Config)[d.ID]
	if name == "" {
		name = d.ID
	}
	return name + " of the VM " + r.Name, nil
}

// linuxTarget is the drive or disk that Linux goes on.
func (s *State) linuxTarget(c *Client, r *linuxRequest) (*proto.Disk, error) {
	if c == nil {
		return nil, errors.New("no such client")
	}
	if r.VM == nil {
		return c.linuxDrive(r)
	}
	if c.Inventory == nil {
		return nil, errors.New("this client has no hardware inventory yet")
	}
	if c.maxMemory() < linuxVMMemory+linuxFiles {
		return nil, errors.New("the installer needs a client with at least 6 GB of memory")
	}
	name, err := s.deployTarget(c, r.VM, true, true)
	return &proto.Disk{Name: name}, err
}

const (
	linuxVMMemory = 3072 // MB, for the installer, which runs from memory
	linuxFiles    = 1024 // the client keeps the installer in memory too
)

// deployFree says why no installation can start on a machine now. Those on VMs of
// the server run beside its other VMs.
func (s *Server) deployFree(id int, vm *DeployVM) error {
	if id != hostID {
		return s.busy(id)
	}
	if vm == nil {
		return errors.New("choose a VM of this server for the system")
	}
	if s.hub.get(id).runs(vm.ID) != nil {
		return errors.New("this VM is running. Shut it down first")
	}
	return cmp.Or(s.hostVMProblem(s.store.Get()), s.busyWith(id, false))
}

// vmInstallRequest is the temporary VM with the installer.
func (s *Server) vmInstallRequest(id int) (*proto.StartVM, error) {
	st := s.store.Get()
	c := st.client(id)
	if c == nil || c.Deploy == nil {
		return nil, errors.New("no such client")
	}
	d := c.Deploy
	if c.vm(d.VM.ID) == nil {
		return nil, errors.New("that VM does not exist any more")
	}
	if _, err := st.deployTarget(c, &DeployVM{ID: d.VM.ID, Disk: d.VM.Disk}, d.linux(), d.VirtIO); err != nil { // it can have been changed meanwhile
		return nil, err
	}
	r := c.vm(d.VM.ID)
	disk := *r.Config.Disk(d.VM.Disk)
	var req *proto.StartVM
	if d.linux() {
		at := "http://" + st.Settings.IP() + "/linux/" + d.Token + "/"
		nics := slices.Clone(r.Config.NICs) // all of them, so that they have the same names later
		mac := strings.ReplaceAll(nics[c.clientNIC(&r.Config)].MAC, ":", "-")
		req = &proto.StartVM{Install: &proto.Install{ID: d.ID, Linux: &proto.InstallLinux{Kernel: at + "vmlinuz", Initrd: []string{at + "initrd.gz", at + "disc.cpio", at + "answers.cpio"},
			Command: linuxKernelArgs("01-"+mac) + " --- net.ifnames=0 quiet"}},
			Config: proto.VMConfig{Cores: min(8, max(1, c.Inventory.Threads)), MemoryMB: min(4096, c.maxMemory()-linuxFiles), NICs: nics}}
	} else {
		var err error
		if req, err = s.installRequest(id); err != nil {
			return nil, err
		}
		req.Config.Disks = req.Config.Disks[:1] // the CD
		if disk.Bus == "virtio" {
			disk.Bus = "sata" // Setup has no driver for it
		}
	}
	req.Install.Target = disk.ID
	req.Several = id == hostID
	req.Config.UUID, req.Config.Firmware = r.Config.UUID, r.Config.Firmware
	req.Config.Disks = append(req.Config.Disks, disk)
	return req, nil
}

// startVMInstall runs the installer. The installation is in DeployInstalling already.
func (s *Server) startVMInstall(ctx context.Context, id int, deploy string) {
	linux, step := s.store.Get().client(id).Deploy.linux(), stepSetup
	if linux {
		step = stepLinux
	}
	req, err := s.vmInstallRequest(id)
	if err == nil {
		err = func() error {
			if err := s.takeStart(s.ctx, s.store.Get().client(id)); err != nil {
				return err
			}
			defer s.setStarting(id, false)
			if id == hostID {
				if err := errors.Join(s.readyForVM(ctx, &req.Config), s.store.Get().Host.memoryFor(s.hub.get(id).running(), &req.Config)); err != nil {
					return err
				}
			}
			own := req.Config
			own.Disks = []proto.VMDisk{*own.Disk(req.Install.Target)}
			src, err := s.openDisks(id, s.store.Get().client(id).Deploy.VM.ID, &own)
			if err != nil {
				return err
			}
			if req.Sources == nil {
				req.Sources = map[string]*proto.DiskSource{}
			}
			for k, x := range src {
				req.Sources[k] = x
			}
			if !linux {
				return s.command(ctx, id, step, proto.CmdVMStart, req, 2*time.Minute)
			}
			s.linuxRuns.set(id, linuxRun{deploy: deploy, at: time.Now(), LinuxReport: proto.LinuxReport{Step: "Loading the installer"}})
			inner, _ := s.events.begin(ctx, id, step) // installReport or failLinux ends it
			return s.send(inner, id, proto.CmdVMStart, req, 10*time.Minute)
		}()
	}
	switch {
	case err == nil && linux:
	case err == nil:
		_, t := s.events.begin(ctx, id, stepCopy) // installReport ends it
		t.note("Windows Setup runs these commands, now and at the first start:\n" + unattend.Commands(req.Install.Answer))
	case linux:
		s.failLinux(id, deploy, err, "")
	default:
		if req == nil {
			s.events.add(ctx, id, step, err)
		}
		s.updateDeploy(id, deploy, func(_ *Client, d *Deploy) error {
			if d.Stage == DeployInstalling {
				d.fail(err)
			}
			return nil
		})
		s.endDeploy(id)
	}
}

// startsDeployed prepares the VM for the system that is on its disk now.
func (c *Client) startsDeployed(d *Deploy) {
	r := c.vm(d.VM.ID)
	if r == nil {
		d.fail(errors.New("the VM was deleted during the installation"))
		return
	}
	if disk := r.Config.Disk(d.VM.Disk); disk != nil && !r.Profile {
		if disk.Bus == "virtio" && !d.linux() && !(d.VirtIO && d.Drivers > 0) {
			disk.Bus = "sata"
		}
		x := *disk
		r.Config.Disks = append([]proto.VMDisk{x}, slices.DeleteFunc(slices.Clone(r.Config.Disks), func(y proto.VMDisk) bool { return y.ID == x.ID })...)
		r.Config.LocalTime = !d.linux()
		if d.Server != nil && d.Server.Adapter != "" && !slices.ContainsFunc(r.Config.NICs, func(n proto.VMNIC) bool { return n.Adapter == d.Server.Adapter }) {
			r.Config.NICs = append(r.Config.NICs, proto.VMNIC{Adapter: d.Server.Adapter, Model: r.Config.NICs[c.clientNIC(&r.Config)].Model, MAC: newMAC()})
		}
	}
	c.startWithPC(r, true)
	if d.VM.Local && !c.showsSomething() {
		c.showLocally(r)
	}
	r.NVRAM, r.SecureNVRAM, r.TPM = nil, nil, nil // a new one finds the system by itself
	c.Orchestration = OrchHypervisor
	if d.linux() && !d.Linux.Agent {
		d.stage(DeployReady) // nothing more is heard of it
	}
}

// startDeployed starts the VM after the installation.
func (s *Server) startDeployed(ctx context.Context, c *Client) {
	d := c.Deploy
	if d.Stage != DeployStarting && d.Stage != DeployReady {
		return
	}
	s.until(s.ctx, 20*time.Second, func() bool {
		a := s.hub.get(c.ID)
		return a == nil || len(a.running()) == 0 || c.ID == hostID && a.runs(proto.InstallVM) == nil
	})
	if err := s.startVMAnyway(ctx, c.ID, d.VM.ID, false); err != nil {
		s.updateDeploy(c.ID, d.ID, func(_ *Client, d *Deploy) error {
			d.Notes = append(d.Notes, "The VM could not be started: "+err.Error())
			return nil
		})
	}
	if d.Stage == DeployReady {
		s.endDeploy(c.ID)
	}
}
