package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/fsusage"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// The partitions of drives and how full they are. What is mounted is asked with
// statfs. Everything else is read from the records of the file system itself,
// so a VM can go on using the drive.

type layoutDev struct {
	Name     string      `json:"name"`
	Type     string      `json:"type"`
	Size     uint64      `json:"size"`
	FSType   string      `json:"fstype"`
	Label    string      `json:"label"`
	PartType string      `json:"parttype"`
	PartUUID string      `json:"partuuid"`
	Table    string      `json:"pttype"`
	Number   int         `json:"partn"`
	Start    uint64      `json:"start"` // in sectors of 512 bytes, whatever the drive has
	Mounts   []string    `json:"mountpoints"`
	Children []layoutDev `json:"children"`
}

func listLayout(ctx context.Context, dev string) (*layoutDev, error) {
	out, err := trace.Command(ctx, "lsblk", "-J", "-b", "-o", "NAME,TYPE,SIZE,FSTYPE,LABEL,PARTTYPE,PARTUUID,PTTYPE,PARTN,START,MOUNTPOINTS", dev).Output()
	var in struct {
		Blockdevices []layoutDev `json:"blockdevices"`
	}
	if err != nil || json.Unmarshal(out, &in) != nil || len(in.Blockdevices) != 1 {
		return nil, errors.New("the drive can't be read")
	}
	d := &in.Blockdevices[0]
	for _, x := range append([]*layoutDev{d}, pointers(d.Children)...) { // udev may not know a disk that just appeared
		if x.FSType == "" && (x != d || len(d.Children) == 0) {
			b := block{Path: "/dev/" + x.Name, Label: x.Label, PartType: x.PartType}
			probe(ctx, &b)
			x.FSType, x.Label, x.PartType = b.FSType, b.Label, b.PartType
		}
	}
	return d, nil
}

func pointers[T any](l []T) []*T {
	out := make([]*T, len(l))
	for i := range l {
		out[i] = &l[i]
	}
	return out
}

// What a partition is for, by its type in a GPT or in an old partition table.
var layoutRoles = map[string]string{
	"21686148-6449-6e6f-744e-656564454649": "Boot program (BIOS)", "0657fd6d-a4ab-43c4-84e5-0933c84b4f4f": "Swap",
	"bc13c2ff-59e6-4262-a352-b275fd6f7172": "Boot files", "e6d6d379-f507-44c2-a23c-238f2a3df928": "LVM",
	"0x27": "Windows recovery", "0xef": "EFI system", "0x82": "Swap", "0x8e": "LVM",
}

func layoutRole(t string) string {
	t = strings.ToLower(t)
	return cmp.Or(partRoles[t], layoutRoles[t])
}

// minGap is the smallest free space that is shown. Partitions start at whole megabytes.
const minGap = 2 << 20

// layoutParts lists the partitions with the free space between them.
func layoutParts(d *layoutDev) []proto.LayoutPart {
	out := []proto.LayoutPart{}
	part := func(x *layoutDev) proto.LayoutPart {
		return proto.LayoutPart{Number: x.Number, Name: x.Name, ID: strings.ToLower(x.PartUUID), Start: x.Start * 512, Size: x.Size, FSType: x.FSType, Label: x.Label, Role: layoutRole(x.PartType)}
	}
	var parts []*layoutDev
	for _, x := range pointers(d.Children) {
		// An extended partition is only the frame around others.
		if x.Type == "part" && !slices.Contains([]string{"0x5", "0xf", "0x85"}, x.PartType) {
			parts = append(parts, x)
		}
	}
	if len(parts) == 0 && d.Table == "" && (d.FSType != "" || len(d.Children) > 0) {
		x := part(d)
		x.Start, x.Number, x.ID = 0, 0, ""
		return append(out, x)
	}
	slices.SortFunc(parts, func(a, b *layoutDev) int { return cmp.Compare(a.Start, b.Start) })
	at := uint64(1 << 20)
	gap := func(to uint64) {
		if to > at && to-at >= minGap {
			out = append(out, proto.LayoutPart{Free: true, Start: at, Size: to - at})
		}
	}
	for _, x := range parts {
		gap(x.Start * 512)
		out = append(out, part(x))
		at = max(at, x.Start*512+x.Size)
	}
	gap(d.Size)
	return out
}

