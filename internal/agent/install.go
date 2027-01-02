package agent

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
	"github.com/richardjenniss/orchestration-server/internal/unzip"
)

// An installation runs Windows Setup in a temporary VM that gets one of the
// client's drives. Setup's first part only copies files, so nothing in it
// depends on the machine, and it needs no drivers for the real one. When Setup
// restarts, QEMU ends, and the client itself starts from that drive.
type installation struct {
	proto.InstallStatus
	Disk     string `json:"disk"`
	Firmware string `json:"firmware"`
	VMD      string `json:"vmd,omitempty"` // the Intel controller that the drive is behind
	Linux    bool   `json:"linux,omitempty"`

	// The VM's own disk that it installs on, instead of Disk.
	Target *proto.VMDisk     `json:"target,omitempty"`
	Source *proto.DiskSource `json:"source,omitempty"`
}

func (v *vmManager) installStatus() *proto.InstallStatus {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.inst == nil {
		return nil
	}
	st := v.inst.InstallStatus
	return &st
}

func (v *vmManager) setInstall(i *installation) {
	v.mu.Lock()
	v.inst = i
	v.mu.Unlock()
	if i == nil {
		os.Remove(v.file("install.json"))
		v.removeAnswers()
		return
	}
	b, _ := json.Marshal(i)
	if err := os.WriteFile(v.file("install.json"), b, 0o600); err != nil {
		log.Print("install: ", err)
	}
}

// loadInstall picks up the state after the agent restarted.
func (v *vmManager) loadInstall() {
	b, err := os.ReadFile(v.file("install.json"))
	var i installation
	if err == nil && json.Unmarshal(b, &i) == nil {
		v.mu.Lock()
		v.inst = &i
		v.mu.Unlock()
	}
}

// fetchWinAgent gets the program that goes on the CD with the answer file.
func (a *Agent) fetchWinAgent() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+a.boot.Server+"/winagent/program", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.boot.Token)
	r, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return fmt.Errorf("the server answered %s", r.Status)
	}
	f, err := os.Create(a.vm.file(proto.WinAgentFile))
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r.Body)
	return errors.Join(err, f.Close())
}

func (v *vmManager) removeAnswers() {
	for _, n := range []string{"answer.iso", "answer2.iso", "answer", "drivers"} {
		os.RemoveAll(v.file(n)) // they hold passwords, and take up memory
	}
}

// fetchDrivers gets the drivers for an installation from the server and
// unpacks them. They go on the CD with the answer file.
func (a *Agent) fetchDrivers(query string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	fail := func(err error) error { return fmt.Errorf("the drivers could not be loaded from the server: %w", err) }
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+a.boot.Server+"/agent/drivers?"+query, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.boot.Token)
	r, err := a.http.Do(req)
	if err != nil {
		return fail(err)
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(r.Body, 500))
		return errors.New(strings.TrimSpace(string(b)))
	}
	file := a.vm.file("drivers.zip")
	defer os.Remove(file)
	f, err := os.Create(file)
	if err != nil {
		return err
	}
	// Everything is in memory here: the zip file, what is in it, and the CD.
	room := int64(meminfo()["MemAvailable"]) / 4
	n, err := io.Copy(f, io.LimitReader(r.Body, room+1))
	if err = errors.Join(err, f.Close()); err != nil {
		return fail(err)
	}
	if n > room {
		return errDriverRoom
	}
	dir := a.vm.file("drivers")
	os.RemoveAll(dir)
	if err := unzip.File(file, dir, room); err != nil {
		os.RemoveAll(dir)
		if errors.Is(err, unzip.ErrRoom) {
			return errDriverRoom
		}
		return fail(err)
	}
	return nil
}

var errDriverRoom = errors.New("the chosen drivers are too large for this client's memory. Choose fewer")

// makeAnswers writes the CD with the answer file and what goes with it.
func (v *vmManager) makeAnswers(ctx context.Context, name string) error {
	if err := run(ctx, "genisoimage", "-quiet", "-J", "-joliet-long", "-r", "-V", "ANSWERS", "-o", v.file(name), v.file("answer")); err != nil {
		return err
	}
	return os.Chmod(v.file(name), 0o600)
}

