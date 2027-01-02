package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/regf"
	"github.com/richardjenniss/orchestration-server/internal/trace"
	"github.com/richardjenniss/orchestration-server/internal/winread"
)

// Root images: copying whole disks of VMs, and giving a copied Windows an
// identity of its own before its first start.

// imgArgs turns a disk into arguments for qemu-img and qemu-nbd.
func (d *vmDisk) imgArgs() (objects []string, name string) {
	for _, a := range d.args {
		if a == "-object" {
			a = "--object"
		}
		objects = append(objects, a)
	}
	n := obj{}
	for k, v := range d.node {
		if k != "node-name" {
			n[k] = v
		}
	}
	return objects, "json:" + jsonArg(n)
}

// copyDisk is a job.
func (a *Agent) copyDisk(ctx context.Context, j *job, in *proto.CopyDisk) (err error) {
	v := a.vm
	a.step(j, "Opening the disks")
	v.op.Lock()
	in.From.ID = "from"
	to := proto.VMDisk{ID: "to", Kind: proto.DiskFile, Format: in.To.Format}
	disks, err := v.openDisks(ctx, []proto.VMDisk{in.From, to}, map[string]*proto.DiskSource{"from": &in.Read, "to": &in.To})
	v.op.Unlock()
	defer v.closeDisks(ctx)
	if err != nil {
		return err
	}
	from, target := &disks[0], &disks[1]
	from.node["read-only"] = true
	if in.Plain && in.To.Device != "" {
		defer func() {
			if err != nil { // mounted until closeDisks
				os.Remove(filepath.Join(v.mountDir(), mountName(mountKey(&in.To)), in.To.File))
			}
		}()
	}

	system, state := "", ""
	if !in.Plain {
		a.step(j, "Looking at the system on the disk")
		if system, state, err = v.lookInside(ctx, from); err != nil {
			return err
		}
	}
	j.update(func(st *proto.JobStatus) { st.System = system })
	if in.Sysprep {
		switch {
		case system == "":
			return errors.New("no Windows was found on this disk")
		case !strings.Contains(state, "GENERALIZE_RESEAL"):
			return errors.New("sysprep has not finished on this Windows, so every copy would be the same computer. Start the VM, run sysprep and let it shut the VM down")
		}
	}

	a.step(j, "Copying")
	args := []string{"convert", "-p", "-n", "-m", "8"}
	if in.Blank {
		args = append(args, "--target-is-zero")
	}
	format, _ := target.node["driver"].(string)
	args = append(args, "-O", format)
	o1, n1 := from.imgArgs()
	o2, n2 := target.imgArgs()
	args = append(append(append(args, o1...), o2...), n1, n2)
	var sp speedometer
	problem := ""
	err = tool(ctx, "/", func(l string) {
		if m := progressRE.FindStringSubmatch(l); m != nil {
			pct := 0.0
			fmt.Sscan(m[1], &pct)
			j.update(func(st *proto.JobStatus) {
				st.Percent = pct
				st.Rate, st.Left = sp.add(time.Now(), pct, in.Bytes)
			})
			return
		}
		problem = l
	}, "qemu-img", args...)
	j.update(func(st *proto.JobStatus) { st.Rate, st.Left = 0, 0 })
	if err != nil && !errors.Is(err, errCanceled) && problem != "" {
		err = errors.New(qemuError(problem))
	}
	return err
}

