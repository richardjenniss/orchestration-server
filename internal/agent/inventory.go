package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/richardjenniss/orchestration-server/internal/netrate"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/winread"
)

func CollectInventory(bootMAC string) proto.Inventory {
	dmi := func(n string) string { return readFile("/sys/class/dmi/id/" + n) }
	inv := proto.Inventory{Vendor: dmi("sys_vendor"), Product: dmi("product_name"), Serial: dmi("product_serial"),
		BIOS: strings.TrimSpace(dmi("bios_vendor") + " " + dmi("bios_version")), Firmware: "bios",
		MemoryBytes: meminfo()["MemTotal"], Disks: disks(), NICs: physicalNICs(), GPUs: []string{}, Cards: graphicsCards(), Monitors: monitors(), GraphicsProblem: graphicsProblem(),
		Board: strings.TrimSpace(dmi("board_vendor") + " " + dmi("board_name")), Modules: memoryModules(), Devices: devices(),
		WindowsKey: winread.FirmwareKey()}
	if _, err := os.Stat("/sys/firmware/efi"); err == nil {
		inv.Firmware = "uefi"
		inv.BootEntries = bootEntries()
	}
	inv.KVM = hasKVM()
	inv.CPU, inv.Sockets, inv.Cores, inv.Threads = parseCPU(readFile("/proc/cpuinfo"))
	for i := range inv.NICs {
		inv.NICs[i].Boot = inv.NICs[i].MAC == bootMAC
	}
	for _, d := range pciDevices() {
		if strings.Contains(d.class, "VGA") || strings.Contains(d.class, "3D controller") || strings.Contains(d.class, "Display") {
			inv.GPUs = append(inv.GPUs, d.name)
		}
	}
	return inv
}

func parseCPU(s string) (model string, sockets, cores, threads int) {
	phys, core := map[string]bool{}, map[string]bool{}
	for _, blk := range strings.Split(s, "\n\n") {
		v := map[string]string{}
		for _, l := range strings.Split(blk, "\n") {
			if k, x, ok := strings.Cut(l, ":"); ok {
				v[strings.TrimSpace(k)] = strings.TrimSpace(x)
			}
		}
		if _, ok := v["processor"]; !ok {
			continue
		}
		threads++
		model = v["model name"]
		phys[v["physical id"]] = true
		id := v["core id"]
		if id == "" {
			id = v["processor"]
		}
		core[v["physical id"]+"/"+id] = true
	}
	return model, len(phys), len(core), threads
}

type pciDev struct{ slot, class, name string }

var quoted = regexp.MustCompile(`"([^"]*)"`)

func pciDevices() []pciDev {
	out, err := exec.Command("lspci", "-Dmm").Output()
	if err != nil {
		return nil
	}
	return parsePCI(string(out))
}

func parsePCI(s string) []pciDev {
	var l []pciDev
	for _, line := range strings.Split(s, "\n") {
		slot, rest, ok := strings.Cut(line, " ")
		q := quoted.FindAllStringSubmatch(rest, -1)
		if ok && len(q) >= 3 {
			l = append(l, pciDev{slot: slot, class: q[0][1], name: q[1][1] + " " + q[2][1]})
		}
	}
	return l
}

func physicalNICs() []proto.NIC {
	names := map[string]string{}
	for _, d := range pciDevices() {
		names[d.slot] = d.name
	}
	out := []proto.NIC{}
	ents, _ := os.ReadDir("/sys/class/net")
	for _, e := range ents {
		d := "/sys/class/net/" + e.Name()
		dev, err := filepath.EvalSymlinks(d + "/device")
		if err != nil {
			continue
		}
		if _, err := os.Stat(d + "/wireless"); err == nil || borrowed(dev) {
			continue // Wi-Fi can't be bridged to a VM
		}
		n := proto.NIC{Name: e.Name(), MAC: readFile(d + "/address"), Carrier: readFile(d+"/carrier") == "1", Wake: canWake(e.Name())}
		fmt.Sscan(readFile(d+"/speed"), &n.SpeedMb)
		n.MaxMb = netrate.MaxSpeed(e.Name())
		if l, err := os.Readlink(d + "/device/driver"); err == nil {
			n.Driver = filepath.Base(l)
		}
		for p := dev; len(p) > len("/sys/devices"); p = filepath.Dir(p) {
			if x := names[filepath.Base(p)]; x != "" {
				n.Model = x
				break
			}
			if x := readFile(p + "/product"); x != "" { // USB adapter
				n.Model = strings.TrimSpace(readFile(p+"/manufacturer") + " " + x)
				break
			}
		}
		out = append(out, n)
	}
	return out
}

