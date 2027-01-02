package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/thumb"
)

// The test of a backup. It is restored with the same command as onto a real
// drive, into a file that grows. Its file systems are mounted only for reading,
// and a sample of the files is read. Then a VM without a network adapter starts
// from it. No program can tell for sure from outside that a system is fine, so
// the proof is that it turns itself off when the VM's power button is pressed:
// firmware without a system doesn't do that.

const (
	testVM         = "btest" // no VM of a client has such an ID
	testSample     = 400     // files that are read in full
	testSampleSize = 64 << 20
	testRoom       = 3 << 30 // what a system may write while it starts
	testReads      = 8 << 20  // firmware that finds nothing reads much less
)

// testTimes are shorter in tests.
type testTimes struct {
	poll, nothing, least, quiet, most, press, off time.Duration
}

var bootTimes = testTimes{
	poll:    2 * time.Second,
	nothing: 4 * time.Minute,  // until something must have been read from the drive
	least:   90 * time.Second, // that a system gets after its last restart
	quiet:   45 * time.Second, // without much work on the drive: it is up
	most:    20 * time.Minute, // then the power button is pressed anyway
	press:   25 * time.Second, // between two presses
	off:     6 * time.Minute,  // for turning off
}

var testFolderRE = regexp.MustCompile(`^\.orchestration-test-[a-z0-9-]{1,40}$`)

// backupChecks are the steps of a test, for the task list.
func backupChecks(in *proto.StartBackupTest) []proto.TestResult {
	l := []proto.TestResult{{ID: proto.CheckRestore, Name: "Restore the backup"}, {ID: proto.CheckFiles, Name: "Read the files"}}
	if in.Boot != "" {
		l = append(l, proto.TestResult{ID: proto.CheckStart, Name: "Start the system in a VM"}, proto.TestResult{ID: proto.CheckOff, Name: "Shut it down"})
	}
	for i := range l {
		l[i].State = proto.JobWaiting
	}
	return l
}

func (a *Agent) testDir() string { return filepath.Join(a.runDir, "backuptest") }

// testPicture is what the VM of the last test showed.
func (a *Agent) testPicture(data []byte) (json.RawMessage, error) {
	var id string
	if err := json.Unmarshal(data, &id); err != nil {
		return nil, err
	}
	st := a.jobs.status()
	if st == nil || st.ID != id {
		return nil, errors.New("that test is over")
	}
	b, err := os.ReadFile(filepath.Join(a.runDir, "backuptest.jpg"))
	if err != nil {
		return json.Marshal(proto.ScreenPicture{Note: "There is no picture"})
	}
	return json.Marshal(proto.ScreenPicture{JPEG: b})
}

// clearTest ends the VM of a test that a crash of this program interrupted.
func (a *Agent) clearTest(ctx context.Context) {
	if _, err := os.Stat(a.testDir()); err != nil {
		return
	}
	v := a.newTestVM()
	v.cleanup(ctx)
	detachNBD(ctx)
	os.RemoveAll(a.testDir())
}

func (a *Agent) newTestVM() *vmManager {
	v := newVMManager(a.testDir(), "", "")
	v.vmID, v.front = testVM, func() bool { return false }
	return v
}

