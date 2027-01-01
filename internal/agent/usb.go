package agent

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// A client's USB device in the VM has this in front of its position, which
// makes QEMU's own list of devices the only record of them.
const usbPrefix = "clientusb-"

var usbIDRE = regexp.MustCompile(`^([0-9]{1,3})-([0-9]{1,3}(?:\.[0-9]{1,3}){0,6})$`)

func (v *vmManager) usbAttached(q *qmp) []string {
	b, err := q.call("qom-list", obj{"path": "/machine/peripheral"})
	if err != nil {
		return nil
	}
	var l []struct{ Name string }
	json.Unmarshal(b, &l)
	var out []string
	for _, x := range l {
		if id, ok := strings.CutPrefix(x.Name, usbPrefix); ok {
			out = append(out, id)
		}
	}
	return out
}

func (v *vmManager) usb(id string, attach bool) error {
	q, err := v.conn()
	if err != nil {
		return err
	}
	defer v.poll()
	if !usbIDRE.MatchString(id) {
		return errors.New("unknown USB device")
	}
	if !attach {
		_, err := q.call("device_del", obj{"id": usbPrefix + id})
		return err
	}
	v.mu.Lock()
	var disks []string
	if v.cfg != nil {
		for _, d := range v.cfg.Disks {
			if d.Path != "" {
				disks = append(disks, d.Path)
			}
		}
	}
	v.mu.Unlock()
	dir := "/sys/bus/usb/devices/" + id
	if err := usbFree(dir, v.bootMAC, disks); err != nil {
		return err
	}
	m := usbIDRE.FindStringSubmatch(id)
	bus, _ := strconv.Atoi(m[1])
	hex := func(n string) int64 { x, _ := strconv.ParseInt(readFile(dir+"/"+n), 16, 32); return x }
	// Bound to its position and kind, it comes back by itself when it was pulled
	// for a moment, and another device in the same port stays with the client.
	if _, err := q.call("device_add", obj{"driver": "usb-host", "id": usbPrefix + id, "bus": "usb.0",
		"hostbus": bus, "hostport": m[2], "vendorid": hex("idVendor"), "productid": hex("idProduct")}); err != nil {
		return err
	}
	for range 30 {
		var on bool
		if b, err := q.call("qom-get", obj{"path": "/machine/peripheral/" + usbPrefix + id, "property": "attached"}); err == nil {
			json.Unmarshal(b, &on)
		}
		if on {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	q.call("device_del", obj{"id": usbPrefix + id})
	return errors.New("the client could not hand this device over")
}

// usbFree refuses devices that the client needs itself.
func usbFree(dir, bootMAC string, vmDisks []string) error {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return errors.New("this device is not plugged in any more")
	}
	if readFile(real+"/bDeviceClass") == "09" {
		return errors.New("a USB hub can't be given to the VM. Choose the devices behind it")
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
			if strings.EqualFold(readFile(p+"/address"), bootMAC) {
				return errors.New("the client is connected to this server through this adapter")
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
					return errors.New("the VM already has this drive, under Hardware")
				}
			}
			if err := checkFree("/dev/" + name); err != nil {
				return err
			}
			return filepath.SkipDir
		}
		return nil
	})
}