// readLayout answers proto.CmdLayout.
func (a *Agent) readLayout(ctx context.Context, data []byte) (json.RawMessage, error) {
	var in proto.ReadLayout
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, proto.LayoutTimeout)
	defer cancel()
	out := []proto.DriveLayout{}
	if in.Disk != nil {
		l, err := a.vmDiskLayout(ctx, &in)
		if err != nil {
			return nil, err
		}
		return json.Marshal(append(out, *l))
	}
	stable := stablePaths()
	for _, p := range in.Paths {
		l := &proto.DriveLayout{Path: p, Parts: []proto.LayoutPart{}}
		dev, err := filepath.EvalSymlinks(p)
		switch {
		case err != nil || !strings.HasPrefix(dev, "/dev/"):
			l.Error = "the drive is not plugged in"
		case a.restores(dev):
			l.Error = "a backup is being restored to this drive"
		default:
			if err = a.drive(ctx, l, dev, in.Keys, stable); err != nil {
				l.Error = err.Error()
			}
			l.Live = a.inVM(dev)
		}
		out = append(out, *l)
	}
	return json.Marshal(out)
}

// restores tells that a job writes to the whole drive.
func (a *Agent) restores(dev string) bool {
	st := a.jobs.status()
	return st.Running() && st.Kind == proto.JobRestore && slices.ContainsFunc(st.Drives, func(p string) bool { return sameDrive(p, dev) })
}

func (a *Agent) inVM(dev string) bool {
	return slices.ContainsFunc(a.vms.drives(), func(p string) bool { return sameDrive(p, dev) })
}

// drive fills in a layout from a block device.
func (a *Agent) drive(ctx context.Context, l *proto.DriveLayout, dev string, keys []string, stable map[string]string) error {
	d, err := listLayout(ctx, dev)
	if err != nil {
		return err
	}
	l.Size, l.Table, l.Parts = d.Size, d.Table, layoutParts(d)
	for i := range l.Parts {
		p := &l.Parts[i]
		if p.Free {
			continue
		}
		x := d
		if j := slices.IndexFunc(d.Children, func(c layoutDev) bool { return c.Name == p.Name }); j >= 0 {
			x = &d.Children[j]
		}
		p.Path = cmp.Or(stable[p.Name], "/dev/"+p.Name)
		measure(ctx, p, x, keys)
	}
	return nil
}

// measure finds out how full a partition is, or says why it can't.
func measure(ctx context.Context, p *proto.LayoutPart, d *layoutDev, keys []string) {
	dev := "/dev/" + d.Name
	for _, m := range d.Mounts {
		if total, used, err := mountUsage(m); strings.HasPrefix(m, "/") && err == nil {
			p.Total, p.Used = total, used
			return
		}
	}
	var err error
	switch kind := p.FSType; {
	case kind == "BitLocker":
		p.Total, p.Used, err = bitLockerUsage(ctx, dev, keys)
	case kind == "LVM2_member":
		err = volumeUsage(ctx, p, dev)
	case fsusage.Known(kind):
		p.Total, p.Used, err = usageOf(ctx, dev, kind)
	case kind == "crypto_LUKS":
		err = errors.New("it is encrypted")
	case kind == "swap" || kind == "" && p.Role != "":
	case kind == "":
		err = errors.New("it has no file system that is known")
	default:
		err = errors.New("how full it is can't be read from this file system")
	}
	if err != nil {
		p.Total, p.Used, p.Note = 0, 0, err.Error()
	}
}

