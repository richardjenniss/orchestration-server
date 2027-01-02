package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// A disk of the VM that is a file or on block storage appears as a block device
// for the time of a backup or restore, so that these work as with a real drive.
//
// While the VM runs, the device shows the disk as it was at one moment: QEMU
// puts what the VM overwrites into a file on the target first (copy before
// write), and offers the old state over NBD. The VM doesn't notice.

const (
	snapNode   = "orch-snap"
	snapJob    = "orch-snap-job"
	snapExport = "orch-snap-export"
	snapFile   = ".orchestration-snapshot.qcow2"
)

// diskDevice is a VM's disk as a block device.
type diskDevice struct {
	size  uint64
	check func() error // whether what was read until now belongs together
	close func()
}

func (d *diskDevice) Close() {
	if d != nil && d.close != nil {
		d.close()
		d.close = nil
	}
}

// attachDisk makes proto.VMDiskDevice. dir can hold what the VM overwrites meanwhile.
func (v *vmManager) attachDisk(ctx context.Context, d proto.VMDisk, s *proto.DiskSource, write bool, dir string) (*diskDevice, error) {
	v.op.Lock()
	defer v.op.Unlock()
	if err := loadNBD(ctx); err != nil {
		return nil, err
	}
	detachNBD(ctx)
	if q, err := v.conn(); err == nil {
		if write {
			return nil, errors.New("the VM is running. Shut it down first")
		}
		return v.snapshot(ctx, q, d, dir)
	}
	if s == nil {
		return nil, errors.New("the VM was just shut down. Try again")
	}
	src := *s
	src.ReadOnly, src.Create = !write, 0
	done := func() { detachNBD(ctx); v.closeDisks(ctx) }
	x, err := v.openDisk(ctx, d, &src)
	if err != nil {
		done()
		return nil, fmt.Errorf("%s: %w", s.Label, err)
	}
	size, err := connectNBD(ctx, nbdArgs(x, write))
	if err != nil {
		done()
		return nil, fmt.Errorf("%s: %w", s.Label, err)
	}
	return &diskDevice{size: size, check: func() error { return nil }, close: done}, nil
}

