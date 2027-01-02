package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// USB devices that another machine uses. The kernel's own USB/IP does the work
// on both sides: usbip-host gives a device away, and vhci-hcd is a USB controller
// whose ports are connected to such devices. Each side gets one end of a socket
// pair, and the other end goes through the encrypted connection to the server.

const (
	usbipHost = "usbip-host"
	usbDriver = "/sys/bus/usb/drivers/" + usbipHost + "/"
	vhciDir   = "/sys/devices/platform/vhci_hcd.0/"

	// borrowedPrefix is before the link's ID in QEMU's name of a device from another machine.
	borrowedPrefix = "borrowed-"
)

// borrowed tells that a device, by its path in /sys, belongs to another machine.
func borrowed(sys string) bool {
	p, err := filepath.EvalSymlinks(sys)
	return err == nil && strings.Contains(p, "/vhci_hcd")
}

func driverOf(dir string) string {
	l, err := os.Readlink(dir + "/driver")
	if err != nil {
		return ""
	}
	return filepath.Base(l)
}

func modprobe(ctx context.Context, name string) error {
	if out, err := trace.Plain(ctx, "modprobe", name).CombinedOutput(); err != nil {
		return fmt.Errorf("could not load %s: %s", name, strings.TrimSpace(string(out)))
	}
	return nil
}

func writeSys(path, v string) error { return os.WriteFile(path, []byte(v), 0o200) }

// kernelSocket makes a socket pair: f is for the kernel, c for this program.
func kernelSocket() (c net.Conn, f *os.File, err error) {
	p, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	mine := os.NewFile(uintptr(p[0]), "usb")
	defer mine.Close()
	f = os.NewFile(uintptr(p[1]), "usb")
	if c, err = net.FileConn(mine); err != nil {
		f.Close()
		return nil, nil, err
	}
	return c, f, nil
}

// waitFor looks every 100 ms.
func waitFor(d time.Duration, f func() bool) bool {
	for end := time.Now().Add(d); ; time.Sleep(100 * time.Millisecond) {
		if f() {
			return true
		}
		if time.Now().After(end) {
			return false
		}
	}
}

// Lender gives USB devices of this machine away.
type Lender struct {
	mu sync.Mutex
	m  map[string]*lent // by port
}

type lent struct {
	net.Conn
	once sync.Once
	back func()
	done chan struct{}
}

// Close also gives the device back to this machine.
func (l *lent) Close() error {
	err := l.Conn.Close()
	l.once.Do(func() { l.back(); close(l.done) })
	<-l.done
	return err
}

// Share takes the device in a port away from this machine, unless it needs the
// device itself. The connection carries USB/IP until it is closed or the
// device is pulled out.
func (l *Lender) Share(port, kind string, macs, drives []string) (net.Conn, *proto.USBInfo, error) {
	dir := usbDir(port)
	if !usbIDRE.MatchString(port) {
		return nil, nil, errors.New("unknown USB device")
	}
	if readFile(dir+"/idVendor")+":"+readFile(dir+"/idProduct") != kind || borrowed(dir) {
		return nil, nil, errors.New("this device is not plugged in any more")
	}
	l.mu.Lock()
	if l.m == nil {
		l.m = map[string]*lent{}
	}
	old := l.m[port]
	l.mu.Unlock()
	if old != nil { // the server only asks when nobody uses it
		old.Close()
	}
	if driverOf(dir) == usbipHost { // this program ended while it was given away
		takeBack(port)
	}
	if err := usbFree(dir, macs, drives); err != nil {
		return nil, nil, err
	}
	if err := freeBlocks(context.Background(), dir); err != nil {
		return nil, nil, err
	}
	if err := modprobe(context.Background(), usbipHost); err != nil {
		return nil, nil, err
	}
	c, f, err := kernelSocket()
	if err != nil {
		return nil, nil, err
	}
	defer f.Close() // the kernel has its own reference
	x := &lent{Conn: c, done: make(chan struct{}), back: func() {
		// The kernel resets the device when the connection ends.
		waitFor(5*time.Second, func() bool { s := readFile(dir + "/usbip_status"); return s == "1" || s == "" })
		l.mu.Lock()
		delete(l.m, port)
		l.mu.Unlock()
		if !takeBack(port) {
			go l.watchPort(port)
		}
	}}
	fail := func(err error) (net.Conn, *proto.USBInfo, error) {
		x.Close()
		return nil, nil, fmt.Errorf("this device can't be handed over: %w", err)
	}
	l.mu.Lock()
	l.m[port] = x
	l.mu.Unlock()
	if driverOf(dir) != "" {
		if err := writeSys(dir+"/driver/unbind", port); err != nil {
			return fail(err)
		}
	}
	if err := writeSys(usbDriver+"match_busid", "add "+port); err != nil {
		return fail(err)
	}
	if err := writeSys(usbDriver+"bind", port); err != nil {
		return fail(err)
	}
	info := &proto.USBInfo{Speed: usbSpeed(readFile(dir + "/speed"))}
	var bus, dev uint32
	fmt.Sscan(readFile(dir+"/busnum"), &bus)
	fmt.Sscan(readFile(dir+"/devnum"), &dev)
	if info.ID = bus<<16 | dev; info.Speed == 0 || dev == 0 {
		return fail(errors.New("its speed is not known"))
	}
	if err := writeSys(dir+"/usbip_sockfd", fmt.Sprint(f.Fd())); err != nil {
		return fail(err)
	}
	return x, info, nil
}

