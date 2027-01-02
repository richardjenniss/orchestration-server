package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// A VM of this client can run on another one while a disk of it stays here. This
// client lends the disk then: qemu-nbd offers it on a port of its own, encrypted
// with a key that only the other client knows.

const lendExport = "disk"

var lendIDRE = regexp.MustCompile(`^[0-9a-f]{12}$`)

var errLending = errors.New("a VM of this client runs on another client and uses a drive of this one. Shut it down first")

// lendKey writes the key of a lent disk and describes it for QEMU. side is client or server.
func (v *vmManager) lendKey(id, side, key string) (obj, error) {
	dir := v.file("tls-" + id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	o := obj{"qom-type": "tls-creds-psk", "id": "tls-" + id, "endpoint": side, "dir": dir}
	if side == "client" {
		o["username"] = proto.LendUser
	}
	return o, os.WriteFile(filepath.Join(dir, "keys.psk"), []byte(proto.LendUser+":"+key+"\n"), 0o600)
}

type lendManager struct {
	dir     string
	first   *vmManager
	op      sync.Mutex // one change at a time
	mu      sync.Mutex
	open    map[string]*openLend
	changed func()
}

type openLend struct {
	proto.Lend
	v      *vmManager // only its folder, for what is mounted
	stop   func()
	exited chan struct{}
	dead   bool
}

func newLends(dir string, first *vmManager) *lendManager {
	return &lendManager{dir: dir, first: first, open: map[string]*openLend{}, changed: first.notify}
}

func (m *lendManager) list() []*openLend {
	m.mu.Lock()
	defer m.mu.Unlock()
	var l []*openLend
	for _, o := range m.open {
		l = append(l, o)
	}
	slices.SortFunc(l, func(a, b *openLend) int { return a.Port - b.Port })
	return l
}

// disks are those of this client that others can write to or read now.
func (m *lendManager) disks() []proto.VMDisk {
	var l []proto.VMDisk
	for _, o := range m.list() {
		l = append(l, o.Disk)
	}
	return l
}

func (m *lendManager) status() []string {
	var l []string
	for _, o := range m.list() {
		l = append(l, o.ID)
	}
	return l
}

// apply lends exactly what is in l. free says why a disk can't be lent now.
func (m *lendManager) apply(ctx context.Context, l []proto.Lend, free func(*proto.VMDisk) error) error {
	m.op.Lock()
	defer m.op.Unlock()
	defer m.changed()
	want := map[string]bool{}
	for _, x := range l {
		want[x.ID] = true
	}
	for _, o := range m.list() {
		if !want[o.ID] {
			m.close(o)
		}
	}
	have := m.status()
	for i := range l {
		x := &l[i]
		if slices.Contains(have, x.ID) {
			continue
		}
		err := free(&x.Disk)
		if err == nil {
			err = m.lend(ctx, x)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", x.Source.Label, err)
		}
	}
	return nil
}

func (m *lendManager) close(o *openLend) {
	o.stop()
	<-o.exited
}

func (m *lendManager) lend(ctx context.Context, x *proto.Lend) error {
	if !lendIDRE.MatchString(x.ID) || x.Port < 1024 || x.Port > 65535 {
		return errors.New("the server sent an unknown disk")
	}
	v := newVMManager(filepath.Join(m.dir, "lend-"+x.ID), m.first.bootMAC, "")
	v.identity = m.first.identity
	if err := os.MkdirAll(v.dir, 0o700); err != nil {
		return err
	}
	clean := func() { v.closeDisks(ctx); os.Remove(v.file("lend.pid")); os.Remove(v.dir) }
	clean() // what an agent left that ended suddenly
	if err := os.MkdirAll(v.dir, 0o700); err != nil {
		return err
	}
	d, err := v.openDisk(ctx, x.Disk, &x.Source)
	var creds obj
	if err == nil {
		creds, err = v.lendKey("lend", "server", x.Key)
	}
	if err != nil {
		clean()
		return err
	}
	pid := v.file("lend.pid") // qemu-nbd writes it once it listens
	args := []string{"--persistent", "--pid-file=" + pid, "--shared=0", "--port=" + strconv.Itoa(x.Port), "--export-name=" + lendExport,
		"--object", jsonArg(creds), "--tls-creds=" + creds["id"].(string)}
	args = append(args, nbdArgs(d, !x.Source.ReadOnly && !x.Disk.CDROM)...)
	cmd := trace.Plain(context.WithoutCancel(ctx), "qemu-nbd", args...)
	var out tail
	r, w, err := os.Pipe()
	if err == nil {
		cmd.Stdout, cmd.Stderr = w, w
		err = cmd.Start()
		w.Close()
	}
	if err != nil {
		if r != nil {
			r.Close()
		}
		clean()
		return err
	}
	go func() { defer r.Close(); splitLines(r, func(l string) { out.add(l, false) }) }()
	o := &openLend{Lend: *x, v: v, exited: make(chan struct{})}
	gone := make(chan struct{})
	go func() { cmd.Wait(); close(gone) }()
	o.stop = func() {
		cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-gone:
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
		}
	}
	go func() {
		<-gone
		clean()
		m.mu.Lock()
		o.dead = true
		if m.open[o.ID] == o {
			delete(m.open, o.ID)
		}
		m.mu.Unlock()
		close(o.exited)
		m.changed()
	}()
	for range 100 {
		select {
		case <-o.exited:
			return errors.New(qemuError(out.last()))
		default:
		}
		if readFile(pid) != "" {
			m.mu.Lock()
			if !o.dead {
				m.open[o.ID] = o
			}
			m.mu.Unlock()
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	o.stop()
	<-o.exited
	return errors.New("the drive could not be lent in time")
}

// lendFree says why a disk can't be lent: this client itself needs it.
func (a *Agent) lendFree(d *proto.VMDisk) error {
	if a.boot.Mode != proto.ModeHypervisor {
		return errors.New("this client is not running the QEMU hypervisor")
	}
	for _, v := range a.vms.running() {
		v.mu.Lock()
		cfg := v.cfg
		v.mu.Unlock()
		if cfg == nil {
			continue
		}
		for _, t := range cfg.Disks {
			if t.Path == "" || !sameDrive(d.Path, t.Path) {
				continue
			}
			if d.Kind == proto.DiskDrive || t.Kind == proto.DiskDrive || d.Path == t.Path && d.File == t.File && !(d.CDROM && t.CDROM) {
				return errors.New("a VM that runs on this client has it")
			}
		}
	}
	return a.vmFree(&proto.VMConfig{Disks: []proto.VMDisk{*d}})
}