// loadNBD makes the devices: the first is proto.VMDiskDevice, the others are for
// containers. The number only counts when the module is loaded.
func loadNBD(ctx context.Context) error {
	if out, err := trace.Plain(ctx, "modprobe", "nbd", fmt.Sprintf("nbds_max=%d", maxNBD), "max_part=31").CombinedOutput(); err != nil {
		return fmt.Errorf("the disk can't be opened: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

const maxNBD = 33

// nbdArgs are qemu-nbd's arguments for a disk that openDisk returned.
func nbdArgs(x *vmDisk, write bool) []string {
	delete(x.node, "node-name")
	x.node["read-only"] = !write
	if f, ok := x.node["file"].(obj); ok {
		f["read-only"] = !write
	}
	args := slices.Clone(x.args)
	for i := range args {
		if args[i] == "-object" {
			args[i] = "--object"
		}
	}
	if !write {
		args = append(args, "--read-only")
	}
	return append(args, "json:"+jsonArg(x.node))
}

func connectNBD(ctx context.Context, args []string) (uint64, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	// The daemon keeps its output open, so it can't be a pipe that is read to the end.
	f, err := os.CreateTemp("", "nbd-")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	defer os.Remove(f.Name())
	cmd := trace.Command(ctx, "qemu-nbd", append([]string{"--fork", "--connect=" + proto.VMDiskDevice}, args...)...)
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Run(); err != nil {
		why := strings.TrimSpace(strings.ReplaceAll(readFile(f.Name()), "qemu-nbd: ", ""))
		if why == "" {
			why = err.Error()
		}
		return 0, fmt.Errorf("the disk can't be opened: %s", why)
	}
	for range 100 {
		if n := counter("/sys/class/block/" + filepath.Base(proto.VMDiskDevice) + "/size"); n > 0 {
			run(ctx, "udevadm", "settle")
			return n * 512, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return 0, errors.New("the disk can't be opened")
}

func detachNBD(ctx context.Context) {
	name := filepath.Base(proto.VMDiskDevice)
	if _, err := os.Stat("/sys/class/block/" + name + "/pid"); err != nil {
		return
	}
	trace.Plain(ctx, "qemu-nbd", "--disconnect", proto.VMDiskDevice).Run()
	for range 50 {
		if _, err := os.Stat("/sys/class/block/" + name + "/pid"); err != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// snapshot is attachDisk for a running VM.
func (v *vmManager) snapshot(ctx context.Context, q *qmp, d proto.VMDisk, dir string) (*diskDevice, error) {
	v.mu.Lock()
	have := v.cfg.Disk(d.ID)
	same := have != nil && !have.CDROM && have.SameDisc(d) && have.Connection == d.Connection
	v.mu.Unlock()
	if !same {
		return nil, errors.New("the running VM does not use this disk. It gets it at its next start")
	}
	size := v.diskStates(q)[d.ID].size
	if size == 0 {
		return nil, errors.New("the VM did not tell the size of the disk")
	}
	file, sock := filepath.Join(dir, snapFile), v.file("snap.sock")
	done := func() {
		detachNBD(ctx)
		dropSnapshot(ctx, q)
		os.Remove(sock)
		os.Remove(file)
	}
	done() // what an earlier one left
	if err := run(ctx, "qemu-img", "create", "-q", "-f", "qcow2", file, fmt.Sprint(size)); err != nil {
		return nil, err
	}
	for _, c := range []struct {
		cmd  string
		args obj
	}{
		{"blockdev-add", obj{"driver": "qcow2", "node-name": snapNode, "file": obj{"driver": "file", "filename": file}, "backing": d.Node()}},
		{"blockdev-backup", obj{"job-id": snapJob, "device": d.Node(), "target": snapNode, "sync": "none"}},
		{"nbd-server-start", obj{"addr": obj{"type": "unix", "data": obj{"path": sock}}}},
		{"block-export-add", obj{"id": snapExport, "type": "nbd", "node-name": snapNode, "name": "snap"}},
	} {
		if _, err := q.call(ctx, c.cmd, c.args); err != nil {
			done()
			return nil, fmt.Errorf("the state of the disk could not be held: %w", err)
		}
	}
	n, err := connectNBD(ctx, []string{"--read-only", "--format=raw", "nbd+unix:///snap?socket=" + sock})
	if err != nil {
		done()
		return nil, err
	}
	return &diskDevice{size: n, close: done, check: func() error {
		// Without the job, newer data would show through.
		if !hasBlockJob(q, snapJob) {
			return errors.New("the VM ended, or wrote more meanwhile than the target has space for, so the copy is not complete")
		}
		return nil
	}}, nil
}

func hasBlockJob(q *qmp, id string) bool {
	var l []struct {
		Device string `json:"device"`
	}
	b, err := q.call(context.Background(), "query-block-jobs", nil)
	if err != nil || json.Unmarshal(b, &l) != nil {
		return false
	}
	for _, j := range l {
		if j.Device == id {
			return true
		}
	}
	return false
}

func dropSnapshot(ctx context.Context, q *qmp) {
	q.call(ctx, "block-export-del", obj{"id": snapExport, "mode": "hard"})
	q.call(ctx, "nbd-server-stop", nil)
	if _, err := q.call(ctx, "block-job-cancel", obj{"device": snapJob, "force": true}); err == nil {
		for range 100 {
			if !hasBlockJob(q, snapJob) {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	for range 20 { // the export goes away in the background
		if _, err := q.call(ctx, "blockdev-del", obj{"node-name": snapNode}); err == nil || strings.Contains(err.Error(), "ind node") || strings.Contains(err.Error(), "not running") {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// attachDisk opens the disk of the VM, or of a container that does not run.
func (a *Agent) attachDisk(ctx context.Context, in *proto.VMDiskJob, write bool, dir string) (*diskDevice, error) {
	if in.Container == "" {
		v, err := a.vms.get(in.VM)
		if err != nil {
			return nil, err
		}
		return v.attachDisk(ctx, in.Disk, in.Source, write, dir)
	}
	if !ctIDRE.MatchString(in.Container) || in.Source == nil {
		return nil, errors.New("the server sent an incomplete container")
	}
	defer a.ct.lock(in.Container)()
	if c := a.ct.get(in.Container); c != nil && c.state != proto.CTStopped {
		return nil, errors.New("the container is running. Stop it first")
	}
	c := a.ct.newContainer(proto.StartCT{ID: in.Container})
	c.cleanup(ctx) // what a crash left
	if err := os.MkdirAll(c.dir, 0o711); err != nil {
		return nil, err
	}
	return c.disks.attachDisk(ctx, in.Disk, in.Source, write, "")
}

// startDiskJob starts a job for which VMs can go on: the backup of a VM's disk,
// a restore to one whose VM is off, and everything with the disk of a container.
func (a *Agent) startDiskJob(st proto.JobStatus, f func(context.Context, *job) error) error {
	a.gate.Lock()
	defer a.gate.Unlock()
	if err := a.san.busy(); err != nil {
		return err
	}
	if a.vm.installStatus() != nil && a.vm.installStatus().State == proto.InstallRunning {
		return errors.New("Windows is being installed on this client")
	}
	return a.jobs.start(st, f)
}