// closeAll ends everything that is given away.
func (l *Lender) closeAll() {
	l.mu.Lock()
	var all []*lent
	for _, x := range l.m {
		all = append(all, x)
	}
	l.mu.Unlock()
	for _, x := range all {
		x.Close()
	}
}

// takeBack lets this machine's own drivers have the device again. It reports
// false when the device is not there.
func takeBack(port string) bool {
	dir := usbDir(port)
	if _, err := os.Stat(dir); err != nil {
		return false
	}
	if driverOf(dir) == usbipHost {
		writeSys(usbDriver+"unbind", port)
	}
	writeSys(usbDriver+"match_busid", "del "+port)
	if writeSys(usbDriver+"rebind", port) != nil && driverOf(dir) == "" {
		writeSys("/sys/bus/usb/drivers/usb/bind", port)
	}
	return true
}

// TakeBackUSB is for the start of a program that may have been stopped while
// devices were given away.
func TakeBackUSB() {
	l, _ := filepath.Glob(usbDriver + "[0-9]*-*")
	for _, d := range l {
		takeBack(filepath.Base(d))
	}
}

// watchPort follows a port whose device was pulled out while it was given away.
// The kernel would give away the next device in that port too, and it has no
// way to change that before one is there.
func (l *Lender) watchPort(port string) {
	for {
		time.Sleep(time.Second)
		l.mu.Lock()
		again := l.m[port] != nil
		l.mu.Unlock()
		if again {
			return
		}
		if d := driverOf(usbDir(port)); d == usbipHost && takeBack(port) {
			return
		}
	}
}

// freeBlocks refuses drives with a volume group or the like on them, which
// don't show up as mounted.
func freeBlocks(ctx context.Context, dir string) error {
	l, _ := filepath.Glob(dir + "/*/host*/target*/*/block/*")
	for _, b := range l {
		out, _ := trace.Plain(ctx, "lsblk", "-n", "-r", "-o", "TYPE", "/dev/"+filepath.Base(b)).Output()
		for _, t := range strings.Fields(string(out)) {
			if t != "disk" && t != "part" && t != "rom" {
				return fmt.Errorf("drive %s is in use on the machine it is plugged into", filepath.Base(b))
			}
		}
	}
	return nil
}

// usbSpeed turns the speed in /sys into the kernel's own number for it.
func usbSpeed(s string) int {
	switch s {
	case "1.5":
		return 1
	case "12":
		return 2
	case "480":
		return 3
	case "":
		return 0
	}
	if n, err := strconv.Atoi(s); err == nil && n >= 5000 {
		return 5
	}
	return 0
}

// vhciPort is a line of vhci-hcd's status files.
type vhciPort struct {
	num    int
	super  bool
	free   bool
	device string // position of the device that is connected, such as 5-1
}

func parseVHCI(s string) []vhciPort {
	var l []vhciPort
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 7 || f[0] != "hs" && f[0] != "ss" {
			continue
		}
		n, err := strconv.Atoi(f[1])
		if err != nil {
			continue
		}
		p := vhciPort{num: n, super: f[0] == "ss", free: f[2] == "004"}
		if f[2] == "006" && f[6] != "0-0" {
			p.device = f[6]
		}
		l = append(l, p)
	}
	return l
}

func vhciPorts() []vhciPort {
	var l []vhciPort
	files, _ := filepath.Glob(vhciDir + "status*")
	for _, f := range files {
		l = append(l, parseVHCI(readFile(f))...)
	}
	return l
}

var vhciMu sync.Mutex // one new connection at a time

// borrowUSB connects a device of another machine to this one. The caller moves
// the data between the connection and the other machine, and then
// waitBorrowed tells where the device is.
func borrowUSB(info proto.USBInfo) (net.Conn, int, error) {
	if err := modprobe(context.Background(), "vhci-hcd"); err != nil {
		return nil, 0, err
	}
	vhciMu.Lock()
	defer vhciMu.Unlock()
	c, f, err := kernelSocket()
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	for _, p := range vhciPorts() {
		if !p.free || p.super != (info.Speed >= 5) {
			continue
		}
		err := writeSys(vhciDir+"attach", fmt.Sprintf("%d %d %d %d", p.num, f.Fd(), info.ID, info.Speed))
		if errors.Is(err, unix.EBUSY) {
			continue
		}
		if err != nil {
			c.Close()
			return nil, 0, err
		}
		return c, p.num, nil
	}
	c.Close()
	return nil, 0, errors.New("this client has too many devices of other machines already")
}

