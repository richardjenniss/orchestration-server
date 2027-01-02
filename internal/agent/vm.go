package agent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

const clockTick = 100

// firmware is the UEFI program for VMs, and its variables for a new VM. Those
// with Secure Boot know Microsoft's keys.
func firmware(secure bool) (code, vars string) {
	if secure {
		return "/usr/share/OVMF/OVMF_CODE_4M.secboot.fd", "/usr/share/OVMF/OVMF_VARS_4M.ms.fd"
	}
	return "/usr/share/OVMF/OVMF_CODE_4M.fd", "/usr/share/OVMF/OVMF_VARS_4M.fd"
}

// vmManager owns one virtual machine of the client. QEMU runs in its own
// systemd unit, so it keeps running when the agent or the server restarts.
type vmManager struct {
	dir     string
	vmID    string // which of the client's VMs this is, empty for the first
	bootMAC string
	// identity tells this client apart from others at an NFS server.
	identity string
	changed  chan struct{}   // wakes the status sender
	own      bool            // it runs on the server itself, see Local
	adapters func() []string // in place of bootMAC there, see LocalHooks

	containers  bool          // this one only opens the disk of a container
	front       func() bool   // whether the VM may be on the client's monitor, nil for always
	arrange     func()        // gives the monitor to the right VM after this one came or went
	monitorSize func() string // of the client's monitor now, such as 1920x1080
	cardMoved   func()        // a graphics card went to the VM or came back

	op      sync.Mutex // one start or stop at a time
	looking sync.Mutex // one look at its state at a time
	picMu   sync.Mutex // one picture for the Screens page at a time

	mu        sync.Mutex
	q         *qmp
	since     time.Time // when this VM was started or found
	cfg       *proto.VMConfig
	kvm       bool
	st        proto.VMStatus
	lastError string
	diskDown  bool   // the VM is halted because a disk did not answer
	nvram     []byte // last copy the server has
	nvramNew  []byte // waiting to be sent
	tpm       []byte // the same for its virtual TPM
	tpmNew    []byte
	secure    bool // nvram belongs to the firmware with Secure Boot
	rates     map[string]*rate
	nets      map[string]*netWatch // adapters in a VLAN, by MAC
	inst      *installation        // the running or last installation

	card       *takenCard // the graphics card that the VM has
	tty        string
	input      *qmp // a second control connection, so that typing never waits for the first
	session    session
	asked      bool // the server wanted it to shut down
	guestOff   bool // the system in it ended it
	resets     int  // how often the system restarted
	offAlone   bool // the same, still to be told to the server
	typing     *typing
	unlock     *proto.Unlock
	armed      time.Time // a BitLocker recovery screen may come up until then
	screen     *localScreen
	screenDone chan struct{}      // closed when the last local screen has ended
	hide       context.CancelFunc // ends the local screen
	onLocal    string             // what is on the client's monitor

	width, height int // of the VM's picture

	filesMu    sync.Mutex // one change of the drive for files at a time. Taken before mu
	filesState string     // see proto.DriveIn

	borrowed map[string]net.Conn // USB devices of other machines in the VM, by link
}

// session is what belongs to one run of the VM, besides its hardware.
type session struct {
	VMID    string               `json:"vmId"`
	Console proto.Console        `json:"console"`
	Unlock  []proto.BitLockerKey `json:"unlock"`
	Sound   string               `json:"sound"`
	Labels  map[string]string    `json:"labels"` // names of the disks that are not whole drives, by ID
	Remote  bool                 `json:"remote"`
	Best    string               `json:"best"` // size that its monitor asks for
}

func newVMManager(dir, bootMAC, tty string) *vmManager {
	return &vmManager{dir: dir, bootMAC: bootMAC, tty: tty, changed: make(chan struct{}, 1),
		st: proto.VMStatus{State: proto.VMStopped, Disks: []proto.DiskRate{}}, rates: map[string]*rate{}, nets: map[string]*netWatch{}, borrowed: map[string]net.Conn{}}
}

func (v *vmManager) file(n string) string { return filepath.Join(v.dir, n) }
func (v *vmManager) vncSocket() string    { return v.file("vnc.sock") }

// unit is the systemd unit that QEMU runs in.
func (v *vmManager) unit() string { return strings.TrimSuffix("orch-vm-"+v.vmID, "-") }