// attachNBD makes a disk a block device of this client, until detach is called.
func (v *vmManager) attachNBD(ctx context.Context, d *vmDisk, write bool) (dev string, detach func() error, err error) {
	if out, err := trace.Plain(ctx, "modprobe", "nbd", "max_part=16").CombinedOutput(); err != nil {
		return "", nil, fmt.Errorf("could not load the disk driver: %s", strings.TrimSpace(string(out)))
	}
	for i := range 16 {
		if _, err := os.Stat(fmt.Sprintf("/sys/block/nbd%d/pid", i)); err != nil {
			dev = fmt.Sprintf("/dev/nbd%d", i)
			break
		}
	}
	if dev == "" {
		return "", nil, errors.New("too many disks are open")
	}
	objects, name := d.imgArgs()
	args := []string{"--connect=" + dev}
	if !write {
		args = append(args, "--read-only")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	// Its children keep the output open, so it goes to a file.
	log := v.file("nbd.log")
	f, err := os.Create(log)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()
	cmd := trace.Command(ctx, "qemu-nbd", append(append(args, objects...), name)...)
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Run(); err != nil {
		return "", nil, errors.New(qemuError(readFile(log)))
	}
	pid := "/sys/block/" + filepath.Base(dev) + "/pid"
	detach = func() error {
		bg := context.WithoutCancel(ctx)
		err := run(bg, "qemu-nbd", "--disconnect", dev)
		for range 150 { // the VM can't open the disk before it is let go
			if _, serr := os.Stat(pid); serr != nil && trace.Plain(ctx, "pgrep", "-f", "qemu-nbd --connect="+dev+" ").Run() != nil {
				return err
			}
			time.Sleep(200 * time.Millisecond)
		}
		return errors.New("the disk is still busy")
	}
	run(ctx, "blockdev", "--rereadpt", dev)
	run(ctx, "udevadm", "settle", "--timeout=15")
	return dev, detach, nil
}

// inWindows runs f with the folder of the Windows that is on a disk. found is
// false when there is none.
func (v *vmManager) inWindows(ctx context.Context, d *vmDisk, write bool, f func(root string) error) (found bool, err error) {
	dev, detach, err := v.attachNBD(ctx, d, write)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, detach()) }()
	parts, _ := filepath.Glob(dev + "p*")
	dir := v.file("windows")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	defer os.Remove(dir)
	mode, locked := "ro", false
	if write {
		mode = "rw"
	}
	for _, p := range append(parts, dev) {
		t, _ := trace.Command(ctx, "blkid", "-p", "-o", "value", "-s", "TYPE", p).Output()
		switch strings.TrimSpace(string(t)) {
		case "BitLocker":
			locked = true
		case "ntfs":
			if err := mountDevice(ctx, p, dir, mode); err != nil {
				if write {
					return false, fmt.Errorf("the Windows drive could not be opened: %w", err)
				}
				continue
			}
			if winread.IsSystem(dir) {
				err := f(dir)
				return true, errors.Join(err, unmount(ctx, dir))
			}
			if err := unmount(ctx, dir); err != nil {
				return false, err
			}
		}
	}
	if locked {
		return false, errors.New("the disk is encrypted with BitLocker. Turn that off in Windows first")
	}
	return false, nil
}

func unmount(ctx context.Context, dir string) error {
	ctx = context.WithoutCancel(ctx)
	err := run(ctx, "umount", dir)
	if err != nil {
		trace.Plain(ctx, "umount", "-l", dir).Run()
	}
	return err
}

// lookInside names the Windows on a disk, and how far its setup is.
func (v *vmManager) lookInside(ctx context.Context, d *vmDisk) (system, state string, err error) {
	_, err = v.inWindows(ctx, d, false, func(root string) error {
		system = "Windows"
		if w, _, err := winread.Read(root); err == nil && w.Product != "" {
			system = strings.TrimSpace(w.Product + " " + w.Release)
		}
		state = setupState(root)
		return nil
	})
	return system, state, err
}

// setupState is IMAGE_STATE_COMPLETE for a Windows in use, and has
// GENERALIZE_RESEAL in it after sysprep.
func setupState(root string) string {
	if h, err := regf.Open(winread.Path(root, "Windows", "System32", "config", "SOFTWARE")); err == nil {
		if s := h.Key(`Microsoft\Windows\CurrentVersion\Setup\State`).Text("ImageState"); s != "" {
			return s
		}
	}
	return readFile(winread.Path(root, "Windows", "Setup", "State", "State.ini"))
}

// prepareCopy is done before a copied Windows starts for the first time.
func (v *vmManager) prepareCopy(ctx context.Context, d *vmDisk, in *proto.Prepare) error {
	found, err := v.inWindows(ctx, d, true, func(root string) error { return personalize(root, in.Answer) })
	if err == nil && !found {
		err = errors.New("no Windows was found on it")
	}
	return err
}

func personalize(root string, answer []byte) error {
	windows := winread.Path(root, "Windows")
	if windows == "" {
		return errors.New("there is no Windows folder")
	}
	panther := below(windows, "Panther")
	// Windows looks in both, and finds what its first setup left there.
	for _, p := range []string{below(below(panther, "Unattend"), "unattend.xml"), below(panther, "unattend.xml")} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, answer, 0o644); err != nil {
			return err
		}
	}
	// Our agent in it would introduce itself as the PC that the image came from.
	if f := winread.Path(root, "ProgramData", proto.WinAgentName, "config.json"); f != "" {
		var c map[string]any
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		if json.Unmarshal(b, &c) == nil && c["token"] != nil {
			delete(c, "token")
			if b, err = json.Marshal(c); err != nil {
				return err
			}
			if err := os.WriteFile(f, b, 0o600); err != nil {
				return err
			}
		}
	}
	return nil
}

// below is a path in dir, in the spelling that is there already.
func below(dir, n string) string {
	if p := winread.Path(dir, n); p != "" {
		return p
	}
	return filepath.Join(dir, n)
}
