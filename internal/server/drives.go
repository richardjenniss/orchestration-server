package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// The drives in the server itself: list them, partition and format them for
// use as storage, and check them for errors.

// ServerDrive is a drive that is plugged into or built into the server.
type ServerDrive struct {
	Device string `json:"device"` // sdb
	Model  string `json:"model"`
	Serial string `json:"serial"`
	Size   uint64 `json:"size"`
	USB    bool   `json:"usb"`
	// Blocked says why nothing on this drive may be changed.
	Blocked string       `json:"blocked,omitempty"`
	Parts   []ServerPart `json:"parts"`
	Free    []FreeSpace  `json:"free"`

	// System marks a drive that the server is installed on. Its own partitions
	// can't be changed, the others can.
	System bool `json:"system"`

	table string // gpt, dos or empty
	hold  string // what Blocked is about
}

// Reasons why a drive is blocked.
const (
	holdReadOnly = "read-only"
	holdLabel    = "label"   // one of our own drives, not in use now
	holdRunning  = "running" // something on it is mounted
	holdGroup    = "group"
)

type ServerPart struct {
	Device    string `json:"device"` // sdb1, or the drive itself when it has no partitions
	Number    int    `json:"number"`
	Size      uint64 `json:"size"`
	FSType    string `json:"fsType"`
	Label     string `json:"label"`
	FSUUID    string `json:"fsUuid"`
	StorageID string `json:"storageId,omitempty"`
	Usable    bool   `json:"usable"`           // it can be added as storage as it is
	System    bool   `json:"system"`           // it belongs to the installed server
	PoolID    string `json:"poolId,omitempty"` // it holds this thin storage

	start uint64
}

// FreeSpace is a gap that a new partition fits in, in sectors of 512 bytes.
type FreeSpace struct {
	Start uint64 `json:"start"`
	Size  uint64 `json:"size"` // bytes
}

const (
	sector      = 512
	alignment   = 1 << 20 / sector // partitions start at a whole MB
	minPartSize = 64 << 20
)

type blockDev struct {
	Name     string     `json:"name"`
	Type     string     `json:"type"`
	Size     uint64     `json:"size"`
	Model    string     `json:"model"`
	Serial   string     `json:"serial"`
	Tran     string     `json:"tran"`
	FSType   string     `json:"fstype"`
	Label    string     `json:"label"`
	UUID     string     `json:"uuid"`
	Table    string     `json:"pttype"`
	PartType string     `json:"parttype"`
	Number   int        `json:"partn"`
	Start    uint64     `json:"start"`
	RO       bool       `json:"ro"`
	Mounts   []string   `json:"mountpoints"`
	Children []blockDev `json:"children"`
}

func (s *Server) serverDrives() ([]ServerDrive, error) {
	out, err := exec.Command("lsblk", "-J", "-b", "-o", "NAME,TYPE,SIZE,MODEL,SERIAL,TRAN,FSTYPE,LABEL,UUID,PTTYPE,PARTTYPE,PARTN,START,RO,MOUNTPOINTS").Output()
	if err != nil {
		return nil, err
	}
	return parseDrives(out, s.cfg.StorageDir, s.store.Get().Storages)
}

// A thin storage shows up as the volumes on its partition.
var thinPartRE = regexp.MustCompile(`^orch(t[0-9a-f]{8})-`)

func volumeNames(p blockDev) string {
	if len(p.Children) > 0 {
		return p.Children[0].Name
	}
	return ""
}

var notADrive = regexp.MustCompile(`^(zram|ram|loop|fd|sr)\d`)