// tap names the network device of an adapter. Linux allows 15 characters.
func (v *vmManager) tap(i int) string {
	if v.vmID == "" {
		return fmt.Sprintf("orchtap%d", i)
	}
	return fmt.Sprintf("ot%sn%d", v.vmID, i)
}

func (v *vmManager) rearrange() {
	if v.arrange != nil {
		v.arrange()
		return
	}
	v.localScreen()
}

func (v *vmManager) notify() {
	select {
	case v.changed <- struct{}{}:
	default:
	}
}

// recover picks up a VM that was running before the agent restarted.
func (v *vmManager) recover() {
	b, err := os.ReadFile(v.file("vm.json"))
	if err != nil {
		return
	}
	var cfg proto.VMConfig
	if json.Unmarshal(b, &cfg) != nil {
		return
	}
	v.nvram, _ = os.ReadFile(v.file("nvram.fd"))
	v.secure = cfg.SecureBoot
	v.loadInstall()
	if b, err := os.ReadFile(v.file("session.json")); err == nil {
		json.Unmarshal(b, &v.session)
	}
	v.loadCard()
	err = v.attach(&cfg)
	for i := 0; err != nil && v.pid() > 0 && i < 10; i++ { // QEMU can be waiting for a disk on the network
		time.Sleep(time.Second)
		err = v.attach(&cfg)
	}
	if err != nil {
		v.cleanup(context.Background())
		v.endInstall(v.installTrace())
		return
	}
	v.findFiles()
	go v.pressKey() // does nothing when no installation runs
}

func (v *vmManager) attach(cfg *proto.VMConfig) error {
	// Each of QEMU's sockets serves one connection at a time.
	v.mu.Lock()
	if v.input != nil {
		v.input.c.Close()
	}
	v.mu.Unlock()
	q, err := dialQMP(v.file("qmp.sock"), v.event)
	if err != nil {
		return err
	}
	input, err := dialQMP(v.file("input.sock"), func(string) {})
	if err != nil {
		q.c.Close()
		return err
	}
	q.call(context.Background(), "qom-set", map[string]any{"path": "/machine/peripheral/balloon0", "property": "guest-stats-polling-interval", "value": 2})
	v.mu.Lock()
	v.q, v.cfg, v.rates, v.nets, v.input = q, cfg, map[string]*rate{}, map[string]*netWatch{}, input
	if fi, err := os.Stat(v.file("vm.json")); err == nil {
		v.since = fi.ModTime()
	}
	v.unlock, v.armed = nil, time.Now().Add(unlockWindow)
	v.asked, v.guestOff, v.offAlone, v.resets = false, false, false, 0
	v.width, v.height = 0, 0
	v.st = proto.VMStatus{State: proto.VMRunning, Disks: []proto.DiskRate{}, Config: cfg}
	v.mu.Unlock()
	v.rearrange()
	v.dropStaleUSB(q)
	go v.watchUnlock(q)
	go func() {
		<-q.done
		// The connection can drop without QEMU ending. QEMU does not answer while
		// it waits for a disk on the network, so that can take a while.
		for v.pid() > 0 {
			time.Sleep(time.Second)
			v.mu.Lock()
			now := v.cfg // it can have changed while the VM ran
			v.mu.Unlock()
			if now == nil {
				now = cfg
			}
			if v.pid() > 0 && v.attach(now) == nil {
				return
			}
		}
		v.op.Lock()
		defer v.op.Unlock()
		v.mu.Lock()
		mine := v.q == q
		if mine {
			v.q = nil
			if v.input != nil {
				v.input.c.Close()
			}
			v.input, v.session = nil, session{}
		}
		v.mu.Unlock()
		v.rearrange()
		if mine {
			v.returnUSB()
			v.saveNVRAM()
			v.saveTPM()
			v.cleanup(context.Background())
			v.endInstall(v.installTrace())
			v.rereadTables()
			v.mu.Lock()
			v.cfg, v.st = nil, proto.VMStatus{State: proto.VMStopped, Disks: []proto.DiskRate{}}
			v.offAlone = v.guestOff && !v.asked
			v.mu.Unlock()
			v.notify()
		}
	}()
	return nil
}

// pid returns QEMU's process id, or 0 when it is not running.
func (v *vmManager) pid() int {
	n, err := strconv.Atoi(readFile(v.file("vm.pid")))
	if err != nil || syscall.Kill(n, 0) != nil {
		return 0
	}
	return n
}

