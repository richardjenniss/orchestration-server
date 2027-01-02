package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
	"github.com/richardjenniss/orchestration-server/internal/winread"
)

// readRecord answers proto.CmdRecord.
func (a *Agent) readRecord(ctx context.Context, data []byte) (json.RawMessage, error) {
	var in proto.ReadRecord
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, proto.RecordTimeout)
	defer cancel()
	r, err := a.record(ctx, &in)
	if err != nil {
		return nil, errors.New("reading the drives took too long")
	}
	return json.Marshal(r)
}

// record collects what an asset record holds. Drives are only looked at while
// neither a VM nor a job uses them.
func (a *Agent) record(ctx context.Context, in *proto.ReadRecord) (*proto.Record, error) {
	r := &proto.Record{Hardware: collectHardware(ctx), Volumes: []proto.WinVolume{}, Windows: []proto.Windows{}, Notes: []string{}}
	a.gate.Lock()
	defer a.gate.Unlock()
	if a.vms.off() != nil {
		r.Notes = append(r.Notes, "A VM is running, so Windows and Linux were not read from the drives. Shut down all VMs to include it.")
		return r, nil
	}
	if a.jobs.busy() != nil {
		r.Notes = append(r.Notes, "A hardware test, a backup or a restore is running, so Windows and Linux were not read from the drives.")
		return r, nil
	}
	if a.san.busy() != nil {
		r.Notes = append(r.Notes, "The drives are exported over iSCSI, so Windows and Linux were not read from them.")
		return r, nil
	}
	r.DrivesRead = true
	blocks := recordBlocks(ctx)
	readDrives(ctx, r, blocks, in.Keys, winread.Read)
	readLinuxDrives(ctx, r, blocks)
	if len(r.Windows) == 0 && len(r.Notes) == 0 {
		r.Notes = append(r.Notes, "No Windows and no Linux was found. If this machine uses Intel RST or RAID, Linux may not see its drives.")
	}
	return r, ctx.Err()
}

// ---- hardware ----

type dmiRecord struct {
	kind int
	v    map[string]string
}

var (
	dmiTypeRE = regexp.MustCompile(`DMI type (\d+)`)
	dmiLineRE = regexp.MustCompile(`^\t([^\t:][^:]*):\s*(.*)$`)
	numberRE  = regexp.MustCompile(`\d+`)
	uuidRE    = regexp.MustCompile(`^[0-9A-Fa-f-]{36}$`)
	usDateRE  = regexp.MustCompile(`^(\d\d)/(\d\d)/(\d{4})$`)
)

func parseDMI(s string) (out []dmiRecord) {
	for _, blk := range strings.Split(s, "\n\n") {
		m := dmiTypeRE.FindStringSubmatch(blk)
		if m == nil {
			continue
		}
		r := dmiRecord{v: map[string]string{}}
		r.kind, _ = strconv.Atoi(m[1])
		for _, l := range strings.Split(blk, "\n") {
			if m := dmiLineRE.FindStringSubmatch(l); m != nil {
				r.v[strings.TrimSpace(m[1])] = strings.TrimSpace(m[2])
			}
		}
		out = append(out, r)
	}
	return out
}

func firstNumber(s string) int { n, _ := strconv.Atoi(numberRE.FindString(s)); return n }

func sizeMiB(s string) int {
	num, unit, _ := strings.Cut(strings.TrimSpace(s), " ")
	n, err := strconv.Atoi(num)
	if err != nil {
		return 0
	}
	switch strings.ToLower(unit) {
	case "kb":
		return n >> 10
	case "mb":
		return n
	case "gb":
		return n << 10
	case "tb":
		return n << 20
	}
	return 0
}

func output(ctx context.Context, name string, args ...string) string {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	b, _ := trace.Command(ctx, name, args...).Output()
	return string(b)
}

func collectHardware(ctx context.Context) proto.Hardware {
	h := hardwareFrom(parseDMI(output(ctx, "dmidecode")))
	if len(h.CPUs) == 0 { // some virtual machines leave this out
		model, _, cores, threads := parseCPU(readFile("/proc/cpuinfo"))
		h.CPUs = []proto.HWProcessor{{Name: cmp.Or(model, "Unknown processor"), Cores: cores, Threads: threads}}
	}
	h.Disks = recordDisks(recordBlocks(ctx))
	h.Ports = recordPorts(output(ctx, "ip", "-j", "addr"))
	addCards(&h, output(ctx, "lspci", "-Dvmm"))
	return h
}

