package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/richardjenniss/orchestration-server/internal/linread"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/winread"
)

// Asset records of what runs on this client.

func emptyRecord() *proto.Record {
	return &proto.Record{Hardware: proto.Hardware{Disks: []proto.HWDisk{}}, Volumes: []proto.WinVolume{}, Windows: []proto.Windows{}, Notes: []string{}}
}

// readVMRecord answers proto.CmdVMRecord. It only reads the disks, and no VM
// starts meanwhile.
func (a *Agent) readVMRecord(ctx context.Context, data []byte) (json.RawMessage, error) {
	var in proto.ReadVMRecord
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, proto.RecordTimeout)
	defer cancel()
	a.gate.Lock()
	defer a.gate.Unlock()
	if err := errors.Join(a.jobs.busy(), a.san.busy()); err != nil {
		return nil, err
	}
	v, err := a.vms.get(in.VM)
	if err != nil {
		return nil, err
	}
	v.op.Lock()
	defer v.op.Unlock()
	if _, err := v.conn(); err == nil {
		return nil, errors.New("the VM was just started")
	}
	if err := loadNBD(ctx); err != nil {
		return nil, err
	}
	r := emptyRecord()
	r.DrivesRead = true
	defer v.closeDisks(ctx)
	for _, d := range in.Disks {
		if d.CDROM {
			continue
		}
		// One disk that can't be opened doesn't keep the others from being read.
		if err := a.readVMDisk(ctx, v, r, d, in.Sources[d.ID], in.Keys); err != nil {
			r.Notes = append(r.Notes, fmt.Sprintf("The disk %s could not be read: %v", d.ID, err))
		}
	}
	if ctx.Err() != nil {
		return nil, errors.New("reading the disks took too long")
	}
	return json.Marshal(r)
}

func (a *Agent) readVMDisk(ctx context.Context, v *vmManager, r *proto.Record, d proto.VMDisk, s *proto.DiskSource, keys []string) (err error) {
	var dev string
	if d.Kind == proto.DiskDrive {
		if err := checkFree(ctx, d.Path); err != nil {
			return err
		}
		if dev, err = filepath.EvalSymlinks(d.Path); err != nil {
			return errors.New("the drive is not there any more")
		}
	} else {
		if s == nil {
			return errors.New("the server did not say where it is")
		}
		src := *s
		src.ReadOnly, src.Create, src.Prepare = true, 0, nil
		x, err := v.openDisk(ctx, d, &src)
		if err != nil {
			return err
		}
		nbdArgs(x, false) // marks every part of it as read-only
		a.ct.slots.Lock()
		nbd, detach, err := v.attachNBD(ctx, x, false)
		a.ct.slots.Unlock()
		if err != nil {
			return err
		}
		defer detach()
		dev = nbd
	}
	blocks := blocksOf(ctx, dev)
	if len(blocks) == 0 {
		return errors.New("it can't be opened")
	}
	r.Hardware.Disks = append(r.Hardware.Disks, proto.HWDisk{Name: d.ID, Slot: d.ID, MiB: int(blocks[0].Size >> 20)})
	part := &proto.Record{}
	readDrives(ctx, part, blocks, keys, winread.ReadGuest)
	readLinuxDrives(ctx, part, blocks)
	renameDisk(part, blocks, dev, d.ID)
	r.Volumes, r.Windows, r.Notes = append(r.Volumes, part.Volumes...), append(r.Windows, part.Windows...), append(r.Notes, part.Notes...)
	return nil
}

// blocksOf lists one drive with its partitions.
func blocksOf(ctx context.Context, dev string) []block {
	var in struct {
		Blockdevices []block `json:"blockdevices"`
	}
	json.Unmarshal([]byte(output(ctx, "lsblk", "-J", "-b", "-p", "-o", "NAME,TYPE,SIZE,FSTYPE,LABEL,PARTTYPE", dev)), &in)
	for i := range in.Blockdevices {
		b := &in.Blockdevices[i]
		probe(ctx, b)
		for j := range b.Children {
			probe(ctx, &b.Children[j])
		}
	}
	return in.Blockdevices
}