type lsblkDev struct {
	Name     string     `json:"name"`
	Type     string     `json:"type"`
	Size     uint64     `json:"size"`
	Model    string     `json:"model"`
	Serial   string     `json:"serial"`
	Tran     string     `json:"tran"`
	Rota     bool       `json:"rota"`
	FSType   string     `json:"fstype"`
	Label    string     `json:"label"`
	PTType   string     `json:"pttype"`
	PTUUID   string     `json:"ptuuid"`
	PartType string     `json:"parttype"`
	PartUUID string     `json:"partuuid"`
	Children []lsblkDev `json:"children"`
}

func blockDevices() []lsblkDev {
	out, err := exec.Command("lsblk", "-J", "-b", "-o", "NAME,TYPE,SIZE,MODEL,SERIAL,TRAN,ROTA,FSTYPE,LABEL,PTTYPE,PTUUID,PARTTYPE,PARTUUID").Output()
	if err != nil {
		return nil
	}
	return parseBlock(out)
}

func parseBlock(b []byte) []lsblkDev {
	var in struct {
		Blockdevices []lsblkDev `json:"blockdevices"`
	}
	json.Unmarshal(b, &in)
	return in.Blockdevices
}

func disks() []proto.Disk {
	// Block storage that a VM uses over the network is not a drive of this client.
	l := listDisks(slices.DeleteFunc(blockDevices(), func(d lsblkDev) bool {
		return fromNetwork(d.Name) || borrowed("/sys/class/block/"+d.Name) && borrowedDrives.port("/sys/class/block/"+d.Name) == ""
	}), stablePaths())
	for i := range l {
		sys, _ := filepath.EvalSymlinks("/sys/class/block/" + l[i].Name)
		l[i].BIOSBoot, l[i].BIOSDrive = biosBoot("/dev/"+l[i].Name, sys)
		l[i].Borrowed = borrowed(sys)
	}
	for _, d := range l {
		for i := range d.Partitions {
			if p := &d.Partitions[i]; p.FSType == "BitLocker" {
				p.BitLocker = readBitLocker("/dev/" + p.Name)
			}
		}
	}
	return l
}

func listDisks(in []lsblkDev, stable map[string]string) []proto.Disk {
	res := []proto.Disk{}
	path := func(name string) string {
		if p := stable[name]; p != "" {
			return p
		}
		return "/dev/" + name
	}
	for _, d := range in {
		if d.Type != "disk" || d.Size == 0 || strings.HasPrefix(d.Name, "zram") || strings.HasPrefix(d.Name, "nbd") || strings.HasPrefix(d.Name, "fd") {
			continue
		}
		x := proto.Disk{Name: d.Name, Path: path(d.Name), Model: strings.TrimSpace(d.Model), Serial: d.Serial,
			SizeBytes: d.Size, Transport: d.Tran, Rotational: d.Rota, BootDrive: d.Label == "ORCH-IPXE", Partitions: []proto.Partition{},
			Table: d.PTType, TableID: strings.ToLower(d.PTUUID)}
		parts := d.Children
		if len(parts) == 0 && d.FSType != "" {
			parts = []lsblkDev{d} // a file system without a partition table
		}
		for _, p := range parts {
			x.BootDrive = x.BootDrive || p.Label == "ORCH-IPXE"
			x.Partitions = append(x.Partitions, proto.Partition{Name: p.Name, Path: path(p.Name), SizeBytes: p.Size, FSType: p.FSType, Label: p.Label,
				Type: strings.ToLower(p.PartType), ID: strings.ToLower(p.PartUUID)})
		}
		res = append(res, x)
	}
	return res
}

// stablePaths maps sda to a name that survives a change of device order.
func stablePaths() map[string]string {
	out := map[string]string{}
	for _, dir := range []string{"/dev/disk/by-id", "/dev/disk/by-path"} {
		ents, _ := os.ReadDir(dir)
		var names []string
		for _, e := range ents {
			names = append(names, e.Name())
		}
		// Names with model and serial number read better than bare numbers.
		num := func(s string) bool {
			return strings.HasPrefix(s, "wwn-") || strings.HasPrefix(s, "nvme-eui.") || strings.HasPrefix(s, "nvme-nvme.")
		}
		sort.SliceStable(names, func(i, j int) bool { return !num(names[i]) && num(names[j]) })
		for _, n := range names {
			p := filepath.Join(dir, n)
			if dev, err := filepath.EvalSymlinks(p); err == nil {
				if b := filepath.Base(dev); out[b] == "" {
					out[b] = p
				}
			}
		}
	}
	return out
}

// hasKVM reports whether the processor can run VMs at full speed.
func hasKVM() bool {
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return false
	}
	f.Close()
	return true
}