func (a *Agent) testBackup(ctx context.Context, j *job, in *proto.StartBackupTest) (err error) {
	if !backupDirRE.MatchString(in.Dir) || !filepath.IsLocal(in.File) || !testFolderRE.MatchString(in.Folder) || in.Bytes == 0 {
		return errors.New("the server sent an incomplete test")
	}
	bg := context.WithoutCancel(ctx)
	os.Remove(filepath.Join(a.runDir, "backuptest.jpg"))
	a.clearTest(bg)
	if err := os.MkdirAll(a.testDir(), 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(a.testDir())

	a.step(j, "Connecting the storage")
	mode, work := "ro", in.Dir
	if in.Device == "" {
		mode = "rw"
	}
	if err := openStore(ctx, in.Share, "", in.Dir, mode); err != nil {
		return err
	}
	defer closeStore(bg, in.Dir)
	if in.Device != "" {
		work = "/mnt/orch-backuptest"
		if err := openStore(ctx, nil, in.Device, work, "rw"); err != nil {
			return err
		}
		defer closeStore(bg, work)
	}
	if _, err := os.Stat(filepath.Join(in.Dir, in.File)); err != nil {
		return fmt.Errorf("the backup %s is not there any more", in.File)
	}
	folder := filepath.Join(work, in.Folder)
	os.RemoveAll(folder) // of a test that was interrupted
	if err := roomFor(work, in.Need); err != nil {
		return err
	}
	if err := os.Mkdir(folder, 0o700); err != nil {
		return fmt.Errorf("the place for the restored drive can't be written to: %w", errors.Unwrap(err))
	}
	defer os.RemoveAll(folder)
	disk := filepath.Join(folder, "drive.qcow2")
	if err := makeDiskFile(ctx, disk, "qcow2", in.Bytes); err != nil {
		return err
	}

	// A step that fails ends the test, and the rest is not tried.
	step := func(id string, f func() (string, error)) error {
		if ctx.Err() != nil {
			return errCanceled
		}
		begin := time.Now()
		set := func(state, detail string) {
			j.update(func(st *proto.JobStatus) {
				st.Tests = slices.Clone(st.Tests)
				for i := range st.Tests {
					if t := &st.Tests[i]; t.ID == id {
						t.State, t.Detail, t.Seconds = state, detail, int64(time.Since(begin).Seconds())
						st.Step = t.Name
					}
				}
			})
			a.jobs.changed()
		}
		set(proto.JobRunning, "")
		text, err := f()
		switch {
		case ctx.Err() != nil:
			set(proto.JobCanceled, "")
			return errCanceled
		case errors.Is(err, errNoSystem):
			set(proto.JobSkipped, err.Error())
			return err
		case err != nil:
			set(proto.JobFailed, err.Error())
			return err
		}
		set(proto.JobPassed, text)
		return nil
	}

	var found testedFiles
	err = a.withTestDisk(ctx, disk, func() error {
		err := step(proto.CheckRestore, func() (string, error) {
			if err := runCopy(ctx, j, in.Dir, in.Command, in.Total); err != nil {
				if roomFor(work, 0) != nil && !errors.Is(err, errCanceled) {
					return "", errors.New("the place for the restored drive is full")
				}
				return "", err
			}
			return "", syncDrive(proto.VMDiskDevice)
		})
		if err != nil {
			return err
		}
		run(ctx, "blockdev", "--rereadpt", proto.VMDiskDevice)
		run(ctx, "udevadm", "settle")
		return step(proto.CheckFiles, func() (string, error) {
			found = readFiles(ctx, blocksOf(ctx, proto.VMDiskDevice), in.Keys)
			return found.result(in.Boot != "")
		})
	})
	if err != nil {
		return err
	}
	if in.Boot == "" {
		return nil
	}
	if found.system == "" && found.hidden == 0 {
		err := step(proto.CheckStart, func() (string, error) { return "", errNoSystem })
		j.update(func(st *proto.JobStatus) {
			for i := range st.Tests {
				if st.Tests[i].ID == proto.CheckOff {
					st.Tests[i].State = proto.JobSkipped
				}
			}
		})
		if errors.Is(err, errNoSystem) {
			return nil
		}
		return err
	}

	vm := a.newTestVM()
	defer vm.cleanup(bg)
	defer vm.stop(bg)
	picture := func() {
		if b := vm.shot(960); b != nil {
			os.WriteFile(filepath.Join(a.runDir, "backuptest.jpg"), b, 0o600)
		}
	}
	w := &bootWatch{v: vm, times: bootTimes, canceled: ctx.Done()}
	err = step(proto.CheckStart, func() (string, error) {
		cfg, err := testConfig(in, disk, found.system)
		if err != nil {
			return "", err
		}
		if err := vm.start(ctx, cfg); err != nil {
			return "", err
		}
		text, err := w.up()
		picture()
		return text, err
	})
	if err != nil {
		return err
	}
	return step(proto.CheckOff, func() (string, error) {
		text, err := w.down()
		if err != nil {
			picture()
		}
		return text, err
	})
}

var errNoSystem = errors.New("there is no operating system on it, so only its files were read")

// roomFor checks the space in the place for the restored drive.
func roomFor(dir string, need uint64) error {
	var sp syscall.Statfs_t
	if err := syscall.Statfs(dir, &sp); err != nil {
		return err
	}
	free := sp.Bavail * uint64(sp.Bsize)
	if need == 0 {
		need = 64 << 20
	} else {
		need += testRoom
	}
	if free < need {
		return fmt.Errorf("the place for the restored drive has too little space: %s are free, and the test may need %s", gigabytes(free), gigabytes(need))
	}
	return nil
}

func gigabytes(n uint64) string { return fmt.Sprintf("%.1f GB", float64(n)/(1<<30)) }

// withTestDisk shows the file as VMDiskDevice while f runs.
func (a *Agent) withTestDisk(ctx context.Context, file string, f func() error) error {
	bg := context.WithoutCancel(ctx)
	if err := loadNBD(ctx); err != nil {
		return err
	}
	detachNBD(ctx)
	defer detachNBD(bg)
	// A copy of every byte is full of zeros, which need no space.
	node := fileNode("", "qcow2", file, false)
	node["discard"], node["detect-zeroes"] = "unmap", "unmap"
	if _, err := connectNBD(ctx, nbdArgs(&vmDisk{node: node}, true)); err != nil {
		return err
	}
	return f()
}

// ---- the files ----

type testedFiles struct {
	volumes        int
	files, read    int
	bytes          uint64
	system         string // the operating system that was found
	hidden         int    // partitions that can't be opened here but may hold one
	notes, damaged []string
}

// readFiles looks at all file systems of the restored drive.
func readFiles(ctx context.Context, blocks []block, keys []string) (t testedFiles) {
	for _, b := range blocks {
		parts := b.Children
		if len(parts) == 0 {
			parts = []block{b} // a file system without a partition table, as in a container's disk
		}
		for _, p := range parts {
			name := cmp.Or(p.Label, strings.TrimPrefix(p.Path, proto.VMDiskDevice+"p"))
			if p.Label == "" && p.Path != b.Path {
				name = "partition " + name
			}
			if p.Path == b.Path {
				name = "the drive"
			}
			switch p.FSType {
			case "", "swap":
				continue
			case "LVM2_member", "crypto_LUKS", "linux_raid_member", "zfs_member":
				t.hidden++
				t.notes = append(t.notes, name+" holds "+p.FSType+", which is not opened here")
				continue
			}
			if _, known := mountTypes[p.FSType]; !known && p.FSType != "BitLocker" {
				t.notes = append(t.notes, name+" has the file system "+p.FSType+", which can't be read here")
				continue
			}
			v, err := openVolume(ctx, proto.Partition{Path: p.Path, Label: p.Label, FSType: p.FSType}, keys, false)
			if errors.Is(err, errLocked) {
				t.hidden++
				t.notes = append(t.notes, name+" is encrypted with BitLocker, and no saved recovery key opens it")
				continue
			} else if err != nil {
				t.damaged = append(t.damaged, name+": "+err.Error())
				continue
			}
			t.look(ctx, v.dir, name)
			v.close()
		}
	}
	return t
}

// look counts the files of a file system and reads some of them, chosen by chance.
func (t *testedFiles) look(ctx context.Context, dir, name string) {
	t.volumes++
	t.system = cmp.Or(t.system, systemIn(dir))
	var sample []string
	seen, limit := 0, time.Now().Add(5*time.Minute)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil || time.Now().After(limit) {
			return fs.SkipAll
		}
		if err != nil {
			if broken(err) {
				t.damaged = append(t.damaged, name+": the folder "+strings.TrimPrefix(p, dir)+" can't be read")
				if len(t.damaged) > 5 {
					return fs.SkipAll
				}
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		seen++
		if len(sample) < testSample {
			sample = append(sample, p)
		} else if k := rand.IntN(seen); k < testSample {
			sample[k] = p
		}
		return nil
	})
	if err != nil && broken(err) {
		t.damaged = append(t.damaged, name+": "+err.Error())
	}
	t.files += seen
	for _, p := range sample {
		if ctx.Err() != nil || len(t.damaged) > 5 {
			return
		}
		f, err := os.OpenFile(p, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		var n int64
		if err == nil {
			n, err = io.Copy(io.Discard, io.LimitReader(f, testSampleSize))
			f.Close()
		}
		switch {
		case err == nil:
			t.read++
			t.bytes += uint64(n)
		case broken(err): // others are files that only Windows can open, such as encrypted ones
			t.damaged = append(t.damaged, name+": the file "+strings.TrimPrefix(p, dir)+" can't be read")
		}
	}
}

func broken(err error) bool {
	return errors.Is(err, syscall.EIO) || errors.Is(err, syscall.EUCLEAN) || errors.Is(err, syscall.EBADMSG)
}

// systemIn names the operating system whose files are in a folder, or is empty.
func systemIn(dir string) string {
	for _, p := range []string{"Windows/System32/config/SYSTEM", "WINDOWS/system32/config/SYSTEM", "Windows/System32/config/system"} {
		if fi, err := os.Stat(filepath.Join(dir, p)); err == nil && fi.Size() > 0 {
			return "Windows"
		}
	}
	for _, p := range []string{"etc/os-release", "usr/lib/os-release"} {
		root, err := os.OpenRoot(dir) // links in it must not lead out
		if err != nil {
			return ""
		}
		f, err := root.Open(p)
		root.Close()
		if err != nil {
			continue
		}
		b, _ := io.ReadAll(io.LimitReader(f, 64<<10))
		f.Close()
		for _, l := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(l, "PRETTY_NAME="); ok {
				if v = strings.Trim(strings.TrimSpace(v), `"'`); v != "" && len(v) < 100 {
					return v
				}
			}
		}
		return "Linux"
	}
	return ""
}

// result says what was found. starts tells that a VM is started from it later.
func (t *testedFiles) result(starts bool) (string, error) {
	notes := ""
	if len(t.notes) > 0 {
		notes = ". " + strings.Join(t.notes, ". ")
	}
	switch {
	case len(t.damaged) > 0:
		return "", errors.New(strings.Join(t.damaged, ". "))
	case t.volumes == 0 && (!starts || t.hidden == 0):
		return "", errors.New("no file system that can be read was found on it" + notes)
	case t.volumes == 0:
		return strings.TrimPrefix(notes, ". "), nil
	case t.files == 0:
		return "", errors.New("there are no files on it" + notes)
	}
	s := fmt.Sprintf("%d files, %d of them read in full", t.files, t.read)
	if t.system != "" {
		s = t.system + ", " + s
	}
	return s + notes, nil
}

// ---- the VM ----

// testConfig is a small VM with nothing but the drive.
func testConfig(in *proto.StartBackupTest, disk, system string) (*proto.StartVM, error) {
	free := meminfo()["MemAvailable"]
	mem := min(4096, int(free>>20)-1024)
	if mem < 2048 {
		return nil, fmt.Errorf("this client has too little free memory for the VM of the test: %s are free, and it needs 3 GB. Shut down a VM first", gigabytes(free))
	}
	d := proto.VMDisk{ID: "d1", Kind: proto.DiskFile, Bus: "sata", File: filepath.Base(disk), Format: "qcow2"}
	c := proto.VMConfig{UUID: newUUID(), Cores: max(1, min(4, runtime.NumCPU()/2)), MemoryMB: mem / 2 * 2, Firmware: in.Boot,
		Disks: []proto.VMDisk{d}, NICs: []proto.VMNIC{}, LocalTime: system == "Windows", Screen: proto.DefaultScreen}
	if len(in.TPM) > 0 && in.Boot == "uefi" {
		c.TPM = proto.TPMVirtual
	}
	return &proto.StartVM{VMID: testVM, Config: c, TPM: in.TPM, Unlock: in.Unlock, Several: true, Console: proto.Console{NoScreen: true, NoSound: true},
		Sources: map[string]*proto.DiskSource{d.ID: {Label: "restored drive", Own: disk, Format: "qcow2"}}}, nil
}

func newUUID() string { return readFile("/proc/sys/kernel/random/uuid") }

// shot is a picture of the VM's screen as a JPEG file, or nil.
func (v *vmManager) shot(width int) []byte {
	v.picMu.Lock()
	defer v.picMu.Unlock()
	q, err := v.conn()
	typing := func() bool { u := v.status().Unlock; return u != nil && u.State == proto.UnlockTyping }
	if err != nil || typing() {
		return nil
	}
	f := v.file("tile.ppm")
	defer os.Remove(f)
	if os.WriteFile(f, nil, 0o600) != nil {
		return nil
	}
	if _, err := q.call(context.Background(), "screendump", obj{"filename": f}); err != nil || typing() {
		return nil
	}
	b, err := os.ReadFile(f)
	if err != nil {
		return nil
	}
	pix, w, h, err := thumb.PPM(b)
	if err != nil {
		return nil
	}
	img, err := thumb.Scale(pix, w, h, width)
	if err != nil {
		return nil
	}
	b, _ = thumb.JPEG(img)
	return b
}

// bootWatch judges from outside how the system in a VM is doing.
type bootWatch struct {
	v        *vmManager
	times    testTimes
	canceled <-chan struct{}
	begin    time.Time
}

func (w *bootWatch) sleep() bool {
	select {
	case <-w.canceled:
		return false
	case <-time.After(w.times.poll):
		return true
	}
}

// gone tells that the VM ended, and whether the system in it did that.
func (w *bootWatch) gone() (ended, byItself bool) {
	w.v.mu.Lock()
	defer w.v.mu.Unlock()
	return w.v.q == nil, w.v.guestOff
}

// up waits until a system has started: it read a good part of the drive, and then became quiet.
func (w *bootWatch) up() (string, error) {
	w.begin = time.Now()
	last, resets := w.begin, 0
	quiet := time.Time{}
	var before uint64
	beforeAt := w.begin
	for w.sleep() {
		if ended, self := w.gone(); ended && self {
			return "", errors.New("the system turned itself off while it started")
		} else if ended {
			return "", errors.New("the VM ended while the system started")
		}
		w.v.poll()
		st := w.v.status()
		now := time.Now()
		w.v.mu.Lock()
		n := w.v.resets
		w.v.mu.Unlock()
		if n != resets { // an update or a new piece of hardware can want a restart
			if resets, last, quiet = n, now, (time.Time{}); n > 5 {
				return "", fmt.Errorf("the system restarts again and again. It restarted %d times", n)
			}
		}
		if u := st.Unlock; u != nil && u.State == proto.UnlockFailed {
			return "", errors.New("the drive is encrypted with BitLocker, and the saved recovery key did not open it")
		}
		var total uint64
		for _, d := range st.Disks {
			total += d.ReadTot + d.WriteTot
		}
		if st.Detail != "" && st.State == proto.VMPaused {
			return "", errors.New("the VM was halted: " + st.Detail)
		}
		if total < testReads {
			if now.Sub(w.begin) > w.times.nothing {
				return "", errors.New("nothing started from the restored drive")
			}
			continue
		}
		rate := 0.0
		if dt := now.Sub(beforeAt).Seconds(); dt > 0 && total >= before {
			rate = float64(total-before) / dt
		}
		before, beforeAt = total, now
		if rate > 1<<20 {
			quiet = time.Time{}
		} else if quiet.IsZero() {
			quiet = now
		}
		if now.Sub(last) > w.times.least && !quiet.IsZero() && now.Sub(quiet) > w.times.quiet {
			return fmt.Sprintf("It was quiet after %s", plainTime(quiet.Sub(w.begin))), nil
		}
		if now.Sub(w.begin) > w.times.most {
			return "It still worked on the drive after " + plainTime(w.times.most), nil
		}
	}
	return "", errCanceled
}

// down presses the power button until the system has turned itself off.
func (w *bootWatch) down() (string, error) {
	begin, pressed := time.Now(), time.Time{}
	for {
		if ended, self := w.gone(); ended && self {
			return "It turned itself off after " + plainTime(time.Since(begin)), nil
		} else if ended {
			return "", errors.New("the VM ended, but not because the system turned itself off")
		}
		if time.Since(begin) > w.times.off {
			return "", fmt.Errorf("it did not turn off within %s after its power button was pressed. Look at the picture: it may still have started, or it shows an error", plainTime(w.times.off))
		}
		if time.Since(pressed) > w.times.press {
			pressed = time.Now()
			if q, err := w.v.conn(); err == nil {
				q.call(context.Background(), "system_powerdown", nil)
			}
		}
		if !w.sleep() {
			return "", errCanceled
		}
	}
}

func plainTime(d time.Duration) string {
	if d < 2*time.Minute {
		return fmt.Sprintf("%d seconds", int(d.Seconds()+0.5))
	}
	return fmt.Sprintf("%d minutes", int(d.Minutes()+0.5))
}