func mountUsage(dir string) (total, used uint64, err error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(dir, &s); err != nil {
		return 0, 0, err
	}
	if s.Blocks == 0 {
		return 0, 0, errors.New("empty")
	}
	n := uint64(s.Bsize)
	return s.Blocks * n, (s.Blocks - s.Bfree) * n, nil
}

// usageOf reads a file system that is not mounted here. A drive that hangs
// doesn't hold up the others.
func usageOf(ctx context.Context, dev, kind string) (total, used uint64, err error) {
	type answer struct {
		total, used uint64
		err         error
	}
	ch := make(chan answer, 1)
	go func() {
		f, err := os.Open(dev)
		if err != nil {
			ch <- answer{err: errors.New("it can't be opened")}
			return
		}
		defer f.Close()
		// A VM writes past what this system remembers of the drive.
		unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED)
		x := answer{}
		x.total, x.used, x.err = fsusage.Read(f, kind)
		ch <- x
	}()
	select {
	case x := <-ch:
		return x.total, x.used, x.err
	case <-time.After(40 * time.Second):
	case <-ctx.Done():
	}
	return 0, 0, errors.New("reading it took too long")
}

var errNoKey = errors.New("it is locked with BitLocker. Save its recovery key on this page to see how full it is")

// bitLockerUsage opens the volume for a moment, through a device that the kernel keeps read-only.
func bitLockerUsage(ctx context.Context, dev string, keys []string) (total, used uint64, err error) {
	info := readBitLocker(dev)
	if info.ClearKey {
		keys = append([]string{"none"}, keys...)
	}
	if len(keys) == 0 {
		return 0, 0, errNoKey
	}
	b, err := trace.Command(ctx, "losetup", "--read-only", "--find", "--show", "--", dev).Output()
	loop := strings.TrimSpace(string(b))
	if err != nil || loop == "" {
		return 0, 0, errors.New("it can't be opened")
	}
	bg := context.WithoutCancel(ctx)
	defer run(bg, "losetup", "-d", loop)
	name := "look-" + filepath.Base(loop)
	if !unlock(ctx, loop, name, keys) {
		return 0, 0, errNoKey
	}
	defer run(bg, "cryptsetup", "close", name)
	return usageOf(ctx, "/dev/mapper/"+name, "ntfs")
}

// ---- LVM ----

type lvmReport struct {
	Report []struct {
		PV []map[string]string `json:"pv"`
		LV []map[string]string `json:"lv"`
	} `json:"report"`
}

// volumeUsage lists the logical volumes of a partition. Only the server has
// LVM's tools. On a client they would switch on the volumes of its VMs.
func volumeUsage(ctx context.Context, p *proto.LayoutPart, dev string) error {
	if _, err := exec.LookPath("lvs"); err != nil {
		return errors.New("it holds LVM volumes, which are only shown for drives in the server")
	}
	var pvs, lvs lvmReport
	ask := func(to *lvmReport, tool, fields string, more ...string) error {
		out, err := trace.Command(ctx, tool, append([]string{"--reportformat", "json", "--units", "b", "--nosuffix", "-o", fields}, more...)...).Output()
		if err != nil || json.Unmarshal(out, to) != nil || len(to.Report) == 0 {
			return errors.New("its LVM volumes can't be read")
		}
		return nil
	}
	if err := ask(&pvs, "pvs", "vg_name", dev); err != nil {
		return err
	}
	if len(pvs.Report[0].PV) == 0 || pvs.Report[0].PV[0]["vg_name"] == "" {
		return errors.New("no LVM volumes are on it yet")
	}
	p.Group = pvs.Report[0].PV[0]["vg_name"]
	if err := ask(&lvs, "lvs", "lv_name,lv_size,data_percent,pool_lv,lv_layout", p.Group); err != nil {
		return err
	}
	p.Volumes, p.Used = lvmVolumes(lvs.Report[0].LV)
	p.Total = p.Size
	p.Used = min(p.Used, p.Total)
	return nil
}