func hardwareFrom(dmi []dmiRecord) proto.Hardware {
	all := func(kind int) (out []map[string]string) {
		for _, r := range dmi {
			if r.kind == kind {
				out = append(out, r.v)
			}
		}
		return
	}
	first := func(kind int) map[string]string {
		if l := all(kind); len(l) > 0 {
			return l[0]
		}
		return nil
	}
	clean := winread.Clean
	bios, sys, board, chassis := first(0), first(1), first(2), first(3)
	h := proto.Hardware{
		Manufacturer: cmp.Or(clean(sys["Manufacturer"]), clean(board["Manufacturer"])),
		Model:        cmp.Or(clean(sys["Product Name"]), clean(board["Product Name"])),
		Serial:       cmp.Or(clean(sys["Serial Number"]), clean(chassis["Serial Number"])),
		UUID:         clean(sys["UUID"]), Chassis: clean(chassis["Type"]), AssetTag: clean(chassis["Asset Tag"]),
		BIOS:  proto.HWFirmware{Vendor: clean(bios["Vendor"]), Version: clean(bios["Version"])},
		Board: proto.HWBoard{Vendor: clean(board["Manufacturer"]), Model: clean(board["Product Name"]), Serial: clean(board["Serial Number"])},
		CPUs:  []proto.HWProcessor{}, Memory: []proto.HWMemory{}, Disks: []proto.HWDisk{}, GPUs: []proto.HWCard{},
		Sound: []proto.HWCard{}, NetCards: []proto.HWCard{}, Controllers: []proto.HWCard{}, Ports: []proto.HWPort{},
	}
	if m := usDateRE.FindStringSubmatch(bios["Release Date"]); m != nil {
		h.BIOS.Date = m[3] + "-" + m[1] + "-" + m[2]
	}
	if !uuidRE.MatchString(h.UUID) || strings.Trim(h.UUID, "0-Ff") == "" {
		h.UUID = ""
	}
	for _, c := range all(4) {
		p := proto.HWProcessor{Name: clean(c["Version"]), Vendor: clean(c["Manufacturer"]), MHz: firstNumber(c["Max Speed"]),
			CurMHz: firstNumber(c["Current Speed"]), Cores: firstNumber(c["Core Count"]), Threads: firstNumber(c["Thread Count"])}
		if !strings.Contains(c["Status"], "Unpopulated") && p.Name != "" {
			h.CPUs = append(h.CPUs, p)
		}
	}
	for _, m := range all(17) {
		if n := sizeMiB(m["Size"]); n > 0 {
			speed := firstNumber(m["Configured Memory Speed"])
			if speed == 0 {
				speed = firstNumber(m["Speed"])
			}
			h.Memory = append(h.Memory, proto.HWMemory{MiB: n, Type: clean(m["Type"]), Form: clean(m["Form Factor"]), MTs: speed,
				Vendor: clean(m["Manufacturer"]), Part: clean(m["Part Number"]), Serial: clean(m["Serial Number"]), Slot: clean(m["Locator"])})
		}
	}
	return h
}

// block is a drive or a part of one, as lsblk lists it.
type block struct {
	Path     string  `json:"name"`
	Type     string  `json:"type"`
	Size     uint64  `json:"size"`
	FSType   string  `json:"fstype"`
	Label    string  `json:"label"`
	PartType string  `json:"parttype"`
	Model    string  `json:"model"`
	Serial   string  `json:"serial"`
	Tran     string  `json:"tran"`
	Rota     bool    `json:"rota"`
	Children []block `json:"children"`
}

// each calls f for the block itself and everything on it.
func (b block) each(f func(block)) {
	f(b)
	for _, c := range b.Children {
		c.each(f)
	}
}

var pseudoDriveRE = regexp.MustCompile(`/(zram|loop|nbd|fd|ram|sr)\d|boot\d$|rpmb$`)

// recordBlocks lists the client's own drives. USB drives come and go, so they
// don't belong in a record, and neither does the iPXE drive.
func recordBlocks(ctx context.Context) []block {
	return ownDrives([]byte(output(ctx, "lsblk", "-J", "-b", "-p", "-o", "NAME,TYPE,SIZE,FSTYPE,LABEL,PARTTYPE,MODEL,SERIAL,TRAN,ROTA")))
}

func ownDrives(b []byte) (out []block) {
	var in struct {
		Blockdevices []block `json:"blockdevices"`
	}
	json.Unmarshal(b, &in)
	for _, d := range in.Blockdevices {
		ipxe := false
		d.each(func(x block) { ipxe = ipxe || x.Label == "ORCH-IPXE" })
		if d.Type == "disk" && d.Size > 0 && d.Tran != "usb" && !ipxe && !pseudoDriveRE.MatchString(d.Path) {
			out = append(out, d)
		}
	}
	return out
}