// continueInstall ends the pause before the drive is erased. Setup waits for a
// file on the CD, which also has the drivers that were chosen meanwhile.
func (v *vmManager) continueInstall(ctx context.Context, in *proto.InstallContinue) error {
	v.op.Lock()
	defer v.op.Unlock()
	v.mu.Lock()
	i := v.inst
	v.mu.Unlock()
	if i == nil || i.ID != in.ID || i.State != proto.InstallRunning {
		return errors.New("this installation is not running any more")
	}
	dir := v.file("answer")
	if _, err := os.Stat(dir); err != nil {
		return errors.New("this installation is not paused")
	}
	if i.VMD != "" && !slices.Contains(in.VMD, i.VMD) {
		return vmdError(i.VMD)
	}
	q, err := v.conn()
	if err != nil {
		return err
	}
	if in.Drivers {
		to := filepath.Join(dir, proto.DriverDir, "more")
		os.RemoveAll(to)
		if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
			return err
		}
		if err := os.Rename(v.file("drivers"), to); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(dir, proto.ContinueFile), []byte("go\r\n"), 0o600); err != nil {
		return err
	}
	if err := v.makeAnswers(ctx, "answer2.iso"); err != nil {
		return err
	}
	for _, c := range []struct {
		name string
		args obj
	}{
		{"blockdev-open-tray", obj{"id": answersID, "force": true}},
		{"blockdev-remove-medium", obj{"id": answersID}},
		{"blockdev-add", fileNode(answersID+"m", "raw", v.file("answer2.iso"), true)},
		{"blockdev-insert-medium", obj{"id": answersID, "node-name": answersID + "m"}},
		{"blockdev-close-tray", obj{"id": answersID}},
	} {
		if _, err := q.call(ctx, c.name, c.args); err != nil {
			return fmt.Errorf("the CD could not be changed: %w", err)
		}
	}
	q.call(ctx, "blockdev-del", obj{"node-name": answersID + "n"})
	os.RemoveAll(dir)
	os.Remove(v.file("answer.iso"))
	return nil
}

func vmdError(id string) error {
	return fmt.Errorf("this drive is behind Intel VMD (also called RST or RAID mode, device 8086:%s), and the chosen drivers don't include one for it. Add Intel's RST or VMD driver, or turn VMD off in the BIOS setup of the client and restart it", id)
}

func (v *vmManager) prepareInstall(ctx context.Context, in *proto.StartVM) error {
	if in.Install.Target != "" {
		i := slices.IndexFunc(in.Config.Disks, func(d proto.VMDisk) bool { return d.ID == in.Install.Target && !d.CDROM })
		if i < 0 {
			return errors.New("the VM does not have the disk to install on")
		}
		n := &installation{Firmware: in.Config.Firmware, Linux: in.Install.Linux != nil, Target: &in.Config.Disks[i], Source: in.Sources[in.Install.Target]}
		n.ID, n.State = in.Install.ID, proto.InstallRunning
		if !n.Linux {
			if err := v.writeAnswers(ctx, in.Install); err != nil {
				return err
			}
		}
		v.setInstall(n)
		return nil
	}
	i := slices.IndexFunc(in.Config.Disks, func(d proto.VMDisk) bool { return d.Kind == proto.DiskDrive })
	if i < 0 || !slices.ContainsFunc(in.Config.Disks, func(d proto.VMDisk) bool { return d.CDROM && !d.Empty() }) {
		return errors.New("an installation needs one drive and an ISO")
	}
	d := &in.Config.Disks[i]
	real, err := filepath.EvalSymlinks(d.Path)
	if err != nil {
		return err
	}
	name := filepath.Base(real)
	sys, _ := filepath.EvalSymlinks("/sys/class/block/" + name)
	vmd := behindVMD(sys)
	if vmd != "" && !in.Install.Pause && !slices.Contains(in.Install.VMD, vmd) {
		return vmdError(vmd)
	}
	if n := counter(sys + "/size"); n*512 < 32<<30 {
		return errors.New("Windows needs a drive of at least 32 GB")
	}
	if counter(sys+"/queue/logical_block_size") == 4096 {
		d.Bus = "nvme"
	}
	if err := v.writeAnswers(ctx, in.Install); err != nil {
		return err
	}
	n := &installation{Disk: d.Path, Firmware: in.Config.Firmware, VMD: vmd}
	n.ID, n.State = in.Install.ID, proto.InstallRunning
	if n.Firmware == "bios" {
		n.BIOSDrive = biosDrive(ctx, real, sys)
	}
	v.setInstall(n)
	return nil
}

// writeAnswers makes the CD for Windows Setup.
func (v *vmManager) writeAnswers(ctx context.Context, in *proto.Install) error {
	dir := v.file("answer")
	os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if !in.Pause {
		defer os.RemoveAll(dir) // it holds passwords
	}
	if err := os.WriteFile(filepath.Join(dir, "autounattend.xml"), in.Answer, 0o600); err != nil {
		return err
	}
	if in.WinAgent {
		if err := os.Rename(v.file(proto.WinAgentFile), filepath.Join(dir, proto.WinAgentFile)); err != nil {
			return err
		}
	}
	if in.Drivers {
		if err := os.Rename(v.file("drivers"), filepath.Join(dir, proto.DriverDir)); err != nil {
			return err
		}
	}
	return v.makeAnswers(ctx, "answer.iso")
}

