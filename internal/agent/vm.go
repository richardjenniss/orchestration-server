package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

const (
	vmUnit    = "orch-vm"
	ovmfCode  = "/usr/share/OVMF/OVMF_CODE_4M.fd"
	ovmfVars  = "/usr/share/OVMF/OVMF_VARS_4M.fd"
	clockTick = 100
)

// vmManager owns the client's one virtual machine. QEMU runs in its own
// systemd unit, so it keeps running when the agent or the server restarts.
type vmManager struct {
	dir     string
	bootMAC string
	changed chan struct{} // wakes the status sender

	op    sync.Mutex // one start or stop at a time
	picMu sync.Mutex // one picture for the Screens page at a time

	mu        sync.Mutex
	q         *qmp
	cfg       *proto.VMConfig
	kvm       bool
	st        proto.VMStatus
	lastError string
	nvram     []byte // last copy the server has
	nvramNew  []byte // waiting to be sent
	rates     map[string]*rate
	inst      *installation // the running or last installation

	tty        string
	input      *qmp // a second control connection, so that typing never waits for the first
	session    session
	typing     *typing
	unlock     *proto.Unlock
	armed      time.Time // a BitLocker recovery screen may come up until then
	screen     *localScreen
	screenDone chan struct{}      // closed when the last local screen has ended
	hide       context.CancelFunc // ends the local screen
	onLocal    string             // what is on the client's monitor

	width, height int // of the VM's picture
}

// session is what belongs to one run of the VM, besides its hardware.
type session struct {
	Console proto.Console        `json:"console"`
	Unlock  []proto.BitLockerKey `json:"unlock"`
	Sound   string               `json:"sound"`
}

func newVMManager(dir, bootMAC, tty string) *vmManager {
	return &vmManager{dir: dir, bootMAC: bootMAC, tty: tty, changed: make(chan struct{}, 1),
		st: proto.VMStatus{State: proto.VMStopped, Disks: []proto.DiskRate{}}, rates: map[string]*rate{}}
}

func (v *vmManager) file(n string) string { return filepath.Join(v.dir, n) }
func (v *vmManager) vncSocket() string    { return v.file("vnc.sock") }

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
	v.loadInstall()
	if b, err := os.ReadFile(v.file("session.json")); err == nil {
		json.Unmarshal(b, &v.session)
	}
	if err := v.attach(&cfg); err != nil {
		v.cleanup()
		v.endInstall()
		return
	}
	go v.pressKey() // does nothing when no installation runs
}

