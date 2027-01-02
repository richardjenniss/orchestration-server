package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
	"github.com/richardjenniss/orchestration-server/internal/vlan"
)

// Linux containers, run by LXC. The files of one are an overlay: the template,
// which many share and nobody changes, and above it a disk of its own.
//
// Everything about a container is in a folder below ctBase:
//
//	session.json   how it was started
//	mnt/           shares and drives with its template or disk
//	lower, shifted the template, and the same with the container's user IDs
//	rw             its disk
//	root           both together, which is what the container sees

const (
	ctBase  = "/run/orch-ct" // everybody may pass through, unlike the agent's own folder
	ctLXC   = ctBase + "/lxc"
	ctLabel = "orch-ct" // file system on the disks that this agent made
	ctVT    = 8         // the text screen for the console of a container

	idRange = 65536 // user IDs of an unprivileged container
)

var ctIDRE = regexp.MustCompile(`^[a-z][0-9a-f]{8}$`)

// container is one that runs, or whose last start failed.
type container struct {
	in    proto.StartCT
	dir   string
	disks *vmManager // opens its disk and template

	// The rest is guarded by ctManager.mu.
	state   string
	err     string
	since   time.Time
	init    int // its first process, as this client counts
	cgroup  string
	addr    string
	setup   string
	step    string
	why     string
	desktop bool
	last    proto.CTStatus
	rates   [3]rate
	nets    map[string]*netWatch // adapters in a VLAN, by MAC

	usbMu    sync.Mutex // one change of the devices at a time. Taken before ctManager.mu
	own      []proto.USBPort
	borrowed map[string]*borrowedCT // by link
	linked   int                    // the first process that has the links to the devices

	// A disk whose PC lost power has changes that only a writing mount can
	// complete. peek reads such a disk without them, and unclean tells that it
	// did. Good enough to list packages, not to copy the system.
	peek, unclean bool
}

type keyLock = sync.Mutex

type ctManager struct {
	host    bool // this is the server itself, see Host
	bootMAC string
	tty     string
	notify  func()
	vm      *vmSet
	hold    func() bool // the menu on the monitor still counts down, or a remote terminal has the monitor
	signing func() bool // a remote terminal has it

	arranging sync.Mutex

	mu    sync.Mutex
	list  map[string]*container
	ops   map[string]*keyLock // one start or stop of a container at a time
	front string              // what is on the monitor: the ID of a container, frontVM or nothing
	pick  string              // what somebody chose for it
	shown onMonitor
	hide  context.CancelFunc
	slots sync.Mutex // finding a free NBD device

	vmThere bool // the VM could be on the monitor when arrange looked last
}

const frontVM = "vm"

func newCTManager(vm *vmSet, tty string) *ctManager {
	m := &ctManager{vm: vm, bootMAC: vm.first.bootMAC, tty: tty, notify: vm.first.notify, list: map[string]*container{}, ops: map[string]*keyLock{}}
	vm.front = func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		// The VM has just started or ended when this is asked, so m.front can be old.
		return m.frontNow(true) == frontVM
	}
	return m
}

func (m *ctManager) lock(id string) func() {
	m.mu.Lock()
	l := m.ops[id]
	if l == nil {
		l = &keyLock{}
		m.ops[id] = l
	}
	m.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (m *ctManager) get(id string) *container {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.list[id]
}

func (m *ctManager) newContainer(in proto.StartCT) *container {
	dir := filepath.Join(ctBase, in.ID)
	d := newVMManager(dir, m.bootMAC, "")
	d.identity, d.containers, d.monitorSize = m.vm.first.identity, true, m.vm.first.monitorSize
	return &container{in: in, dir: dir, disks: d, state: proto.CTStarting, nets: map[string]*netWatch{}, borrowed: map[string]*borrowedCT{}}
}

func (c *container) file(n string) string { return filepath.Join(c.dir, n) }
func (c *container) unit() string         { return ctUnit(c.in.ID) }
func ctUnit(id string) string             { return "orch-ct-" + id }

func (c *container) lxc(ctx context.Context, name string, args ...string) *trace.Cmd {
	return trace.Plain(ctx, name, append([]string{"-P", ctLXC, "-n", c.in.ID}, args...)...)
}

// pid is LXC's monitor of the container, which lives as long as that does.
func (c *container) pid() int {
	n, err := strconv.Atoi(readFile(c.file("pid")))
	if err != nil || syscall.Kill(n, 0) != nil || !strings.Contains(readFile(fmt.Sprintf("/proc/%d/cmdline", n)), "lxc") {
		return 0
	}
	return n
}

// running tells how many containers run or start.
func (m *ctManager) running() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, c := range m.list {
		if c.state != proto.CTStopped {
			n++
		}
	}
	return n
}