func (v *vmManager) cleanup(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	if v.own && v.pid() > 0 { // otherwise the unit would wait for the system in the VM, see launch
		trace.Plain(ctx, "systemctl", "kill", "-s", "KILL", v.unit()+".service").Run()
	}
	trace.Plain(ctx, "systemctl", "stop", v.unit()+".service").Run()
	v.stopTPM(ctx)
	v.cleanNet(ctx)
	v.closeDisks(ctx)
	v.returnCard(ctx)
	v.dropFiles()
	for _, n := range []string{"vm.json", "vm.pid", "qmp.sock", "input.sock", "stop.sock", "vnc.sock", "session.json", "screen.ppm", "tile.ppm"} {
		os.Remove(v.file(n))
	}
}

func (v *vmManager) conn() (*qmp, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.q == nil {
		return nil, errors.New("the VM is not running")
	}
	return v.q, nil
}

func (v *vmManager) simple(ctx context.Context, cmd string) error {
	q, err := v.conn()
	if err == nil {
		_, err = q.call(ctx, cmd, nil)
	}
	if err == nil {
		v.poll()
	}
	return err
}

func (v *vmManager) shutdown(ctx context.Context) error {
	v.mu.Lock()
	paused := v.st.State == proto.VMPaused
	v.mu.Unlock()
	if paused {
		return errors.New("the VM is paused. Resume it before you shut it down")
	}
	v.mu.Lock()
	v.asked = true
	v.mu.Unlock()
	return v.simple(ctx, "system_powerdown")
}