// behindVMD returns the PCI device ID of the Intel VMD controller that a drive
// is connected to, or nothing.
func behindVMD(sys string) string {
	for p := sys; len(p) > len("/sys/devices"); p = filepath.Dir(p) {
		if l, err := os.Readlink(p + "/driver"); err == nil && filepath.Base(l) == "vmd" {
			return strings.TrimPrefix(readFile(p+"/device"), "0x")
		}
	}
	return ""
}

// biosDrive finds the number that the BIOS gave a drive when the client
// started. iPXE needs it to start that drive later. Empty when it is not clear.
func biosDrive(ctx context.Context, dev, sys string) string {
	trace.Plain(ctx, "modprobe", "edd").Run()
	f, err := os.Open(dev)
	if err != nil {
		return ""
	}
	defer f.Close()
	b := make([]byte, 512)
	if _, err := io.ReadFull(f, b); err != nil {
		return ""
	}
	return matchEDD("/sys/firmware/edd", binary.LittleEndian.Uint32(b[0x1b8:]), counter(sys+"/size"))
}

func matchEDD(dir string, signature uint32, sectors uint64) string {
	l, _ := filepath.Glob(dir + "/int13_dev8*")
	found := ""
	for _, d := range l {
		sig := uint64(0)
		fmt.Sscanf(readFile(d+"/mbr_signature"), "0x%x", &sig)
		if uint32(sig) != signature || counter(d+"/sectors") != sectors {
			continue
		}
		if found != "" {
			return "" // two identical empty drives
		}
		found = "0x" + strings.TrimPrefix(filepath.Base(d), "int13_dev")
	}
	return found
}

// answersID is the CD with the answer file, which only an installation has.
const answersID = "answers"

func withAnswers(in *proto.StartVM, file string) ([]proto.VMDisk, map[string]*proto.DiskSource) {
	src := map[string]*proto.DiskSource{answersID: {Label: "Answer file", Own: file, ReadOnly: true}}
	maps.Copy(src, in.Sources)
	return append(slices.Clone(in.Config.Disks), proto.VMDisk{ID: answersID, CDROM: true, Kind: proto.DiskLocal}), src
}

// pressKey answers "Press any key to boot from CD or DVD". It stops as soon
// as the VM reads more from the CD than the part that asks. From then on a
// restart means that Setup has finished here. Before that, it can be the firmware.
func (v *vmManager) pressKey() {
	v.mu.Lock()
	linux := v.inst != nil && v.inst.Linux
	v.mu.Unlock()
	if linux {
		return
	}
	ctx := v.installTrace()
	for {
		time.Sleep(time.Second)
		if st := v.installStatus(); st == nil || st.State != proto.InstallRunning {
			return
		}
		q, err := v.conn()
		if err != nil {
			continue
		}
		v.mu.Lock()
		read := uint64(0)
		for _, d := range v.st.Disks {
			if d.CDROM {
				read = max(read, d.ReadTot)
			}
		}
		v.mu.Unlock()
		if read > 24<<20 {
			if _, err := q.call(ctx, "set-action", map[string]any{"reboot": "shutdown"}); err != nil {
				log.Print("install: ", err)
				continue
			}
			return
		}
		q.call(ctx, "send-key", map[string]any{"keys": []any{map[string]any{"type": "qcode", "data": "ret"}}})
	}
}

// installTrace records commands for the installation, for the time when no
// command of the server waits for them.
func (v *vmManager) installTrace() context.Context {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.inst == nil {
		return context.Background()
	}
	return reports.With(context.Background(), "deploy:"+v.inst.ID, nil)
}

// endInstall runs when QEMU has ended. What is on the drive decides whether
// the installation worked, not how QEMU ended.
func (v *vmManager) endInstall(ctx context.Context) {
	v.mu.Lock()
	i := v.inst
	v.mu.Unlock()
	if i == nil || i.State != proto.InstallRunning {
		return
	}
	v.removeAnswers()
	next := *i
	next.Target, next.Source = nil, nil // it can hold a password
	esp, err := "", error(nil)
	switch {
	case i.Linux: // the installer told the server itself how it went
	case i.Target != nil:
		esp, err = v.checkTarget(ctx, i, &next)
	default:
		esp, err = checkInstalled(ctx, &next, v.file("target"))
	}
	if err != nil {
		next.State, next.Error = proto.InstallFailed, err.Error()
	} else {
		next.State, next.ESP = proto.InstallDone, esp
		if i.Firmware == "uefi" && i.Target == nil {
			if err := addBootEntry(ctx, i.Disk, esp); err != nil {
				log.Print("efibootmgr: ", err) // iPXE starts Windows without it
			}
		}
	}
	v.setInstall(&next)
	v.notify()
}