// probe asks the device itself for what udev doesn't know yet.
func probe(ctx context.Context, b *block) {
	if b.FSType != "" {
		return
	}
	for _, l := range strings.Split(output(ctx, "blkid", "-p", "-o", "export", b.Path), "\n") {
		k, v, _ := strings.Cut(l, "=")
		switch k {
		case "TYPE":
			b.FSType = v
		case "LABEL":
			b.Label = cmp.Or(b.Label, v)
		case "PART_ENTRY_TYPE":
			b.PartType = cmp.Or(b.PartType, v)
		}
	}
}

// renameDisk replaces the names that the disk had here for a moment, such as
// /dev/nbd3p2, with those of the VM: disk0p2.
func renameDisk(r *proto.Record, blocks []block, dev, id string) {
	var paths []string
	for _, b := range blocks {
		b.each(func(x block) { paths = append(paths, x.Path) })
	}
	slices.SortFunc(paths, func(a, b string) int { return cmp.Compare(len(b), len(a)) }) // p12 before p1
	var pairs []string
	for _, p := range paths {
		n := strings.TrimPrefix(strings.TrimPrefix(p, dev), "p")
		switch {
		case p == dev:
			pairs = append(pairs, p, id)
		case strings.HasPrefix(p, dev):
			pairs = append(pairs, p, id+"p"+n)
		}
	}
	names := strings.NewReplacer(pairs...)
	for i := range r.Volumes {
		r.Volumes[i].Path = names.Replace(r.Volumes[i].Path)
	}
	for i := range r.Windows {
		r.Windows[i].Volume = names.Replace(r.Windows[i].Volume)
	}
	for i := range r.Notes {
		r.Notes[i] = names.Replace(r.Notes[i])
	}
}

// readCTRecord answers proto.CmdCTRecord.
func (a *Agent) readCTRecord(ctx context.Context, data []byte) (json.RawMessage, error) {
	var in proto.ReadCTRecord
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, err
	}
	if !ctIDRE.MatchString(in.Start.ID) || in.Start.Template == nil {
		return nil, errors.New("the server sent an incomplete container")
	}
	ctx, cancel := context.WithTimeout(ctx, proto.RecordTimeout)
	defer cancel()
	a.gate.Lock() // a backup could have its disk open
	defer a.gate.Unlock()
	defer a.ct.lock(in.Start.ID)()
	r := emptyRecord()
	var err error
	if c := a.ct.get(in.Start.ID); c != nil && c.pid() != 0 {
		err = readLinux(ctx, r, c.file("root"), func() ([]byte, error) {
			return linread.Output(ctx, c.attach(ctx, nil, linread.RPMQuery...).Cmd)
		})
	} else if err = a.jobs.busy(); err == nil {
		err = a.readStopped(ctx, r, &in)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(r)
}

func (a *Agent) readStopped(ctx context.Context, r *proto.Record, in *proto.ReadCTRecord) error {
	c := a.ct.newContainer(in.Start)
	c.cleanup(ctx)
	if err := os.MkdirAll(c.dir, 0o711); err != nil {
		return err
	}
	defer c.cleanup(ctx)
	dir := c.file("root")
	if !in.New {
		c.peek = true
		_, err := a.ct.open(ctx, c, false)
		if c.unclean {
			r.Notes = append(r.Notes, "The container was not shut down properly, so its last changes can be missing here. Starting it once repairs its disk.")
		}
		if in.New = errors.Is(err, errNeverStarted); err != nil && !in.New {
			return err
		}
	}
	if in.New {
		dir = c.file("lower")
		if err := os.MkdirAll(dir, 0o711); err != nil {
			return err
		}
		if isMounted(dir) { // by open
			return readLinux(ctx, r, dir, nil)
		}
		if err := a.ct.openTemplate(ctx, c); err != nil {
			return fmt.Errorf("template %s: %w", in.Start.Template.Label, err)
		}
	}
	return readLinux(ctx, r, dir, nil)
}

func readLinux(ctx context.Context, r *proto.Record, dir string, rpm func() ([]byte, error)) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	w, notes, err := linread.Read(linread.Dir{Root: root}, rpm)
	if err != nil {
		return err
	}
	w.Build, w.Arch = linread.Kernel() // containers share it
	r.Windows, r.Notes = append(r.Windows, w), append(r.Notes, notes...)
	return nil
}