// left lists the containers that ran before the agent restarted.
func (m *ctManager) left() (ids []string) {
	l, _ := filepath.Glob(ctBase + "/*/session.json")
	for _, f := range l {
		if id := filepath.Base(filepath.Dir(f)); ctIDRE.MatchString(id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// recover finds the containers that ran before the agent restarted.
func (m *ctManager) recover() {
	l, _ := filepath.Glob(ctBase + "/*/session.json")
	for _, f := range l {
		var in proto.StartCT
		if b, err := os.ReadFile(f); err != nil || json.Unmarshal(b, &in) != nil || !ctIDRE.MatchString(in.ID) {
			continue
		}
		c := m.newContainer(in)
		if c.pid() == 0 {
			c.cleanup(context.Background())
			continue
		}
		c.state, c.since = proto.CTRunning, time.Now()
		if fi, err := os.Stat(f); err == nil {
			c.since = fi.ModTime()
		}
		c.own = c.savedUSB()
		m.mu.Lock()
		m.list[in.ID] = c
		m.mu.Unlock()
		go m.prepare(c)
	}
}

func (m *ctManager) start(ctx context.Context, in proto.StartCT) (err error) {
	if !ctIDRE.MatchString(in.ID) || in.Template == nil {
		return errors.New("the server sent an incomplete container")
	}
	defer m.lock(in.ID)()
	if c := m.get(in.ID); c != nil && c.state != proto.CTStopped {
		return errors.New("the container is running already")
	}
	c := m.newContainer(in)
	m.mu.Lock()
	m.list[in.ID] = c
	m.mu.Unlock()
	m.notify()
	defer func() {
		if err != nil {
			c.cleanup(ctx)
		}
		m.mu.Lock()
		if err != nil {
			c.state, c.err = proto.CTStopped, err.Error()
		} else {
			c.state, c.since = proto.CTRunning, time.Now()
		}
		m.mu.Unlock()
		m.notify()
	}()
	c.cleanup(ctx) // what a crash left
	if err := os.MkdirAll(ctLXC, 0o711); err != nil {
		return err
	}
	if err := os.MkdirAll(c.dir, 0o711); err != nil {
		return err
	}
	fresh, err := m.open(ctx, c, true)
	if err != nil {
		return err
	}
	if err := c.prepareRoot(fresh); err != nil {
		return fmt.Errorf("the files of the container could not be prepared: %w", err)
	}
	if err := c.mountUSB(ctx); err != nil {
		return err
	}
	conf, err := c.config(ctx, m.bootMAC)
	if err != nil {
		return err
	}
	if err := os.WriteFile(c.file("config"), []byte(conf), 0o600); err != nil {
		return err
	}
	b, _ := json.Marshal(in)
	if err := os.WriteFile(c.file("session.json"), b, 0o600); err != nil {
		return err
	}
	if err := c.run(ctx, m.host); err != nil {
		return err
	}
	c.look()
	if err := vlan.Sync(ctx); err != nil {
		log.Print(err)
	}
	go m.prepare(c)
	return nil
}

// run starts LXC. The files of the container are mounted already.
func (c *container) run(ctx context.Context, host bool) error {
	logf := c.file("lxc.log")
	os.Remove(logf)
	// A unit of its own, so that it survives a restart of this agent.
	args := []string{"--quiet", "--collect", "--unit=" + c.unit(), "--description=Container " + c.in.Name, "--service-type=forking",
		"-p", "PIDFile=" + c.file("pid"), "-p", "Delegate=yes", "-p", "TasksMax=infinity", "-p", "LimitNOFILE=524288", "-p", "TimeoutStartSec=25", "-p", "KillMode=mixed"}
	if host {
		// A server that shuts down ends the container properly, and only then its
		// disk and the storage below that.
		args = append(args, "-p", "RequiresMountsFor="+c.file("root"), "-p", "After="+c.unit()+"-disk.service", "-p", fmt.Sprintf("TimeoutStopSec=%d", ctStopTime+10),
			"-p", fmt.Sprintf("ExecStop=-/usr/bin/lxc-stop -P %s -n %s -t %d", ctLXC, c.in.ID, ctStopTime),
			// Without this the disk would go away while its file system is mounted.
			"-p", fmt.Sprintf(`ExecStopPost=-/bin/sh -c '[ "$$(systemctl is-system-running)" = stopping ] || exit 0; for i in 1 2 3 4 5 6 7 8; do umount %s && break; sleep 1; done; umount %s || sync'`, c.file("root"), c.file("rw")))
	}
	err := run(ctx, "systemd-run", append(args, "--",
		"lxc-start", "-P", ctLXC, "-n", c.in.ID, "-f", c.file("config"), "-d", "-p", c.file("pid"), "-o", logf, "-l", "WARN")...)
	if err != nil {
		return fmt.Errorf("the container did not start: %s", lxcError(readFile(logf), err))
	}
	return nil
}

var lxcLineRE = regexp.MustCompile(`^\S+ \S+ \S+ ERROR\s+\S+ - \S+:\d+ - (.*)$`)

// lxcError picks the first error from LXC's log, which is the cause of the others.
func lxcError(text string, err error) string {
	for _, l := range strings.Split(text, "\n") {
		if x := lxcLineRE.FindStringSubmatch(strings.TrimSpace(l)); x != nil {
			return x[1]
		}
	}
	return err.Error()
}

// ---- its files ----

// ctDisk is saved on the disk of a container.
type ctDisk struct {
	Template string `json:"template"`
	FirstID  int    `json:"firstId"`  // the user ID on the client that is root in the container, 0 when privileged
	Password string `json:"password"` // that was set last
	Setup    string `json:"setup"`    // what was installed, see setupKey
}

func (c *container) record() (d ctDisk) {
	b, _ := os.ReadFile(c.file("rw/orchestration.json"))
	json.Unmarshal(b, &d)
	return d
}

func (c *container) setRecord(d ctDisk) error {
	b, _ := json.Marshal(d)
	return os.WriteFile(c.file("rw/orchestration.json"), b, 0o600)
}

var errNeverStarted = errors.New("this container was never started")

// open mounts the files of a container at root. It tells whether the disk is new.
func (m *ctManager) open(ctx context.Context, c *container, write bool) (fresh bool, err error) {
	for _, d := range []string{"lower", "shifted", "rw", "root"} {
		if err := os.MkdirAll(c.file(d), 0o711); err != nil {
			return false, err
		}
	}
	trace.Plain(ctx, "modprobe", "overlay").Run()
	cfg := &c.in.Config
	// The disk comes first: when the template is on the same share, that has to be writable.
	if cfg.Disk.Kind == "" {
		err = run(ctx, "mount", "-t", "tmpfs", "-o", "size=50%,mode=711", "container", c.file("rw"))
	} else if c.in.Source == nil {
		err = errors.New("the server did not say where the disk of the container is")
	} else if err = m.openDisk(ctx, c, write); err != nil {
		err = fmt.Errorf("%s: %w", c.in.Source.Label, err)
	}
	if err != nil {
		return false, err
	}
	if err := m.openTemplate(ctx, c); err != nil {
		return false, fmt.Errorf("template %s: %w", c.in.Template.Label, err)
	}

	d := c.record()
	if fresh = d.Template == ""; fresh {
		if !write {
			return false, errNeverStarted
		}
		d.Template = cfg.Template
		if !cfg.Privileged {
			d.FirstID = idRange * (2 + rand.IntN(4000)) // not the same for two containers, most likely
		}
		if err := errors.Join(os.RemoveAll(c.file("rw/upper")), os.RemoveAll(c.file("rw/work")), os.Mkdir(c.file("rw/work"), 0o700), os.Mkdir(c.file("rw/upper"), 0o755)); err != nil {
			return false, err
		}
		if err := errors.Join(os.Chown(c.file("rw/upper"), d.FirstID, d.FirstID), os.Chmod(c.file("rw/upper"), 0o755)); err != nil { // not limited by the umask
			return false, err
		}
		if err := c.setRecord(d); err != nil {
			return false, err
		}
	}
	if d.Template != cfg.Template {
		return false, errors.New("the disk belongs to another template. A container can't change its template, so give it a new disk")
	}
	if cfg.Privileged != (d.FirstID == 0) {
		return false, errors.New("the disk was made with another setting for \"Privileged\". Change it back, or give the container a new disk")
	}
	lower := c.file("lower")
	if d.FirstID != 0 {
		// Files of root in the template then belong to the container's root. What the
		// container writes has its user IDs from the start.
		if err := run(ctx, "mount", "--bind", "-o", fmt.Sprintf("X-mount.idmap=b:0:%d:%d", d.FirstID, idRange), lower, c.file("shifted")); err != nil {
			return false, err
		}
		lower = c.file("shifted")
	}
	opts := "lowerdir=" + lower + ",upperdir=" + c.file("rw/upper") + ",workdir=" + c.file("rw/work")
	if !write {
		opts = "ro,lowerdir=" + c.file("rw/upper") + ":" + lower
	}
	return fresh, run(ctx, "mount", "-t", "overlay", "-o", opts, "container", c.file("root"))
}

func (m *ctManager) openTemplate(ctx context.Context, c *container) error {
	dir, err := c.disks.mount(ctx, c.in.Template, false)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if fi, err := root.Stat(c.in.Template.File); err != nil || !fi.Mode().IsRegular() {
		return errors.New("the file is not there any more")
	}
	return run(ctx, "mount", "-t", "squashfs", "-o", "loop,ro,nodev", "--", filepath.Join(dir, c.in.Template.File), c.file("lower"))
}

func (m *ctManager) openDisk(ctx context.Context, c *container, write bool) error {
	if err := loadNBD(ctx); err != nil {
		return err
	}
	src := *c.in.Source
	src.ReadOnly = !write
	d := c.in.Config.Disk
	d.ID = "disk0"
	x, err := c.disks.openDisk(ctx, d, &src)
	if err != nil {
		return err
	}
	dev, err := m.connect(ctx, c, nbdArgs(x, write))
	if err != nil {
		return err
	}
	mode := "ro"
	if write {
		mode = "rw"
		if err := formatCT(ctx, dev); err != nil {
			return err
		}
	} else if blank, _ := blankDisk(ctx, dev); blank {
		return errNeverStarted
	}
	mount := func(mode string) error {
		return run(ctx, "mount", "-t", "ext4", "-o", mode+",noatime,nodev,discard,errors=remount-ro", "--", dev, c.file("rw"))
	}
	err = mount(mode)
	if err != nil && !write && c.peek && mount("ro,noload") == nil {
		c.unclean, err = true, nil
	}
	return err
}

// connect gives the disk a free device, held by a unit of its own.
func (m *ctManager) connect(ctx context.Context, c *container, args []string) (string, error) {
	m.slots.Lock()
	defer m.slots.Unlock()
	for i := 1; i < maxNBD; i++ {
		name := fmt.Sprintf("nbd%d", i)
		if _, err := os.Stat("/sys/class/block/" + name + "/pid"); err == nil || counter("/sys/class/block/"+name+"/size") > 0 {
			continue
		}
		dev, logf := "/dev/"+name, c.file("disk.log")
		os.WriteFile(c.file("device"), []byte(dev), 0o600)
		os.Remove(logf)
		a := []string{"--quiet", "--collect", "--unit=" + c.unit() + "-disk", "--description=Disk of the container " + c.in.Name, "--service-type=forking",
			"-p", "StandardOutput=file:" + logf, "-p", "StandardError=file:" + logf, "-p", "OOMScoreAdjust=-500"}
		if m.host && c.in.Source != nil && c.in.Source.Local != "" {
			a = append(a, "-p", "RequiresMountsFor="+c.in.Source.Local)
		}
		a = append(a, "--", "qemu-nbd", "--fork", "--connect="+dev)
		if err := run(ctx, "systemd-run", append(a, args...)...); err != nil {
			why := strings.TrimSpace(strings.ReplaceAll(readFile(logf), "qemu-nbd: ", ""))
			if strings.Contains(why, "lock") {
				why = "another VM or container uses it"
			}
			if why == "" {
				why = err.Error()
			}
			return "", fmt.Errorf("the disk can't be opened: %s", why)
		}
		for range 100 {
			if counter("/sys/class/block/"+name+"/size") > 0 {
				run(ctx, "udevadm", "settle", "--timeout=10")
				return dev, nil
			}
			time.Sleep(100 * time.Millisecond)
		}
		return "", errors.New("the disk can't be opened")
	}
	return "", errors.New("too many disks of containers are in use on this client")
}

// formatCT makes a file system on an empty disk. Anything else on it is left alone.
func formatCT(ctx context.Context, dev string) error {
	blank, err := blankDisk(ctx, dev)
	if err != nil || !blank {
		return err
	}
	return run(ctx, "mkfs.ext4", "-q", "-L", ctLabel, "-m", "1", "-E", "lazy_itable_init=1,lazy_journal_init=1", dev)
}

// blankDisk tells an empty disk from one that this agent made for a container.
// Any other is an error.
func blankDisk(ctx context.Context, dev string) (bool, error) {
	out, err := trace.Command(ctx, "blkid", "-p", "-o", "export", "--", dev).Output()
	var e *exec.ExitError
	if err != nil && !(errors.As(err, &e) && e.ExitCode() == 2) {
		return false, errors.New("the disk can't be read")
	}
	if len(out) > 0 {
		if s := string(out); strings.Contains(s, "TYPE=ext4\n") && strings.Contains(s, "LABEL="+ctLabel+"\n") {
			return false, nil
		}
		return false, errors.New("the disk has something else on it, so it is left alone. A container needs an empty disk")
	}
	f, err := os.Open(dev)
	if err != nil {
		return false, err
	}
	b := make([]byte, 1<<20)
	n, _ := f.Read(b)
	f.Close()
	if slices.ContainsFunc(b[:n], func(x byte) bool { return x != 0 }) {
		return false, errors.New("the disk has unknown data on it, so it is left alone. A container needs an empty disk")
	}
	return true, nil
}

// cleanup undoes open and start. It can be called at any time while nothing runs.
func (c *container) cleanup(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	trace.Plain(ctx, "systemctl", "stop", c.unit()+".service").Run()
	trace.Plain(ctx, "systemctl", "reset-failed", c.unit()+".service").Run()
	for _, d := range []string{"root", "shifted", "lower", "rw", "usb"} {
		dir := c.file(d)
		for i := 0; isMounted(dir); i++ {
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := trace.Command(ctx, "umount", dir).Run()
			cancel()
			if err == nil {
				continue
			}
			if i >= 10 {
				trace.Plain(ctx, "umount", "-l", dir).Run()
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	if dev := readFile(c.file("device")); dev != "" {
		trace.Plain(ctx, "qemu-nbd", "--disconnect", dev).Run()
		for i := 0; i < 50; i++ {
			if _, err := os.Stat("/sys/class/block/" + filepath.Base(dev) + "/pid"); err != nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		trace.Plain(ctx, "systemctl", "stop", c.unit()+"-disk.service").Run()
	}
	c.disks.closeDisks(ctx)
	nets, _ := filepath.Glob(c.file("net*"))
	for _, n := range nets {
		os.Remove(n)
	}
	for _, n := range []string{"session.json", "pid", "device", "config", "usb.json", "reboot", "hook"} {
		os.Remove(c.file(n))
	}
}

// ---- LXC ----

func (c *container) config(ctx context.Context, bootMAC string) (string, error) {
	cfg := &c.in.Config
	l := []string{"lxc.include = /usr/share/lxc/config/common.conf"}
	add := func(k, v string) { l = append(l, k+" = "+v) }
	if first := c.record().FirstID; first != 0 {
		add("lxc.include", "/usr/share/lxc/config/userns.conf")
		add("lxc.idmap", fmt.Sprintf("u 0 %d %d", first, idRange))
		add("lxc.idmap", fmt.Sprintf("g 0 %d %d", first, idRange))
	}
	add("lxc.include", "/usr/share/lxc/config/nesting.conf") // systemd in a container needs parts of it
	add("lxc.arch", "amd64")
	add("lxc.uts.name", c.in.Host)
	add("lxc.rootfs.path", "dir:"+c.file("root"))
	if readFile("/sys/module/apparmor/parameters/enabled") == "Y" {
		if _, err := exec.LookPath("apparmor_parser"); err == nil {
			add("lxc.apparmor.profile", "generated")
			add("lxc.apparmor.allow_nesting", "1")
		} else {
			add("lxc.apparmor.profile", "unconfined")
		}
	}
	add("lxc.signal.halt", c.haltSignal())
	// As on a usual computer. Databases refuse to start with less than 65535.
	add("lxc.prlimit.nofile", "1024:524288")
	// Notes that the container restarts, see endedItself.
	hook := "[ \"$LXC_TARGET\" != reboot ] || : > " + c.file("reboot") + "\n"
	if err := os.WriteFile(c.file("hook"), []byte(hook), 0o600); err != nil {
		return "", err
	}
	add("lxc.hook.post-stop", "/bin/sh "+c.file("hook"))
	add("lxc.mount.entry", c.file("usb")+" dev/orch-usb none bind,create=dir 0 0")
	for _, b := range c.in.Binds {
		if strings.ContainsAny(b.From+b.To, " \t\n\\") {
			return "", fmt.Errorf("the folder %q can't be shown in a container", b.From)
		}
		how := "ro"
		if b.Write {
			how = "rw"
		}
		add("lxc.mount.entry", b.From+" "+b.To+" none bind,"+how+",nosuid,nodev,noexec,create=dir 0 0")
	}
	if cfg.MemoryMB > 0 {
		add("lxc.cgroup2.memory.max", fmt.Sprint(uint64(cfg.MemoryMB)<<20))
	}
	if cfg.Cores > 0 {
		add("lxc.cgroup2.cpu.max", fmt.Sprintf("%d 100000", cfg.Cores*100000))
	}
	for i, n := range cfg.NICs {
		if !macRE.MatchString(n.MAC) {
			return "", fmt.Errorf("%q is not the address of a network adapter", n.MAC)
		}
		br, err := bridgeFor(ctx, n.Adapter, bootMAC)
		if err != nil {
			return "", err
		}
		if err := errors.Join(vlan.Check(n.VLAN), vlan.Filter(ctx, br)); err != nil {
			return "", err
		}
		p := fmt.Sprintf("lxc.net.%d.", i)
		add(p+"type", "veth")
		add(p+"link", br)
		add(p+"flags", "up")
		add(p+"name", fmt.Sprintf("eth%d", i))
		add(p+"hwaddr", n.MAC)
		add(p+"veth.pair", c.veth(i))
		if n.VLAN != 0 {
			add(p+"veth.vlan.id", fmt.Sprint(n.VLAN))
		}
		// When the container restarts itself, LXC makes the adapter again in the
		// VLAN above, which changeNet may have changed. This script has the current one.
		if err := os.WriteFile(c.file(fmt.Sprintf("net%d", i)), []byte(vlan.Script(c.veth(i), n.VLAN)), 0o600); err != nil {
			return "", err
		}
		add(p+"script.up", "/bin/sh "+c.file(fmt.Sprintf("net%d", i)))
	}
	if len(cfg.NICs) == 0 {
		add("lxc.net.0.type", "empty")
	}
	return strings.Join(l, "\n") + "\n", nil
}

func (c *container) veth(i int) string { return fmt.Sprintf("ct%s.%d", c.in.ID, i) }

// haltSignal is what the first process of the container takes as "shut down".
func (c *container) haltSignal() string {
	root, err := os.OpenRoot(c.file("root"))
	if err != nil {
		return "SIGPWR"
	}
	defer root.Close()
	for _, p := range []string{"sbin/init", "usr/sbin/init"} {
		if l, err := root.Readlink(p); err == nil {
			switch {
			case strings.Contains(l, "systemd"):
				return "SIGRTMIN+3"
			case strings.Contains(l, "busybox"):
				return "SIGUSR2"
			}
		}
	}
	return "SIGPWR"
}

const ctStopTime = 60 // seconds to shut down properly

func (m *ctManager) stop(ctx context.Context, id string, kill bool) error {
	c := m.get(id)
	if c == nil || c.pid() == 0 {
		return errors.New("the container is not running")
	}
	if !kill { // while this waits, somebody can still stop it the hard way
		defer m.lock(id)()
		if c.pid() == 0 {
			return nil
		}
	}
	m.mu.Lock()
	c.state = proto.CTStopping
	m.mu.Unlock()
	m.notify()
	args := []string{"-t", fmt.Sprint(ctStopTime)}
	if kill {
		args = []string{"-k"}
	}
	out, err := c.lxc(ctx, "lxc-stop", args...).CombinedOutput()
	for range 50 {
		if c.pid() == 0 {
			err = nil
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil && c.pid() > 0 {
		m.mu.Lock()
		c.state = proto.CTRunning
		m.mu.Unlock()
		return fmt.Errorf("the container did not stop: %s", strings.TrimSpace(string(out)))
	}
	if !kill {
		m.ended(ctx, c)
		return nil
	}
	defer m.lock(id)()
	m.ended(ctx, c)
	return nil
}

// ended cleans up after a container. The caller holds its lock.
func (m *ctManager) ended(ctx context.Context, c *container) {
	m.mu.Lock()
	mine := m.list[c.in.ID] == c && c.state != proto.CTStopped
	if mine {
		c.state = proto.CTStopping
	}
	m.mu.Unlock()
	if !mine {
		return
	}
	m.arrange()
	m.dropUSB(c)
	c.cleanup(ctx)
	m.mu.Lock()
	c.state = proto.CTStopped
	if c.err == "" {
		delete(m.list, c.in.ID)
	}
	m.mu.Unlock()
	if err := vlan.Sync(context.Background()); err != nil {
		log.Print(err)
	}
	m.notify()
	m.arrange()
}

// changeNet puts the adapters of a running container into other VLANs. Like a
// VM, it sees the cable pulled for a moment.
func (m *ctManager) changeNet(ctx context.Context, id string, vlans map[string]int) error {
	c := m.get(id)
	if c == nil || c.pid() == 0 {
		return errors.New("the container is not running")
	}
	defer m.lock(id)()
	m.mu.Lock()
	in := c.in
	m.mu.Unlock()
	in.Config.NICs = slices.Clone(in.Config.NICs)
	var errs []error
	for i := range in.Config.NICs {
		n := &in.Config.NICs[i]
		to, ok := vlans[n.MAC]
		if !ok || to == n.VLAN {
			continue
		}
		err := run(ctx, "ip", "link", "set", c.veth(i), "down")
		if err == nil {
			time.Sleep(cableOut)
			if err = vlan.Access(ctx, c.veth(i), to); err == nil {
				n.VLAN = to
			}
			err = errors.Join(err, vlan.Sync(ctx), run(ctx, "ip", "link", "set", c.veth(i), "up"))
		}
		m.mu.Lock()
		delete(c.nets, n.MAC)
		m.mu.Unlock()
		errs = append(errs, err)
	}
	m.mu.Lock()
	c.in, c.addr = in, ""
	m.mu.Unlock()
	b, _ := json.Marshal(in)
	errs = append(errs, os.WriteFile(c.file("session.json"), b, 0o600))
	// The scripts in it are used when the container restarts itself.
	if conf, err := c.config(ctx, m.bootMAC); err != nil {
		errs = append(errs, err)
	} else {
		errs = append(errs, os.WriteFile(c.file("config"), []byte(conf), 0o600))
	}
	return errors.Join(errs...)
}

// endedItself is for a container that was shut down or restarted from the inside.
// LXC restarts a container on its own, but fails when its console was in use.
// Then this does it. The files stay mounted, so even a container without a disk
// keeps its changes, as with LXC's own restart.
func (m *ctManager) endedItself(c *container) {
	defer m.lock(c.in.ID)()
	fi, err := os.Stat(c.file("reboot"))
	m.mu.Lock()
	again := err == nil && time.Since(fi.ModTime()) < 20*time.Second && m.list[c.in.ID] == c && c.state == proto.CTRunning
	m.mu.Unlock()
	if c.pid() != 0 { // this was called twice
		return
	}
	if again {
		os.Remove(c.file("reboot"))
		exec.Command("systemctl", "stop", c.unit()+".service").Run()
		exec.Command("systemctl", "reset-failed", c.unit()+".service").Run()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err = c.run(ctx, m.host); err == nil {
			c.look()
			go m.prepare(c)
			return
		}
		m.mu.Lock()
		c.err = err.Error()
		m.mu.Unlock()
	}
	m.ended(context.Background(), c)
}

// stopAll shuts all containers down before the client restarts.
func (m *ctManager) stopAll() {
	m.mu.Lock()
	var ids []string
	for id, c := range m.list {
		if c.state != proto.CTStopped {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() {
			if err := m.stop(context.Background(), id, false); err != nil {
				log.Printf("container %s: %v", id, err)
			}
		})
	}
	wg.Wait()
}

// ---- status ----

// look finds out where the container's processes are.
func (c *container) look() (init int, cgroup string) {
	out, _ := c.lxc(context.Background(), "lxc-info", "-p", "-H").Output()
	init, _ = strconv.Atoi(strings.TrimSpace(string(out)))
	if init == 0 {
		return 0, ""
	}
	_, g, _ := strings.Cut(readFile(fmt.Sprintf("/proc/%d/cgroup", init)), "::")
	// systemd in the container moves itself further down.
	if i := strings.Index(g, c.in.ID); i >= 0 {
		g, _, _ = strings.Cut(g[i:], "/")
		g = "lxc.payload." + g
	}
	return init, "/sys/fs/cgroup/" + strings.Trim(g, "/")
}

func (m *ctManager) loop(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for i := 0; ; i++ {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		m.mu.Lock()
		var l []*container
		for _, c := range m.list {
			if c.state == proto.CTRunning {
				l = append(l, c)
			}
		}
		m.mu.Unlock()
		for _, c := range l {
			if c.pid() == 0 {
				go m.endedItself(c)
				continue
			}
			m.measure(c, i%3 == 0)
			m.syncUSB(c)
		}
		m.arrange()
		if i%5 == 0 { // also for the VMs
			if err := vlan.Sync(ctx); err != nil {
				log.Print(err)
			}
		}
	}
}

func (m *ctManager) measure(c *container, all bool) {
	m.mu.Lock()
	init, group, addr := c.init, c.cgroup, c.addr
	m.mu.Unlock()
	if all || init == 0 || syscall.Kill(init, 0) != nil {
		init, group = c.look() // a restart inside the container changes it
		addr = ""
		out, _ := c.lxc(context.Background(), "lxc-info", "-i", "-H").Output()
		for _, a := range strings.Fields(string(out)) {
			if !strings.Contains(a, ":") {
				addr = a
				break
			}
		}
	}
	desktop := c.in.Config.Desktop && init > 0 && listens(readFile(fmt.Sprintf("/proc/%d/net/unix", init)), "/"+desktopSocket)
	var rx, tx uint64 // the other end of the cable, so it is the other way round
	for i := range c.in.Config.NICs {
		d := "/sys/class/net/" + c.veth(i) + "/statistics/"
		rx, tx = rx+counter(d+"tx_bytes"), tx+counter(d+"rx_bytes")
	}
	usec := uint64(0)
	for _, l := range strings.Split(readFile(group+"/cpu.stat"), "\n") {
		if v, ok := strings.CutPrefix(l, "usage_usec "); ok {
			usec, _ = strconv.ParseUint(v, 10, 64)
		}
	}
	// Files that were only read are not memory that the container needs.
	mem := counter(group + "/memory.current")
	for _, l := range strings.Split(readFile(group+"/memory.stat"), "\n") {
		if v, ok := strings.CutPrefix(l, "inactive_file "); ok {
			n, _ := strconv.ParseUint(v, 10, 64)
			mem -= min(mem, n)
		}
	}
	var fs syscall.Statfs_t
	syscall.Statfs(c.file("rw"), &fs)
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	changed := c.desktop != desktop || c.addr != addr
	c.init, c.cgroup, c.addr, c.desktop = init, group, addr, desktop
	s := &c.last
	s.RxPS, s.TxPS, s.Memory = c.rates[0].per(rx, now), c.rates[1].per(tx, now), mem
	s.CPU = min(100, c.rates[2].per(usec, now)/1e6/float64(max(1, threads()))*100)
	s.SilentVLANs = nil
	for i, n := range c.in.Config.NICs {
		if d := "/sys/class/net/" + c.veth(i) + "/statistics/"; n.VLAN != 0 {
			if c.nets[n.MAC] == nil {
				c.nets[n.MAC] = &netWatch{}
			}
			if c.nets[n.MAC].silent(counter(d+"rx_packets"), counter(d+"tx_packets"), now) {
				s.SilentVLANs = append(s.SilentVLANs, n.VLAN)
			}
		}
	}
	s.DiskSize, s.DiskUsed = fs.Blocks*uint64(fs.Bsize), (fs.Blocks-fs.Bfree)*uint64(fs.Bsize)
	if changed {
		go m.notify()
	}
}

var threads = sync.OnceValue(func() int { return len(strings.Split(readFile("/proc/stat"), "\ncpu")) - 1 })

func (m *ctManager) status() []proto.CTStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []proto.CTStatus
	for id, c := range m.list {
		s := proto.CTStatus{ID: id, State: c.state, Error: c.err}
		if c.state == proto.CTRunning || c.state == proto.CTStopping {
			s = c.last
			cfg := c.in.Config
			cfg.Password = ""
			s.ID, s.State, s.Config, s.UptimeSec, s.Address = id, c.state, &cfg, int64(time.Since(c.since).Seconds()), c.addr
			s.USB = slices.Clone(c.own)
			s.Setup, s.SetupStep, s.SetupError, s.Desktop, s.Front = c.setup, c.step, c.why, c.desktop, m.shown.id == id
		}
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b proto.CTStatus) int { return strings.Compare(a.ID, b.ID) })
	return out
}