type partition struct {
	Name     string      `json:"name"`
	FSType   string      `json:"fstype"`
	PartType string      `json:"parttype"`
	PartUUID string      `json:"partuuid"`
	Number   json.Number `json:"partn"`
	Children []partition `json:"children"`
}

const espType = "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"

func partitions(ctx context.Context, disk string) ([]partition, error) {
	out, err := trace.Plain(ctx, "lsblk", "-J", "-o", "NAME,FSTYPE,PARTTYPE,PARTUUID,PARTN", disk).Output()
	if err != nil {
		return nil, err
	}
	var d struct {
		Blockdevices []partition `json:"blockdevices"`
	}
	if err := json.Unmarshal(out, &d); err != nil || len(d.Blockdevices) != 1 {
		return nil, errors.New("the drive's partitions can't be read")
	}
	return d.Blockdevices[0].Children, nil
}

// checkTarget looks at a disk of a VM the same way.
func (v *vmManager) checkTarget(ctx context.Context, i, next *installation) (string, error) {
	defer v.closeDisks(ctx)
	l, err := v.openDisks(ctx, []proto.VMDisk{*i.Target}, map[string]*proto.DiskSource{i.Target.ID: i.Source})
	if err != nil {
		return "", fmt.Errorf("the disk could not be checked after Windows Setup: %w", err)
	}
	dev, detach, err := v.attachNBD(ctx, &l[0], false)
	if err != nil {
		return "", fmt.Errorf("the disk could not be checked after Windows Setup: %w", err)
	}
	next.Disk = dev
	esp, err := checkInstalled(ctx, next, v.file("target"))
	next.Disk = ""
	if derr := detach(); err == nil && derr != nil {
		log.Print("install: ", derr)
	}
	return esp, err
}

// What the systems need, as their own installers say.
const (
	minWindowsDisk = 32 << 30
	minLinuxDisk   = 20e9
)

// checkRoom refuses a disk that is too small, before anything is erased.
func (v *vmManager) checkRoom(ctx context.Context, in *proto.Install, disks []vmDisk) error {
	i := slices.IndexFunc(disks, func(d vmDisk) bool { return d.ID == in.Target })
	if in.Target == "" || i < 0 {
		return nil
	}
	info, err := imageInfo(ctx, &disks[i])
	if err != nil {
		return err
	}
	if in.Linux != nil && info.Bytes < minLinuxDisk {
		return errors.New("Linux needs a disk of at least 20 GB")
	}
	if in.Linux == nil && info.Bytes < minWindowsDisk {
		return errors.New("Windows needs a disk of at least 32 GB")
	}
	return nil
}

// fetchInstaller loads the Debian installer into memory. QEMU keeps it open, so
// dropInstaller can follow as soon as the VM runs.
func (v *vmManager) fetchInstaller(ctx context.Context, in *proto.InstallLinux) error {
	v.dropInstaller(ctx)
	dir := v.file("installer")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// The usual place for such files is too small for this one.
	if err := run(ctx, "mount", "-t", "tmpfs", "-o", "size=3g,mode=700", "installer", dir); err != nil {
		return err
	}
	if err := fetchParts(ctx, filepath.Join(dir, "kernel"), []string{in.Kernel}); err != nil {
		return err
	}
	return fetchParts(ctx, filepath.Join(dir, "initrd"), in.Initrd)
}

func (v *vmManager) dropInstaller(ctx context.Context) {
	if dir := v.file("installer"); isMounted(dir) {
		trace.Plain(ctx, "umount", "-l", dir).Run()
	}
}

func (v *vmManager) installerArgs(in *proto.InstallLinux) []string {
	dir := v.file("installer")
	return []string{"-kernel", filepath.Join(dir, "kernel"), "-initrd", filepath.Join(dir, "initrd"), "-append", in.Command, "-action", "reboot=shutdown"}
}

