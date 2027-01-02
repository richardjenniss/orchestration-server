package server

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// A choice is what a client boots. Besides the orchestrations in state.go it
// is one of these, which hand the machine over to a system of its own:
//
//	drive:<Disk.Path>            what is on this drive
//	efi:<partition>:<file>       one entry of the UEFI boot list
//	usb                          the USB drive that is plugged in
//
// or vm:<ID>, which starts the hypervisor for one of several VMs (profiles.go),
// rdp:<ID>, which shows a remote desktop instead of a VM (rdp.go),
// or ct:<ID>, which does so for a container (containers.go).
const (
	choiceUSB   = "usb"
	choiceDrive = "drive:"
	choiceEFI   = "efi:"
)

// NextBoot is a choice for the next start only.
type NextBoot struct {
	Choice string `json:"choice"`
	ID     string `json:"id"` // the client's boot file asks for it once with this
}

// LastStart is what a client asked to start, as far as this server was asked.
type LastStart struct {
	Choice string    `json:"choice"`
	Name   string    `json:"name"`
	Once   bool      `json:"once"`
	Failed bool      `json:"failed"` // the hypervisor started instead
	At     time.Time `json:"at"`
}

func bootsLocally(choice string) bool {
	return choice == choiceUSB || strings.HasPrefix(choice, choiceDrive) || strings.HasPrefix(choice, choiceEFI)
}

// startsLocally tells that the client normally runs a system of its own.
func (c *Client) startsLocally() bool { return bootsLocally(c.Orchestration) }

func (c *Client) disk(path string) *proto.Disk {
	if c.Inventory != nil {
		for i := range c.Inventory.Disks {
			if c.Inventory.Disks[i].Path == path {
				return &c.Inventory.Disks[i]
			}
		}
	}
	return nil
}

// usbDrive is the USB drive that the client would start. Its iPXE drive never counts.
func (c *Client) usbDrive() *proto.Disk {
	if c.Inventory == nil {
		return nil
	}
	var first *proto.Disk
	for i := range c.Inventory.Disks {
		d := &c.Inventory.Disks[i]
		if d.Transport != "usb" || d.BootDrive || d.Borrowed {
			continue
		}
		if c.canStart(d) {
			return d
		}
		if first == nil {
			first = d
		}
	}
	return first
}

const espGUID = "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"

// loaderParts are the partitions where UEFI looks for a program to start.
func loaderParts(d *proto.Disk) []proto.Partition {
	var esp, fat []proto.Partition
	for _, p := range d.Partitions {
		switch {
		case p.ID == "":
		case p.Type == espGUID || p.Type == "0xef":
			esp = append(esp, p)
		case p.FSType == "vfat" && d.Transport == "usb":
			fat = append(fat, p)
		}
	}
	return append(esp, fat...)
}

func (c *Client) canStart(d *proto.Disk) bool {
	if c.Inventory.Firmware == "uefi" {
		return len(loaderParts(d)) > 0
	}
	return d.BIOSBoot
}

var linuxFS = map[string]bool{"ext2": true, "ext3": true, "ext4": true, "btrfs": true, "xfs": true, "LVM2_member": true, "crypto_LUKS": true, "f2fs": true, "zfs_member": true}

