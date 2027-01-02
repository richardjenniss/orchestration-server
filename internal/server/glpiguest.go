package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/glpi"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/winread"
)

// VMs and containers as computers in GLPI. This server knows their hardware,
// because it is a setting. What is installed in them comes from our agent in
// the VM, from its disks while it is off, or from the files of the container.

// machineKey tells the previews and transfers of one client apart: empty for
// the client itself, "vm/" and the ID of a VM, or "ct/" and that of a container.
type machineKey struct {
	client int
	guest  string
}

const (
	guestVM = "vm/"
	guestCT = "ct/"
)

// guestRecord is what belongs to the preview of a VM or container besides the record.
type guestRecord struct {
	glpi.Guest
	host proto.Hardware // as far as it identifies the client
}

// pathMachine is the client of a request, or its VM (?vm=) or container (?ct=).
func (s *Server) pathMachine(w http.ResponseWriter, r *http.Request) (k machineKey, ok bool) {
	id, found := s.pathClient(w, r)
	if !found {
		return k, false
	}
	k.client = id
	c, q := s.store.Get().client(id), r.URL.Query()
	switch {
	case q.Has("vm"):
		k.guest = guestVM + q.Get("vm")
		ok = c.vm(q.Get("vm")) != nil
	case q.Has("ct"):
		k.guest = guestCT + q.Get("ct")
		ok = c.container(q.Get("ct")) != nil
	default:
		return k, true
	}
	if !ok {
		httpError(w, http.StatusNotFound, errors.New("that machine does not exist any more"))
	}
	return k, ok
}