func recordDisks(l []block) []proto.HWDisk {
	out := []proto.HWDisk{}
	for _, d := range l {
		x := proto.HWDisk{Name: filepath.Base(d.Path), Model: cmp.Or(winread.Clean(d.Model), "Unknown drive"), Serial: winread.Clean(d.Serial),
			MiB: int(d.Size >> 20), Bus: strings.ToUpper(d.Tran), Kind: "SSD"}
		if d.Rota {
			x.Kind = "HDD"
		}
		out = append(out, x)
	}
	return out
}

func recordPorts(ipJSON string) []proto.HWPort {
	var links []struct {
		Name   string `json:"ifname"`
		MAC    string `json:"address"`
		Perm   string `json:"permaddr"`
		Master string `json:"master"`
		Addrs  []struct {
			Scope string `json:"scope"`
			Local string `json:"local"`
		} `json:"addr_info"`
	}
	json.Unmarshal([]byte(ipJSON), &links)
	ips := map[string][]string{}
	for _, l := range links {
		for _, a := range l.Addrs {
			if a.Scope == "global" && a.Local != "" {
				ips[l.Name] = append(ips[l.Name], a.Local)
			}
		}
	}
	out := []proto.HWPort{}
	for _, l := range links {
		d := "/sys/class/net/" + l.Name
		if _, err := os.Stat(d + "/device"); err != nil {
			continue // bridges and other virtual adapters
		}
		p := proto.HWPort{Name: l.Name, MAC: cmp.Or(l.Perm, l.MAC), IPs: ips[l.Name]}
		if len(p.IPs) == 0 { // the address of the boot adapter is on its bridge
			p.IPs = ips[l.Master]
		}
		if _, err := os.Stat(d + "/wireless"); err == nil {
			p.WiFi = true
		}
		out = append(out, p)
	}
	return out
}

func addCards(h *proto.Hardware, lspci string) {
	macs := map[string]string{}
	for _, p := range h.Ports {
		if dev, err := filepath.EvalSymlinks("/sys/class/net/" + p.Name + "/device"); err == nil {
			for ; len(dev) > len("/sys/devices"); dev = filepath.Dir(dev) { // virtio sits below its PCI device
				macs[filepath.Base(dev)] = p.MAC
			}
		}
	}
	for _, blk := range strings.Split(lspci, "\n\n") {
		v := map[string]string{}
		for _, l := range strings.Split(blk, "\n") {
			if k, x, ok := strings.Cut(l, ":\t"); ok {
				v[k] = x
			}
		}
		c := proto.HWCard{Name: v["Device"], Vendor: v["Vendor"], Slot: v["Slot"], Class: v["Class"]}
		has := func(words ...string) bool {
			for _, w := range words {
				if strings.Contains(c.Class, w) {
					return true
				}
			}
			return false
		}
		switch {
		case has("VGA", "3D", "Display"):
			h.GPUs = append(h.GPUs, c)
		case has("Audio", "audio"):
			h.Sound = append(h.Sound, c)
		case has("Ethernet", "Network"):
			c.MAC = macs[c.Slot]
			h.NetCards = append(h.NetCards, c)
		case strings.Contains(strings.ToLower(c.Class), "controller"):
			h.Controllers = append(h.Controllers, c)
		}
	}
}

// ---- Windows on the drives ----

var partRoles = map[string]string{
	"e3c9e316-0b5c-4db8-817d-f92df00215ae": "Microsoft reserved",
	"de94bba4-06d1-4d40-a16a-bfd50179d6ac": "Windows recovery",
	"c12a7328-f81f-11d2-ba4b-00a0c93ec93b": "EFI system",
}

// windowsReader is winread.Read or ReadGuest.
type windowsReader func(root string) (proto.Windows, []string, error)

func readDrives(ctx context.Context, r *proto.Record, drives []block, keys []string, read windowsReader) {
	for _, d := range drives {
		d.each(func(p block) {
			role := partRoles[strings.ToLower(p.PartType)]
			if p.Type == "crypt" || role == "" && p.FSType != "ntfs" && p.FSType != "BitLocker" && p.FSType != "ReFS" {
				return
			}
			v := proto.WinVolume{Path: p.Path, FSType: p.FSType, MiB: int(p.Size >> 20), Label: p.Label, Role: role}
			if p.FSType == "ntfs" || p.FSType == "BitLocker" {
				if err := readVolume(ctx, r, &v, keys, read); err != nil {
					v.Role = cmp.Or(v.Role, "Unreadable")
					r.Notes = append(r.Notes, fmt.Sprintf("%s could not be read: %v", p.Path, err))
				}
			}
			r.Volumes = append(r.Volumes, v)
		})
	}
}

