package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Installing the server on a local drive. The drive gets these partitions:
//
//	1  the second part of GRUB, for a machine that starts in BIOS mode
//	2  EFI system partition, for UEFI
//	3  the system, with room for three versions and an ISO (ORCH-LOCAL)
//	4  the save area (ORCH-SAVE)
//	5  a storage in all that is left, if wanted
//
// A repair makes 2 and 3 anew and leaves the others alone.
const (
	espSize    = 512 << 20
	systemSize = 12 << 30
	saveSize   = 4 << 30
	minInstall = 1<<20 + espSize + systemSize + saveSize + 2<<20 // with room for the partition tables

	minRest = 2 << 30 // less than this is not worth a storage
)

const installDir = "/run/orch-install"

type installRequest struct {
	// The drive that the administrator saw and confirmed.
	Device string `json:"device"`
	Model  string `json:"model"`
	Serial string `json:"serial"`
	Size   uint64 `json:"size"`

	Keep    bool `json:"keep"`    // repair the server that is installed there, with its settings
	Storage bool `json:"storage"` // make a storage in the rest of the drive
}

// InstallTarget is a drive that the server could be installed on.
type InstallTarget struct {
	Device    string `json:"device"`
	Model     string `json:"model"`
	Serial    string `json:"serial"`
	Size      uint64 `json:"size"`
	USB       bool   `json:"usb"`
	Installed bool   `json:"installed"` // it holds an installed server already
	Parts     int    `json:"parts"`
	Rest      uint64 `json:"rest"`    // what a storage would get
	Blocked   string `json:"blocked"` // why not
}

// progress is a long task of the server that somebody watches.
type progress struct {
	mu   sync.Mutex
	view progressView
	stop context.CancelFunc
	log  *eventLog
	task *work
}

type progressView struct {
	State   string  `json:"state"` // empty, running, done or failed
	What    string  `json:"what"`
	Step    string  `json:"step"`
	Percent float64 `json:"percent"`
	Error   string  `json:"error"`
}

func (p *progress) get() progressView {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.view
}

func (p *progress) step(text string, percent float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.view.Step, p.view.Percent = text, percent
	p.task.stepTo(text, percent)
}

func (p *progress) cancel() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stop != nil {
		p.stop()
	}
}

var errTaskRuns = errors.New("the server is already working on an installation or an update")

// start runs fn in the background, unless a task is running. who is the context
// of whoever asked for it.
func (p *progress) start(ctx, who context.Context, what, task string, fn func(context.Context) error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.view.State == "running" {
		return errTaskRuns
	}
	ctx, cancel := context.WithCancel(values(ctx, who))
	ctx, t := p.log.begin(ctx, 0, task)
	t.stopWith(cancel)
	p.task = t
	p.view, p.stop = progressView{State: "running", What: what, Step: "Starting"}, cancel
	go func() {
		err := fn(ctx)
		stopped := err != nil && ctx.Err() != nil
		cancel()
		p.mu.Lock()
		p.view.State, p.view.Error, p.stop = "done", errText(err), nil
		if err != nil {
			p.view.State = "failed"
		}
		p.mu.Unlock()
		if stopped {
			err = errCanceledTask
		}
		t.end(err)
	}()
	return nil
}

// ---- where to ----

func installTargets(drives []ServerDrive) []InstallTarget {
	out := []InstallTarget{}
	for _, d := range drives {
		x := InstallTarget{Device: d.Device, Model: d.Model, Serial: d.Serial, Size: d.Size, USB: d.USB, Installed: d.System, Parts: len(d.Parts)}
		if d.Size > minInstall {
			x.Rest = d.Size - minInstall
		}
		switch {
		case d.hold == holdRunning:
			x.Blocked = "the server runs from it"
		case d.hold != "" && d.hold != holdLabel:
			x.Blocked = strings.ToLower(d.Blocked[:1]) + d.Blocked[1:]
		case d.Size < minInstall:
			x.Blocked = "it is too small. At least 18 GB are needed"
		case slices.ContainsFunc(d.Parts, func(p ServerPart) bool { return p.StorageID != "" }) && !d.System:
			x.Blocked = "a storage is on it. Remove that storage first"
		}
		out = append(out, x)
	}
	return out
}