func parseDrives(b []byte, base string, storages []*Storage) ([]ServerDrive, error) {
	var in struct {
		Blockdevices []blockDev `json:"blockdevices"`
	}
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, err
	}
	out := []ServerDrive{}
	for _, x := range in.Blockdevices {
		if x.Type != "disk" || x.Size == 0 || notADrive.MatchString(x.Name) {
			continue
		}
		d := ServerDrive{Device: x.Name, Model: strings.TrimSpace(x.Model), Serial: strings.TrimSpace(x.Serial), Size: x.Size,
			USB: x.Tran == "usb", table: x.Table, Parts: []ServerPart{}, Free: []FreeSpace{}}
		if x.RO {
			d.Blocked, d.hold = "It is write-protected", holdReadOnly
		}
		extended := false
		for i, p := range append([]blockDev{x}, x.Children...) {
			mounted := false
			for _, m := range p.Mounts {
				mounted = mounted || m != "" && !strings.HasPrefix(m, base+"/")
			}
			system := i > 0 && installedPart(x.Table, p)
			pool := ""
			if m := thinPartRE.FindStringSubmatch(volumeNames(p)); p.FSType == "LVM2_member" && m != nil {
				pool = m[1]
			}
			d.System = d.System || p.Label == sysLabel
			switch {
			case mounted && d.hold != holdReadOnly:
				d.Blocked, d.hold = "It holds the orchestration server or the iPXE drive for clients", holdRunning
			case strings.HasPrefix(p.Label, "ORCH-") && d.hold == "" && !system:
				d.Blocked, d.hold = "It holds the orchestration server or the iPXE drive for clients", holdLabel
			case pool != "":
			case i > 0 && p.Type != "part", len(p.Children) > 0 && i > 0, slices.Contains([]string{"linux_raid_member", "LVM2_member"}, p.FSType) && len(p.Children) > 0:
				d.Blocked, d.hold = "It is part of a RAID or a volume group", holdGroup
			}
			extended = extended || p.PartType == "0x5" || p.PartType == "0xf" || p.PartType == "0x85"
			if i == 0 && (p.FSType == "" || len(x.Children) > 0) {
				continue
			}
			part := ServerPart{Device: p.Name, Number: p.Number, Size: p.Size, FSType: p.FSType, Label: p.Label, FSUUID: p.UUID, start: p.Start,
				Usable: storageFS[p.FSType] && fsUUIDRE.MatchString(p.UUID) && !system, System: system}
			part.PoolID = pool
			for _, st := range storages {
				if st.Kind == "usb" && part.FSUUID != "" && st.FSUUID == part.FSUUID {
					part.StorageID = st.ID
				}
			}
			d.Parts = append(d.Parts, part)
		}
		if d.System && d.hold == holdRunning { // the rest of this drive is free to use
			d.Blocked = ""
		}
		if d.table == "gpt" || d.table == "dos" && !extended && len(d.Parts) < 4 {
			d.Free = freeSpace(x.Size, d.table, d.Parts)
		}
		out = append(out, d)
	}
	return out, nil
}

// installedPart tells whether a partition belongs to an installed server. The
// one for GRUB has no file system, so it goes by its type.
func installedPart(table string, p blockDev) bool {
	return table == "gpt" && (p.Label == sysLabel || p.Label == saveLabel || p.Label == espLabel || strings.EqualFold(p.PartType, "21686148-6449-6E6F-744E-656564454649"))
}

func freeSpace(size uint64, table string, parts []ServerPart) []FreeSpace {
	end := size/sector - alignment // the last MB holds the second copy of a GPT
	if table == "dos" {
		end = min(end, 1<<32-1)
	}
	parts = slices.Clone(parts)
	slices.SortFunc(parts, func(a, b ServerPart) int {
		if a.start < b.start {
			return -1
		}
		return 1
	})
	out := []FreeSpace{}
	at := uint64(alignment)
	gap := func(to uint64) {
		to -= to % alignment
		if to > at && (to-at)*sector >= minPartSize {
			out = append(out, FreeSpace{Start: at, Size: (to - at) * sector})
		}
	}
	for _, p := range parts {
		gap(min(p.start, end))
		next := p.start + p.Size/sector
		at = max(at, (next+alignment-1)/alignment*alignment)
	}
	gap(end)
	return out
}

// ---- partition and format ----

// What formatRequest.What can be.
const (
	formatDrive = "drive" // erase it, with one new partition
	formatPart  = "partition"
	formatFree  = "free" // a new partition in free space
)

type formatRequest struct {
	What string `json:"what"`
	// The drive that the administrator saw and confirmed.
	Device string `json:"device"`
	Model  string `json:"model"`
	Serial string `json:"serial"`
	Size   uint64 `json:"size"`

	Partition string `json:"partition"` // for formatPart
	FSUUID    string `json:"fsUuid"`    // what was on it
	Start     uint64 `json:"start"`     // for formatFree
	Bytes     uint64 `json:"bytes"`     // of the new partition, 0 for all there is

	FSType string `json:"fsType"`
	Name   string `json:"name"` // of the new storage
	Use    string `json:"use"`
}

// formats are the file systems that can be made, with the partition types for
// GPT and for old partition tables.
var formats = map[string]struct{ gpt, dos string }{
	"ntfs": {"EBD0A0A2-B9E5-4433-87C0-68B6B72699C7", "7"},
	"vfat": {"EBD0A0A2-B9E5-4433-87C0-68B6B72699C7", "c"},
	thinFS: {"E6D6D379-F507-44C2-A23C-238F2A3DF928", "8e"}, // not a file system, see thin.go
	"ext4": {"0FC63DAF-8483-4772-8E79-3D69D8477DE4", "83"},
}

