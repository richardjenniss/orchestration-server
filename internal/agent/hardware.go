package agent

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// devices lists everything on the PCI and USB buses, and a few things that
// are on neither, whether or not a VM could use them.
func devices() []proto.Device {
	out := []proto.Device{}
	for _, d := range pciDevices() {
		x := proto.Device{Bus: "pci", ID: d.slot, Class: d.class, Name: d.name}
		if l, err := os.Readlink("/sys/bus/pci/devices/" + d.slot + "/driver"); err == nil {
			x.Driver = filepath.Base(l)
		}
		out = append(out, x)
	}
	out = append(out, usbDevices("/sys/bus/usb/devices")...)
	for _, d := range blockDevices() {
		if d.Type == "rom" && !borrowed("/sys/class/block/"+d.Name) {
			out = append(out, proto.Device{Bus: "other", ID: d.Name, Class: "Optical drive", Name: strings.TrimSpace(d.Model)})
		}
	}
	if v := readFile("/sys/class/tpm/tpm0/tpm_version_major"); v != "" {
		out = append(out, proto.Device{Bus: "other", ID: "tpm0", Class: "Security chip (TPM)", Name: "TPM " + v})
	}
	ents, _ := os.ReadDir("/sys/class/power_supply")
	for _, e := range ents {
		d := "/sys/class/power_supply/" + e.Name() + "/"
		if readFile(d+"type") == "Battery" {
			out = append(out, proto.Device{Bus: "other", ID: e.Name(), Class: "Battery",
				Name: strings.TrimSpace(readFile(d+"manufacturer") + " " + readFile(d+"model_name"))})
		}
	}
	return out
}

// Classes of the USB standard. A device usually names them per interface.
var usbClasses = map[string]string{
	"01": "Audio", "02": "Communication", "03": "Input", "05": "Physical", "06": "Camera", "07": "Printer",
	"08": "Storage", "09": "Hub", "0a": "Communication", "0b": "Smart card reader", "0d": "Security", "0e": "Video",
	"0f": "Health", "10": "Audio and video", "dc": "Diagnostic", "e0": "Wireless", "ef": "Other", "fe": "Other", "ff": "Vendor specific",
}

// withMaker puts the maker's name before the product's, unless that has it already.
func withMaker(maker, product string) string {
	if strings.HasPrefix(strings.ToLower(product), strings.ToLower(maker)) {
		return product
	}
	return strings.TrimSpace(maker + " " + product)
}

func usbDevices(dir string) []proto.Device {
	out := []proto.Device{}
	names := usbNames()
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		d := filepath.Join(dir, e.Name())
		vid, pid := readFile(d+"/idVendor"), readFile(d+"/idProduct")
		if vid == "" || strings.HasPrefix(e.Name(), "usb") || borrowed(d) { // an interface, the root hub of a controller, or not ours
			continue
		}
		x := proto.Device{Bus: "usb", ID: e.Name(), Kind: vid + ":" + pid, Serial: strings.ToValidUTF8(readFile(d+"/serial"), "?"), Class: usbClasses[readFile(d+"/bDeviceClass")],
			Name: withMaker(readFile(d+"/manufacturer"), readFile(d+"/product"))}
		if readFile(d+"/product") == "" {
			if n := names[vid+":"+pid]; n != "" {
				x.Name = n
			}
		}
		if x.Name == "" {
			x.Name = "USB device " + vid + ":" + pid
		}
		var classes, drivers []string
		ifs, _ := filepath.Glob(d + "/" + e.Name() + ":*")
		for _, i := range ifs {
			classes = appendNew(classes, usbClasses[readFile(i+"/bInterfaceClass")])
			if l, err := os.Readlink(i + "/driver"); err == nil {
				drivers = appendNew(drivers, filepath.Base(l))
			}
		}
		if len(classes) > 0 && x.Class != "Hub" {
			x.Class = strings.Join(classes, ", ")
		}
		x.Driver = strings.Join(drivers, ", ")
		out = append(out, x)
	}
	return out
}

func appendNew(l []string, s string) []string {
	if s == "" {
		return l
	}
	for _, x := range l {
		if x == s {
			return l
		}
	}
	return append(l, s)
}

var lsusbRE = regexp.MustCompile(`ID ([0-9a-f]{4}:[0-9a-f]{4}) (.+)`)

// usbNames looks up devices that don't carry a name of their own.
func usbNames() map[string]string {
	out := map[string]string{}
	b, _ := exec.Command("lsusb").Output()
	for _, m := range lsusbRE.FindAllStringSubmatch(string(b), -1) {
		out[m[1]] = strings.TrimSpace(m[2])
	}
	return out
}