// planInstall checks a request against what is in the server now.
func planInstall(in *installRequest, drives []ServerDrive) (*ServerDrive, error) {
	i := slices.IndexFunc(drives, func(d ServerDrive) bool { return d.Device == in.Device })
	if i < 0 || drives[i].Model != in.Model || drives[i].Serial != in.Serial || drives[i].Size != in.Size {
		return nil, errors.New("that drive is not there any more, or another one is in its place. Choose again")
	}
	t := installTargets(drives[i : i+1])[0]
	if t.Blocked != "" {
		return nil, errors.New("this drive can't be used: " + t.Blocked)
	}
	if in.Keep && !t.Installed {
		return nil, errors.New("there is no installed server on this drive that could be repaired")
	}
	if !in.Keep && slices.ContainsFunc(drives[i].Parts, func(p ServerPart) bool { return p.StorageID != "" }) {
		return nil, errors.New("a storage is on this drive. Remove that storage first")
	}
	if in.Storage && t.Rest < minRest {
		in.Storage = false
	}
	return &drives[i], nil
}

const linuxGUID = "0FC63DAF-8483-4772-8E79-3D69D8477DE4"

// installLayout is the input for sfdisk. Partitions start at a whole MB.
func installLayout(size uint64, storage bool) string {
	l := "size=1MiB, type=21686148-6449-6E6F-744E-656564454649\n" +
		fmt.Sprintf("size=%d, type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B\n", espSize/sector) +
		fmt.Sprintf("size=%d, type=%s\n", uint64(systemSize)/sector, linuxGUID) +
		fmt.Sprintf("size=%d, type=%s\n", uint64(saveSize)/sector, linuxGUID)
	if storage {
		rest := size - minInstall
		l += fmt.Sprintf("size=%d, type=%s\n", rest/(1<<20)*(1<<20)/sector, linuxGUID)
	}
	return l
}

// ---- the work ----

func (s *Server) installSystem(ctx context.Context, in *installRequest) (err error) {
	if runningSlot() != "" {
		return errors.New("this server runs from a local drive already")
	}
	if s.sys.Dev {
		return errors.New("not in development mode")
	}
	s.driveMu.Lock()
	defer s.driveMu.Unlock()
	drives, err := s.serverDrives()
	if err != nil {
		return err
	}
	d, err := planInstall(in, drives)
	if err != nil {
		return err
	}
	dev, p := "/dev/"+d.Device, s.install
	run := func(limit time.Duration, name string, args ...string) error {
		return s.sys.runFor(limit, "", name, args...)
	}

	p.step("Preparing the drive", 1)
	if !in.Keep {
		for _, x := range d.Parts { // so that no old file system shows up again later
			run(time.Minute, "wipefs", "-a", "-q", "/dev/"+x.Device)
		}
		if err := s.sys.runFor(2*time.Minute, installLayout(d.Size, in.Storage), "sfdisk", "--quiet", "--wipe", "always", "--wipe-partitions", "always", "--label", "gpt", dev); err != nil {
			return fmt.Errorf("the drive could not be divided: %w", err)
		}
	}
	count := 4
	if in.Storage && !in.Keep {
		count = 5
	}
	part, err := s.partitions(d.Device, count)
	if err != nil {
		return err
	}
	if in.Keep { // the numbers could be others after changes by hand
		for _, x := range d.Parts {
			if x.Label == espLabel && x.Number != 2 || x.Label == sysLabel && x.Number != 3 || x.Label == saveLabel && x.Number != 4 {
				return errors.New("the partitions on this drive were changed, so it can't be repaired. Install the server anew")
			}
		}
	}
	if err := run(5*time.Minute, "mkfs.vfat", "-F", "32", "-n", espLabel, part[2]); err != nil {
		return err
	}
	// GRUB has to read this one, so it gets no feature that is newer than GRUB.
	if err := run(10*time.Minute, "mkfs.ext4", "-q", "-F", "-m", "1", "-O", "^metadata_csum_seed,^orphan_file", "-L", sysLabel, part[3]); err != nil {
		return err
	}
	if in.Keep {
		var e *exec.ExitError
		if err := run(30*time.Minute, "e2fsck", "-f", "-y", part[4]); err != nil && !(errors.As(err, &e) && e.ExitCode() < 4) {
			return fmt.Errorf("the settings on this drive can't be read: %w", err)
		}
	} else if err := run(10*time.Minute, "mkfs.ext4", "-q", "-F", "-m", "1", "-L", saveLabel, part[4]); err != nil {
		return err
	}

	sys, esp, save := filepath.Join(installDir, "sys"), filepath.Join(installDir, "esp"), filepath.Join(installDir, "save")
	mount := func(dev, dir string) error {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		return run(time.Minute, "mount", dev, dir)
	}
	defer func() {
		for _, dir := range []string{sys, esp, save} {
			if _, e := s.sys.with(ctx).run("mountpoint", "-q", dir); e == nil {
				if _, e := s.sys.with(ctx).run("umount", dir); e != nil && err == nil {
					err = errors.New("the drive could not be closed properly. Try again")
				}
			}
		}
	}()
	if err := mount(part[3], sys); err != nil {
		return err
	}
	if err := mount(part[2], esp); err != nil {
		return err
	}
	slot := newSlot()
	if err := copySystem(ctx, filepath.Join(liveMedium, runningSystem()), bootDir(), filepath.Join(sys, slot), func(x float64) {
		p.step("Copying the system", 3+x*0.85)
	}); err != nil {
		return err
	}
	p.step("Installing the boot loader", 90)
	if err := s.installLoader(ctx, dev, part[3], sys, esp, slot); err != nil {
		return err
	}
	if !in.Keep {
		p.step("Copying the settings", 95)
		if err := s.copySettings(mount, part, save, in.Storage); err != nil {
			return err
		}
	}
	p.step("Finishing", 98)
	s.sys.with(ctx).run("sync")
	return nil
}

