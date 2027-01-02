package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A client's USB device in the VM has this in front of its position, which
// makes QEMU's own list of devices the only record of them.
const usbPrefix = "clientusb-"

var usbIDRE = regexp.MustCompile(`^([0-9]{1,3})-([0-9]{1,3}(?:\.[0-9]{1,3}){0,6})$`)

func (v *vmManager) usbAttached(q *qmp) []string { return peripherals(q, usbPrefix) }

// peripherals lists the devices that were added to QEMU with this prefix in their names.
func peripherals(q *qmp, prefix string) []string {
	b, err := q.call(context.Background(), "qom-list", obj{"path": "/machine/peripheral"})
	if err != nil {
		return nil
	}
	var l []struct{ Name string }
	json.Unmarshal(b, &l)
	var out []string
	for _, x := range l {
		if id, ok := strings.CutPrefix(x.Name, prefix); ok {
			out = append(out, id)
		}
	}
	return out
}

func (v *vmManager) usb(ctx context.Context, id string, attach bool) error {
	q, err := v.conn()
	if err != nil {
		return err
	}
	defer v.poll()
	if !usbIDRE.MatchString(id) {
		return errors.New("unknown USB device")
	}
	if !attach {
		_, err := q.call(ctx, "device_del", obj{"id": usbPrefix + id})
		return err
	}
	if driverOf(usbDir(id)) == usbipHost {
		return errors.New("another client uses this device")
	}
	own := []string{v.bootMAC}
	if v.adapters != nil {
		own = v.adapters()
	}
	if err := usbFree(usbDir(id), own, v.drives()); err != nil {
		return err
	}
	return plugUSB(ctx, q, usbPrefix+id, id)
}

// plugUSB gives the device in a port to QEMU, which calls it name.
func plugUSB(ctx context.Context, q *qmp, name, port string) error {
	m, dir := usbIDRE.FindStringSubmatch(port), usbDir(port)
	if m == nil {
		return errors.New("unknown USB device")
	}
	bus, _ := strconv.Atoi(m[1])
	hex := func(n string) int64 { x, _ := strconv.ParseInt(readFile(dir+"/"+n), 16, 32); return x }
	// Bound to its position and kind, it comes back by itself when it was pulled
	// for a moment, and another device in the same port stays with the client.
	if _, err := q.call(ctx, "device_add", obj{"driver": "usb-host", "id": name, "bus": "usb.0",
		"hostbus": bus, "hostport": m[2], "vendorid": hex("idVendor"), "productid": hex("idProduct")}); err != nil {
		return err
	}
	for range 30 {
		var on bool
		if b, err := q.call(ctx, "qom-get", obj{"path": "/machine/peripheral/" + name, "property": "attached"}); err == nil {
			json.Unmarshal(b, &on)
		}
		if on {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	q.call(ctx, "device_del", obj{"id": name})
	return errors.New("the client could not hand this device over")
}

func usbDir(port string) string { return "/sys/bus/usb/devices/" + port }

// StartedFrom tells that this machine runs from the drive in a USB port.
func StartedFrom(port string) bool {
	for _, l := range strings.Split(readFile("/proc/self/mounts"), "\n") {
		if f := strings.Fields(l); len(f) > 1 && f[1] == "/run/live/medium" {
			sys, err := filepath.EvalSymlinks("/sys/class/block/" + filepath.Base(f[0]))
			return err == nil && strings.Contains(sys, "/"+port+"/")
		}
	}
	return false
}

// usbFree refuses devices that this machine needs itself: the adapters in macs,
// the iPXE drive, and drives in use.
func usbFree(dir string, macs, vmDisks []string) error {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return errors.New("this device is not plugged in any more")
	}
	if readFile(real+"/bDeviceClass") == "09" {
		return errors.New("a USB hub can't be given to the VM. Choose the devices behind it")
	}
	if sensorAt(real) {
		return errSensor
	}
	boot := map[string]bool{}
	for _, d := range disks() {
		boot[d.Name] = d.BootDrive
	}
	return filepath.WalkDir(real, func(p string, e fs.DirEntry, err error) error {
		if err != nil || !e.IsDir() {
			return nil
		}
		name := filepath.Base(p)
		switch filepath.Base(filepath.Dir(p)) {
		case "net":
			if slices.Contains(macs, strings.ToLower(readFile(p+"/address"))) {
				return errors.New("the client and the server are connected through this adapter")
			}
			if _, err := os.Stat(p + "/master"); err == nil {
				return errors.New("a network adapter of the VM uses this device")
			}
		case "block":
			if boot[name] {
				return errors.New("this is the client's iPXE drive")
			}
			for _, d := range vmDisks {
				if x, err := filepath.EvalSymlinks(d); err == nil && filepath.Base(x) == name {
					return errors.New("the VM already has this drive, under its Hardware")
				}
			}
			if err := checkFree(context.Background(), "/dev/"+name); err != nil {
				return err
			}
			return filepath.SkipDir
		}
		return nil
	})
}
