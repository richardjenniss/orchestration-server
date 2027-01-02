package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// leftOutFile lists the devices that only have a driver in modules which the
// image leaves out, in the form of modules.alias. See image/left-out-drivers.sh.
const leftOutFile = "/usr/local/share/orchestration/left-out-drivers"

// bare is a device without a driver.
type bare struct {
	proto.DriverFound
	dir     string   // in sysfs
	aliases []string // by which the kernel looks for a driver. A USB device has one per interface
	display bool
	vendor  string
}

// Parts of the mainboard, such as bridges and memory controllers, need no driver.
var driverless = []string{"0x05", "0x06", "0x08", "0x0b", "0x13"}

// bareDevices lists what has no driver. all are the devices of the inventory.
func bareDevices(sys string, all []proto.Device) []bare {
	var l []bare
	for _, d := range all {
		b := bare{DriverFound: proto.DriverFound{Bus: d.Bus, ID: d.ID, Class: d.Class, Name: d.Name}, dir: filepath.Join(sys, "bus", d.Bus, "devices", d.ID)}
		switch {
		case d.Driver != "" || d.Class == "Hub":
			continue
		case d.Bus == "pci":
			class := readFile(b.dir + "/class")
			if len(class) < 6 || slices.Contains(driverless, class[:4]) && class[:6] != "0x0c05" {
				continue
			}
			b.display, b.vendor = class[:4] == "0x03", readFile(b.dir+"/vendor")
			b.Windows = fmt.Sprintf(`PCI\VEN_%s&DEV_%s`, strings.ToUpper(strings.TrimPrefix(b.vendor, "0x")), strings.ToUpper(strings.TrimPrefix(readFile(b.dir+"/device"), "0x")))
			b.aliases = []string{readFile(b.dir + "/modalias")}
		case d.Bus == "usb":
			vid, pid, _ := strings.Cut(d.Kind, ":")
			b.Windows = fmt.Sprintf(`USB\VID_%s&PID_%s`, strings.ToUpper(vid), strings.ToUpper(pid))
			ifs, _ := filepath.Glob(b.dir + "/" + d.ID + ":*/modalias")
			for _, i := range ifs {
				b.aliases = append(b.aliases, readFile(i))
			}
		default:
			continue
		}
		l = append(l, b)
	}
	return l
}

// driver is what the device has by now.
func (b *bare) driver() string {
	l, _ := filepath.Glob(b.dir + "/driver")
	if b.Bus == "usb" {
		l, _ = filepath.Glob(b.dir + "/" + b.ID + ":*/driver")
	}
	for _, p := range l {
		if t, err := os.Readlink(p); err == nil {
			return filepath.Base(t)
		}
	}
	return ""
}

// leftOut finds the module for a device in the list of those that are not in the image.
func leftOut(list string, aliases []string) string {
	for s := range strings.Lines(list) {
		f := strings.Fields(s)
		if len(f) != 3 || f[0] != "alias" {
			continue
		}
		for _, a := range aliases {
			if ok, _ := path.Match(f[1], a); ok {
				return f[2]
			}
		}
	}
	return ""
}

func leftOutDetail(b *bare, module string) string {
	s := "Linux has the driver " + module + ", but the client's system leaves it out. "
	switch {
	case module == "nouveau":
		return s + "Its firmware is too large to load at every start. The client keeps the simple picture, and a VM can have the whole graphics card."
	case b.Bus == "usb":
		return s + "A VM can use the device anyway, with the driver of the system in it."
	}
	return s + "VMs, drives, sound and the wired network don't need it."
}

// graphicsBusy says why the driver of the graphics chip can't be changed now.
func (a *Agent) graphicsBusy() error {
	switch {
	case a.simple.Load():
		return errors.New("the driver of the graphics chip is turned off for this client, with \"Simple picture\" in its Boot menu")
	case len(a.vms.running()) > 0:
		return errors.New("a VM is running, and its picture would be lost. Shut down the VMs and search again, or restart the PC")
	case a.ct.onScreen() || a.term.status().Busy():
		return errors.New("the monitor is in use. Search again when it is free, or restart the PC")
	}
	return nil
}