// planFormat checks a request against what is in the server now. It returns
// the partition to format, or else the input for sfdisk that makes a new one.
func planFormat(in *formatRequest, drives []ServerDrive, st *State) (part *ServerPart, script string, err error) {
	t, ok := formats[in.FSType]
	if !ok {
		return nil, "", errors.New("choose a format")
	}
	i := slices.IndexFunc(drives, func(d ServerDrive) bool { return d.Device == in.Device })
	if i < 0 || drives[i].Model != in.Model || drives[i].Serial != in.Serial || drives[i].Size != in.Size {
		return nil, "", errors.New("that drive is not there any more, or another one is in its place. Look at the list again")
	}
	d := &drives[i]
	if d.Blocked != "" {
		return nil, "", errors.New("this drive can't be changed. " + d.Blocked)
	}
	if d.System && in.What == formatDrive {
		return nil, "", errors.New("the server is installed on this drive. Only its free space and its other partitions can be used")
	}
	inUse := func(p ServerPart) error {
		if p.System {
			return errors.New("this partition belongs to the installed server")
		}
		if p.PoolID != "" {
			name := "that is not in the list any more"
			if x := st.pool(p.PoolID); x != nil {
				name = x.Name
			}
			return fmt.Errorf("the thin storage %s is on it. Remove that one first", name)
		}
		if x := st.storage(p.StorageID); x != nil {
			return fmt.Errorf("storage %q is on it. Remove that storage first", x.Name)
		}
		return nil
	}
	var room uint64
	typ := t.gpt
	start := uint64(alignment)
	switch in.What {
	case formatDrive:
		for _, p := range d.Parts {
			if err := inUse(p); err != nil {
				return nil, "", err
			}
		}
		if d.Size < 2*minPartSize {
			return nil, "", errors.New("this drive is too small")
		}
		room = d.Size - 2<<20
	case formatFree:
		k := slices.IndexFunc(d.Free, func(f FreeSpace) bool { return f.Start == in.Start })
		if k < 0 {
			return nil, "", errors.New("the partitions have changed. Look at the list again")
		}
		room, start = d.Free[k].Size, in.Start
		if d.table == "dos" {
			typ = t.dos
		}
	case formatPart:
		k := slices.IndexFunc(d.Parts, func(p ServerPart) bool { return p.Device == in.Partition && p.FSUUID == in.FSUUID })
		if k < 0 {
			return nil, "", errors.New("the partitions have changed. Look at the list again")
		}
		part = &d.Parts[k]
		if err := inUse(*part); err != nil {
			return nil, "", err
		}
		room = part.Size
	default:
		return nil, "", errors.New("choose what to format")
	}
	size := room
	if in.Bytes > 0 && part == nil {
		size = in.Bytes
	}
	size -= size % (1 << 20)
	if size > room || size < minPartSize {
		return nil, "", fmt.Errorf("the partition must have between 64 MB and %d MB", room>>20)
	}
	if in.FSType == "vfat" && size >= 2<<40 {
		return nil, "", errors.New("FAT32 works only up to 2 TB")
	}
	if part == nil {
		script = fmt.Sprintf("start=%d, size=%d, type=%s\n", start, size/sector, typ)
	}
	return part, script, nil
}

var notLabel = regexp.MustCompile(`[^A-Za-z0-9 _-]+`)

// fsLabel makes a name for the drive that every file system accepts. Names
// that start with ORCH- mark our own drives.
func fsLabel(name, fsType string) string {
	l := strings.TrimSpace(notLabel.ReplaceAllString(name, ""))
	if strings.HasPrefix(strings.ToUpper(l), "ORCH-") {
		l = "ORCH " + l[5:]
	}
	n := map[string]int{"ntfs": 32, "ext4": 16, "vfat": 11}[fsType]
	if l = strings.TrimSpace(l[:min(len(l), n)]); l == "" {
		l = "STORAGE"
	}
	if fsType == "vfat" {
		l = strings.ToUpper(l)
	}
	return l
}

func (y *System) runFor(limit time.Duration, stdin, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	cmd := trace.Command(ctx, name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	if out, err := cmd.CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("the drive is too slow or does not answer (%s)", name)
		}
		l := strings.Split(strings.TrimSpace(string(out)), "\n")
		return fmt.Errorf("%s: %w: %s", name, err, l[len(l)-1])
	}
	return nil
}