// partitions waits for the new partitions and returns their devices by number.
func (s *Server) partitions(device string, count int) (map[int]string, error) {
	for range 20 {
		s.sys.run("udevadm", "settle", "--timeout=20")
		drives, err := s.serverDrives()
		if err != nil {
			return nil, err
		}
		out := map[int]string{}
		for _, d := range drives {
			for _, p := range d.Parts {
				if _, err := os.Stat("/dev/" + p.Device); d.Device == device && p.Number > 0 && err == nil {
					out[p.Number] = "/dev/" + p.Device
				}
			}
		}
		if len(out) >= count {
			return out, nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return nil, errors.New("the partitions did not appear. Restart the server and try again")
}

// Signed by Debian, so that they start with Secure Boot too.
var efiFiles = map[string]string{
	"shimx64.efi": "/usr/lib/shim/shimx64.efi.signed",
	"mmx64.efi":   "/usr/lib/shim/mmx64.efi.signed",
	"grubx64.efi": "/usr/lib/grub/x86_64-efi-signed/gcdx64.efi.signed", // reads /boot/grub/grub.cfg
}

// installLoader makes the drive start in both modes, whichever the machine uses now.
func (s *Server) installLoader(ctx context.Context, dev, sysPart, sys, esp, slot string) error {
	uuid, err := s.sys.with(ctx).run("blkid", "-p", "-o", "value", "-s", "UUID", sysPart)
	if err != nil {
		return err
	}
	write := func(path, body string) error {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		return writeAtomic(path, []byte(body), 0o644)
	}
	if err := write(filepath.Join(sys, "boot/grub/grub.cfg"), grubConfig); err != nil {
		return err
	}
	if err := writeEnv(sys, bootEnv{"slot": slot}); err != nil {
		return err
	}
	if err := write(filepath.Join(esp, "boot/grub/grub.cfg"), "search --no-floppy --fs-uuid --set=root "+strings.TrimSpace(uuid)+"\nset prefix=($root)/boot/grub\nconfigfile $prefix/grub.cfg\n"); err != nil {
		return err
	}
	for name, from := range efiFiles {
		for _, to := range []string{"EFI/orchestration/" + name, "EFI/BOOT/" + strings.Replace(name, "shimx64.efi", "BOOTX64.EFI", 1)} {
			to = filepath.Join(esp, to)
			if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
				return err
			}
			if err := copyFile(s.ctx, from, to, func(int64) {}); err != nil {
				return err
			}
		}
	}
	if err := s.sys.runFor(5*time.Minute, "", "grub-install", "--target=i386-pc", "--boot-directory="+filepath.Join(sys, "boot"), dev); err != nil {
		return fmt.Errorf("the boot loader could not be installed: %w", err)
	}
	if _, err := os.Stat("/sys/firmware/efi"); err == nil {
		// Without an entry, most firmware still finds EFI/BOOT/BOOTX64.EFI.
		if out, err := s.sys.with(ctx).run("efibootmgr"); err == nil {
			for _, n := range oldEntries(out) {
				s.sys.with(ctx).run("efibootmgr", "-q", "-B", "-b", n)
			}
		}
		if _, err := s.sys.with(ctx).run("efibootmgr", "-q", "-c", "-d", dev, "-p", "2", "-L", efiEntry, "-l", `\EFI\orchestration\shimx64.efi`); err != nil {
			s.events.add(ctx, 0, "Add the server to the UEFI boot menu", err)
		}
	}
	return nil
}

const efiEntry = "Orchestration Server"

// oldEntries finds what an earlier installation added to the firmware's boot menu.
func oldEntries(efibootmgr string) (out []string) {
	for _, l := range strings.Split(efibootmgr, "\n") {
		if len(l) > 8 && strings.HasPrefix(l, "Boot") {
			name, _, _ := strings.Cut(strings.TrimLeft(l[8:], "* "), "\t")
			if strings.TrimSpace(name) == efiEntry {
				out = append(out, l[4:8])
			}
		}
	}
	return
}

// copySettings moves the settings to the new save area. From then on this
// server saves nothing any more, until the restart that must follow.
func (s *Server) copySettings(mount func(dev, dir string) error, part map[int]string, save string, storage bool) error {
	var add *Storage
	if storage {
		if err := s.sys.runFor(10*time.Minute, "", "mkfs.ext4", "-q", "-F", "-m", "0", "-L", "Server storage", part[5]); err != nil {
			return err
		}
		uuid, err := s.sys.run("blkid", "-p", "-o", "value", "-s", "UUID", part[5])
		if err != nil {
			return err
		}
		add = &Storage{ID: "s" + randomHex(4), Name: "Server drive", Kind: "usb", FSUUID: strings.TrimSpace(uuid)}
	}
	if err := mount(part[4], save); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(save, "server"), 0o700); err != nil {
		return err
	}
	// Leases keep a client from getting an address that another one still has.
	if _, err := os.Stat("/var/lib/orchestration/kea"); err == nil {
		if _, err := s.sys.run("cp", "-a", "/var/lib/orchestration/kea", save+"/"); err != nil {
			return err
		}
	}
	b, err := s.store.moveAway(func(st *State) {
		if add != nil {
			for i := 2; st.freeName(add) != nil; i++ {
				add.Name = fmt.Sprintf("Server drive %d", i)
			}
			st.Storages = append(st.Storages, add)
		}
	})
	if err == nil {
		err = writeAtomic(filepath.Join(save, "server/state.json"), b, 0o600)
	}
	if err != nil {
		s.store.stay()
	}
	return err
}