// guestUUID is the one of a container, which has none of its own. It stays the
// same for as long as the container exists.
func (c *Client) guestUUID(x *ClientCT) string {
	h := sha256.Sum256([]byte("container|" + cmp.Or(c.StorageKey, fmt.Sprint(c.ID)) + "|" + x.ID))
	h[6], h[8] = h[6]&0x0f|0x80, h[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", h[:4], h[4:6], h[6:8], h[8:10], h[10:16])
}

// hostHardware is what a client is recognized by in GLPI.
func (c *Client) hostHardware() (h proto.Hardware) {
	if c.Inventory != nil {
		h.Serial = winread.Clean(c.Inventory.Serial)
	}
	if u := strings.ToLower(c.UUID); usableUUID(u) {
		h.UUID = u
	}
	return h
}

func (s *Server) vmGuest(c *Client, r *vmRef) glpi.Guest {
	cfg := cmp.Or(s.vmNow(c, r.ID), r.Config)
	return glpi.Guest{UUID: r.Config.UUID, Name: r.Name, Kind: "QEMU", Running: s.hub.get(c.ID).runs(r.ID) != nil, VCPU: cfg.Cores, MiB: cfg.MemoryMB}
}

func (s *Server) ctGuest(c *Client, x *ClientCT) glpi.Guest {
	g := glpi.Guest{UUID: c.guestUUID(x), Name: x.Name, Kind: "LXC", VCPU: x.Config.Cores, MiB: x.Config.MemoryMB}
	if a := s.hub.get(c.ID); a != nil {
		g.Running = a.ctRuns(x.ID)
	}
	if g.VCPU == 0 && c.Inventory != nil { // no limit
		g.VCPU = c.Inventory.Threads
	}
	return g
}

// guestsOf lists all VMs and containers of a client.
func (s *Server) guestsOf(c *Client) (out []glpi.Guest) {
	for _, r := range c.vms() {
		if r.Config.UUID != "" && r.Home == nil {
			out = append(out, s.vmGuest(c, &r))
		}
	}
	for _, x := range c.Containers {
		out = append(out, s.ctGuest(c, x))
	}
	return out
}

func guestHardware(c *Client, g *glpi.Guest) proto.Hardware {
	h := proto.Hardware{Virtual: true, UUID: g.UUID, CPUs: []proto.HWProcessor{}, Memory: []proto.HWMemory{}, Disks: []proto.HWDisk{}, GPUs: []proto.HWCard{},
		Sound: []proto.HWCard{}, NetCards: []proto.HWCard{}, Controllers: []proto.HWCard{}, Ports: []proto.HWPort{}}
	if c.Inventory != nil && g.VCPU > 0 {
		h.CPUs = append(h.CPUs, proto.HWProcessor{Name: cmp.Or(winread.Clean(c.Inventory.CPU), "Unknown processor"), Cores: g.VCPU, Threads: g.VCPU})
	}
	return h
}

func (s *Server) vmHardware(st *State, c *Client, r *vmRef, g *glpi.Guest) proto.Hardware {
	cfg := cmp.Or(s.vmNow(c, r.ID), r.Config)
	h := guestHardware(c, g)
	h.Chassis, h.Manufacturer, h.Model = "Virtual machine", "QEMU", "Standard PC (Q35 + ICH9, 2009)"
	h.Memory = append(h.Memory, proto.HWMemory{MiB: cfg.MemoryMB, Type: "RAM", Form: "DIMM", Vendor: "QEMU", Slot: "DIMM 0"})
	sizes := map[string]uint64{}
	if x := s.hub.get(c.ID).runs(r.ID); x != nil {
		for _, d := range x.Disks {
			sizes[d.ID] = d.Size
		}
	}
	labels, buses := st.diskLabels(c, cfg), map[string]string{"virtio": "VirtIO", "nvme": "NVMe"}
	for _, d := range cfg.Disks {
		if d.CDROM || d.Kind == "" {
			continue
		}
		size := cmp.Or(sizes[d.ID], d.Bytes)
		if x := c.disk(d.Path); x != nil && d.Kind == proto.DiskDrive {
			size = x.SizeBytes
		}
		h.Disks = append(h.Disks, proto.HWDisk{Name: d.ID, Slot: d.ID, Model: "QEMU HARDDISK", MiB: int(size >> 20), Bus: cmp.Or(buses[d.Bus], "SATA"), Kind: "Virtual", Place: labels[d.ID]})
	}
	for i, n := range cfg.NICs {
		card := proto.HWCard{Name: "82574L Gigabit Network Connection", Vendor: "Intel Corporation", Class: "Ethernet controller", Slot: fmt.Sprint("net", i), MAC: strings.ToLower(n.MAC)}
		if n.Model == "virtio" {
			card.Name, card.Vendor = "Virtio network device", "Red Hat, Inc."
		}
		h.NetCards = append(h.NetCards, card)
		h.Ports = append(h.Ports, proto.HWPort{Name: card.Slot, MAC: card.MAC, IPs: []string{}})
	}
	if g.Running {
		s.addLeases(&h)
	}
	return h
}

func (s *Server) ctHardware(st *State, c *Client, x *ClientCT, g *glpi.Guest) proto.Hardware {
	h := guestHardware(c, g)
	h.Chassis, h.Model = "Linux container", "LXC"
	if g.MiB > 0 {
		h.Memory = append(h.Memory, proto.HWMemory{MiB: g.MiB, Type: "RAM", Slot: "Limit"})
	}
	var now proto.CTStatus
	if a := s.hub.get(c.ID); a != nil && g.Running {
		for _, v := range a.containers() {
			if v.ID == x.ID {
				now = v
			}
		}
	}
	if d := x.Config.Disk; d.Kind != "" {
		h.Disks = append(h.Disks, proto.HWDisk{Name: d.ID, Slot: cmp.Or(d.ID, "disk"), Model: "Container disk", MiB: int(cmp.Or(d.Bytes, now.DiskSize) >> 20), Kind: "Virtual",
			Place: st.diskLabels(c, &proto.VMConfig{Disks: []proto.VMDisk{d}})[d.ID]})
	}
	for i, n := range x.Config.NICs {
		h.Ports = append(h.Ports, proto.HWPort{Name: fmt.Sprint("eth", i), MAC: strings.ToLower(n.MAC), IPs: []string{}})
	}
	if g.Running {
		s.addLeases(&h)
		if len(h.Ports) > 0 && len(h.Ports[0].IPs) == 0 && now.Address != "" {
			h.Ports[0].IPs = append(h.Ports[0].IPs, now.Address)
		}
	}
	return h
}

// addLeases fills in the addresses that our DHCP server gave out.
func (s *Server) addLeases(h *proto.Hardware) {
	if s.sys == nil || len(h.Ports) == 0 {
		return
	}
	l, err := s.sys.leases(time.Now())
	if err != nil {
		return // the addresses are only an extra
	}
	for _, x := range l {
		if x.State == keaAssigned {
			addPort(h, x.MAC, x.Address)
		}
	}
}

// addPort notes addresses of the port with this MAC address.
func addPort(h *proto.Hardware, mac string, ips ...string) {
	for i := range h.Ports {
		if p := &h.Ports[i]; strings.EqualFold(p.MAC, mac) {
			for _, ip := range ips {
				if !slices.Contains(p.IPs, ip) {
					p.IPs = append(p.IPs, ip)
				}
			}
		}
	}
}

// readGuest collects the record of a VM or container. What is installed in it
// is an extra: when that can't be read, a note says why.
func (s *Server) readGuest(k machineKey, key string) (*proto.Record, *guestRecord, string, error) {
	st := s.store.Get()
	c := st.client(k.client)
	rec := &proto.Record{Volumes: []proto.WinVolume{}, Windows: []proto.Windows{}, Notes: []string{}}
	gr := &guestRecord{host: c.hostHardware()}
	var in *proto.Record
	var err error
	name, unread := "", ""
	if id, ok := strings.CutPrefix(k.guest, guestVM); ok {
		r := c.vm(id)
		if r == nil || r.Config.UUID == "" {
			return nil, nil, "", errors.New("that VM does not exist any more")
		}
		gr.Guest = s.vmGuest(c, r)
		rec.Hardware = s.vmHardware(st, c, r, &gr.Guest)
		name, unread = c.Name+" "+r.Name, "Only the hardware of the VM is shown. What is installed in it was not read: "
		if gr.Running {
			in, err = s.askSystem(c, r.Config.UUID)
		} else {
			keys := st.recoveryKeys(c)
			if key != "" {
				keys = append([]string{key}, keys...)
			}
			in, err = s.readVMDisks(c, r, keys)
		}
	} else {
		x := c.container(strings.TrimPrefix(k.guest, guestCT))
		if x == nil {
			return nil, nil, "", errors.New("that container does not exist any more")
		}
		gr.Guest = s.ctGuest(c, x)
		rec.Hardware = s.ctHardware(st, c, x, &gr.Guest)
		name, unread = ctHost(c, x.Name), "Only the limits of the container are shown. Its system was not read: "
		in, err = s.readCT(c, x, gr.Running)
		if in != nil {
			for i := range in.Windows {
				in.Windows[i].Hostname = name
			}
		}
		if x.Config.Disk.Kind == "" {
			rec.Notes = append(rec.Notes, "This container has no saved disk. Everything that changes in it is lost when it stops, and then only its template is left.")
		}
	}
	if err != nil {
		rec.Notes = append(rec.Notes, unread+err.Error()+".")
		return rec, gr, name, nil
	}
	rec.DrivesRead, rec.Notes = in.DrivesRead, append(rec.Notes, in.Notes...)
	rec.Volumes, rec.Windows = append(rec.Volumes, in.Volumes...), append(rec.Windows, in.Windows...)
	for _, d := range in.Hardware.Disks { // the client knows sizes that the settings don't
		for i := range rec.Hardware.Disks {
			if x := &rec.Hardware.Disks[i]; x.Slot == d.Slot && d.MiB > 0 {
				x.MiB = d.MiB
			}
		}
	}
	for _, p := range in.Hardware.Ports { // others are made by programs in it, such as VPNs
		addPort(&rec.Hardware, p.MAC, p.IPs...)
	}
	return rec, gr, name, nil
}

func askRecord(ctx context.Context, a *agentConn, name string, in any) (*proto.Record, error) {
	ctx, cancel := context.WithTimeout(ctx, proto.RecordTimeout+20*time.Second)
	defer cancel()
	b, err := a.ask(ctx, name, in)
	if err != nil {
		return nil, err
	}
	r := &proto.Record{}
	if err := json.Unmarshal(b, r); err != nil {
		return nil, fmt.Errorf("the client's answer is not valid: %w", err)
	}
	return r, nil
}

// askSystem asks our agent in a running VM.
func (s *Server) askSystem(c *Client, uuid string) (*proto.Record, error) {
	const how = "the VM is running. Install our agent in it, or shut it down and read again if it has Windows"
	a := s.win.get(c.ID)
	switch {
	case a == nil:
		return nil, errors.New(how)
	case !strings.EqualFold(a.uuid, uuid):
		if len(c.MoreVMs) > 0 {
			return nil, errors.New("the VM is running, and our agent in another system of this client is connected. Only one per client can be. Shut this VM down and read again if it has Windows")
		}
		return nil, errors.New(how)
	case a.old:
		return nil, errors.New("our agent in the VM is being updated. Try again in a minute")
	}
	return askRecord(s.ctx, a.agentConn, proto.CmdSystemRecord, struct{}{})
}

// readable tells whether the client can open disks now.
func (s *Server) readable(c *Client) (*agentConn, error) {
	a := s.hub.get(c.ID)
	switch {
	case a == nil:
		return nil, errOffline
	case s.held(c.ID):
		return nil, errHeld
	case a.mode != proto.ModeHypervisor:
		return nil, errors.New("the client is not running the QEMU hypervisor")
	case a.version != Version:
		return nil, fmt.Errorf("the client still runs version %s. Restart it, so that it loads the one of this server", a.version)
	case c.copying() || c.usesVMDisk():
		return nil, errors.New("a disk is being copied, backed up or restored on this client")
	}
	return a, a.occupied()
}

// readVMDisks looks for Windows on the disks of a VM that is off. Nothing can
// start it meanwhile.
func (s *Server) readVMDisks(c *Client, r *vmRef, keys []string) (*proto.Record, error) {
	var rec *proto.Record
	err := s.withVMOff(c, r, "", func(a *agentConn, cfg *proto.VMConfig, src map[string]*proto.DiskSource) (err error) {
		if len(cfg.Disks) == 0 {
			rec = &proto.Record{DrivesRead: true, Notes: []string{"The VM has no disk with data on it yet."}}
			return nil
		}
		rec, err = askRecord(s.ctx, a, proto.CmdVMRecord, proto.ReadVMRecord{VM: r.ID, Disks: cfg.Disks, Sources: src, Keys: keys})
		return err
	})
	if err == nil && len(rec.Windows) == 0 && len(rec.Notes) == 0 && !slices.ContainsFunc(rec.Volumes, func(v proto.WinVolume) bool { return v.Locked }) {
		rec.Notes = append(rec.Notes, "No Windows was found on the disks of the VM. If it has Linux, install our agent in it and read it while it runs.")
	}
	return rec, err
}

// withVMOff opens the disks of a VM that is off for reading, or only one of them.
// Disks that don't exist yet are left out. Nothing can start the VM meanwhile.
func (s *Server) withVMOff(c *Client, r *vmRef, only string, f func(a *agentConn, cfg *proto.VMConfig, src map[string]*proto.DiskSource) error) error {
	a, err := s.readable(c)
	if err != nil {
		return err
	}
	if g, _ := s.store.Get().guestOf(c.ID, r.ID); g != nil {
		return fmt.Errorf("the VM is on %s now. Return it first", g.Name)
	}
	if err := s.takeStart(s.ctx, c); err != nil {
		return err
	}
	defer s.setStarting(c.ID, false)
	if a.runs(r.ID) != nil {
		return errors.New("the VM was just started. Read it again")
	}
	st := s.store.Get()
	cfg := *r.Config
	// What doesn't exist yet would be made.
	cfg.Disks = slices.DeleteFunc(slices.Clone(cfg.Disks), func(d proto.VMDisk) bool {
		if d.Kind == proto.DiskClone {
			k := st.copyOf(c.ID, r.ID, d.ID)
			return k == nil || k.State != imageReady
		}
		return only != "" && d.ID != only || d.CDROM || d.Kind == "" || !c.hasDisk(&d)
	})
	if len(cfg.Disks) == 0 {
		return f(a, &cfg, nil)
	}
	if err := c.drivesFree(a.running(), r.ID, &cfg); err != nil {
		return err
	}
	defer s.releaseUses(c.ID, cfg.UUID)
	src, err := s.openDisks(c.ID, r.ID, &cfg)
	if err != nil {
		return err
	}
	for _, x := range src {
		x.ReadOnly, x.Create, x.Prepare = true, 0, nil
	}
	return f(a, &cfg, src)
}

// readCT reads the Linux in a container, whether it runs or not.
func (s *Server) readCT(c *Client, x *ClientCT, running bool) (*proto.Record, error) {
	a, err := s.readable(c)
	if running && a == nil && s.hub.get(c.ID) != nil && s.hub.get(c.ID).version == Version {
		a, err = s.hub.get(c.ID), nil // only its files are read, which disturbs nothing
	}
	if err != nil {
		return nil, err
	}
	if running {
		return askRecord(s.ctx, a, proto.CmdCTRecord, proto.ReadCTRecord{Start: proto.StartCT{ID: x.ID, Name: x.Name, Config: x.Config, Template: &proto.DiskSource{}}})
	}
	if s.runsCT(c.ID, x.ID) {
		return nil, errors.New("the container is starting. Try again in a moment")
	}
	if c.copiesCT(x.ID) {
		return nil, errCopiesCT
	}
	defer s.ctStarting(c.ID, x.ID)()
	y := *x
	fresh := y.Config.Disk.Kind == "" || !c.hasDisk(&y.Config.Disk)
	if fresh {
		y.Config.Disk = proto.VMDisk{}
	}
	defer s.releaseUses(c.ID, ctOwner(x.ID))
	req, err := s.openContainer(c.ID, &y)
	if err != nil {
		return nil, err
	}
	if req.Source != nil {
		req.Source.ReadOnly, req.Source.Create = true, 0
	}
	return askRecord(s.ctx, a, proto.CmdCTRecord, proto.ReadCTRecord{Start: *req, New: fresh})
}