// formatServerDrive does what was asked and adds the result as a storage.
func (s *Server) formatServerDrive(ctx context.Context, in *formatRequest) (id string, err error) {
	s.driveMu.Lock()
	defer s.driveMu.Unlock()
	st := s.store.Get()
	// Nothing may be erased for a storage that can't be added afterwards.
	x := Storage{Name: strings.TrimSpace(in.Name), Kind: "usb", FSUUID: "0000", Use: in.Use}
	if in.FSType == thinFS {
		err = st.freePoolName("", x.Name)
	} else if err = x.validate(); err == nil {
		err = st.freeName(&x)
	}
	if err != nil {
		return "", err
	}
	drives, err := s.serverDrives()
	if err != nil {
		return "", err
	}
	part, script, err := planFormat(in, drives, st)
	if err != nil {
		return "", err
	}
	dev := "/dev/" + in.Device
	d := drives[slices.IndexFunc(drives, func(d ServerDrive) bool { return d.Device == in.Device })]
	for _, p := range d.Parts {
		if p.StorageID == "" && (in.What == formatDrive || part != nil && p.Device == part.Device) {
			s.unmountDevice("/dev/" + p.Device) // of a storage that was just removed
		}
	}
	if s.sys.Dev {
		return "", errors.New("not in development mode")
	}
	if part == nil {
		args := []string{"--quiet", "--wipe", "always", "--wipe-partitions", "always"}
		if in.What == formatDrive {
			for _, p := range d.Parts { // so that no old file system shows up again later
				s.sys.runFor(time.Minute, "", "wipefs", "-a", "-q", "/dev/"+p.Device)
			}
			args = append(args, "--label", "gpt", dev)
		} else {
			args = append(args, "--append", "--no-reread", dev) // other partitions may be mounted
		}
		if err := s.sys.runFor(2*time.Minute, script, "sfdisk", args...); err != nil {
			return "", fmt.Errorf("the partition could not be made: %w", err)
		}
		if in.What == formatFree {
			// While another partition is mounted, sfdisk doesn't tell the kernel.
			s.sys.runFor(time.Minute, "", "partx", "-u", dev)
		}
		if part, err = s.newPartition(in, script); err != nil {
			return "", err
		}
	} else if part.Number > 0 {
		t := formats[in.FSType].gpt
		if d.table == "dos" {
			t = formats[in.FSType].dos
		}
		// Windows goes by the type. Without it, the rest still works.
		s.sys.runFor(time.Minute, "", "sfdisk", "--quiet", "--no-reread", "--part-type", dev, fmt.Sprint(part.Number), t)
		s.sys.with(ctx).run("udevadm", "settle", "--timeout=20")
	}
	dev = "/dev/" + part.Device
	label := fsLabel(in.Name, in.FSType)
	s.sys.runFor(time.Minute, "", "wipefs", "-a", "-q", dev)
	if in.FSType == thinFS {
		p, err := s.makePool(dev, x.Name)
		if err != nil {
			return "", err
		}
		s.events.add(ctx, 0, fmt.Sprintf("Made the thin storage %s on %s (%s)", p.Name, cmp.Or(in.Model, "a drive"), part.Device), nil)
		return p.ID, nil
	}
	switch in.FSType {
	case "ntfs":
		err = s.sys.runFor(10*time.Minute, "", "mkfs.ntfs", "-Q", "-F", "-L", label, dev)
	case "vfat":
		err = s.sys.runFor(10*time.Minute, "", "mkfs.vfat", "-F", "32", "-I", "-n", label, dev)
	case "ext4":
		err = s.sys.runFor(10*time.Minute, "", "mkfs.ext4", "-q", "-F", "-m", "0", "-L", label, dev)
	}
	if err != nil {
		return "", fmt.Errorf("the drive could not be formatted: %w", err)
	}
	s.sys.runFor(2*time.Minute, "", "blockdev", "--flushbufs", dev)
	uuid, err := s.sys.with(ctx).run("blkid", "-p", "-o", "value", "-s", "UUID", dev)
	if err != nil {
		return "", err
	}
	s.sys.with(ctx).run("udevadm", "trigger", "--action=change", dev)
	s.sys.with(ctx).run("udevadm", "settle", "--timeout=20") // makes the link that the storage is found by
	x.FSUUID = strings.TrimSpace(uuid)
	if err := s.addStorage(&x); err != nil {
		return "", err
	}
	s.events.add(ctx, 0, fmt.Sprintf("Formatted %s (%s) as storage %s", in.Model, part.Device, x.Name), nil)
	return x.ID, nil
}

