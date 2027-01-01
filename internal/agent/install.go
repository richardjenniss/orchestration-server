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
		os.Remove(v.file("answer.iso"))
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

func (v *vmManager) prepareInstall(in *proto.StartVM) error {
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
	if behindVMD(sys) {
		return errors.New("this drive is behind Intel VMD (also called RST or RAID mode), for which Windows has no driver of its own. Turn VMD off in the BIOS setup of the client and restart it")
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
	defer os.RemoveAll(dir) // it holds passwords
	if err := os.WriteFile(filepath.Join(dir, "autounattend.xml"), in.Install.Answer, 0o600); err != nil {
		return err
	}
	if in.Install.WinAgent {
		if err := os.Rename(v.file(proto.WinAgentFile), filepath.Join(dir, proto.WinAgentFile)); err != nil {
			return err
		}
	}
	if err := run(context.Background(), "genisoimage", "-quiet", "-J", "-r", "-V", "ANSWERS", "-o", v.file("answer.iso"), dir); err != nil {
		return err
	}
	os.Chmod(v.file("answer.iso"), 0o600)
	n := &installation{Disk: d.Path, Firmware: in.Config.Firmware}
	n.ID, n.State = in.Install.ID, proto.InstallRunning
	if n.Firmware == "bios" {
		n.BIOSDrive = biosDrive(real, sys)
	}
	v.setInstall(n)
	return nil
}

func behindVMD(sys string) bool {
	for p := sys; len(p) > len("/sys/devices"); p = filepath.Dir(p) {
		if l, err := os.Readlink(p + "/driver"); err == nil && filepath.Base(l) == "vmd" {
			return true
		}
	}
	return false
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
	os.Remove(v.file("answer.iso"))
	next := *i
	esp, err := checkInstalled(i, v.file("target"))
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
		found = readFile(filepath.Join(dir, proto.InstallMarker)) == i.ID
		run(ctx, "umount", dir)
	}
	if !found || i.Firmware == "uefi" && esp == "" {
		return "", errors.New("Windows Setup ended before Windows was copied to the drive")
	}
	return esp, nil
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