// searchDrivers looks for a driver for each device without one, in the client's
// system and on the server, and loads what it finds.
func (a *Agent) searchDrivers(ctx context.Context) (json.RawMessage, error) {
	if !a.searching.TryLock() {
		return nil, errors.New("a search is running already")
	}
	defer a.searching.Unlock()
	out := []proto.DriverFound{}
	list, err := os.ReadFile(leftOutFile)
	complete := err == nil
	for _, b := range bareDevices("/sys", devices()) {
		if b.display && graphicsPacks[b.vendor] != "" {
			a.tryGraphics(ctx, &b)
		} else if mods := modulesFor(ctx, b.aliases); len(mods) > 0 {
			tryModules(ctx, &b, mods)
		} else if m := leftOut(string(list), b.aliases); m != "" {
			b.State, b.Driver, b.Detail = proto.DriverLeft, m, leftOutDetail(&b, m)
		} else {
			b.State, b.Detail = proto.DriverNone, "This version of Linux has no driver for it."
			if !complete {
				b.Detail = "The client's system has no driver for it."
			}
		}
		out = append(out, b.DriverFound)
	}
	if slices.ContainsFunc(out, func(d proto.DriverFound) bool { return d.State == proto.DriverLoaded }) {
		select { // the server saves what is there now
		case a.rescan <- struct{}{}:
		default:
		}
	}
	return json.Marshal(out)
}

// modulesFor asks for the modules in the client's system that fit.
func modulesFor(ctx context.Context, aliases []string) []string {
	var l []string
	for _, m := range aliases {
		if m == "" {
			continue
		}
		b, _ := exec.CommandContext(ctx, "modprobe", "-b", "-R", m).Output()
		for _, x := range strings.Fields(string(b)) {
			l = appendNew(l, x)
		}
	}
	return l
}

func tryModules(ctx context.Context, b *bare, mods []string) {
	var why string
	for _, m := range b.aliases {
		if m == "" {
			continue
		}
		mctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if out, err := trace.Command(mctx, "modprobe", "-b", m).CombinedOutput(); err != nil {
			why = cmp.Or(strings.TrimSpace(string(out)), err.Error())
		}
		cancel()
	}
	b.settle(ctx, strings.Join(mods, ", "), why)
}

// settle waits a moment for the driver to take the device, and notes the outcome.
func (b *bare) settle(ctx context.Context, mods, why string) {
	for range 12 {
		if b.Driver = b.driver(); b.Driver != "" || ctx.Err() != nil {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if b.Driver != "" {
		b.State = proto.DriverLoaded
		return
	}
	if why == "" {
		said, _ := trace.Command(ctx, "dmesg", "--level=emerg,alert,crit,err,warn").Output()
		why = kernelReason(string(said), b.ID)
	}
	b.State, b.Driver, b.Detail = proto.DriverFailed, mods, "The driver "+mods+" did not take the device."
	if why != "" {
		b.Detail = "The driver " + mods + " did not take the device: " + strings.TrimSuffix(why, ".") + "."
	}
}

// tryGraphics gets the driver from the server when it isn't here yet.
func (a *Agent) tryGraphics(ctx context.Context, b *bare) {
	select {
	case <-a.graphicsDone: // the attempt at the start
	default:
		b.State, b.Detail = proto.DriverLater, "The client still loads its graphics drivers. Search again in a minute."
		return
	}
	a.gate.Lock() // no VM starts meanwhile
	defer a.gate.Unlock()
	if err := a.graphicsBusy(); err != nil {
		b.State, b.Detail = proto.DriverLater, sentence(err.Error())
		return
	}
	pack := graphicsPacks[b.vendor]
	if !hasDriver(strings.Join(modulesFor(ctx, b.aliases), " ")) {
		if mounted(filepath.Join(graphicsDir, pack)) {
			b.State, b.Detail = proto.DriverNone, "The server's drivers for this maker don't know this chip. It may be newer than this version."
			return
		}
		if err := a.installGraphics(ctx, pack); err != nil {
			b.State, b.Detail = proto.DriverFailed, "The driver could not be loaded from the server: "+strings.TrimSuffix(err.Error(), ".")+"."
			return
		}
	}
	driverError.Store("")
	graphics(ctx, false)
	driverTried.Store(true)
	why, _ := driverError.Load().(string)
	os.WriteFile(filepath.Join(a.runDir, "graphics"), []byte(why), 0o600)
	b.settle(ctx, cmp.Or(strings.Join(modulesFor(ctx, b.aliases), ", "), pack), why)
}

func mounted(dir string) bool {
	return slices.ContainsFunc(strings.Split(readFile("/proc/self/mounts"), "\n"), func(l string) bool {
		f := strings.Fields(l)
		return len(f) > 1 && f[1] == dir
	})
}