// newPartition waits for the partition that sfdisk made.
func (s *Server) newPartition(in *formatRequest, script string) (*ServerPart, error) {
	var start uint64
	fmt.Sscanf(script, "start=%d,", &start)
	for range 20 {
		s.sys.run("udevadm", "settle", "--timeout=20")
		drives, err := s.serverDrives()
		if err != nil {
			return nil, err
		}
		for _, d := range drives {
			for _, p := range d.Parts {
				if d.Device == in.Device && d.Serial == in.Serial && p.Number > 0 && p.start == start {
					if _, err := os.Stat("/dev/" + p.Device); err == nil {
						return &p, nil
					}
				}
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return nil, errors.New("the new partition did not appear. Unplug the drive, plug it in again and look at the list")
}

// unmountDevice ends our own mounts of a partition.
func (s *Server) unmountDevice(dev string) {
	out, _ := s.sys.run("findmnt", "-n", "-r", "-o", "TARGET", "--source", dev)
	for _, dir := range strings.Fields(out) {
		if filepath.Dir(dir) == s.cfg.StorageDir {
			s.storage.unexport(dir, s.store.Get().Settings)
			s.sys.run("umount", dir)
		}
	}
}

// ---- check for errors ----

// checkDrive repairs the file system of a storage, which is needed when the
// server or the drive lost power while something was written.
func (s *Server) checkDrive(id string) error {
	s.driveMu.Lock()
	defer s.driveMu.Unlock()
	st := s.store.Get()
	x := st.storage(id)
	if x == nil || x.Kind != "usb" {
		return errors.New("only a drive in this server can be checked")
	}
	if s.shareOpen(id) {
		return errWriting
	}
	for _, c := range st.Clients {
		if a := s.hub.get(c.ID); a.vmRuns() && c.usesFile(id, "") || slices.ContainsFunc(c.Uses, func(u DiskUse) bool { return u.Storage == id }) {
			return fmt.Errorf("a VM or container of %s uses a file on this drive. Shut it down first", c.Name)
		}
	}
	dev, err := filepath.EvalSymlinks("/dev/disk/by-uuid/" + x.FSUUID)
	if err != nil {
		return errors.New("the drive is not plugged in")
	}
	typ, _ := s.sys.run("blkid", "-o", "value", "-s", "TYPE", dev)
	typ = strings.TrimSpace(typ)
	dir := filepath.Join(s.cfg.StorageDir, id)
	if typ == "ntfs" {
		if _, err := os.Stat(filepath.Join(dir, "hiberfil.sys")); err == nil {
			return errors.New("a Windows that is not fully shut down is on this drive. Start it and shut it down with the Shift key held")
		}
	}
	if !s.storage.pause(id) {
		return errWriting
	}
	defer s.storage.Kick()
	defer s.storage.resume()
	s.storage.unexport(dir, st.Settings)
	s.sys.run("exportfs", "-f")
	if _, err := s.sys.run("mountpoint", "-q", dir); err == nil {
		if _, err := s.sys.run("umount", dir); err != nil {
			return errors.New("a client still reads from this drive. Try again in a minute")
		}
	}
	const limit = 30 * time.Minute
	switch typ {
	case "ntfs":
		err = s.sys.runFor(limit, "", "ntfsfix", "-d", dev)
	case "ext4", "ext3", "ext2":
		err = s.sys.runFor(limit, "", "e2fsck", "-f", "-y", dev)
	case "vfat":
		err = s.sys.runFor(limit, "", "fsck.vfat", "-a", "-w", dev)
	default:
		return fmt.Errorf("drives with the format %s can't be checked here", typ)
	}
	var e *exec.ExitError
	if errors.As(err, &e) && e.ExitCode() == 1 && typ != "ntfs" {
		err = nil // errors were found and corrected
	}
	if err != nil {
		return fmt.Errorf("the drive has errors that can't be repaired here. Check it on a Windows or Linux PC (%w)", err)
	}
	return nil
}

// ---- routes ----

func (s *Server) driveRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/drives", func(w http.ResponseWriter, r *http.Request) {
		l, err := s.serverDrives()
		if err != nil {
			httpError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, l)
	})
	mux.HandleFunc("POST /api/drives/format", func(w http.ResponseWriter, r *http.Request) {
		var in formatRequest
		if !readJSON(w, r, &in) {
			return
		}
		id, err := s.formatServerDrive(r.Context(), &in)
		if err != nil {
			s.events.add(r.Context(), 0, "Format drive "+in.Device, err)
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]string{"id": id})
	})
	mux.HandleFunc("POST /api/storages/{id}/check", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		err := s.checkDrive(id)
		if x := s.store.Get().storage(id); x != nil {
			s.events.add(r.Context(), 0, "Check drive "+x.Name, err)
		}
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
}