func waitBorrowed(num int) (string, error) {
	pos := ""
	if !waitFor(10*time.Second, func() bool {
		for _, p := range vhciPorts() {
			if p.num == num && p.device != "" && driverOf(usbDir(p.device)) != "" {
				pos = p.device
			}
		}
		return pos != ""
	}) {
		return "", errors.New("the device did not answer over the network")
	}
	return pos, nil
}

// ---- commands of the server ----

// lentUSB is what this client has for others.
type lentUSB struct {
	Lender
	prints sync.Map // running printer connections
}

// tunnel opens a connection that the server expects.
func (a *Agent) tunnel(id string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ws, err := a.dial(ctx, "/agent/tunnel?id="+url.QueryEscape(id))
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(-1)
	return websocket.NetConn(context.Background(), ws, websocket.MessageBinary), nil
}

func (a *Agent) shareUSB(ctx context.Context, data []byte) (json.RawMessage, error) {
	var in proto.USBShare
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, err
	}
	a.gate.Lock() // no job or VM starts to use it meanwhile
	c, info, err := a.lend(&in)
	a.gate.Unlock()
	if err != nil {
		return nil, err
	}
	t, err := a.tunnel(in.Tunnel)
	if err != nil {
		c.Close()
		return nil, err
	}
	go proto.Pipe(c, t)
	return json.Marshal(info)
}

// takenDrives are the drives that running VMs, a job or shares have.
func (a *Agent) takenDrives() []string {
	l := append(a.vms.drives(), a.shares.drives()...)
	if st := a.jobs.status(); st.Running() {
		l = append(l, st.Drives...)
	}
	return l
}

func (a *Agent) lend(in *proto.USBShare) (net.Conn, *proto.USBInfo, error) {
	if a.vms.hasUSB(in.Port) {
		return nil, nil, errors.New("a VM of the client it is plugged into has it")
	}
	if name := a.ct.usbHolder(in.Port); name != "" {
		return nil, nil, fmt.Errorf("the container %s on the client it is plugged into has it", name)
	}
	if l, _ := filepath.Glob(usbDir(in.Port) + "/*/host*/target*/*/block/*"); len(l) > 0 {
		if err := errors.Join(a.jobs.busy(), a.san.busy()); err != nil {
			return nil, nil, err
		}
	}
	return a.lent.Share(in.Port, in.Kind, []string{a.boot.MAC}, a.takenDrives())
}

// useUSB gives a device of another machine to the running VM.
func (a *Agent) useUSB(ctx context.Context, in *proto.USBUse) error {
	if in.CT != "" {
		return a.useUSBInCT(in)
	}
	if in.Own {
		t, err := a.tunnel(in.Tunnel)
		if err != nil {
			return err
		}
		_, err = a.borrowDrive(in.Link, in.Info, t)
		return err
	}
	v, err := a.vms.get(in.VM)
	if err != nil {
		return err
	}
	q, err := v.conn()
	if err != nil {
		return err
	}
	t, err := a.tunnel(in.Tunnel)
	if err != nil {
		return err
	}
	c, num, err := borrowUSB(in.Info)
	if err != nil {
		t.Close()
		return err
	}
	name, ended := borrowedPrefix+in.Link, make(chan struct{})
	v.mu.Lock()
	v.borrowed[in.Link] = c
	v.mu.Unlock()
	go func() {
		proto.Pipe(c, t)
		close(ended)
	}()
	pos, err := waitBorrowed(num)
	if err == nil {
		err = plugUSB(ctx, q, name, pos)
	}
	if err != nil {
		c.Close()
	}
	go func() {
		<-ended
		q.call(ctx, "device_del", obj{"id": name}) // an error means that the VM is gone
		v.mu.Lock()
		delete(v.borrowed, in.Link)
		v.mu.Unlock()
	}()
	return err
}

// endUSB ends every connection of this client's USB devices with other machines.
func (a *Agent) endUSB() {
	for _, v := range a.vms.all() {
		v.returnUSB()
	}
	a.ct.returnUSB()
	borrowedDrives.closeAll()
	a.lent.prints.Range(func(k, _ any) bool { k.(net.Conn).Close(); return true })
	a.lent.closeAll()
}

// returnUSB ends the use of other machines' devices.
func (v *vmManager) returnUSB() {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, c := range v.borrowed {
		c.Close()
	}
}

// dropStaleUSB removes devices whose connection ended with an earlier run of this program.
func (v *vmManager) dropStaleUSB(q *qmp) {
	for _, id := range peripherals(q, borrowedPrefix) {
		v.mu.Lock()
		c := v.borrowed[id]
		v.mu.Unlock()
		if c == nil {
			q.call(context.Background(), "device_del", obj{"id": borrowedPrefix + id})
		}
	}
}

// drives are the local ones that the running VM has.
func (v *vmManager) drives() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	var l []string
	if v.cfg != nil {
		for _, d := range v.cfg.Disks {
			if d.Path != "" {
				l = append(l, d.Path)
			}
		}
	}
	return l
}