// ---- routes ----

func (s *Server) installRoutes(mux *http.ServeMux) {
	// Only on the server's own screen, because whoever installs has to take out
	// the USB drive afterwards.
	local := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !isLocal(r) {
				http.NotFound(w, r)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("GET /api/install", local(func(w http.ResponseWriter, r *http.Request) {
		drives, err := s.serverDrives()
		if err != nil {
			httpError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, installView{Targets: installTargets(drives), Task: s.install.get()})
	}))
	mux.HandleFunc("POST /api/install", local(func(w http.ResponseWriter, r *http.Request) {
		var in installRequest
		if !readJSON(w, r, &in) {
			return
		}
		err := s.install.start(s.ctx, r.Context(), "Install", "Install the server on "+in.Model+" ("+in.Device+")", func(ctx context.Context) error { return s.installSystem(ctx, &in) })
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	}))
}

type installView struct {
	Targets []InstallTarget `json:"targets"`
	Task    progressView    `json:"task"`
}

// moveAway returns the state with a last change, for another place. Nothing is
// saved here after that.
func (s *Store) moveAway(fn func(*State)) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed != nil {
		return nil, s.closed
	}
	b, err := json.Marshal(s.cur.Load())
	if err != nil {
		return nil, err
	}
	next := &State{}
	if err := json.Unmarshal(b, next); err != nil {
		return nil, err
	}
	fn(next)
	if b, err = json.Marshal(next); err == nil {
		s.closed = errors.New("the server moved to its local drive. Restart it from there")
	}
	return b, err
}

// stay takes moveAway back.
func (s *Store) stay() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = nil
}