func memoryModules() []proto.MemoryModule {
	b, err := exec.Command("dmidecode", "-t", "17").Output()
	if err != nil {
		return []proto.MemoryModule{}
	}
	return parseMemory(string(b))
}

func parseMemory(s string) []proto.MemoryModule {
	out := []proto.MemoryModule{}
	for _, blk := range strings.Split(s, "\n\n") {
		if !strings.Contains(blk, "\nMemory Device\n") {
			continue
		}
		v := map[string]string{}
		for _, l := range strings.Split(blk, "\n") {
			if k, x, ok := strings.Cut(l, ":"); ok {
				x = strings.TrimSpace(x)
				switch x {
				case "Unknown", "Not Specified", "None", "Undefined":
					x = ""
				}
				v[strings.TrimSpace(k)] = x
			}
		}
		m := proto.MemoryModule{Slot: v["Locator"], Type: v["Type"], Maker: v["Manufacturer"], Part: v["Part Number"]}
		num, unit, _ := strings.Cut(v["Size"], " ")
		n, _ := strconv.ParseUint(num, 10, 64)
		m.SizeBytes = n << map[string]uint{"kB": 10, "KB": 10, "MB": 20, "GB": 30, "TB": 40}[unit]
		speed := v["Configured Memory Speed"]
		if speed == "" {
			speed = v["Speed"]
		}
		fmt.Sscan(speed, &m.SpeedMT)
		if m.SizeBytes == 0 {
			m = proto.MemoryModule{Slot: m.Slot}
		}
		out = append(out, m)
	}
	return out
}

// switchOnNICs turns every adapter on, because only then it can tell whether
// it has a cable.
func switchOnNICs(ctx context.Context) {
	for _, n := range physicalNICs() {
		d := "/sys/class/net/" + n.Name
		if flags, err := strconv.ParseInt(readFile(d+"/flags"), 0, 64); err == nil && flags&1 == 0 {
			os.WriteFile("/proc/sys/net/ipv6/conf/"+n.Name+"/disable_ipv6", []byte("1"), 0o644)
			run(ctx, "ip", "link", "set", n.Name, "up")
		}
	}
}

// rescan asks the buses for hardware that did not announce itself, such as a
// SATA drive on a port without hot-plug.
func rescan(ctx context.Context) {
	hosts, _ := filepath.Glob("/sys/class/scsi_host/host*/scan")
	for _, h := range hosts {
		os.WriteFile(h, []byte("- - -"), 0o200)
	}
	os.WriteFile("/sys/bus/pci/rescan", []byte("1"), 0o200)
	run(ctx, "udevadm", "settle", "--timeout=10")
	switchOnNICs(ctx)
}

// watchDevices sends on ch after hardware was plugged in or pulled. It reads
// the events that udev publishes once it has set up a device.
func watchDevices(ctx context.Context, ch chan<- struct{}) error {
	const udevGroup = 2
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, syscall.NETLINK_KOBJECT_UEVENT)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	if err := syscall.Bind(fd, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK, Groups: udevGroup}); err != nil {
		return err
	}
	syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_RCVBUF, 1<<20)
	tv := syscall.NsecToTimeval(int64(time.Second))
	if err := syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv); err != nil {
		return err
	}
	buf := make([]byte, 64<<10)
	for ctx.Err() == nil {
		n, _, err := syscall.Recvfrom(fd, buf, 0)
		switch err {
		case nil:
			if !hardwareEvent(buf[:n]) {
				continue
			}
		case syscall.EAGAIN, syscall.EINTR:
			continue
		case syscall.ENOBUFS: // some events were lost, so look
		default:
			return err
		}
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	return nil
}

// hardwareEvent reports whether a udev message is about a device that came or
// went. Virtual devices, such as the VM's network taps, don't count.
func hardwareEvent(b []byte) bool {
	const magic = 0xfeedcafe
	if len(b) < 24 || !bytes.HasPrefix(b, []byte("libudev\x00")) || binary.BigEndian.Uint32(b[8:]) != magic {
		return false
	}
	off := binary.NativeEndian.Uint32(b[16:])
	if int(off) > len(b) {
		return false
	}
	v := map[string]string{}
	for _, p := range strings.Split(string(b[off:]), "\x00") {
		if k, x, ok := strings.Cut(p, "="); ok {
			v[k] = x
		}
	}
	if strings.HasPrefix(v["DEVPATH"], "/devices/virtual/") {
		return false
	}
	switch v["SUBSYSTEM"] {
	case "block":
		return true // "change" covers a card put into a reader and a new partition table
	case "usb", "pci", "net", "power_supply", "nvme":
		return v["ACTION"] == "add" || v["ACTION"] == "remove"
	case "drm":
		return v["HOTPLUG"] == "1" // a monitor
	}
	return false
}