func (v *vmManager) stop(ctx context.Context) error {
	q, err := v.conn()
	if err != nil {
		return err
	}
	q.call(ctx, "quit", nil) // the answer can get lost as QEMU ends
	for i := 0; i < 100 && v.pid() > 0; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if v.pid() > 0 {
		trace.Plain(ctx, "systemctl", "kill", "-s", "KILL", v.unit()+".service").Run()
	}
	<-q.done
	// Wait until everything is cleaned up, so that a start right after works.
	for i := 0; i < 150; i++ {
		if v.status().State == proto.VMStopped {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("the VM ended, but the client is still cleaning up")
}

func (v *vmManager) start(ctx context.Context, in *proto.StartVM) (err error) {
	v.op.Lock()
	defer v.op.Unlock()
	if _, err := v.conn(); err == nil {
		return errors.New("the VM is already running")
	}
	defer func() {
		v.mu.Lock()
		v.lastError = ""
		if err != nil {
			v.lastError = err.Error()
		}
		v.mu.Unlock()
		v.notify()
	}()
	ctx = context.WithoutCancel(ctx)
	v.cleanup(ctx)
	defer func() {
		if err != nil {
			v.cleanup(ctx)
		}
	}()

	var installer *proto.InstallLinux
	if in.Install != nil {
		if installer = in.Install.Linux; installer != nil {
			defer v.dropInstaller(ctx)
			if err := v.fetchInstaller(ctx, installer); err != nil {
				return err
			}
		}
		if err := v.prepareInstall(ctx, in); err != nil {
			return err
		}
		defer func() {
			if err != nil {
				v.setInstall(nil)
			}
		}()
	}
	list, sources := in.Config.Disks, in.Sources
	if in.Install != nil && installer == nil {
		list, sources = withAnswers(in, v.file("answer.iso"))
	}
	disks, err := v.openDisks(ctx, list, sources)
	if err != nil {
		return err
	}
	if in.Install != nil {
		if err := v.checkRoom(ctx, in.Install, disks); err != nil {
			return err
		}
	}
	for i := range disks {
		if s := sources[disks[i].ID]; s != nil && s.Prepare != nil {
			if err := v.prepareCopy(ctx, &disks[i], s.Prepare); err != nil {
				return fmt.Errorf("the copy of the root image could not be prepared: %w", err)
			}
		}
	}
	if err := v.connectNet(ctx, in.Config.NICs); err != nil {
		return err
	}
	if in.Config.Firmware == "uefi" {
		nv := in.NVRAM
		_, vars := firmware(in.Config.SecureBoot)
		tmpl, err := os.ReadFile(vars)
		if err != nil {
			return err
		}
		if len(nv) != len(tmpl) {
			nv = tmpl
		}
		if err := os.WriteFile(v.file("nvram.fd"), nv, 0o600); err != nil {
			return err
		}
		v.mu.Lock()
		v.nvram, v.nvramNew, v.secure = nv, nil, in.Config.SecureBoot
		v.mu.Unlock()
	}
	tpm, err := v.startTPM(ctx, in)
	if err != nil {
		return err
	}
	if in.Config.GPU != nil {
		if v.monitorSize != nil { // it can't be asked for its size once the card is gone
			in.Monitor = cmp.Or(v.monitorSize(), in.Monitor)
		}
		if err := v.takeCard(ctx, in.Config.GPU); err != nil {
			return err
		}
	}
	if !v.own {
		setOwnScreen(in.Console.Own)
	}
	args := qemuArgs(&in.Config, disks, v.dir, hasKVM(), v.tap)
	ses := session{VMID: in.VMID, Console: in.Console, Unlock: in.Unlock, Labels: map[string]string{}}
	for _, d := range disks {
		if s := sources[d.ID]; s != nil {
			ses.Labels[d.ID] = s.Label
		}
		ses.Remote = ses.Remote || d.remote
	}
	args = append(args, bootArgs(in.Console.Own.ShowStart || in.Install != nil)...)
	args = append(args, tpm...)
	if installer != nil {
		args = append(args, v.installerArgs(installer)...)
	}
	screen := v.screenArgs(in)
	args = append(args, screen...)
	if in.Config.GPU == nil && len(screen) > 0 {
		ses.Best = bestSize(screen)
	}
	if in.Install == nil && !in.Console.NoSound {
		var a []string
		a, ses.Sound = soundArgs(ctx, in.Several)
		args = append(args, a...)
	}
	if in.Config.GPU != nil {
		args = append(args, v.card.args(in.Config.GPU)...)
	}
	if err := v.setSession(ses); err != nil {
		return err
	}
	b, _ := json.Marshal(in.Config)
	if err := os.WriteFile(v.file("vm.json"), b, 0o600); err != nil {
		return err
	}
	logf := v.file("vm.log")
	os.Remove(logf)
	if v.own {
		args = append(args, "-qmp", "unix:"+v.file("stop.sock")+",server=on,wait=off")
	}
	if err := v.launch(ctx, logf, args, localDirs(sources)); err != nil {
		return err
	}
	cfg := in.Config
	for i := 0; ; i++ {
		if err = v.attach(&cfg); err == nil {
			break
		}
		// A first start over a slow network takes seconds until QEMU is loaded.
		gone := i > 5 && v.pid() == 0 && trace.Plain(ctx, "systemctl", "is-active", "--quiet", v.unit()).Run() != nil
		if gone || i > 100 && in.Config.GPU == nil || i > 900 { // with a graphics card, all memory is made ready first
			if t := strings.TrimSpace(readFile(logf)); t != "" {
				return fmt.Errorf("QEMU did not start: %s", startError(t, in.Sources))
			}
			return errors.New("QEMU did not start")
		}
		time.Sleep(200 * time.Millisecond)
	}
	v.poll()
	if in.Install != nil {
		go v.pressKey()
	}
	return nil
}

// bootArgs gives people two seconds to press Esc for the firmware's own menu. It
// says so on the screen, which a hidden start doesn't want.
func bootArgs(show bool) []string {
	if show {
		return []string{"-boot", "menu=on,splash-time=2000"}
	}
	return []string{"-boot", "menu=off"}
}

func (v *vmManager) launch(ctx context.Context, logf string, args, mounts []string) error {
	a := []string{"--quiet", "--collect", "--unit=" + v.unit(), "--description=Virtual machine",
		"-p", "StandardOutput=file:" + logf, "-p", "StandardError=file:" + logf, "-p", "LimitNOFILE=65536"}
	if v.own {
		// A server that restarts or turns off in any way lets its VMs shut down
		// first, while its network and storages are still there.
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		a = append(a, "-p", "ExecStop="+exe+" vm-stop "+v.dir, "-p", fmt.Sprintf("TimeoutStopSec=%d", int((OwnShutdown+30*time.Second).Seconds())),
			"-p", "After=network.target systemd-networkd.service")
		for _, d := range mounts {
			a = append(a, "-p", "WantsMountsFor="+d)
		}
	} else {
		a = append(a, "-p", "OOMScoreAdjust=-500")
	}
	return run(ctx, "systemd-run", append(append(a, "--", "qemu-system-x86_64"), args...)...)
}

// localDirs are the folders of the server's storages that hold disks of a VM.
func localDirs(src map[string]*proto.DiskSource) (l []string) {
	for _, s := range src {
		if s != nil && s.Local != "" && !slices.Contains(l, s.Local) {
			l = append(l, s.Local)
		}
	}
	slices.Sort(l)
	return l
}

// OwnShutdown is how long the system in a VM of the server has to shut down when
// the server does.
const OwnShutdown = 3 * time.Minute

// StopVM asks the system in a VM to shut down, and ends the VM when that takes
// too long. dir is the folder of the VM. Nothing is done when it is off already.
func StopVM(dir string) error {
	q, err := dialQMP(filepath.Join(dir, "stop.sock"), func(string) {})
	if err != nil {
		return nil
	}
	defer q.c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), OwnShutdown)
	defer cancel()
	q.call(ctx, "cont", nil) // one that is paused can't shut down
	for {
		if _, err := q.call(ctx, "system_powerdown", nil); err != nil && ctx.Err() == nil {
			return nil
		}
		select {
		case <-q.done:
			return nil
		case <-ctx.Done():
			q.call(context.Background(), "quit", nil)
			return errors.New("the system in the VM did not shut down in time")
		case <-time.After(20 * time.Second): // some miss the first signal
		}
	}
}