// systemOn guesses what is installed on a drive.
func (c *Client) systemOn(d *proto.Disk) string {
	if x := c.Deploy; x.installed() && x.Disk == d.Path {
		return x.Edition
	}
	var out []string
	add := func(s string) {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	for _, e := range c.Inventory.BootEntries {
		if slices.ContainsFunc(d.Partitions, func(p proto.Partition) bool { return p.ID == e.Partition }) {
			add(strings.Replace(e.Name, "Windows Boot Manager", "Windows", 1))
		}
	}
	for _, p := range d.Partitions {
		switch {
		case len(out) > 0:
		case p.FSType == "iso9660" && p.Label != "":
			add(p.Label)
		case (p.FSType == "ntfs" || p.FSType == "BitLocker") && c.canStart(d):
			add("Windows")
		}
	}
	if len(out) == 0 && slices.ContainsFunc(d.Partitions, func(p proto.Partition) bool { return linuxFS[p.FSType] }) {
		add("Linux")
	}
	return strings.Join(out, ", ")
}

func driveName(d *proto.Disk) string {
	n := d.Model
	if n == "" {
		n = d.Name
	}
	return n + ", " + sizeText(d.SizeBytes)
}

// choiceName is safe to put into a boot file: clients report parts of it.
func (c *Client) choiceName(choice string) string {
	name := ""
	switch {
	case choice == choiceUSB:
		name = "USB drive"
		if d := c.usbDrive(); d != nil {
			name += " (" + driveName(d) + ")"
		}
	case strings.HasPrefix(choice, choiceDrive):
		path := strings.TrimPrefix(choice, choiceDrive)
		if d := c.disk(path); d != nil {
			name = driveName(d)
			if s := c.systemOn(d); s != "" {
				name = s + " on " + name
			}
		} else if c.Deploy != nil && c.Deploy.Disk == path && path != "" {
			name = c.Deploy.Edition + " on " + c.Deploy.DiskName
		} else {
			name = "Missing drive (" + filepath.Base(path) + ")"
		}
	case strings.HasPrefix(choice, choiceEFI):
		name = "UEFI entry"
		if e := c.bootEntry(choice); e != nil {
			name += " " + e.Name
		}
	case strings.HasPrefix(choice, choiceCT):
		name = "Linux container"
		if x := c.ctOf(choice); x != nil {
			name += " " + x.Name
		} else {
			name += ", missing"
		}
	case bootsVM(choice):
		name = orchNames[OrchHypervisor]
		if r := c.vmOf(choice); r == nil {
			name += ", missing VM"
		} else if len(c.MoreVMs) > 0 {
			name += ", " + r.Name
		}
	case showsDesktop(choice):
		name = "Remote desktop"
		if d := c.desktop(choice); d != nil {
			name += " " + d.Name
		} else {
			name = "Missing remote desktop"
		}
	default:
		return orchNames[choice]
	}
	return unsafeText.ReplaceAllString(name, "_")
}

var unsafeText = regexp.MustCompile(`[^A-Za-z0-9 ._,()/+:-]`)

func entryChoice(e proto.BootEntry) string { return choiceEFI + e.Partition + ":" + e.File }

func (c *Client) bootEntry(choice string) *proto.BootEntry {
	if c.Inventory != nil {
		for i, e := range c.Inventory.BootEntries {
			if entryChoice(e) == choice {
				return &c.Inventory.BootEntries[i]
			}
		}
	}
	return nil
}

// checkChoice says why a client can't be told to boot this.
func (c *Client) checkChoice(choice string) error {
	if c.Deploy.active() {
		return errors.New(c.Deploy.system() + " is being installed on this client")
	}
	if choice != OrchNone && c.Inventory == nil {
		return errors.New("choices become available once the client's hardware inventory is saved")
	}
	switch {
	case choice == choiceUSB:
	case strings.HasPrefix(choice, choiceCT):
		if c.ctOf(choice) == nil {
			return errors.New("that container does not exist any more")
		}
	case bootsVM(choice):
		if c.vmOf(choice) == nil {
			return errors.New("that VM does not exist any more")
		}
	case showsDesktop(choice):
		if c.desktop(choice) == nil {
			return errors.New("that remote desktop is not available for this client any more")
		}
	case choice == OrchStorage:
		if c.SAN == nil || len(c.SAN.Drives) == 0 {
			return errors.New("choose the drives to export first")
		}
	case strings.HasPrefix(choice, choiceDrive):
		d := c.disk(strings.TrimPrefix(choice, choiceDrive))
		if d == nil {
			return errors.New("that drive is not in this client any more. Refresh the hardware")
		}
		if d.BootDrive {
			return errors.New("that is the client's iPXE drive")
		}
	case strings.HasPrefix(choice, choiceEFI):
		e := c.bootEntry(choice)
		if e == nil {
			return errors.New("that entry is not in the client's UEFI boot list any more. Refresh the hardware")
		}
		if ipxeID(e.Partition) == "" || !efiFileRE.MatchString(e.File) {
			return errors.New("that entry of the UEFI boot list can't be started by the server")
		}
	default:
		if _, known := orchNames[choice]; !known {
			return errors.New("unknown boot choice")
		}
	}
	return nil
}

// ---- the menu ----

type bootChoice struct {
	ID    string `json:"id"`
	Group string `json:"group"`
	Name  string `json:"name"`
	Hint  string `json:"hint"`
}

func (c *Client) bootChoices() []bootChoice {
	l := []bootChoice{}
	if len(c.MoreVMs) == 0 {
		l = append(l, bootChoice{OrchHypervisor, "Orchestrations", "QEMU hypervisor", "Debian 13 with kernel 7. The VM is controlled from here."})
	} else {
		for _, r := range c.vms() {
			hint := ""
			if r.Profile {
				hint = "From a VM profile."
			}
			l = append(l, bootChoice{r.choice(), "QEMU hypervisor", r.Name, hint})
		}
	}
	for _, d := range c.Desktops {
		l = append(l, bootChoice{choiceRDP + d.ID, "Remote desktops", d.Name, "Shows the desktop of " + cmp.Or(d.Host, "another computer") + " on this client's monitor."})
	}
	for _, x := range c.Containers {
		hint := "Starts this container. Others that start with the client start too."
		if x.Profile {
			hint = "From a container profile."
		}
		l = append(l, bootChoice{choiceCT + x.ID, "Linux containers", x.Name, hint})
	}
	l = append(l, []bootChoice{
		{OrchStorage, "Orchestrations", "iSCSI storage (SAN)", "Exports this client's drives to other computers. No VM can run meanwhile."},
		{OrchNone, "Orchestrations", "None", "Only collects the hardware and waits."},
	}...)
	add := func(id, group, hint string) {
		if !slices.ContainsFunc(l, func(b bootChoice) bool { return b.ID == id }) {
			l = append(l, bootChoice{id, group, c.choiceName(id), hint})
		}
	}
	if c.Inventory != nil {
		for i := range c.Inventory.Disks {
			d := &c.Inventory.Disks[i]
			if d.BootDrive || d.Borrowed {
				continue
			}
			hint := "Runs directly on the machine, without the hypervisor."
			if d.Table != "" && !c.canStart(d) {
				hint = "No system to start was found on this drive when the client last reported its hardware."
			} else if d.Table == "" && d.TableID == "" && len(d.Partitions) == 0 {
				hint = "This drive looked empty when the client last reported its hardware."
			}
			add(choiceDrive+d.Path, "Drives of this client", hint)
		}
		add(choiceUSB, "Drives of this client", "Whichever USB drive is plugged in, except the iPXE drive. The client must have reported it, so plug it in while the hypervisor runs.")
		for _, e := range c.Inventory.BootEntries {
			if id := entryChoice(e); c.checkChoice(id) == nil || id == c.Orchestration {
				where := ""
				for i := range c.Inventory.Disks {
					for _, p := range c.Inventory.Disks[i].Partitions {
						if p.ID == e.Partition && !c.Inventory.Disks[i].BootDrive {
							where = driveName(&c.Inventory.Disks[i])
						}
					}
				}
				if where != "" {
					add(id, "UEFI boot list", "On "+where+".")
				}
			}
		}
	}
	add(c.Orchestration, "Drives of this client", "Not found when the client last reported its hardware.")
	return l
}

// ---- boot files ----

var (
	efiFileRE = regexp.MustCompile(`^\\[\x20-\x7e]{1,200}$`)
	dosPartRE = regexp.MustCompile(`^([0-9a-f]{8})-([0-9a-f]{2})$`)
	dosDiskRE = regexp.MustCompile(`^(0x)?([0-9a-f]{8})$`)
)

// ipxeID is the identifier that our iPXE finds a drive or partition by. Those
// with the older partition table have none, so iPXE makes one from the disk
// signature and the partition number (image/ipxe/find-drive.patch).
func ipxeID(id string) string {
	id = strings.ToLower(id)
	if uuidRE.MatchString(id) {
		return id
	}
	if m := dosPartRE.FindStringSubmatch(id); m != nil {
		return m[1] + "-00" + m[2] + "-0000-0000-000000000000"
	}
	if m := dosDiskRE.FindStringSubmatch(id); m != nil && m[2] != "00000000" {
		return m[2] + "-0000-0000-0000-000000000000"
	}
	return ""
}

// localTry is one attempt to start a system on the client itself.
type localTry struct {
	id    string // of the partition for UEFI, or of the whole drive for BIOS
	file  string // UEFI only
	drive string // BIOS only, when there is no id: the drive's number
}

const windowsLoader = `\EFI\Microsoft\Boot\bootmgfw.efi`

// Where systems put their boot loader, for drives that the firmware has no
// entry for. The last is what UEFI itself starts on such a drive. It comes last
// because on some Linux systems it adds an entry in front of the iPXE drive.
var loaderFiles = []string{windowsLoader, `\EFI\ubuntu\shimx64.efi`, `\EFI\debian\shimx64.efi`, `\EFI\fedora\shimx64.efi`,
	`\EFI\redhat\shimx64.efi`, `\EFI\opensuse\shim.efi`, `\EFI\BOOT\BOOTX64.EFI`}

func (c *Client) localTries(choice string) (efi, bios []localTry) {
	if e := c.bootEntry(choice); e != nil {
		if id := ipxeID(e.Partition); id != "" && efiFileRE.MatchString(e.File) {
			efi = append(efi, localTry{id: id, file: e.File})
		}
		return
	}
	var d *proto.Disk
	path := strings.TrimPrefix(choice, choiceDrive)
	if choice == choiceUSB {
		d = c.usbDrive()
	} else {
		d = c.disk(path)
	}
	add := func(id, file string) {
		t := localTry{id: id, file: file}
		if id != "" && !slices.Contains(efi, t) {
			efi = append(efi, t)
		}
	}
	if d != nil {
		parts := loaderParts(d)
		for _, e := range c.Inventory.BootEntries {
			if slices.ContainsFunc(parts, func(p proto.Partition) bool { return p.ID == e.Partition }) && efiFileRE.MatchString(e.File) {
				add(ipxeID(e.Partition), e.File)
			}
		}
		files := loaderFiles
		if d.Transport == "usb" { // most likely an installer
			files = []string{`\EFI\BOOT\BOOTX64.EFI`}
		}
		for _, p := range parts {
			for _, f := range files {
				add(ipxeID(p.ID), f)
			}
		}
		if id := ipxeID(d.TableID); id != "" {
			bios = append(bios, localTry{id: id})
		} else if biosDriveRE.MatchString(d.BIOSDrive) {
			bios = append(bios, localTry{drive: d.BIOSDrive})
		}
	}
	// Windows that this server installed, also when the inventory is from before.
	if x := c.Deploy; x.installed() && !x.linux() && x.Disk == path {
		if partUUIDRE.MatchString(x.ESP) {
			add(x.ESP, windowsLoader)
		} else if len(efi) == 0 {
			efi = append(efi, localTry{file: windowsLoader})
		}
		if len(bios) == 0 {
			first, other := "0x81", "0x80" // 0x80 is the iPXE drive itself, unless the BIOS started it as a CD
			if biosDriveRE.MatchString(x.BIOSDrive) {
				first = x.BIOSDrive
			}
			if first == other {
				other = "0x81"
			}
			bios = append(bios, localTry{drive: first}, localTry{drive: other})
		}
	}
	return
}

func isDOS(id string) bool { return strings.HasSuffix(id, "-0000-0000-000000000000") }

// needsFinder tells which firmware needs an iPXE with our own addition. An
// iPXE drive from before that gets it from the server.
func needsFinder(efi, bios []localTry) (e, b bool) {
	return slices.ContainsFunc(efi, func(t localTry) bool { return isDOS(t.id) }), slices.ContainsFunc(bios, func(t localTry) bool { return t.id != "" })
}

// localScript hands the client over to a system of its own. When that can't be
// started, the script in fallback follows.
func (c *Client) localScript(choice, fallback string) string {
	efi, bios := c.localTries(choice)
	needE, needB := needsFinder(efi, bios)
	name := c.choiceName(choice)
	var b strings.Builder
	fmt.Fprintf(&b, "#!ipxe\n%s# %s\nimgfree\necho Starting %s\niseq ${platform} efi && goto efi ||\n", generated, name, name)
	if needB {
		b.WriteString("isset ${orch-finder} || goto failed\n")
	}
	for _, t := range bios {
		if t.id != "" {
			fmt.Fprintf(&b, "sanboot --no-describe --uuid %s ||\n", t.id)
		} else {
			fmt.Fprintf(&b, "sanboot --no-describe --drive %s ||\n", t.drive)
		}
	}
	b.WriteString("goto failed\n:efi\n")
	if needE {
		b.WriteString("isset ${orch-finder} || goto failed\n")
	}
	for _, t := range efi {
		id := ""
		if t.id != "" {
			id = " --uuid " + t.id
		}
		// As hexadecimal digits, nothing in the name can be taken for a command.
		fmt.Fprintf(&b, "# %s\nset orch-file:hexraw %s\nsanboot --no-describe --drive 0%s --filename ${orch-file:string} ||\n",
			unsafeText.ReplaceAllString(strings.ReplaceAll(t.file, `\`, "/"), "_"), hex.EncodeToString([]byte(t.file)), id)
	}
	fmt.Fprintf(&b, ":failed\necho\necho Could not start %s\necho The QEMU hypervisor starts instead, so that the server can reach this client.\nsleep 5\n", name)
	b.WriteString(strings.TrimPrefix(fallback, "#!ipxe\n"))
	return b.String()
}

// startScript boots one choice.
func (c *Client) startScript(ip, fingerprint, choice string, once bool) string {
	what := fmt.Sprintf("Client %d: %s", c.ID, c.choiceName(choice))
	if bootsLocally(choice) {
		return c.localScript(choice, c.linuxScript("Client "+fmt.Sprint(c.ID)+": fallback", ip, fingerprint, proto.ModeHypervisor, "orch.fallback=1"))
	}
	var extra []string
	if once {
		extra = append(extra, "orch.once=1")
	}
	return c.linuxScript(what, ip, fingerprint, bootMode(choice), extra...)
}

const startEvery = "every"

// bootScript is the client's own boot file.
func (c *Client) bootScript(ip, fingerprint string) string {
	if c.Deploy.active() && c.Deploy.netboot() {
		return c.linuxStart(ip, c.linuxScript(fmt.Sprintf("Client %d: fallback", c.ID), ip, fingerprint, proto.ModeHypervisor))
	}
	if c.Deploy.active() {
		return c.linuxScript(fmt.Sprintf("Client %d: %s installation", c.ID, c.Deploy.system()), ip, fingerprint, proto.ModeHypervisor)
	}
	every := c.startScript(ip, fingerprint, c.Orchestration, false)
	if c.Next == nil && !c.startsLocally() {
		return every
	}
	// The server hands out the choice itself, so that it knows of the start and
	// a choice for one start is used only once. Without an answer, the usual
	// choice follows.
	efi, bios := c.localTries(c.Orchestration)
	needE, needB := needsFinder(efi, bios)
	id := startEvery
	if c.Next != nil {
		id = c.Next.ID
		efi, bios = c.localTries(c.Next.Choice)
		e, b := needsFinder(efi, bios)
		needE, needB = needE || e, needB || b
	}
	head := "#!ipxe\n" + generated
	if needB {
		head += "iseq ${platform} efi || isset ${orch-finder} || chain --autofree tftp://${next-server}/ipxe/ipxe.lkrn ||\n"
	}
	if needE {
		head += "iseq ${platform} pcbios || isset ${orch-finder} || chain --autofree tftp://${next-server}/ipxe/ipxe.efi ||\n"
	}
	return head + fmt.Sprintf("chain --autofree --timeout 10000 http://%s/start/%s/%s ||\n", ip, c.Token, id) + strings.TrimPrefix(every, "#!ipxe\n")
}

// handleStart answers a client's boot file. A choice for one start is used up here.
func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	token, id := r.PathValue("token"), r.PathValue("id")
	st := s.store.Get()
	i := slices.IndexFunc(st.Clients, func(c *Client) bool { return tokenRE.MatchString(token) && c.Token == token })
	if i < 0 {
		http.NotFound(w, r)
		return
	}
	cid, script, last := st.Clients[i].ID, "", LastStart{}
	err := s.store.Update(func(st *State) error {
		c := st.client(cid)
		if c == nil || c.Deploy.active() {
			return errors.New("no such client")
		}
		choice, once := c.Orchestration, false
		if id != startEvery {
			if c.Next == nil || c.Next.ID != id {
				return errors.New("this choice was used already")
			}
			choice, once = c.Next.Choice, true
			c.Next = nil
		}
		if s.lending(cid) != nil && bootMode(choice) != proto.ModeHypervisor {
			// A VM on another client has its drive. What is on it must not start now.
			choice = OrchHypervisor
		}
		script = c.startScript(st.Settings.IP(), s.fingerprint(), choice, once)
		last = LastStart{Choice: choice, Name: c.choiceName(choice), Once: once, At: time.Now()}
		c.LastStart = &last
		c.linuxStarted(choice)
		return nil
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	s.changed()
	what := "Client starts " + last.Name
	if last.Once {
		what += ", for this start only"
	}
	s.events.add(r.Context(), cid, what, nil)
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprint(w, script)
}

// startFailed notes that the client had to start the hypervisor instead.
func (s *Server) startFailed(id int) {
	name := "the chosen drive"
	s.store.Update(func(st *State) error {
		if c := st.client(id); c != nil && c.LastStart != nil {
			c.LastStart.Failed, name = true, c.LastStart.Name
		}
		return nil
	})
	s.events.add(s.ctx, id, "Start "+name, errors.New("nothing could be started there, so the QEMU hypervisor started instead"))
}

// ---- changes ----

// setNext chooses what a client boots at its next start only.
func (c *Client) setNext(choice string) error {
	if err := c.checkChoice(choice); err != nil {
		return err
	}
	c.Next = &NextBoot{Choice: choice, ID: randomHex(8)}
	return nil
}

// bootOnce is setNext for other parts of the server. The caller restarts the client.
func (s *Server) bootOnce(ctx context.Context, id int, choice string) error {
	name := ""
	err := s.store.Update(func(st *State) error {
		c := st.client(id)
		if c == nil {
			return errors.New("no such client")
		}
		name = c.choiceName(choice)
		return c.setNext(choice)
	})
	if err == nil {
		s.changed()
		s.events.add(ctx, id, "Next start set to "+name, nil)
	}
	return err
}

func (s *Server) bootRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("POST /api/clients/{id}/boot", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		var in struct {
			Choice string `json:"choice"`
			Once   bool   `json:"once"`
			// AutoStart is the same setting as in the VM's hardware. Left out, it stays.
			// It belongs to the VM that is chosen, or to the usual one.
			AutoStart *bool `json:"autoStart"`
			// AutoStarts is the same for several VMs, by their boot choice.
			AutoStarts map[string]bool `json:"autoStarts"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		name := ""
		if !s.save(w, func(st *State) error {
			c := st.client(id)
			if c == nil {
				return errors.New("no such client")
			}
			if showsDesktop(in.Choice) { // choosing it allows it
				if err := st.addDesktop(c, in.Choice); err != nil {
					return err
				}
			}
			name = c.choiceName(in.Choice)
			onlyVM := false
			if in.AutoStart != nil {
				r := c.vmOf(in.Choice)
				if r == nil {
					r = c.usualVM()
				}
				in.AutoStarts = map[string]bool{r.choice(): *in.AutoStart}
			}
			for choice, on := range in.AutoStarts {
				if r := c.vmOf(choice); r != nil && r.Config.AutoStart != on {
					r.Config.AutoStart, onlyVM = on, in.Choice == c.Orchestration
				}
			}
			if in.Once {
				if err := c.setNext(in.Choice); err != nil {
					return err
				}
				st.keepDesktops(c)
				return nil
			}
			if err := c.checkChoice(in.Choice); err != nil {
				return err
			}
			c.Orchestration = in.Choice
			st.keepDesktops(c)
			if !onlyVM { // who only changes that box wants to keep the choice for the next start
				c.Next = nil
			}
			return nil
		}) {
			return
		}
		what := "Boot choice set to " + name
		if in.Once {
			what = "Next start set to " + name
		}
		s.events.add(r.Context(), id, what, nil)
		s.menuChanged(id)
		writeJSON(w, ok)
	})
	mux.HandleFunc("DELETE /api/clients/{id}/boot/next", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if found && s.save(w, func(st *State) error {
			if c := st.client(id); c != nil {
				c.Next = nil
			}
			return nil
		}) {
			s.events.add(r.Context(), id, "Choice for the next start removed", nil)
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("POST /api/clients/{id}/wake", s.handleWake)
	mux.HandleFunc("PUT /api/clients/{id}/san", s.handleSAN)
}

// bootView is what the web interface shows about a client's start.
type bootView struct {
	Name     string       `json:"name"` // of the usual choice
	Local    bool         `json:"local"`
	Next     string       `json:"next"` // name of the choice for the next start
	HasNext  bool         `json:"hasNext"`
	Last     *LastStart   `json:"last"`
	Once     bool         `json:"once"`     // it runs a choice that was for this start only
	Fallback bool         `json:"fallback"` // it runs the hypervisor because its choice failed
	Choices  []bootChoice `json:"choices"`
	Wake     bool         `json:"wake"` // an adapter supports Wake-on-LAN

	MainDrive string `json:"mainDrive"` // as it was set
	Main      string `json:"main"`      // name of the one that counts now
	MainError string `json:"mainError"`

	Back      string `json:"back"`      // what it returns to after a backup or restore that starts from Windows
	Returning bool   `json:"returning"` // it does so after the current one
	Stays     bool   `json:"stays"`     // it does not, because a restore was not finished
}

func (c *Client) bootView(a *agentConn) bootView {
	v := bootView{Name: c.choiceName(c.Orchestration), Local: c.startsLocally(), Last: c.LastStart, Choices: c.bootChoices()}
	v.MainDrive = c.MainDrive
	if m, err := c.mainLocal(); err != nil {
		v.MainError = err.Error()
	} else {
		v.Main = c.choiceName(m)
	}
	if c.Next != nil {
		v.Next, v.HasNext = c.choiceName(c.Next.Choice), true
	}
	if back := c.wayBack(); c.Back != nil {
		r := c.Restore
		v.Back, v.Stays = c.choiceName(c.Back.Choice), c.Back.Broken && r != nil && (r.State == proto.JobFailed || r.State == proto.JobCanceled)
		v.Returning = !v.Stays
	} else if back != "" {
		v.Back = c.choiceName(back)
	}
	if c.Inventory != nil {
		v.Wake = slices.ContainsFunc(c.Inventory.NICs, func(n proto.NIC) bool { return n.Wake })
	}
	if a != nil {
		v.Once, v.Fallback = a.once, a.fallback
	}
	return v
}

// migrateBoot converts choices that older versions saved.
func migrateBoot(s *State) {
	for _, c := range s.Clients {
		if c != nil && c.Orchestration == "windows" {
			c.Orchestration = OrchHypervisor
			if c.Deploy != nil {
				c.Orchestration = choiceDrive + c.Deploy.Disk
			}
		}
	}
}
