package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/agent"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// The server can run VMs itself. They belong to its own client, State.Host, and
// go through the same code as those of other clients. Only what differs is here:
// when it is possible, how much memory they get, their network and their disks.

// who names a machine in the middle of a sentence.
func (c *Client) who() string {
	if c.ID == hostID {
		return "this server"
	}
	return c.Name
}

func (c *Client) kind() string {
	if c.ID == hostID {
		return "server"
	}
	return "client"
}

// number is {client} in the name of a file.
func (c *Client) number() string {
	if c.ID == hostID {
		return "server"
	}
	return strconv.Itoa(c.ID)
}

// keepHost completes what the server's own client needs for VMs. It runs
// whenever something changes, because most of it follows other settings.
func (s *State) keepHost() {
	h := s.Host
	if h == nil {
		return
	}
	h.Several = true
	if !tokenRE.MatchString(h.Token) {
		h.Token = randomHex(16)
	}
	if was := h.BootMAC; was != s.Settings.Interface {
		h.BootMAC = s.Settings.Interface
		for _, r := range h.VMs {
			for i := range r.Config.NICs { // they stay in the client network
				if n := &r.Config.NICs[i]; n.Adapter == was {
					n.Adapter = h.BootMAC
				}
			}
		}
	}
	if h.StorageKey == "" {
		h.StorageKey = "server-" + randomHex(4)
	}
	h.Reserve = s.hostReserve()
}

// ---- memory ----

const (
	minHostKeep = 1024 // MB, for the server without its services
	minHostVMs  = 512  // MB, less is no use
)

// ownMemory is what the server itself needs, without its services: 4 GB on a big
// one, an eighth on smaller ones, but never less than 2 GB. The administrator can
// choose another amount.
func (s *State) ownMemory() int {
	h := s.Host
	if h.Keep > 0 {
		return h.Keep
	}
	if h.Inventory == nil {
		return 4096
	}
	return min(4096, max(2048, int(h.Inventory.MemoryBytes>>20)/8))
}

func (s *State) serviceMemory() (sum int) {
	for _, v := range s.Services {
		sum += v.MemoryMB
	}
	return sum
}

// hostReserve is what VMs of the server must leave, in MB.
func (s *State) hostReserve() int { return s.ownMemory() + s.serviceMemory() }

// maxMemory, goodMemory and newMemory are maxVMMemory and so on for one machine.
func (c *Client) maxMemory() int {
	if c.ID == hostID {
		return max(0, int(c.Inventory.MemoryBytes>>20)-c.Reserve)
	}
	return maxVMMemory(c.Inventory)
}

func (c *Client) goodMemory() int {
	if c.ID == hostID {
		return c.maxMemory() / 256 * 256
	}
	return goodVMMemory(c.Inventory)
}

func (c *Client) newMemory() int {
	if c.ID == hostID {
		return max(256, min(4096, c.goodMemory()))
	}
	return newVMMemory(c.Inventory)
}

// roomBeside checks that a service with this much memory fits beside the VMs of
// the server that run. old is what it had before.
func (s *Server) roomBeside(mb, old int) error {
	h := s.store.Get().Host
	if h == nil || h.Inventory == nil {
		return nil
	}
	used := 0
	for _, x := range s.hub.get(hostID).running() {
		if x.Config != nil {
			used += x.Config.MemoryMB
		}
	}
	if free := h.maxMemory() - used + old; used > 0 && mb > free {
		return fmt.Errorf("not enough memory: the VMs of this server that run leave %s. Shut one down or give it less memory", memoryText(max(0, free)))
	}
	return nil
}

// ---- when it is possible ----

// hostVMs is for the web interface.
type hostVMs struct {
	Problem  string `json:"problem"`    // why the server can't run VMs, or empty
	OwnMB    int    `json:"ownMb"`      // kept for the server itself
	KeepMB   int    `json:"keepMb"`     // the same as chosen by the administrator, 0 for automatic
	ServedMB int    `json:"servicesMb"` // kept for its services
	RoomMB   int    `json:"roomMb"`     // for all VMs together
}