// checkFree refuses a drive that this client itself is using.
func checkFree(ctx context.Context, path string) error {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("drive %s is not in this client any more", filepath.Base(path))
	}
	out, _ := trace.Plain(ctx, "lsblk", "-n", "-r", "-o", "MOUNTPOINT", real).Output()
	if strings.TrimSpace(string(out)) != "" {
		return fmt.Errorf("drive %s is in use by the client itself", filepath.Base(path))
	}
	return nil
}

func jsonArg(v any) string {
	b, _ := json.Marshal(v) // JSON form, so commas and spaces in names are safe
	return string(b)
}

type obj = map[string]any

func qemuArgs(c *proto.VMConfig, disks []vmDisk, dir string, kvm bool, tap func(int) string) []string {
	f := func(n string) string { return filepath.Join(dir, n) }
	accel, cpu := "tcg", "max"
	if kvm {
		accel, cpu = "kvm", "host"
	}
	if c.GPU != nil {
		cpu = cardCPU(cpu, iommuBits("/sys/class/iommu"))
	}
	clock := "utc"
	if c.LocalTime {
		clock = "localtime"
	}
	machine := "q35,accel=" + accel
	if c.SecureBoot { // the firmware keeps its variables where the system in the VM can't write
		machine += ",smm=on"
	}
	a := []string{
		"-name", "orchestration-vm", "-uuid", c.UUID, "-nodefaults", "-no-user-config",
		"-machine", machine, "-cpu", cpu,
		"-smp", fmt.Sprintf("%d,sockets=1,cores=%d,threads=1", c.Cores, c.Cores),
		"-m", fmt.Sprint(c.MemoryMB), "-rtc", "base=" + clock + ",driftfix=slew",
		"-pidfile", f("vm.pid"), "-qmp", "unix:" + f("qmp.sock") + ",server=on,wait=off",
		"-qmp", "unix:" + f("input.sock") + ",server=on,wait=off",
		"-display", "none", "-vnc", "unix:" + f("vnc.sock"),
		"-device", "qemu-xhci,id=usb,p2=15,p3=15",
	}
	if c.GPU == nil { // see takenCard.args
		a = append(a, "-device", usbTablet)
	}
	a = append(a, "-device", "usb-kbd,bus=usb.0",
		"-device", "virtio-balloon-pci,id=balloon0", "-device", "virtio-rng-pci")
	if c.Firmware == "uefi" {
		code, _ := firmware(c.SecureBoot)
		a = append(a, "-drive", "if=pflash,format=raw,unit=0,readonly=on,file="+code,
			"-drive", "if=pflash,format=raw,unit=1,file="+f("nvram.fd"))
		if c.SecureBoot {
			a = append(a, "-global", "driver=cfi.pflash01,property=secure,value=on", "-global", "ICH9-LPC.disable_s3=1")
		}
	}
	a = append(a, diskArgs(disks)...)
	for i, n := range c.NICs {
		id := fmt.Sprintf("net%d", i)
		dev := obj{"driver": "e1000e", "id": id, "netdev": id + "h", "mac": n.MAC}
		nd := "tap,id=" + id + "h,ifname=" + tap(i) + ",script=no,downscript=no"
		if n.Model == "virtio" {
			dev["driver"] = "virtio-net-pci"
			if kvm {
				nd += ",vhost=on"
			}
		}
		a = append(a, "-netdev", nd, "-device", jsonArg(dev))
	}
	return append(a, sparePort()...)
}