func (v *vmManager) attach(cfg *proto.VMConfig) error {
	q, err := dialQMP(v.file("qmp.sock"), v.event)
	if err != nil {
		return err
	}
	input, err := dialQMP(v.file("input.sock"), func(string) {})
	if err != nil {
		log.Print("input: ", err) // the VM comes from an older agent, or QEMU just ended
	}
	q.call("qom-set", map[string]any{"path": "/machine/peripheral/balloon0", "property": "guest-stats-polling-interval", "value": 2})
	v.mu.Lock()
	if v.input != nil {
		v.input.c.Close()
	}
	v.q, v.cfg, v.rates, v.input = q, cfg, map[string]*rate{}, input
	v.unlock, v.armed = nil, time.Now().Add(unlockWindow)
	v.width, v.height = 0, 0
	v.st = proto.VMStatus{State: proto.VMRunning, Disks: []proto.DiskRate{}, Config: cfg}
	v.mu.Unlock()
	v.localScreen()
	go v.watchUnlock(q)
	go func() {
		<-q.done
		// The connection can drop without QEMU ending. Try to get it back.
		if v.pid() > 0 {
			time.Sleep(time.Second)
			if v.pid() > 0 && v.attach(cfg) == nil {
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
		v.localScreen()
		if mine {
			v.saveNVRAM()
			v.cleanup()
			v.endInstall()
			v.rereadTables()
			v.mu.Lock()
			v.cfg, v.st = nil, proto.VMStatus{State: proto.VMStopped, Disks: []proto.DiskRate{}}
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

func (v *vmManager) cleanup() {
	ctx := context.Background()
	exec.Command("systemctl", "stop", vmUnit+".service").Run()
	cleanNet(ctx)
	iso := v.file("iso")
	if exec.Command("mountpoint", "-q", iso).Run() == nil {
		exec.Command("umount", "-l", iso).Run()
	}
	for _, n := range []string{"vm.json", "vm.pid", "qmp.sock", "input.sock", "vnc.sock", "session.json", "screen.ppm", "tile.ppm"} {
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

func (v *vmManager) simple(cmd string) error {
	q, err := v.conn()
	if err == nil {
		_, err = q.call(cmd, nil)
	}
	if err == nil {
		v.poll()
	}
	return err
}

func (v *vmManager) shutdown() error {
	v.mu.Lock()
	paused := v.st.State == proto.VMPaused
	v.mu.Unlock()
	if paused {
		return errors.New("the VM is paused. Resume it before you shut it down")
	}
	return v.simple("system_powerdown")
}

func (v *vmManager) stop() error {
	q, err := v.conn()
	if err != nil {
		return err
	}
	q.call("quit", nil) // the answer can get lost as QEMU ends
	select {
	case <-q.done:
	case <-time.After(10 * time.Second):
		exec.Command("systemctl", "kill", "-s", "KILL", vmUnit+".service").Run()
		<-q.done
	}
	// Wait until everything is cleaned up, so that a start right after works.
	for i := 0; i < 150; i++ {
		if v.status().State == proto.VMStopped {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("the VM ended, but the client is still cleaning up")
}

func (v *vmManager) start(in *proto.StartVM) (err error) {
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
	ctx := context.Background()
	v.cleanup()
	defer func() {
		if err != nil {
			v.cleanup()
		}
	}()

	for _, d := range in.Config.Disks {
		if err := checkFree(d.Path); err != nil {
			return err
		}
	}
	if in.Install != nil {
		if err := v.prepareInstall(in); err != nil {
			return err
		}
		defer func() {
			if err != nil {
				v.setInstall(nil)
			}
		}()
	}
	var iso *isoDrive
	if in.ISO != nil {
		if iso, err = v.openISO(ctx, in.ISO); err != nil {
			return err
		}
	}
	for i, n := range in.Config.NICs {
		br, err := bridgeFor(ctx, n.Adapter, v.bootMAC)
		if err != nil {
			return err
		}
		if err := addTap(ctx, i, br); err != nil {
			return err
		}
	}
	if in.Config.Firmware == "uefi" {
		nv := in.NVRAM
		tmpl, err := os.ReadFile(ovmfVars)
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
		v.nvram, v.nvramNew = nv, nil
		v.mu.Unlock()
	}
	args := qemuArgs(&in.Config, iso, v.dir, hasKVM())
	ses := session{Console: in.Console, Unlock: in.Unlock}
	args = append(args, screenArgs(&in.Config)...)
	if in.Install != nil {
		args = append(args, installArgs(v.dir)...)
	} else if !in.Console.NoSound {
		var a []string
		a, ses.Sound = soundArgs(ctx)
		args = append(args, a...)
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
	if err := v.launch(ctx, logf, args); err != nil {
		return err
	}
	cfg := in.Config
	for i := 0; ; i++ {
		if err = v.attach(&cfg); err == nil {
			break
		}
		if i > 5 && v.pid() == 0 || i > 100 {
			if t := strings.TrimSpace(readFile(logf)); t != "" {
				return fmt.Errorf("QEMU did not start: %s", t)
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

func (v *vmManager) launch(ctx context.Context, logf string, args []string) error {
	a := []string{"--quiet", "--collect", "--unit=" + vmUnit, "--description=Virtual machine",
		"-p", "StandardOutput=file:" + logf, "-p", "StandardError=file:" + logf,
		"-p", "OOMScoreAdjust=-500", "-p", "LimitNOFILE=65536", "--", "qemu-system-x86_64"}
	return run(ctx, "systemd-run", append(a, args...)...)
}

// checkFree refuses a drive that this client itself is using.
func checkFree(path string) error {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("drive %s is not in this client any more", filepath.Base(path))
	}
	out, _ := exec.Command("lsblk", "-n", "-r", "-o", "MOUNTPOINT", real).Output()
	if strings.TrimSpace(string(out)) != "" {
		return fmt.Errorf("drive %s is in use by the client itself", filepath.Base(path))
	}
	return nil
}

type isoDrive struct{ path, url string }

func (v *vmManager) openISO(ctx context.Context, src *proto.ISOSource) (*isoDrive, error) {
	if src.Kind == "http" {
		return &isoDrive{url: src.URL}, nil
	}
	dir := v.file("iso")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	mctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	cmd, done, err := proto.MountCommand(mctx, *src, dir, "ro", false)
	if err != nil {
		return nil, err
	}
	defer done()
	if out, err := cmd.CombinedOutput(); err != nil {
		if mctx.Err() != nil {
			return nil, fmt.Errorf("the client can't reach %s. If it is outside the client network, turn on \"Relay through this server\" for the storage", src.Server)
		}
		return nil, fmt.Errorf("the client could not open the share on %s: %s", src.Server, strings.TrimSpace(string(out)))
	}
	p := filepath.Join(dir, src.Path)
	if fi, err := os.Stat(p); err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("the ISO %s is not on the share any more", src.Path)
	}
	return &isoDrive{path: p}, nil
}

func jsonArg(v any) string {
	b, _ := json.Marshal(v) // JSON form, so commas and spaces in names are safe
	return string(b)
}

type obj = map[string]any

func qemuArgs(c *proto.VMConfig, iso *isoDrive, dir string, kvm bool) []string {
	f := func(n string) string { return filepath.Join(dir, n) }
	accel, cpu := "tcg", "max"
	if kvm {
		accel, cpu = "kvm", "host"
	}
	clock := "utc"
	if c.LocalTime {
		clock = "localtime"
	}
	a := []string{
		"-name", "orchestration-vm", "-uuid", c.UUID, "-nodefaults", "-no-user-config",
		"-machine", "q35,accel=" + accel, "-cpu", cpu,
		"-smp", fmt.Sprintf("%d,sockets=1,cores=%d,threads=1", c.Cores, c.Cores),
		"-m", fmt.Sprint(c.MemoryMB), "-rtc", "base=" + clock + ",driftfix=slew",
		"-pidfile", f("vm.pid"), "-qmp", "unix:" + f("qmp.sock") + ",server=on,wait=off",
		"-qmp", "unix:" + f("input.sock") + ",server=on,wait=off",
		"-display", "none", "-vnc", "unix:" + f("vnc.sock"),
		"-device", "qemu-xhci,id=usb,p2=15,p3=15", "-device", "usb-tablet,bus=usb.0", "-device", "usb-kbd,bus=usb.0",
		"-device", "virtio-balloon-pci,id=balloon0", "-device", "virtio-rng-pci",
		"-boot", "menu=on,splash-time=2000",
	}
	if c.Firmware == "uefi" {
		a = append(a, "-drive", "if=pflash,format=raw,unit=0,readonly=on,file="+ovmfCode,
			"-drive", "if=pflash,format=raw,unit=1,file="+f("nvram.fd"))
	}
	diskBase, cdIndex := 1, 50
	if c.Boot == "iso" {
		diskBase, cdIndex = 10, 1
	}
	port := 0
	for i, d := range c.Disks {
		id := fmt.Sprintf("disk%d", i)
		a = append(a, "-blockdev", jsonArg(obj{"driver": "raw", "node-name": id + "n", "discard": "unmap",
			"cache": obj{"direct": true}, "file": obj{"driver": "host_device", "filename": d.Path, "cache": obj{"direct": true}, "discard": "unmap"}}))
		dev := obj{"id": id, "drive": id + "n", "bootindex": diskBase + i}
		switch d.Bus {
		case "virtio":
			dev["driver"] = "virtio-blk-pci"
		case "nvme": // the only type that Windows Setup knows with 4096-byte sectors
			dev["driver"], dev["serial"], dev["logical_block_size"], dev["physical_block_size"] = "nvme", id, 4096, 4096
		default:
			dev["driver"], dev["bus"] = "ide-hd", fmt.Sprintf("ide.%d", port)
			port++
		}
		a = append(a, "-device", jsonArg(dev))
	}
	if iso != nil {
		file := obj{"driver": "file", "filename": iso.path}
		if iso.url != "" {
			file = obj{"driver": "http", "url": iso.url, "readahead": 1 << 20, "timeout": 30}
		}
		file["read-only"] = true
		a = append(a, "-blockdev", jsonArg(obj{"driver": "raw", "node-name": "cd0n", "read-only": true, "file": file}),
			"-device", jsonArg(obj{"driver": "ide-cd", "id": "cd0", "drive": "cd0n", "bus": "ide.5", "bootindex": cdIndex}))
	}
	for i, n := range c.NICs {
		id := fmt.Sprintf("net%d", i)
		dev := obj{"driver": "e1000e", "id": id, "netdev": id + "h", "mac": n.MAC}
		nd := "tap,id=" + id + "h,ifname=" + tapName(i) + ",script=no,downscript=no"
		if n.Model == "virtio" {
			dev["driver"] = "virtio-net-pci"
			if kvm {
				nd += ",vhost=on"
			}
		}
		a = append(a, "-netdev", nd, "-device", jsonArg(dev))
	}
	return a
}

// ---- status ----

func (v *vmManager) loop(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for i := 0; ; i++ {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		v.poll()
		if i%3 == 0 {
			v.measure()
		}
		if i%15 == 0 {
			v.saveNVRAM()
		}
	}
}

func (v *vmManager) status() proto.VMStatus {
	v.mu.Lock()
	defer v.mu.Unlock()
	st := v.st
	st.LastError = v.lastError
	if st.State != proto.VMStopped {
		st.Width, st.Height = v.width, v.height
		st.Unlock, st.Screen, st.Sound = v.unlock, v.onLocal, v.session.Sound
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

func (v *vmManager) takeNVRAM() []byte {
	v.mu.Lock()
	defer v.mu.Unlock()
	b := v.nvramNew
	v.nvramNew = nil
	return b
}

func (v *vmManager) returnNVRAM() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.nvramNew == nil {
		v.nvramNew = v.nvram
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
	b, err := q.call("query-status", nil)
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
	if b, err := q.call("qom-get", map[string]any{"path": "/machine/peripheral/balloon0", "property": "guest-stats"}); err == nil {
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
	if b, err := q.call("query-blockstats", nil); err != nil {
		log.Print("blockstats: ", err)
	} else {
		json.Unmarshal(b, &blk)
	}

	st.USB = v.usbAttached(q)

	v.mu.Lock()
	defer v.mu.Unlock()
	if v.q != q {
		return
	}
	now := time.Now()
	add := func(id, name string, cd bool, size uint64) {
		d := proto.DiskRate{Name: name, CDROM: cd, Size: size}
		for _, x := range blk {
			if x.Qdev == id || strings.Contains(x.Qdev+"/", "/"+id+"/") {
				d.ReadTot, d.WriteTot = x.Stats.Rd, x.Stats.Wr
			}
		}
		d.ReadPS, d.WritePS = v.rate(id+"r", d.ReadTot, now), v.rate(id+"w", d.WriteTot, now)
		st.Disks = append(st.Disks, d)
	}
	for i, d := range cfg.Disks {
		add(fmt.Sprintf("disk%d", i), d.Path, false, deviceSize(d.Path))
	}
	if cfg.ISO != nil {
		add("cd0", cfg.ISO.Path, true, 0)
	}
	for i := range cfg.NICs {
		d := "/sys/class/net/" + tapName(i) + "/statistics/"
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

func deviceSize(path string) uint64 {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return 0
	}
	return counter("/sys/class/block/"+filepath.Base(real)+"/size") * 512
}