// fetchParts writes files of the server behind each other. The kernel wants
// each archive in its first file system to begin at a multiple of four.
func fetchParts(ctx context.Context, to string, urls []string) error {
	f, err := os.OpenFile(to, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	at := int64(0)
	for _, u := range urls {
		if err = func() error {
			req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
			if err != nil {
				return err
			}
			r, err := http.DefaultClient.Do(req)
			if err != nil {
				return err
			}
			defer r.Body.Close()
			if r.StatusCode != http.StatusOK {
				b, _ := io.ReadAll(io.LimitReader(r.Body, 300))
				return fmt.Errorf("the server answered %s: %s", r.Status, strings.TrimSpace(string(b)))
			}
			n, err := io.Copy(f, r.Body)
			if err != nil {
				return err
			}
			if r.ContentLength >= 0 && n != r.ContentLength {
				return io.ErrUnexpectedEOF
			}
			at += n
			pad := (4 - at%4) % 4
			at += pad
			_, err = f.Write(make([]byte, pad))
			return err
		}(); err != nil {
			break
		}
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("the installer could not be loaded from the server: %w", err)
	}
	return nil
}

func checkInstalled(ctx context.Context, i *installation, dir string) (string, error) {
	disk, err := filepath.EvalSymlinks(i.Disk)
	if err != nil {
		return "", errors.New("the drive is not in this client any more")
	}
	run(ctx, "blockdev", "--rereadpt", disk)
	run(ctx, "udevadm", "settle")
	parts, err := partitions(ctx, disk)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	esp, found := "", false
	for _, p := range parts {
		if strings.EqualFold(p.PartType, espType) {
			esp = strings.ToLower(p.PartUUID)
		}
		if p.FSType != "ntfs" || found {
			continue
		}
		dev := "/dev/" + p.Name
		if err := run(ctx, "ntfs-3g", "-o", "ro", dev, dir); err != nil {
			log.Print("install: ", err)
			continue
		}
		if found = readFile(filepath.Join(dir, proto.InstallMarker)) == i.ID; found {
			i.DriversAdded, i.DriversFailed = driverLog(readFile(filepath.Join(dir, proto.DriverLog)))
		}
		run(ctx, "umount", dir)
	}
	if !found || i.Firmware == "uefi" && esp == "" {
		return "", errors.New("Windows Setup ended before Windows was copied to the drive")
	}
	return esp, nil
}

var driverRE = regexp.MustCompile(`(?m)^Installing \d+ of \d+ - (.*\.inf): (.*)`)

// driverLog reads what DISM said about each driver.
func driverLog(text string) (added int, failed []string) {
	for _, m := range driverRE.FindAllStringSubmatch(text, -1) {
		if strings.Contains(m[2], "successfully") {
			added++
		} else {
			failed = append(failed, m[1][strings.LastIndexByte(m[1], '\\')+1:])
		}
	}
	return added, failed
}

var (
	bootOrderRE = regexp.MustCompile(`(?m)^BootOrder: ([0-9A-F,]+)`)
	bootEntryRE = regexp.MustCompile(`(?m)^Boot([0-9A-F]{4})`)
)

// addBootEntry makes the new Windows known to the firmware, as the last
// choice. The iPXE drive must stay first, or the server would lose the client.
func addBootEntry(ctx context.Context, disk, esp string) error {
	if _, err := os.Stat("/sys/firmware/efi/efivars"); err != nil {
		return nil
	}
	trace.Plain(ctx, "mount", "-t", "efivarfs", "efivarfs", "/sys/firmware/efi/efivars").Run() // usually is already
	real, err := filepath.EvalSymlinks(disk)
	if err != nil {
		return err
	}
	parts, err := partitions(ctx, real)
	if err != nil {
		return err
	}
	num := ""
	for _, p := range parts {
		if strings.EqualFold(p.PartUUID, esp) {
			num = p.Number.String()
		}
	}
	before, err := trace.Plain(ctx, "efibootmgr").Output()
	if err != nil {
		return err
	}
	out, err := trace.Plain(ctx, "efibootmgr", "--create-only", "--disk", real, "--part", num, "--label", "Windows Boot Manager",
		"--loader", `\EFI\Microsoft\Boot\bootmgfw.efi`).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, out)
	}
	n := newBootEntry(string(before), string(out))
	if n == "" {
		return errors.New("the new entry was not found")
	}
	order := n
	if m := bootOrderRE.FindStringSubmatch(string(before)); m != nil {
		order = m[1] + "," + n
	}
	return run(ctx, "efibootmgr", "--quiet", "--bootorder", order)
}

func newBootEntry(before, after string) string {
	had := map[string]bool{}
	for _, m := range bootEntryRE.FindAllStringSubmatch(before, -1) {
		had[m[1]] = true
	}
	for _, m := range bootEntryRE.FindAllStringSubmatch(after, -1) {
		if !had[m[1]] {
			return m[1]
		}
	}
	return ""
}
