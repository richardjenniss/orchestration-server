package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// vmSet has all VMs of this client. Each has a vmManager of its own. The one
// without an ID always exists, because it also runs installations.
type vmSet struct {
	dir   string
	first *vmManager
	front func() bool // whether a VM may be on the monitor, and not a container

	mu      sync.Mutex
	list    map[string]*vmManager
	monitor string // the VM that belongs on the client's monitor

	handing atomic.Bool // a graphics card is on its way to a VM
	screens func()      // like arrange, and looks at the containers too

	lent func() []proto.VMDisk // what VMs of this client have while they run on another one
}

var vmIDRE = regexp.MustCompile(`^[a-z][0-9a-f]{8}$`)

func newVMSet(first *vmManager) *vmSet {
	s := &vmSet{dir: first.dir, first: first, list: map[string]*vmManager{"": first}}
	s.adopt(first)
	return s
}

func (s *vmSet) adopt(v *vmManager) {
	v.front = func() bool { return (s.front == nil || s.front()) && s.onMonitor() == v }
	v.arrange = s.arrange
}

// get returns the manager of a VM and makes it if needed.
func (s *vmSet) get(id string) (*vmManager, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == proto.InstallVM {
		id = ""
	}
	if v := s.list[id]; v != nil {
		return v, nil
	}
	if !vmIDRE.MatchString(id) {
		return nil, errors.New("the server sent an unknown VM")
	}
	v := newVMManager(filepath.Join(s.dir, "vm-"+id), s.first.bootMAC, s.first.tty)
	v.vmID, v.identity, v.changed, v.monitorSize, v.cardMoved = id, s.first.identity, s.first.changed, s.first.monitorSize, s.first.cardMoved
	v.own, v.adapters = s.first.own, s.first.adapters
	s.adopt(v)
	if err := os.MkdirAll(v.dir, 0o700); err != nil {
		return nil, err
	}
	s.list[id] = v
	return v, nil
}

// all lists the managers, the first VM first.
func (s *vmSet) all() []*vmManager {
	s.mu.Lock()
	defer s.mu.Unlock()
	var l []*vmManager
	for _, v := range s.list {
		l = append(l, v)
	}
	slices.SortFunc(l, func(a, b *vmManager) int { return strings.Compare(a.vmID, b.vmID) })
	return l
}

// running lists those whose VM runs, the one that runs longest first.
func (s *vmSet) running() []*vmManager {
	type run struct {
		v     *vmManager
		since time.Time
	}
	var l []run
	for _, v := range s.all() {
		v.mu.Lock()
		if v.q != nil {
			l = append(l, run{v, v.since})
		}
		v.mu.Unlock()
	}
	slices.SortStableFunc(l, func(a, b run) int { return a.since.Compare(b.since) })
	out := make([]*vmManager, len(l))
	for i := range l {
		out[i] = l[i].v
	}
	return out
}

// installing tells whether a system is being installed.
func (s *vmSet) installing() bool {
	return slices.ContainsFunc(s.all(), func(v *vmManager) bool {
		v.mu.Lock()
		defer v.mu.Unlock()
		return v.inst != nil && v.inst.State == proto.InstallRunning
	})
}

// off refuses what needs all VMs to be off.
func (s *vmSet) off() error {
	switch len(s.running()) {
	case 0:
		return nil
	case 1:
		return errors.New("the VM is running. Shut it down first")
	}
	return errors.New("VMs are running. Shut them down first")
}

// drives are the client's own drives that running VMs have, here or on another client.
func (s *vmSet) drives() []string {
	var l []string
	for _, v := range s.running() {
		l = append(l, v.drives()...)
	}
	for _, d := range s.lentDisks() {
		l = append(l, d.Path)
	}
	return l
}

func (s *vmSet) lentDisks() []proto.VMDisk {
	if s.lent == nil {
		return nil
	}
	return s.lent()
}

// hasUSB tells whether a running VM has the USB device in a port.
func (s *vmSet) hasUSB(port string) bool {
	return slices.ContainsFunc(s.running(), func(v *vmManager) bool {
		q, err := v.conn()
		return err == nil && slices.Contains(v.usbAttached(q), port)
	})
}