// ---- status ----

// loop looks after the VMs. Each has its turn on its own, because QEMU does
// not answer while it waits for a disk on the network.
func (s *vmSet) loop(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for i := 0; ; i++ {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		for _, v := range s.running() {
			if !v.looking.TryLock() {
				continue
			}
			go func() {
				defer v.looking.Unlock()
				v.look(i)
			}()
		}
	}
}

func (v *vmManager) look(i int) {
	v.poll()
	v.saveTPM()
	if i%3 == 0 {
		v.measure()
	}
	if i%15 == 0 {
		v.saveNVRAM()
	}
	if i%5 == 0 {
		v.resumeDisks()
	}
}

// reportID is how the server knows this VM. An installation is none of its VMs.
func (v *vmManager) reportID() string {
	if v.vmID == "" && v.q != nil && v.inst != nil && v.inst.State == proto.InstallRunning {
		return proto.InstallVM
	}
	return v.vmID
}

func (v *vmManager) status() proto.VMStatus {
	v.mu.Lock()
	defer v.mu.Unlock()
	st := v.st
	st.LastError = v.lastError
	if st.State != proto.VMStopped {
		st.VMID, st.Width, st.Height = v.reportID(), v.width, v.height
		st.Unlock, st.Screen, st.Sound = v.unlock, v.onLocal, v.session.Sound
		st.Files, st.Best = v.filesState, v.session.Best
		if v.typing != nil {
			t := v.typing.Typing
			st.Typing = &t
		}
	}
	return st
}

// saveNVRAM queues the UEFI variables for the server when they changed.
func (v *vmManager) saveNVRAM() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.cfg == nil || v.cfg.Firmware != "uefi" || v.inst != nil && v.inst.State == proto.InstallRunning {
		return
	}
	b, err := os.ReadFile(v.file("nvram.fd"))
	if err == nil && len(b) > 0 && !bytes.Equal(b, v.nvram) {
		v.nvram, v.nvramNew = b, b
		select {
		case v.changed <- struct{}{}:
		default:
		}
	}
}

// takeStore returns what the server has to save for this VM, or nil.
func (v *vmManager) takeStore() *proto.VMStore {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.nvramNew == nil && v.tpmNew == nil {
		return nil
	}
	x := &proto.VMStore{VM: v.vmID, SecureBoot: v.secure, NVRAM: v.nvramNew, TPM: v.tpmNew}
	v.nvramNew, v.tpmNew = nil, nil
	return x
}

// returnStore takes back what could not be sent.
func (v *vmManager) returnStore(x *proto.VMStore) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.nvramNew == nil && x.NVRAM != nil {
		v.nvramNew = v.nvram
	}
	if v.tpmNew == nil && x.TPM != nil {
		v.tpmNew = v.tpm
	}
}

func (v *vmManager) rate(k string, n uint64, t time.Time) float64 {
	if v.rates[k] == nil {
		v.rates[k] = &rate{}
	}
	return v.rates[k].per(n, t)
}