// lvmVolumes also adds up what is used: all of a normal volume, and the part of
// a thin pool that has data.
func lvmVolumes(l []map[string]string) (out []proto.LayoutVolume, used uint64) {
	for _, x := range l {
		v := proto.LayoutVolume{Name: x["lv_name"], Thin: x["pool_lv"] != "", Pool: strings.Contains(x["lv_layout"], "pool")}
		v.Size, _ = strconv.ParseUint(x["lv_size"], 10, 64)
		v.Used = v.Size
		if pct, err := strconv.ParseFloat(x["data_percent"], 64); err == nil {
			v.Used = uint64(float64(v.Size) * min(pct, 100) / 100)
		} else if v.Thin || v.Pool {
			v.Used = 0
		}
		if !v.Thin {
			used += v.Used
		}
		out = append(out, v)
	}
	return out, used
}

// ---- disks of VMs ----

// vmDiskLayout looks at a disk that is a file or block storage. While the VM
// runs, QEMU itself shows it, because nobody else may open it.
func (a *Agent) vmDiskLayout(ctx context.Context, in *proto.ReadLayout) (*proto.DriveLayout, error) {
	if in.Disk.CDROM || in.Disk.Kind == proto.DiskDrive {
		return nil, errors.New("this is not a virtual drive")
	}
	v, err := a.vms.get(in.VM)
	if err != nil {
		return nil, err
	}
	if err := errors.Join(a.jobs.busy(), a.san.busy()); err != nil { // those may have it open
		return nil, err
	}
	v.op.Lock()
	defer v.op.Unlock()
	l := &proto.DriveLayout{Parts: []proto.LayoutPart{}}
	show := func(x *vmDisk) error {
		if err := loadNBD(ctx); err != nil {
			return err
		}
		a.ct.slots.Lock()
		dev, detach, err := v.attachNBD(ctx, x, false)
		a.ct.slots.Unlock()
		if err != nil {
			return err
		}
		defer detach()
		err = a.drive(ctx, l, dev, in.Keys, nil)
		for i := range l.Parts { // its names here are only for this moment
			p := &l.Parts[i]
			p.Name, p.Path = "", ""
			if p.Note == errNoKey.Error() {
				p.Note = "it is locked with BitLocker"
			}
		}
		return err
	}
	if q, err := v.conn(); err == nil {
		l.Live = true
		return l, v.whileRunning(ctx, q, *in.Disk, show)
	}
	if in.Source == nil {
		return nil, errors.New("the VM was just shut down. Try again")
	}
	src := *in.Source
	src.ReadOnly, src.Create, src.Prepare = true, 0, nil
	defer v.closeDisks(ctx)
	x, err := v.openDisk(ctx, *in.Disk, &src)
	if err != nil {
		return nil, err
	}
	x.node["read-only"] = true
	if f, ok := x.node["file"].(obj); ok {
		f["read-only"] = true
	}
	return l, show(x)
}

const lookExport = "orch-look"

// whileRunning has QEMU offer a disk of the running VM for reading.
func (v *vmManager) whileRunning(ctx context.Context, q *qmp, d proto.VMDisk, f func(*vmDisk) error) error {
	v.mu.Lock()
	have := v.cfg.Disk(d.ID)
	same := have != nil && !have.CDROM && have.SameDisc(d) && have.Connection == d.Connection
	v.mu.Unlock()
	if !same {
		return errors.New("the running VM does not use this disk. It gets it at its next start")
	}
	if hasBlockJob(q, snapJob) {
		return errors.New("the disk is being backed up")
	}
	bg, sock := context.WithoutCancel(ctx), v.file("look.sock")
	done := func() {
		q.call(bg, "block-export-del", obj{"id": lookExport, "mode": "hard"})
		q.call(bg, "nbd-server-stop", nil)
		os.Remove(sock)
	}
	done() // what an earlier one left
	defer done()
	if _, err := q.call(ctx, "nbd-server-start", obj{"addr": obj{"type": "unix", "data": obj{"path": sock}}}); err != nil {
		return err
	}
	if _, err := q.call(ctx, "block-export-add", obj{"id": lookExport, "type": "nbd", "node-name": d.Node(), "name": "look", "writable": false}); err != nil {
		return fmt.Errorf("the running VM does not show its disk: %w", err)
	}
	return f(&vmDisk{VMDisk: d, node: obj{"driver": "raw", "read-only": true,
		"file": obj{"driver": "nbd", "export": "look", "server": obj{"type": "unix", "path": sock}, "read-only": true}}})
}

