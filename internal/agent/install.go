package agent

import (
	"archive/zip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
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
	if err := unzip(file, dir, room); err != nil {
		os.RemoveAll(dir)
		return fail(err)
	}
	return nil
}

var errDriverRoom = errors.New("the chosen drivers are too large for this client's memory. Choose fewer")

func unzip(file, dir string, room int64) error {
	z, err := zip.OpenReader(file)
	if err != nil {
		return err
	}
	defer z.Close()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir) // names in the file can't lead out of it
	if err != nil {
		return err
	}
	defer root.Close()
	for _, x := range z.File {
		if room -= int64(x.UncompressedSize64); room < 0 {
			return errDriverRoom
		}
		if !x.Mode().IsRegular() {
			continue
		}
		if err := root.MkdirAll(filepath.Dir(x.Name), 0o700); err != nil {
			return err
		}
		if err := func() error {
			r, err := x.Open()
			if err != nil {
				return err
			}
			defer r.Close()
			w, err := root.Create(x.Name)
			if err != nil {
				return err
			}
			_, err = io.Copy(w, r)
			return errors.Join(err, w.Close())
		}(); err != nil {
			return err
		}
	}
	return nil
}

// makeAnswers writes the CD with the answer file and what goes with it.
func (v *vmManager) makeAnswers(name string) error {
	if err := run(context.Background(), "genisoimage", "-quiet", "-J", "-joliet-long", "-r", "-V", "ANSWERS", "-o", v.file(name), v.file("answer")); err != nil {
		return err
	}
	return os.Chmod(v.file(name), 0o600)
}

// continueInstall ends the pause before the drive is erased. Setup waits for a
// file on the CD, which also has the drivers that were chosen meanwhile.
func (v *vmManager) continueInstall(in *proto.InstallContinue) error {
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
	if err := v.makeAnswers("answer2.iso"); err != nil {
		return err
	}
	for _, c := range []struct {
		name string
		args obj
	}{
		{"blockdev-open-tray", obj{"id": "cd1", "force": true}},
		{"blockdev-remove-medium", obj{"id": "cd1"}},
		{"blockdev-add", answerNode(v.dir, "cd1m", "answer2.iso")},
		{"blockdev-insert-medium", obj{"id": "cd1", "node-name": "cd1m"}},
		{"blockdev-close-tray", obj{"id": "cd1"}},
	} {
		if _, err := q.call(c.name, c.args); err != nil {
			return fmt.Errorf("the CD could not be changed: %w", err)
		}
	}
	q.call("blockdev-del", obj{"node-name": "cd1n"})
	os.RemoveAll(dir)
	os.Remove(v.file("answer.iso"))
	return nil
}

func vmdError(id string) error {
	return fmt.Errorf("this drive is behind Intel VMD (also called RST or RAID mode, device 8086:%s), and the chosen drivers don't include one for it. Add Intel's RST or VMD driver, or turn VMD off in the BIOS setup of the client and restart it", id)
}

func (v *vmManager) prepareInstall(in *proto.StartVM) error {
	if len(in.Config.Disks) != 1 || in.ISO == nil {
		return errors.New("an installation needs one drive and an ISO")
	}
	d := &in.Config.Disks[0]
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
	dir := v.file("answer")
	os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if !in.Install.Pause {
		defer os.RemoveAll(dir) // it holds passwords
	}
	if err := os.WriteFile(filepath.Join(dir, "autounattend.xml"), in.Install.Answer, 0o600); err != nil {
		return err
	}
	if in.Install.WinAgent {
		if err := os.Rename(v.file(proto.WinAgentFile), filepath.Join(dir, proto.WinAgentFile)); err != nil {
			return err
		}
	}
	if in.Install.Drivers {
		if err := os.Rename(v.file("drivers"), filepath.Join(dir, proto.DriverDir)); err != nil {
			return err
		}
	}
	if err := v.makeAnswers("answer.iso"); err != nil {
		return err
	}
	i := &installation{Disk: d.Path, Firmware: in.Config.Firmware, VMD: vmd}
	i.ID, i.State = in.Install.ID, proto.InstallRunning
	if i.Firmware == "bios" {
		i.BIOSDrive = biosDrive(real, sys)
	}
	v.setInstall(i)
	return nil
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
func biosDrive(dev, sys string) string {
	exec.Command("modprobe", "edd").Run()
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

func answerNode(dir, node, file string) obj {
	return obj{"driver": "raw", "node-name": node, "read-only": true, "file": obj{"driver": "file", "filename": filepath.Join(dir, file), "read-only": true}}
}

func installArgs(dir string) []string {
	return []string{"-blockdev", jsonArg(answerNode(dir, "cd1n", "answer.iso")),
		"-device", jsonArg(obj{"driver": "ide-cd", "id": "cd1", "drive": "cd1n", "bus": "ide.4"})}
}

// pressKey answers "Press any key to boot from CD or DVD". It stops as soon
// as the VM reads more from the CD than the part that asks. From then on a
// restart means that Setup has finished here. Before that, it can be the firmware.
func (v *vmManager) pressKey() {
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
				read = d.ReadTot
			}
		}
		v.mu.Unlock()
		if read > 24<<20 {
			if _, err := q.call("set-action", map[string]any{"reboot": "shutdown"}); err != nil {
				log.Print("install: ", err)
				continue
			}
			return
		}
		q.call("send-key", map[string]any{"keys": []any{map[string]any{"type": "qcode", "data": "ret"}}})
	}
}

// endInstall runs when QEMU has ended. What is on the drive decides whether
// the installation worked, not how QEMU ended.
func (v *vmManager) endInstall() {
	v.mu.Lock()
	i := v.inst
	v.mu.Unlock()
	if i == nil || i.State != proto.InstallRunning {
		return
	}
	v.removeAnswers()
	next := *i
	esp, err := checkInstalled(&next, v.file("target"))
	if err != nil {
		next.State, next.Error = proto.InstallFailed, err.Error()
	} else {
		next.State, next.ESP = proto.InstallDone, esp
		if i.Firmware == "uefi" {
			if err := addBootEntry(i.Disk, esp); err != nil {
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

func partitions(disk string) ([]partition, error) {
	out, err := exec.Command("lsblk", "-J", "-o", "NAME,FSTYPE,PARTTYPE,PARTUUID,PARTN", disk).Output()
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

func checkInstalled(i *installation, dir string) (string, error) {
	ctx := context.Background()
	disk, err := filepath.EvalSymlinks(i.Disk)
	if err != nil {
		return "", errors.New("the drive is not in this client any more")
	}
	run(ctx, "blockdev", "--rereadpt", disk)
	run(ctx, "udevadm", "settle")
	parts, err := partitions(disk)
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
func addBootEntry(disk, esp string) error {
	if _, err := os.Stat("/sys/firmware/efi/efivars"); err != nil {
		return nil
	}
	exec.Command("mount", "-t", "efivarfs", "efivarfs", "/sys/firmware/efi/efivars").Run() // usually is already
	real, err := filepath.EvalSymlinks(disk)
	if err != nil {
		return err
	}
	parts, err := partitions(real)
	if err != nil {
		return err
	}
	num := ""
	for _, p := range parts {
		if strings.EqualFold(p.PartUUID, esp) {
			num = p.Number.String()
		}
	}
	before, err := exec.Command("efibootmgr").Output()
	if err != nil {
		return err
	}
	out, err := exec.Command("efibootmgr", "--create-only", "--disk", real, "--part", num, "--label", "Windows Boot Manager",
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
	return run(context.Background(), "efibootmgr", "--quiet", "--bootorder", order)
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