func (v *vmManager) poll() {
	v.mu.Lock()
	q, cfg := v.q, v.cfg
	v.mu.Unlock()
	if q == nil || cfg == nil {
		return
	}
	b, err := q.call(context.Background(), "query-status", nil)
	if err != nil {
		return
	}
	var qs struct{ Status string }
	json.Unmarshal(b, &qs)
	st := proto.VMStatus{State: proto.VMRunning, Config: cfg, MemTotal: uint64(cfg.MemoryMB) << 20, Disks: []proto.DiskRate{}}
	switch qs.Status {
	case "running":
	case "paused", "suspended":
		st.State = proto.VMPaused
	default:
		st.State, st.Detail = proto.VMPaused, qs.Status
	}

	var bal struct {
		Stats map[string]uint64 `json:"stats"`
	}
	if b, err := q.call(context.Background(), "qom-get", map[string]any{"path": "/machine/peripheral/balloon0", "property": "guest-stats"}); err == nil {
		json.Unmarshal(b, &bal)
	}
	known := func(k string) uint64 { // QEMU says 2^64-1 for "not reported"
		if n := bal.Stats[k]; n != ^uint64(0) {
			return n
		}
		return 0
	}
	if st.GuestTotal = known("stat-total-memory"); st.GuestTotal > 0 {
		st.GuestInfo = true
		if st.GuestAvail = known("stat-available-memory"); st.GuestAvail == 0 {
			st.GuestAvail = known("stat-free-memory")
		}
		st.SwapIn, st.SwapOut = known("stat-swap-in"), known("stat-swap-out")
	}

	var blk []struct {
		Qdev  string `json:"qdev"`
		Stats struct {
			Rd uint64 `json:"rd_bytes"`
			Wr uint64 `json:"wr_bytes"`
		} `json:"stats"`
	}
	if b, err := q.call(context.Background(), "query-blockstats", nil); err != nil {
		log.Print("blockstats: ", err)
	} else {
		json.Unmarshal(b, &blk)
	}

	st.USB = v.usbAttached(q)
	states := v.diskStates(q)

	v.mu.Lock()
	defer v.mu.Unlock()
	if v.q != q {
		return
	}
	now := time.Now()
	v.diskDown = qs.Status == "io-error"
	add := func(id, name string, cd bool, size uint64) {
		d := proto.DiskRate{ID: id, Name: name, CDROM: cd, Size: size}
		for _, x := range blk {
			if x.Qdev == id || strings.Contains(x.Qdev+"/", "/"+id+"/") {
				d.ReadTot, d.WriteTot = x.Stats.Rd, x.Stats.Wr
			}
		}
		d.ReadPS, d.WritePS = v.rate(id+"r", d.ReadTot, now), v.rate(id+"w", d.WriteTot, now)
		st.Disks = append(st.Disks, d)
	}
	for _, d := range cfg.Disks {
		name := v.session.Labels[d.ID]
		if d.Kind == proto.DiskDrive {
			name = d.Path
		}
		add(d.ID, name, d.CDROM, states[d.ID].size)
		if !v.diskDown { // QEMU keeps the mark when the VM goes on
			continue
		}
		switch states[d.ID].failed {
		case "failed":
			st.Detail = "no answer from " + name
		case "nospace":
			st.Detail = "no space left for " + name
		}
	}
	for i, n := range cfg.NICs {
		d := "/sys/class/net/" + v.tap(i) + "/statistics/"
		if n.VLAN != 0 {
			if v.nets[n.MAC] == nil {
				v.nets[n.MAC] = &netWatch{}
			}
			if v.nets[n.MAC].silent(counter(d+"rx_packets"), counter(d+"tx_packets"), now) {
				st.SilentVLANs = append(st.SilentVLANs, n.VLAN)
			}
		}
		st.NetRxPS += v.rate(fmt.Sprintf("rx%d", i), counter(d+"tx_bytes"), now) // the VM receives what the tap sends
		st.NetTxPS += v.rate(fmt.Sprintf("tx%d", i), counter(d+"rx_bytes"), now)
	}
	if pid := v.pid(); pid > 0 {
		cpu, start := procTimes(readFile(fmt.Sprintf("/proc/%d/stat", pid)))
		st.CPUPercent = min(100, v.rate("cpu", cpu, now)/clockTick/float64(max(1, cfg.Cores))*100)
		var up float64
		fmt.Sscan(readFile("/proc/uptime"), &up)
		st.UptimeSec = max(0, int64(up)-int64(start/clockTick))
		var size, rss uint64
		fmt.Sscan(readFile(fmt.Sprintf("/proc/%d/statm", pid)), &size, &rss)
		st.MemHost = rss * uint64(os.Getpagesize())
	}
	v.st = st
}

// procTimes returns the used CPU time and the start time, in clock ticks.
func procTimes(s string) (cpu, start uint64) {
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, 0
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 20 {
		return 0, 0
	}
	n := func(i int) uint64 { x, _ := strconv.ParseUint(f[i], 10, 64); return x }
	return n(11) + n(12), n(19)
}