// start runs a VM, beside others only if the server allows that.
func (s *vmSet) start(ctx context.Context, in *proto.StartVM) error {
	v, err := s.get(in.VMID)
	if err != nil {
		return err
	}
	taken := s.lentDisks()
	chip := false
	var cards []string
	for _, x := range s.running() {
		if x == v {
			continue
		}
		if !in.Several {
			return errors.New("another VM is running on this client")
		}
		x.mu.Lock()
		if x.cfg != nil {
			taken = append(taken, x.cfg.Disks...)
			chip = chip || x.cfg.TPM == proto.TPMHost
		}
		if x.card != nil {
			cards = append(cards, x.card.ID)
		}
		x.mu.Unlock()
	}
	if chip && in.Config.TPM == proto.TPMHost {
		return errors.New("another running VM has the TPM of this client")
	}
	for _, d := range in.Config.Disks {
		for _, t := range taken {
			if d.Path == "" || t.Path == "" || !sameDrive(d.Path, t.Path) {
				continue
			}
			if d.Kind == proto.DiskDrive || t.Kind == proto.DiskDrive {
				return fmt.Errorf("another running VM has the drive %s", filepath.Base(wholeDrive(t.Path)))
			}
			if !(d.CDROM && t.CDROM) && d.Path == t.Path && strings.EqualFold(d.File, t.File) {
				return fmt.Errorf("another running VM has the disk file %s", d.File)
			}
		}
	}
	s.setMonitor(in.Console.Monitor)
	if want := in.Config.GPU; want != nil {
		if v.monitorSize != nil {
			v.monitorSize() // waits until this client has found its graphics cards
		}
		c, err := pickCard(graphicsCards(), want, cards)
		if err != nil {
			return err
		}
		g := *want
		g.ID, g.Kind, g.Name = c.ID, c.Kind, c.Name
		in.Config.GPU = &g
		// A container's desktop must not hold on to the card.
		s.handing.Store(true)
		s.arrangeAll()
		defer func() { s.handing.Store(false); s.arrangeAll() }()
	}
	return v.start(ctx, in)
}

// wholeDrive is the block device of a drive, also for one of its partitions.
func wholeDrive(path string) string {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return path
	}
	sys, err := filepath.EvalSymlinks("/sys/class/block/" + filepath.Base(real))
	if err != nil {
		return real
	}
	if _, err := os.Stat(sys + "/partition"); err == nil {
		return "/dev/" + filepath.Base(filepath.Dir(sys))
	}
	return real
}

func sameDrive(a, b string) bool { return wholeDrive(a) == wholeDrive(b) }

func (s *vmSet) setMonitor(id string) {
	s.mu.Lock()
	s.monitor = id
	s.mu.Unlock()
}

// onMonitor is the VM that belongs on the client's monitor: the chosen one, if it
// runs, or one with a graphics card of its own.
func (s *vmSet) onMonitor() *vmManager {
	s.mu.Lock()
	want := s.monitor
	s.mu.Unlock()
	var best *vmManager
	for _, v := range s.running() {
		if !v.wantsScreen() {
			continue
		}
		// One with a graphics card of its own has the picture on that, and needs
		// the keyboard and mouse.
		card := v.cardID() != ""
		if !card && v.vmID != want {
			continue
		}
		if best == nil || card && best.cardID() == "" || v.vmID == want && best.cardID() == "" {
			best = v
		}
	}
	return best
}

func (s *vmSet) wantsScreen() bool { return s.onMonitor() != nil }

// arrangeAll also looks at the containers.
func (s *vmSet) arrangeAll() {
	if s.screens != nil {
		s.screens()
	}
}

// arrange brings the right VM to the monitor and takes the others off it.
func (s *vmSet) arrange() {
	for _, v := range s.all() {
		v.localScreen()
	}
}

func (s *vmSet) setConsole(c proto.Console) error {
	s.setMonitor(c.Monitor)
	var err error
	for _, v := range s.all() {
		err = errors.Join(err, v.setConsole(c))
	}
	s.arrange()
	return err
}

// recover picks up the VMs that were running before the agent restarted.
func (s *vmSet) recover() {
	dirs, _ := filepath.Glob(filepath.Join(s.dir, "vm-*", "vm.json"))
	for _, f := range dirs {
		s.get(strings.TrimPrefix(filepath.Base(filepath.Dir(f)), "vm-"))
	}
	for _, v := range s.all() {
		v.recover()
		v.mu.Lock()
		on, c := v.q != nil, v.session.Console
		v.mu.Unlock()
		if on {
			s.setMonitor(c.Monitor)
		}
	}
	s.arrange()
}

// fill adds the state of all VMs to a status. The single one is for programs
// that know only one: the VM on the monitor, or else the one that runs longest.
func (s *vmSet) fill(st *proto.Status) {
	one := s.first
	if l := s.running(); len(l) > 0 {
		one = l[0]
	}
	if v := s.onMonitor(); v != nil {
		one = v
	}
	st.VM = one.status()
	for _, v := range s.all() {
		if x := v.status(); x.State != proto.VMStopped || x.LastError != "" {
			if x.State == proto.VMStopped {
				x.VMID = v.vmID
			}
			st.VMs = append(st.VMs, x)
		}
	}
}