// ---- the biggest folders ----

// readFolders answers proto.CmdFolders.
func (a *Agent) readFolders(ctx context.Context, data []byte) (json.RawMessage, error) {
	var in proto.ReadFolders
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, err
	}
	dev, err := filepath.EvalSymlinks(in.Partition)
	drive, err2 := filepath.EvalSymlinks(in.Drive)
	if err != nil || err2 != nil {
		return nil, errors.New("the drive is not plugged in")
	}
	switch {
	case a.restores(drive):
		return nil, errors.New("a backup is being restored to this drive")
	case a.inVM(dev) || a.inVM(drive):
		return nil, errors.New("a VM is using this drive. Shut it down first")
	}
	d, err := listLayout(ctx, drive)
	if err != nil {
		return nil, err
	}
	var part *layoutDev
	for _, x := range append([]*layoutDev{d}, pointers(d.Children)...) {
		if "/dev/"+x.Name == dev {
			part = x
		}
	}
	if part == nil {
		return nil, errors.New("this partition is not on the drive any more")
	}
	v, err := openVolume(ctx, proto.Partition{Name: part.Name, Path: dev, FSType: part.FSType, Label: part.Label, Type: part.PartType}, in.Keys, false)
	if err != nil {
		return nil, err
	}
	defer v.close()
	wctx, stop := context.WithTimeout(ctx, proto.FoldersTimeout-time.Minute)
	defer stop()
	out, err := folderSizes(wctx, v.dir)
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

const (
	folderDepth = 3  // below the top folder
	folderCount = 30 // in the answer
)

// folderSizes adds up what the files in the folders take on the drive.
func folderSizes(ctx context.Context, root string) (*proto.FolderSizes, error) {
	var top syscall.Stat_t
	if err := syscall.Stat(root, &top); err != nil {
		return nil, errors.New("the files can't be read")
	}
	out, sums, linked := &proto.FolderSizes{}, map[string]uint64{}, map[uint64]bool{}
	err := filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			out.Skipped++
			if e != nil && e.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		i, err := e.Info()
		if err != nil {
			return nil
		}
		st, ok := i.Sys().(*syscall.Stat_t)
		if !ok {
			return nil
		}
		if e.IsDir() {
			if st.Dev != top.Dev { // another drive is mounted there
				return fs.SkipDir
			}
			return nil
		}
		if st.Nlink > 1 { // one file with several names
			if linked[st.Ino] {
				return nil
			}
			linked[st.Ino] = true
		}
		n := uint64(st.Blocks) * 512
		out.Total, out.Files = out.Total+n, out.Files+1
		rel, _ := filepath.Rel(root, filepath.Dir(p))
		if rel == "." {
			return nil
		}
		at := 0
		for range folderDepth {
			j := strings.IndexByte(rel[at:], '/')
			if j < 0 {
				sums[rel] += n
				break
			}
			sums[rel[:at+j]] += n
			at += j + 1
		}
		return nil
	})
	out.Partial = err != nil
	for p, n := range sums {
		out.Folders = append(out.Folders, proto.FolderSize{Path: strings.ToValidUTF8(p, "?"), Bytes: n})
	}
	slices.SortFunc(out.Folders, func(a, b proto.FolderSize) int {
		return cmp.Or(cmp.Compare(b.Bytes, a.Bytes), cmp.Compare(a.Path, b.Path))
	})
	out.Folders = out.Folders[:min(len(out.Folders), folderCount)]
	if out.Folders == nil {
		out.Folders = []proto.FolderSize{}
	}
	return out, nil
}
