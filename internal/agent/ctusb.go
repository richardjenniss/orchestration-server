package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// USB devices in containers. The client's kernel has the drivers, so a container
// gets the files in /dev that belong to the device: the one for programs that
// talk to it themselves, such as for a scanner, and the ones of a driver, such
// as ttyUSB0 of a serial port. A container can't make such files, so they are in
// a small file system of the client, which the container sees as /dev/orch-usb,
// with links from their usual places.

// borrowedCT is a device of another machine in a container.
type borrowedCT struct {
	conn net.Conn
	port string // where it is on this client, empty at first
}

type usbNode struct{ major, minor uint32 }

var nodeNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*(/[A-Za-z0-9][A-Za-z0-9_-]*)*$`)

// usbNodes lists the files in /dev of the device in this folder of /sys.
func usbNodes(dir string) map[string]usbNode {
	out := map[string]usbNode{}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return out
	}
	filepath.WalkDir(real, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.Name() != "dev" || !e.Type().IsRegular() {
			return nil
		}
		p = filepath.Dir(p)
		kind, _ := os.Readlink(p + "/subsystem")
		if k := filepath.Base(kind); k == "block" || k == "input" { // the client uses these itself
			return nil
		}
		name := ""
		for _, l := range strings.Split(readFile(p+"/uevent"), "\n") {
			if v, ok := strings.CutPrefix(l, "DEVNAME="); ok {
				name = v
			}
		}
		a, b, _ := strings.Cut(readFile(p+"/dev"), ":")
		major, err1 := strconv.ParseUint(a, 10, 32)
		minor, err2 := strconv.ParseUint(b, 10, 32)
		if nodeNameRE.MatchString(name) && err1 == nil && err2 == nil {
			out[name] = usbNode{uint32(major), uint32(minor)}
		}
		return nil
	})
	return out
}

// usbForCT refuses what a container can't use.
func usbForCT(dir string) error {
	l, _ := filepath.Glob(dir + "/*:*/bInterfaceClass")
	drives := 0
	for _, f := range l {
		if readFile(f) == "08" {
			drives++
		}
	}
	nets, _ := filepath.Glob(dir + "/*:*/net/*")
	if len(nets) > 0 || drives > 0 && drives == len(l) {
		return errors.New("a container can't use USB drives and network adapters. Use them in a VM")
	}
	return nil
}

func (c *container) mountUSB(ctx context.Context) error {
	if err := os.MkdirAll(c.file("usb"), 0o755); err != nil {
		return err
	}
	return run(ctx, "mount", "-t", "tmpfs", "-o", "size=1m,mode=755,nosuid,noexec,dev", "usb", c.file("usb"))
}

func (c *container) savedUSB() (l []proto.USBPort) {
	b, _ := os.ReadFile(c.file("usb.json"))
	json.Unmarshal(b, &l)
	return l
}

// usbHolder is the name of the container that has the device in a port of this client.
func (m *ctManager) usbHolder(port string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.list {
		if slices.ContainsFunc(c.own, func(p proto.USBPort) bool { return p.Port == port }) {
			return c.in.Name
		}
	}
	return ""
}

func usbKind(port string) string {
	return readFile(usbDir(port)+"/idVendor") + ":" + readFile(usbDir(port)+"/idProduct")
}

// ownUSB gives a container these of the client's own devices, and takes the others back.
func (a *Agent) ownUSB(in *proto.CTUSB) error {
	a.gate.Lock() // nobody else takes them meanwhile
	defer a.gate.Unlock()
	m := a.ct
	c := m.get(in.ID)
	if c == nil || c.pid() == 0 {
		return errors.New("the container is not running")
	}
	c.usbMu.Lock()
	defer c.usbMu.Unlock()
	m.mu.Lock()
	old := c.own
	m.mu.Unlock()
	var list []proto.USBPort
	var failed error
	for _, p := range in.Devices {
		if slices.Contains(old, p) || func() bool { err := a.freeForCT(p); failed = errors.Join(failed, err); return err == nil }() {
			list = append(list, p)
		}
	}
	m.mu.Lock()
	c.own = list
	m.mu.Unlock()
	b, _ := json.Marshal(list)
	err := os.WriteFile(c.file("usb.json"), b, 0o600)
	if err == nil {
		err = m.placeUSB(c)
	}
	for _, p := range old {
		if !slices.Contains(list, p) && usbKind(p.Port) == p.Kind {
			// Programs in the container may still have it open. This is like pulling it out for a moment.
			f := usbDir(p.Port) + "/authorized"
			if writeSys(f, "0") == nil {
				writeSys(f, "1")
			}
		}
	}
	go m.notify()
	return errors.Join(failed, err)
}

func (a *Agent) freeForCT(p proto.USBPort) error {
	dir := usbDir(p.Port)
	if !usbIDRE.MatchString(p.Port) || usbKind(p.Port) != p.Kind || borrowed(dir) {
		return errors.New("this device is not plugged in any more")
	}
	if driverOf(dir) == usbipHost {
		return errors.New("another client uses this device")
	}
	if name := a.ct.usbHolder(p.Port); name != "" {
		return fmt.Errorf("the container %s has this device", name)
	}
	var drives []string
	if q, err := a.vm.conn(); err == nil {
		if slices.Contains(a.vm.usbAttached(q), p.Port) {
			return errors.New("the VM has this device")
		}
		drives = a.vm.drives()
	}
	if err := usbForCT(dir); err != nil {
		return err
	}
	return usbFree(dir, []string{a.boot.MAC}, drives)
}

// useUSBInCT is useUSB for a container.
func (a *Agent) useUSBInCT(in *proto.USBUse) error {
	m := a.ct
	c := m.get(in.CT)
	if c == nil || c.pid() == 0 {
		return errors.New("the container is not running")
	}
	t, err := a.tunnel(in.Tunnel)
	if err != nil {
		return err
	}
	conn, num, err := borrowUSB(in.Info)
	if err != nil {
		t.Close()
		return err
	}
	b, ended := &borrowedCT{conn: conn}, make(chan struct{})
	m.mu.Lock()
	gone := m.list[in.CT] != c || c.state != proto.CTRunning
	if !gone {
		c.borrowed[in.Link] = b
	}
	m.mu.Unlock()
	go func() {
		proto.Pipe(conn, t)
		close(ended)
	}()
	if gone { // it ended meanwhile, and nobody would close the connection
		conn.Close()
		return errors.New("the container is not running")
	}
	port, err := waitBorrowed(num)
	if err == nil {
		err = usbForCT(usbDir(port))
	}
	if err == nil {
		m.mu.Lock()
		b.port = port
		m.mu.Unlock()
		c.usbMu.Lock()
		err = m.placeUSB(c)
		c.usbMu.Unlock()
	}
	if err != nil {
		conn.Close()
	}
	go func() {
		<-ended
		m.mu.Lock()
		delete(c.borrowed, in.Link)
		m.mu.Unlock()
		m.syncUSB(c)
	}()
	return err
}

// returnUSB ends the use of other machines' devices in all containers.
func (m *ctManager) returnUSB() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.list {
		for _, b := range c.borrowed {
			b.conn.Close()
		}
	}
}

// dropUSB ends the use of all devices, when the container has ended.
func (m *ctManager) dropUSB(c *container) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, b := range c.borrowed {
		b.conn.Close()
	}
	c.own = nil
}

// syncUSB follows devices that are plugged in again, and drivers that need a moment.
func (m *ctManager) syncUSB(c *container) {
	c.usbMu.Lock()
	defer c.usbMu.Unlock()
	if m.get(c.in.ID) != c || c.pid() == 0 {
		return
	}
	if err := m.placeUSB(c); err != nil {
		log.Printf("USB devices of container %s: %v", c.in.ID, err)
	}
}

const linkScript = `for n in $GONE; do [ ! -L "/dev/$n" ] || rm -f "/dev/$n"; done
for n in $LINKS; do case "$n" in */*) mkdir -p "/dev/${n%/*}";; esac; ln -sfn "/dev/orch-usb/$n" "/dev/$n" || exit 1; done`

// placeUSB makes the container's files match the devices that it has. The caller holds usbMu.
func (m *ctManager) placeUSB(c *container) error {
	m.mu.Lock()
	init := c.init
	own := slices.Clone(c.own)
	var ports []string
	for _, b := range c.borrowed {
		if b.port != "" {
			ports = append(ports, b.port)
		}
	}
	m.mu.Unlock()
	for _, p := range own {
		if usbKind(p.Port) == p.Kind {
			ports = append(ports, p.Port)
		}
	}
	want := map[string]usbNode{}
	for _, p := range ports {
		for n, d := range usbNodes(usbDir(p)) {
			want[n] = d
		}
	}
	root := c.file("usb")
	have := nodesIn(root)
	if len(want) == 0 && len(have) == 0 {
		return nil
	}
	if !isMounted(root) {
		return errors.New("stop the container and start it again, then it can have USB devices")
	}
	var gone, links []string
	for n, d := range have {
		if want[n] != d {
			if err := os.Remove(filepath.Join(root, n)); err != nil {
				return err
			}
			if _, ok := want[n]; !ok {
				gone = append(gone, n)
			}
		}
	}
	for n, d := range want {
		if have[n] == d {
			if init != c.linked {
				links = append(links, n)
			}
			continue
		}
		f := filepath.Join(root, n)
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			return err
		}
		if err := unix.Mknod(f, unix.S_IFCHR|0o600, int(unix.Mkdev(d.major, d.minor))); err != nil {
			return err
		}
		if err := os.Chmod(f, 0o666); err != nil { // also for the user of the desktop
			return err
		}
		if c.in.Config.Privileged { // the others have no list of devices that they may open
			if out, err := c.lxc("lxc-cgroup", "devices.allow", fmt.Sprintf("c %d:%d rwm", d.major, d.minor)).CombinedOutput(); err != nil {
				return fmt.Errorf("the container may not open the device: %s", strings.TrimSpace(string(out)))
			}
		}
		links = append(links, n)
	}
	if len(gone)+len(links) > 0 {
		c.linked = 0 // all of them again, should this fail
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if out, err := c.attach(ctx, []string{"GONE=" + strings.Join(gone, " "), "LINKS=" + strings.Join(links, " ")}, "/bin/sh", "-c", linkScript).CombinedOutput(); err != nil {
			return fmt.Errorf("the container did not take the device: %s", strings.TrimSpace(string(out)))
		}
	}
	c.linked = init
	return nil
}

// nodesIn lists the device files below a folder.
func nodesIn(root string) map[string]usbNode {
	out := map[string]usbNode{}
	filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		var st unix.Stat_t
		if err == nil && e.Type()&fs.ModeCharDevice != 0 && unix.Lstat(p, &st) == nil {
			n, _ := filepath.Rel(root, p)
			out[n] = usbNode{unix.Major(uint64(st.Rdev)), unix.Minor(uint64(st.Rdev))}
		}
		return nil
	})
	return out
}