// readVolume mounts a volume for a moment. It goes through a loop device that
// is read-only, so the kernel itself refuses any write, and the drive stays
// usable for the VM afterwards.
func readVolume(ctx context.Context, r *proto.Record, v *proto.WinVolume, keys []string, read windowsReader) error {
	bg := context.WithoutCancel(ctx) // cleaning up has to work after a timeout too
	b, err := trace.Command(ctx, "losetup", "--read-only", "--find", "--show", "--", v.Path).Output()
	dev := strings.TrimSpace(string(b))
	if err != nil || dev == "" {
		return errors.New("the drive can't be opened")
	}
	defer run(bg, "losetup", "-d", dev)
	if v.FSType == "BitLocker" {
		info := readBitLocker(dev)
		v.KeyIDs = info.KeyIDs
		if info.ClearKey {
			// Protection is suspended, so any key might open it.
			keys = append([]string{"none"}, keys...)
			defer func() {
				if v.Locked {
					v.Suspended = true
					r.Notes = append(r.Notes, "BitLocker on "+v.Path+" is suspended or was not finished, and it can't be read in this state. In Windows, resume or finish BitLocker first.")
				}
			}()
		}
		name := "record-" + filepath.Base(v.Path)
		if !unlock(ctx, dev, name, keys) {
			v.Locked, v.Role = true, cmp.Or(v.Role, "Locked with BitLocker")
			return nil
		}
		defer run(bg, "cryptsetup", "close", name)
		dev = "/dev/mapper/" + name
	}
	dir, err := os.MkdirTemp("/run", "record-")
	if err != nil {
		return err
	}
	defer os.Remove(dir)
	err = run(ctx, "mount", "-t", "ntfs-3g", "-o", "ro", dev, dir)
	if err != nil {
		if run(ctx, "mount", "-t", "ntfs3", "-o", "ro", dev, dir) != nil {
			log.Print("reading ", v.Path, ": ", err)
			return errors.New("its file system is damaged or not known. Checking the drive in Windows with chkdsk may help")
		}
	}
	defer func() {
		if run(bg, "umount", dir) != nil {
			run(bg, "umount", "-l", dir)
		}
	}()
	kind := winread.Role(dir)
	if kind == "Windows" || v.Role == "" {
		v.Role = kind
	}
	var fs syscall.Statfs_t
	if syscall.Statfs(dir, &fs) == nil {
		v.FreeMiB = int(fs.Bavail * uint64(fs.Bsize) >> 20)
	}
	if !winread.IsSystem(dir) {
		return nil
	}
	w, notes, err := read(dir)
	r.Notes = append(r.Notes, notes...)
	if err != nil {
		return fmt.Errorf("the Windows registry on it is not readable: %w", err)
	}
	w.Volume = v.Path
	r.Windows = append(r.Windows, w)
	return nil
}

var notDigit = regexp.MustCompile(`\D`)

// bitlockerKey brings a recovery key into the form that cryptsetup expects.
// Anything else is taken as a password.
func bitlockerKey(s string) string {
	d := notDigit.ReplaceAllString(s, "")
	if len(d) != 48 {
		return strings.TrimSpace(s)
	}
	var l []string
	for i := 0; i < 48; i += 6 {
		l = append(l, d[i:i+6])
	}
	return strings.Join(l, "-")
}

// unlock opens a BitLocker volume with the first key that fits.
func unlock(ctx context.Context, dev, name string, keys []string) bool {
	return unlockVolume(ctx, dev, name, keys, false)
}

func unlockVolume(ctx context.Context, dev, name string, keys []string, write bool) bool {
	args := []string{"open", "--type", "bitlk", "--key-file", "-", dev, name}
	if !write {
		args = append(args, "--readonly")
	}
	for _, k := range keys {
		k = bitlockerKey(k)
		if k == "" || strings.ContainsAny(k, "\r\n") {
			continue
		}
		cmd := trace.Command(ctx, "cryptsetup", args...)
		cmd.Stdin = strings.NewReader(k)
		if cmd.Run() == nil {
			run(ctx, "udevadm", "settle", "--timeout=10")
			return true
		}
	}
	return false
}