func (s *Server) hostVMView(st *State) hostVMs {
	v := hostVMs{Problem: errText(s.hostVMProblem(st)), ServedMB: st.serviceMemory()}
	if h := st.Host; h != nil {
		v.KeepMB, v.OwnMB = h.Keep, st.ownMemory()
		if h.Inventory != nil {
			v.RoomMB = h.maxMemory()
		}
	}
	return v
}

// hostVMProblem says why this server can't run VMs.
func (s *Server) hostVMProblem(st *State) error {
	h := st.Host
	if h == nil || h.Inventory == nil {
		return errors.New("the hardware of this server is not known yet. Wait a minute")
	}
	if s.cfg.Dev {
		return nil
	}
	if runningSlot() == "" {
		return errors.New("this server runs from a USB drive or a CD. Install it on a local drive first, under Hardware of the server")
	}
	// Tests in a virtual machine use orch.vms=slow. VMs are ten times slower then.
	how, _ := bootArg(sysfs("/proc/cmdline"), "orch.vms")
	if _, err := os.Stat("/dev/kvm"); err != nil && how != "slow" {
		return errors.New("the processor of this server can't run VMs now. Turn on virtualization in its BIOS setup, which is called Intel VT-x, AMD-V or SVM, and restart it")
	}
	if _, err := exec.LookPath("qemu-system-x86_64"); err != nil {
		return errors.New("QEMU is missing in this version of the server")
	}
	if h.maxMemory() < minHostVMs {
		return fmt.Errorf("this server has too little memory for VMs. It has %s, and keeps %s for itself and its services", memoryText(int(h.Inventory.MemoryBytes>>20)), memoryText(h.Reserve))
	}
	return nil
}

// checkHostVM is the part of validateVM that is different for the server.
func (s *State) checkHostVM(v *proto.VMConfig) error {
	if v.GPU != nil {
		return errors.New("a VM of this server can't have a graphics card of it")
	}
	if v.TPM == proto.TPMHost {
		return errors.New("a VM of this server can't have the TPM of the server. Choose a virtual one")
	}
	for _, n := range v.NICs {
		if u := s.Settings.Uplink.Interface; u != "" && n.Adapter == u {
			return errors.New("this server uses that adapter for its second network. Turn that off under Network of the server first, or choose another adapter")
		}
	}
	return nil
}

// uplinkFree makes sure that no VM has the adapter of the second network.
func (s *State) uplinkFree() error {
	u := s.Settings.Uplink.Interface
	if s.Host == nil || u == "" {
		return nil
	}
	for _, r := range s.Host.VMs {
		if slices.ContainsFunc(r.Config.NICs, func(n proto.VMNIC) bool { return n.Adapter == u }) {
			return fmt.Errorf("the VM %s of this server uses the adapter of the second network. Give it another one first", r.Name)
		}
	}
	return nil
}

// ---- before a start ----

// readyForVM prepares the server for the start of one of its VMs.
func (s *Server) readyForVM(ctx context.Context, cfg *proto.VMConfig) error {
	st := s.store.Get()
	if err := s.hostVMProblem(st); err != nil {
		return err
	}
	if s.closing.Load() {
		return errors.New("this server is about to shut down")
	}
	if err := st.checkHostVM(cfg); err != nil {
		return err
	}
	if s.sys.Dev || !slices.ContainsFunc(cfg.NICs, func(n proto.VMNIC) bool { return n.Adapter == st.Settings.Interface }) {
		return nil
	}
	return s.hostBridge(ctx)
}

// hostBridge puts the server's address on a bridge, which its VMs and services
// share. It stays there from then on.
func (s *Server) hostBridge(ctx context.Context) error {
	if !s.store.Get().Settings.Bridge {
		if err := s.store.Update(func(st *State) error { st.Settings.Bridge = true; return nil }); err != nil {
			return err
		}
		s.events.add(ctx, 0, "Put the address of this server on a bridge, for its VMs", nil)
		s.changed()
	}
	return s.wait(ctx, 90*time.Second, errors.New("the network of this server could not be prepared for VMs"), func() (bool, error) {
		return s.applyError() == "" && hasAddress(agent.HostBridge, s.store.Get().Settings.IP()), nil
	})
}

func hasAddress(name, ip string) bool {
	x, err := net.InterfaceByName(name)
	if err != nil {
		return false
	}
	l, _ := x.Addrs()
	return slices.ContainsFunc(l, func(a net.Addr) bool {
		n, ok := a.(*net.IPNet)
		return ok && n.IP.String() == ip
	})
}

// ---- start and shutdown of the server ----

// hostStarted remembers in /run that the VMs of this start of the machine were
// started. This program can restart without them.
func (s *Server) hostStarted() string { return filepath.Join(s.cfg.Root, localDir, "vms-started") }

// startHostVMs starts the VMs that start with the server.
func (s *Server) startHostVMs() {
	if _, err := os.Stat(s.hostStarted()); err == nil {
		return
	}
	if err := os.WriteFile(s.hostStarted(), nil, 0o600); err != nil {
		s.events.add(s.ctx, hostID, "Start the VMs of this server", err)
		return
	}
	s.failHostDeploy("the server restarted during the installation")
	l := s.store.Get().Host.startsWith()
	if len(l) == 0 {
		return
	}
	// Storages need a moment, and one on a NAS that starts at the same time even more.
	s.until(s.ctx, 3*time.Minute, func() bool {
		st := s.store.Get()
		for _, r := range l {
			for _, d := range r.Config.Disks {
				if x := st.storage(d.Storage); x != nil && !d.CDROM && !s.storage.Live(x.ID).Online {
					return false
				}
			}
		}
		return s.applyError() == ""
	})
	s.autoStart(s.ctx, s.store.Get().Host, "")
}

// failHostDeploy ends an installation whose VM is gone.
func (s *Server) failHostDeploy(why string) {
	h := s.store.Get().Host
	if h == nil || h.Deploy == nil || h.Deploy.Stage != DeployWaiting && h.Deploy.Stage != DeployInstalling {
		return
	}
	s.updateDeploy(hostID, h.Deploy.ID, func(_ *Client, d *Deploy) error { d.fail(errors.New(why)); return nil })
	s.endDeploy(hostID)
}

// hostVMsDown shuts the server's VMs down before the server itself. Those that
// don't answer are stopped.
func (s *Server) hostVMsDown(ctx context.Context) {
	s.closing.Store(true)
	if n := len(s.hub.get(hostID).running()); n == 0 {
		return
	}
	ctx, t := s.events.begin(ctx, hostID, "Shut down the VMs of this server")
	t.end(s.vmDown(ctx, hostID, true, func(string) {}))
}

// hostInstalls refuses a restart of the server during an installation on one of its VMs.
func (s *Server) hostInstalls() error {
	if s.hub.get(hostID).runs(proto.InstallVM) != nil {
		return errors.New("a system is being installed on a VM of this server. Wait until it is done, or cancel it")
	}
	return nil
}

// ---- web interface ----

func (s *Server) hostVMRoutes(mux *http.ServeMux) {
	// The memory that VMs leave for the server itself.
	mux.HandleFunc("PUT /api/server/reserve", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			KeepMB int `json:"keepMb"` // 0 for automatic
		}
		if !readJSON(w, r, &in) {
			return
		}
		if s.save(w, func(st *State) error {
			h := st.Host
			if h.Inventory == nil {
				return errors.New("the hardware of this server is not known yet. Wait a minute")
			}
			if most := int(h.Inventory.MemoryBytes >> 20); in.KeepMB != 0 && (in.KeepMB < minHostKeep || in.KeepMB > most) {
				return fmt.Errorf("the memory for the server must be between %d and %d MB", minHostKeep, most)
			}
			h.Keep = in.KeepMB
			return nil
		}) {
			s.events.add(r.Context(), 0, "Memory that VMs leave for the server changed", nil)
			writeJSON(w, map[string]bool{"ok": true})
		}
	})
}

// hostAction says whether a request about power is for a VM of the server, not
// for the server.
func hostAction(action string, orderly bool) bool {
	if orderly {
		return action == "restart"
	}
	return slices.Contains(strings.Fields("start shutdown stop reset pause resume unlock system-restart"), action)
}
