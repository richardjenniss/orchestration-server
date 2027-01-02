package agent

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
	"github.com/richardjenniss/orchestration-server/internal/winread"
)

// A virus scan runs ClamAV's daemon for as long as it takes. The daemon is an
// unprivileged user and sees no drive: the agent mounts them read-only and hands it
// one open file after the other.

const (
	scanDir       = "/run/orch-scan"
	quarantineDir = "Orchestration Quarantine"
	scanMemory    = 2200 << 20 // the definitions alone take about 1.3 GB once they are loaded
	scanFileLimit = 200 << 20  // larger files are not scanned
	maxFindings   = 200
)

// volume is a partition that is mounted for a scan.
type volume struct {
	path, name, dir string
	kind            proto.VolumeKind
	close           func()
}

var mountTypes = map[string][2]string{ // file system: options to read, and to write
	"ntfs": {"ro", "rw"}, "vfat": {"ro", "rw"}, "exfat": {"ro", "rw"}, "ext2": {"ro", "rw"}, "ext3": {"ro,noload", "rw"}, "ext4": {"ro,noload", "rw"},
	"xfs": {"ro,norecovery", "rw"}, "btrfs": {"ro,rescue=nologreplay", "rw"},
}

var errLocked = errors.New("it is encrypted with BitLocker, and no saved recovery key opens it")

// openVolume mounts a partition. To read it goes through a loop device that is
// read-only, so that not even the kernel can change the drive.
func openVolume(ctx context.Context, p proto.Partition, keys []string, write bool) (v *volume, err error) {
	bg := context.WithoutCancel(ctx)
	var undo []func()
	closeAll := func() {
		for _, f := range slices.Backward(undo) {
			f()
		}
	}
	defer func() {
		if err != nil {
			closeAll()
		}
	}()
	dev, err := filepath.EvalSymlinks(p.Path)
	if err != nil {
		return nil, errors.New("the partition is not there any more")
	}
	if old := mountedAt(ctx, dev); old != "" { // the server's storages, or files of a VM or container
		if write {
			return nil, errors.New("it is in use. Files on it can't be removed from here")
		}
		dir, err := os.MkdirTemp("/run", "scan-")
		if err != nil {
			return nil, err
		}
		undo = append(undo, func() { os.Remove(dir) })
		if err := run(ctx, "mount", "--bind", "--", old, dir); err != nil {
			return nil, errors.New("the partition can't be opened")
		}
		undo = append(undo, func() {
			if run(bg, "umount", dir) != nil {
				run(bg, "umount", "-l", dir)
			}
		})
		return &volume{path: p.Path, name: volumeName(p), dir: dir, kind: volumeKind(p, dir), close: closeAll}, nil
	}
	if !write {
		b, err := trace.Command(ctx, "losetup", "--read-only", "--find", "--show", "--", dev).Output()
		if dev = strings.TrimSpace(string(b)); err != nil || dev == "" {
			return nil, errors.New("the partition can't be opened")
		}
		undo = append(undo, func() { run(bg, "losetup", "-d", dev) })
	}
	kind := p.FSType
	if kind == "BitLocker" {
		name := "scan-" + filepath.Base(p.Path)
		if readBitLocker(dev).ClearKey {
			keys = append([]string{"none"}, keys...)
		}
		if !unlockVolume(ctx, dev, name, keys, write) {
			return nil, errLocked
		}
		undo = append(undo, func() { run(bg, "cryptsetup", "close", name) })
		dev, kind = "/dev/mapper/"+name, "ntfs"
	}
	opts, known := mountTypes[kind]
	if !known {
		return nil, fmt.Errorf("the file system %s can't be read here", kind)
	}
	o := opts[0]
	if write {
		o = opts[1]
	}
	dir, err := os.MkdirTemp("/run", "scan-")
	if err != nil {
		return nil, err
	}
	undo = append(undo, func() { os.Remove(dir) })
	if kind == "ntfs" {
		kind = "ntfs-3g" // it refuses to write after Windows was only hibernated
	}
	if err := run(ctx, "mount", "-t", kind, "-o", o+",nosuid,nodev,noexec", dev, dir); err != nil {
		log.Print("scan: ", err)
		return nil, errors.New("its file system is damaged or still in use by a system that was not shut down fully")
	}
	undo = append(undo, func() {
		if run(bg, "umount", dir) != nil {
			run(bg, "umount", "-l", dir)
		}
	})
	var st unix.Statfs_t
	if write && (unix.Statfs(dir, &st) != nil || st.Flags&unix.ST_RDONLY != 0) {
		return nil, errors.New("it can only be read. If it holds Windows, restart Windows once, because Shut down keeps its drive reserved (fast startup)")
	}
	return &volume{path: p.Path, name: volumeName(p), dir: dir, kind: volumeKind(p, dir), close: closeAll}, nil
}

// mountedAt is where a partition is mounted, or empty.
func mountedAt(ctx context.Context, dev string) string {
	out, _ := trace.Command(ctx, "findmnt", "-n", "-r", "-f", "-o", "TARGET,FSROOT", "--source", dev).Output()
	if f := strings.Fields(string(out)); len(f) == 2 && f[1] == "/" && !strings.Contains(f[0], `\x`) {
		return f[0]
	}
	return ""
}

func volumeName(p proto.Partition) string {
	if p.Label != "" {
		return p.Name + " (" + p.Label + ")"
	}
	return p.Name
}

func volumeKind(p proto.Partition, dir string) proto.VolumeKind {
	has := func(l ...string) bool {
		for _, f := range l {
			if _, err := os.Lstat(filepath.Join(dir, f)); err != nil {
				return false
			}
		}
		return true
	}
	switch {
	case strings.EqualFold(p.Type, "c12a7328-f81f-11d2-ba4b-00a0c93ec93b") || p.FSType == "vfat" && has("EFI"):
		return proto.VolumeEFI
	case winread.IsSystem(dir), has("Windows/System32"):
		return proto.VolumeWindows
	case has("etc", "usr", "var"):
		return proto.VolumeLinux
	}
	return proto.VolumeData
}

// scan looks for viruses on the client's own drives.
func (a *Agent) scan(ctx context.Context, j *job, in *proto.StartScan) error {
	if free := meminfo()["MemAvailable"]; free < scanMemory {
		return fmt.Errorf("a virus scan needs about %.1f GB of free memory, and this client has %.1f GB", float64(scanMemory)/(1<<30), float64(free)/(1<<30))
	}
	res := proto.ScanResult{Findings: []proto.Finding{}}
	var mu sync.Mutex
	publish := func(f func(*proto.ScanResult)) {
		mu.Lock()
		f(&res)
		c := res
		c.Findings, c.Notes = slices.Clone(res.Findings), slices.Clone(res.Notes)
		mu.Unlock()
		j.update(func(s *proto.JobStatus) { s.Scan = &c })
	}
	note := func(format string, x ...any) {
		publish(func(r *proto.ScanResult) { r.Notes = append(r.Notes, fmt.Sprintf(format, x...)) })
	}

	a.step(j, "Loading the virus definitions")
	c, err := startClamd(ctx, a.fetchDefinitions)
	if err != nil {
		return err
	}
	defer c.stop()
	publish(func(r *proto.ScanResult) { r.Definitions = c.definitions })

	// The parts are weighed first, so that the progress means something.
	type part struct {
		p     proto.Partition
		files int
		bytes int64
		deep  bool
	}
	var parts []part
	var total int64
	a.step(j, "Counting the files")
	read := 0
	for _, d := range disks() {
		if d.BootDrive || len(in.Drives) == 0 && d.Transport == "usb" || len(in.Drives) > 0 && !slices.Contains(in.Drives, d.Path) {
			continue
		}
		for _, p := range d.Partitions {
			if p.FSType == "" || p.FSType == "swap" || p.Path == "" {
				continue
			}
			if p.FSType == "LVM2_member" || strings.HasPrefix(p.FSType, "crypto") || p.FSType == "linux_raid_member" {
				note("%s was not scanned, because %s is not supported", volumeName(p), map[bool]string{true: "LVM", false: "its encryption or RAID"}[p.FSType == "LVM2_member"])
				continue
			}
			v, err := openVolume(ctx, p, in.Keys, false)
			if ctx.Err() != nil {
				return errCanceled
			}
			if err != nil {
				note("%s was not scanned: %v", volumeName(p), err)
				continue
			}
			// Who picks a drive without a system wants to know about all of it.
			x := part{p: p, deep: in.Thorough || v.kind == proto.VolumeData && len(in.Drives) > 0}
			if x.deep || v.kind != proto.VolumeData {
				walk(ctx, v, x.deep, func(_ string, size int64) { x.files++; x.bytes += weight(size) })
				parts = append(parts, x)
				total += x.bytes
			} else {
				note("%s holds no system. Only a full scan includes it", volumeName(p))
			}
			read++
			v.close()
		}
	}
	if ctx.Err() != nil {
		return errCanceled
	}
	if read == 0 {
		if len(res.Notes) > 0 {
			return errors.New("no drive could be scanned. " + strings.Join(res.Notes, ". "))
		}
		return errors.New("no drive with files was found on this client")
	}

	var done atomic.Int64
	var files, skipped, failed atomic.Int64
	begin := time.Now()
	progress := func() {
		n, t := done.Load(), time.Since(begin).Seconds()
		publish(func(r *proto.ScanResult) { r.Files, r.Bytes = int(files.Load()), uint64(n) })
		j.update(func(s *proto.JobStatus) {
			if total > 0 {
				s.Percent = min(99.9, float64(n)*100/float64(total))
			}
			if t > 5 && n > 0 {
				s.Rate = float64(n) / t
				s.Left = int64(float64(max(0, total-n)) / s.Rate)
			}
		})
		a.jobs.changed()
	}
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-tick.C:
				progress()
			case <-stop:
				return
			}
		}
	}()

	for _, x := range parts {
		v, err := openVolume(ctx, x.p, in.Keys, false)
		if err != nil {
			note("%s was not scanned: %v", volumeName(x.p), err)
			continue
		}
		a.step(j, "Scanning "+v.name)
		var found []proto.Finding
		work := make(chan string, 64)
		var wg sync.WaitGroup
		for range c.threads {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for rel := range work {
					virus, size, err := c.file(ctx, filepath.Join(v.dir, rel))
					done.Add(weight(size))
					files.Add(1)
					if err != nil {
						if errors.Is(err, errTooLarge) {
							skipped.Add(1)
						} else if ctx.Err() == nil {
							failed.Add(1)
						}
						continue
					}
					if virus == "" {
						continue
					}
					f := proto.Finding{Volume: v.path, VolumeName: v.name, Path: rel, Virus: virus, Size: size, State: proto.FoundOpen, Time: time.Now(), System: proto.SystemFile(v.kind, rel)}
					if f.SHA256, err = hashFile(filepath.Join(v.dir, rel)); err != nil || slices.Contains(in.Allow, f.SHA256) {
						continue
					}
					mu.Lock()
					found = append(found, f)
					mu.Unlock()
					publish(func(r *proto.ScanResult) { addFinding(r, f) })
				}
			}()
		}
		walk(ctx, v, x.deep, func(rel string, _ int64) {
			select {
			case work <- rel:
			case <-ctx.Done():
			}
		})
		close(work)
		wg.Wait()
		v.close()
		if ctx.Err() != nil {
			return errCanceled
		}
		if !c.alive() {
			return errors.New("the virus scanner stopped. The client may have too little memory")
		}
		if in.Action == proto.ScanReport || len(found) == 0 {
			continue
		}
		a.step(j, "Cleaning "+v.name)
		cleanFound(ctx, x.p, in, found)
		publish(func(r *proto.ScanResult) {
			for _, f := range found {
				if i := slices.IndexFunc(r.Findings, func(y proto.Finding) bool { return y.Volume == f.Volume && y.Path == f.Path }); i >= 0 {
					r.Findings[i] = f
				}
			}
		})
	}
	if n := skipped.Load(); n > 0 {
		note("%d files were not scanned, because they are larger than %d MB", n, scanFileLimit>>20)
	}
	if n := failed.Load(); n > 0 {
		note("%d files could not be scanned", n)
	}
	if files.Load() > 0 && failed.Load() > files.Load()/2 {
		return errors.New("most files could not be scanned")
	}
	progress()
	return nil
}

func addFinding(r *proto.ScanResult, f proto.Finding) {
	if len(r.Findings) >= maxFindings {
		r.More++
		return
	}
	r.Findings = append(r.Findings, f)
}

// cleanFound does what the server wants done with infected files by itself.
func cleanFound(ctx context.Context, p proto.Partition, in *proto.StartScan, found []proto.Finding) {
	ctx = context.WithoutCancel(ctx) // finishes what it began
	var v *volume
	var err error
	for i := range found {
		f := &found[i]
		switch {
		case f.System:
			f.Detail = "the system may need this file to start, so it was not removed by itself"
			continue
		case strings.HasPrefix(f.Virus, "Heuristics."):
			f.Detail = "this is only suspicious and not a known virus, so it was not removed by itself"
			continue
		}
		if v == nil && err == nil {
			if v, err = openVolume(ctx, p, in.Keys, true); err == nil {
				defer v.close()
			}
		}
		if err != nil {
			f.Detail = "it could not be removed: " + err.Error()
			continue
		}
		if e := actOn(v.dir, f, in.Action); e != nil {
			f.Detail = "it could not be removed: " + e.Error()
		}
	}
}

// scanAct does something with one finding because the administrator wants it.
func (a *Agent) scanAct(ctx context.Context, in *proto.ScanAct) (*proto.Finding, error) {
	a.gate.Lock()
	defer a.gate.Unlock()
	if err := errors.Join(a.san.busy(), a.jobs.busy()); err != nil {
		return nil, err
	}
	f := in.Finding
	for _, d := range disks() {
		for _, p := range d.Partitions {
			if p.Path != f.Volume || d.BootDrive {
				continue
			}
			if err := a.drivesOff([]string{d.Path}); err != nil {
				return nil, err
			}
			back, err := a.shares.hold(ctx, []string{d.Path})
			if err != nil {
				return nil, err
			}
			defer back()
			v, err := openVolume(ctx, p, in.Keys, true)
			if err != nil {
				return nil, fmt.Errorf("%s can't be changed: %w", volumeName(p), err)
			}
			defer v.close()
			f.Detail = ""
			return &f, actOn(v.dir, &f, in.Action)
		}
	}
	return nil, errors.New("the drive is not in this client any more")
}

func (a *Agent) actOnFinding(ctx context.Context, data []byte) (json.RawMessage, error) {
	var in proto.ScanAct
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, err
	}
	f, err := a.scanAct(ctx, &in)
	if err != nil {
		return nil, err
	}
	return json.Marshal(f)
}

var quarantineRE = regexp.MustCompile(`^[A-Z2-7]{26}$`) // rand.Text

// quarantined describes a file in quarantine, next to it.
type quarantined struct {
	Path   string    `json:"path"`
	Virus  string    `json:"virus"`
	SHA256 string    `json:"sha256"`
	Plain  bool      `json:"plain,omitempty"` // it has other names, so its content was left alone
	Time   time.Time `json:"time"`
}

// actOn works in a volume that is mounted for writing. os.Root makes sure that no link leads out of it.
func actOn(dir string, f *proto.Finding, action string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	q := path.Join(quarantineDir, f.Quarantine)
	switch action {
	case proto.ScanQuarantine, proto.ScanDelete:
		fi, err := root.Lstat(f.Path)
		if errors.Is(err, fs.ErrNotExist) {
			return errors.New("the file is not there any more")
		} else if err != nil {
			return errors.New("the file can't be read")
		}
		sum, err := hashRoot(root, f.Path)
		if err != nil || !fi.Mode().IsRegular() {
			return errors.New("the file can't be read")
		}
		if sum != f.SHA256 {
			return errors.New("the file has changed since the scan. Scan again")
		}
		if action == proto.ScanDelete {
			if err := root.Remove(f.Path); err != nil {
				return plainError(err)
			}
			f.State = proto.FoundDeleted
			return syncDir(root, path.Dir(f.Path))
		}
		if err := root.Mkdir(quarantineDir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return plainError(err)
		}
		if fi, err := root.Lstat(quarantineDir); err != nil || !fi.IsDir() {
			return errors.New("the quarantine folder can't be used")
		}
		id := rand.Text()
		st, _ := fi.Sys().(*syscall.Stat_t)
		x := quarantined{Path: f.Path, Virus: f.Virus, SHA256: f.SHA256, Plain: st == nil || st.Nlink > 1, Time: time.Now()}
		b, _ := json.MarshalIndent(x, "", " ")
		q = path.Join(quarantineDir, id)
		if err := root.WriteFile(q+".json", b, 0o600); err != nil {
			return plainError(err)
		}
		if err := root.Rename(f.Path, q+".bin"); err != nil {
			root.Remove(q + ".json")
			return plainError(err)
		}
		f.State, f.Quarantine = proto.FoundQuarantined, id
		if !x.Plain {
			if err := scramble(root, q+".bin"); err != nil {
				log.Print("quarantine: ", err) // it is out of the way all the same, and a restore checks the content
			}
		}
		return errors.Join(syncDir(root, path.Dir(f.Path)), syncDir(root, quarantineDir))
	case proto.ScanRestore, proto.ScanPurge:
		if !quarantineRE.MatchString(f.Quarantine) {
			return errors.New("this file is not in quarantine")
		}
		if action == proto.ScanPurge {
			if err := root.Remove(q + ".bin"); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return plainError(err)
			}
			root.Remove(q + ".json")
			f.State, f.Quarantine = proto.FoundDeleted, ""
			return syncDir(root, quarantineDir)
		}
		b, err := root.ReadFile(q + ".json")
		var x quarantined
		if err != nil || json.Unmarshal(b, &x) != nil {
			return errors.New("the file is not in quarantine any more")
		}
		if _, err := root.Lstat(f.Path); err == nil {
			return errors.New("there is another file in its old place")
		}
		if sum, _ := hashRoot(root, q+".bin"); sum != f.SHA256 {
			if err := scramble(root, q+".bin"); err != nil {
				return plainError(err)
			}
			if sum, _ := hashRoot(root, q+".bin"); sum != f.SHA256 {
				scramble(root, q+".bin")
				return errors.New("the file in quarantine is damaged")
			}
		}
		if err := root.Rename(q+".bin", f.Path); err != nil {
			scramble(root, q+".bin")
			if errors.Is(err, fs.ErrNotExist) {
				return errors.New("its old folder is not there any more")
			}
			return plainError(err)
		}
		root.Remove(q + ".json")
		f.State, f.Quarantine = proto.FoundRestored, ""
		return errors.Join(syncDir(root, path.Dir(f.Path)), syncDir(root, quarantineDir))
	}
	return errors.New("unknown action")
}

// scramble flips every bit, so that nobody can run a file in quarantine, and
// another virus scanner leaves it alone. Doing it again brings the file back.
func scramble(root *os.Root, name string) error {
	f, err := root.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	buf := make([]byte, 1<<20)
	for off := int64(0); ; {
		n, err := f.ReadAt(buf, off)
		for i := range buf[:n] {
			buf[i] ^= 0xff
		}
		if n > 0 {
			if _, err := f.WriteAt(buf[:n], off); err != nil {
				return err
			}
		}
		off += int64(n)
		if err == io.EOF {
			return f.Sync()
		} else if err != nil {
			return err
		}
	}
}

func plainError(err error) error {
	switch {
	case errors.Is(err, syscall.EROFS):
		return errors.New("the drive can only be read")
	case errors.Is(err, syscall.ENOSPC):
		return errors.New("the drive is full")
	case errors.Is(err, syscall.EPERM), errors.Is(err, syscall.EACCES):
		return errors.New("the file is protected")
	}
	var p *fs.PathError
	if errors.As(err, &p) {
		return p.Err
	}
	return err
}

func syncDir(root *os.Root, dir string) error {
	if d, err := root.Open(dir); err == nil {
		unix.Syncfs(int(d.Fd()))
		d.Close()
	}
	return nil
}

func hashRoot(root *os.Root, name string) (string, error) {
	f, err := root.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return hashOf(f)
}

func hashFile(name string) (string, error) {
	f, err := openScan(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return hashOf(f)
}

func hashOf(r io.Reader) (string, error) {
	h := sha256.New()
	_, err := io.Copy(h, r)
	return hex.EncodeToString(h.Sum(nil)), err
}

// ---- which files ----

// quickDirs are the places that viruses use. Those that end in / are searched in depth.
var quickDirs = map[proto.VolumeKind][]string{
	proto.VolumeWindows: {"", "users/", "programdata/", "windows", "windows/temp/", "windows/tasks/", "windows/system32", "windows/syswow64", "windows/system32/tasks/", "windows/system32/drivers/", "efi/", "boot/"},
	proto.VolumeLinux:   {"", "home/", "root/", "tmp/", "var/tmp/", "var/www/", "srv/", "opt/", "usr/local/", "usr/bin", "usr/sbin", "etc/", "boot/"},
	proto.VolumeEFI:     {"", "/"},
}

// quick says whether the files of a folder are scanned, and whether anything below may be.
func quick(k proto.VolumeKind, dir string) (files, below bool) {
	dir = strings.ToLower(dir)
	if k == proto.VolumeEFI {
		return true, true
	}
	for _, q := range quickDirs[k] {
		name, deep := strings.CutSuffix(q, "/")
		if dir == name || deep && strings.HasPrefix(dir, name+"/") {
			files = true
		}
		if dir == "" || deep && (dir == name || strings.HasPrefix(dir, name+"/")) || strings.HasPrefix(name, dir+"/") {
			below = true
		}
	}
	return
}

// Files of Windows itself that hold its memory.
var memoryFiles = []string{"pagefile.sys", "hiberfil.sys", "swapfile.sys"}

func walk(ctx context.Context, v *volume, thorough bool, f func(rel string, size int64)) {
	filepath.WalkDir(v.dir, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return fs.SkipAll
		}
		rel, _ := filepath.Rel(v.dir, p)
		if rel == "." {
			rel = ""
		}
		if d == nil {
			return nil
		}
		if d.IsDir() {
			if err != nil || rel == quarantineDir {
				return fs.SkipDir
			}
			if !thorough {
				if files, below := quick(v.kind, rel); !files && !below {
					return fs.SkipDir
				}
			}
			return nil
		}
		if !d.Type().IsRegular() || v.kind != proto.VolumeLinux && !strings.Contains(rel, "/") && slices.Contains(memoryFiles, strings.ToLower(rel)) {
			return nil
		}
		if !thorough {
			dir := path.Dir(rel)
			if dir == "." {
				dir = ""
			}
			if files, _ := quick(v.kind, dir); !files {
				return nil
			}
		}
		if fi, err := d.Info(); err == nil && fi.Size() > 0 {
			f(rel, fi.Size())
		}
		return nil
	})
}

// weight is how long a file takes, in bytes. Opening one costs something too.
func weight(size int64) int64 {
	if size > scanFileLimit {
		return 0
	}
	return size + 64<<10
}

// ---- ClamAV ----

type clamd struct {
	threads     int
	definitions string
	cancel      context.CancelFunc
	done        chan struct{}
	mounted     bool
}

var errTooLarge = errors.New("too large")

// startClamd runs the scanner. fetch puts the definitions into a folder.
func startClamd(ctx context.Context, fetch func(context.Context, string) error) (c *clamd, err error) {
	c = &clamd{threads: min(runtime.NumCPU(), 2+int(meminfo()["MemAvailable"]>>30), 16), done: make(chan struct{})}
	c.cancel = func() { close(c.done) }
	os.MkdirAll(scanDir, 0o755)
	run(ctx, "umount", scanDir) // from an agent that ended in between
	if err := run(ctx, "mount", "-t", "tmpfs", "-o", "mode=0755,nosuid,nodev,noexec,size=60%", "tmpfs", scanDir); err != nil {
		return nil, err
	}
	c.mounted = true
	defer func() {
		if err != nil {
			c.stop()
		}
	}()
	for _, d := range []string{"db", "tmp"} {
		os.Mkdir(scanDir+"/"+d, 0o755)
	}
	if err := run(ctx, "chown", "clamav:", scanDir, scanDir+"/tmp"); err != nil {
		return nil, err
	}
	if err := fetch(ctx, scanDir+"/db"); err != nil {
		return nil, err
	}
	conf := fmt.Sprintf(`Foreground yes
User clamav
LocalSocket %[1]s/sock
DatabaseDirectory %[1]s/db
TemporaryDirectory %[1]s/tmp
MaxThreads %[2]d
MaxQueue %[3]d
SelfCheck 0
ConcurrentDatabaseReload no
MaxFileSize %[4]dM
MaxScanSize %[5]dM
StreamMaxLength %[4]dM
AlertBrokenExecutables no
ExitOnOOM yes
`, scanDir, c.threads, 4*c.threads, scanFileLimit>>20, 2*scanFileLimit>>20)
	if err := os.WriteFile(scanDir+"/clamd.conf", []byte(conf), 0o644); err != nil {
		return nil, err
	}
	var out tail
	dctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	c.cancel = cancel
	go func() {
		defer close(c.done)
		err := tool(dctx, "/", func(l string) { out.add(l, false) }, "clamd", "--config-file="+scanDir+"/clamd.conf")
		log.Print("clamd ended: ", err)
	}()
	for end := time.Now().Add(10 * time.Minute); ; {
		if v, err := c.ask(ctx, "zVERSION\x00", nil); err == nil {
			// ClamAV 1.4.3/27866/Fri Jan  1 08:25:10 2027
			if p := strings.SplitN(v, "/", 3); len(p) == 3 {
				if t, err := time.Parse(time.ANSIC, strings.TrimSpace(p[2])); err == nil {
					c.definitions = t.Format("2006-01-02")
				}
			}
			break
		}
		select {
		case <-c.done:
			return nil, fmt.Errorf("the virus scanner did not start: %s", out.last())
		case <-ctx.Done():
			return nil, errCanceled
		case <-time.After(500 * time.Millisecond):
		}
		if time.Now().After(end) {
			return nil, errors.New("the virus scanner did not start within ten minutes")
		}
	}
	os.RemoveAll(scanDir + "/db") // they are in memory now
	return c, nil
}

func (c *clamd) alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

func (c *clamd) stop() {
	c.cancel()
	<-c.done
	if c.mounted {
		run(context.Background(), "umount", "-l", scanDir)
	}
}

// ask sends a command, and with it an open file.
func (c *clamd) ask(ctx context.Context, cmd string, f *os.File) (string, error) {
	n, err := (&net.Dialer{}).DialContext(ctx, "unix", scanDir+"/sock")
	if err != nil {
		return "", err
	}
	defer n.Close()
	defer context.AfterFunc(ctx, func() { n.Close() })()
	n.SetDeadline(time.Now().Add(10 * time.Minute))
	if _, err := io.WriteString(n, cmd); err != nil {
		return "", err
	}
	if f != nil {
		if _, _, err := n.(*net.UnixConn).WriteMsgUnix([]byte{0}, unix.UnixRights(int(f.Fd())), nil); err != nil {
			return "", err
		}
	}
	s, err := bufio.NewReader(n).ReadString(0)
	if s = strings.TrimRight(s, "\x00\n"); s == "" && err != nil {
		return "", err
	}
	return s, nil
}

func openScan(name string) (*os.File, error) {
	return os.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOATIME, 0)
}

// file returns the name of the virus in a file, or "".
func (c *clamd) file(ctx context.Context, name string) (virus string, size int64, err error) {
	f, err := openScan(name)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	if size = fi.Size(); size > scanFileLimit {
		return "", size, errTooLarge
	}
	s, err := c.ask(ctx, "zFILDES\x00", f)
	if err != nil {
		return "", size, err
	}
	virus, err = clamReply(s)
	return virus, size, err
}

// clamReply reads an answer such as "fd[10]: Win.Test.EICAR_HDB-1 FOUND".
func clamReply(s string) (virus string, err error) {
	if i := strings.Index(s, ": "); i >= 0 {
		s = s[i+2:]
	}
	if v, ok := strings.CutSuffix(s, " FOUND"); ok {
		return v, nil
	}
	if s == "OK" || s == "Empty file" {
		return "", nil
	}
	return "", errors.New(s)
}

// fetchDefinitions loads what ClamAV knows from the server.
func (a *Agent) fetchDefinitions(ctx context.Context, dir string) error {
	if a.local != nil {
		return a.local.Definitions(ctx, dir)
	}
	r, err := a.get(ctx, "/agent/clamav")
	if err != nil {
		return fmt.Errorf("the virus definitions could not be loaded: %w", err)
	}
	var l []string
	err = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&l)
	r.Body.Close()
	if err != nil {
		return err
	}
	for _, n := range l {
		if n != filepath.Base(n) {
			return errors.New("bad file name")
		}
		r, err := a.get(ctx, "/agent/clamav/"+n)
		if err != nil {
			return fmt.Errorf("the virus definitions could not be loaded: %w", err)
		}
		f, err := os.Create(filepath.Join(dir, n))
		if err == nil {
			_, err = io.Copy(f, r.Body)
			err = errors.Join(err, f.Close())
		}
		r.Body.Close()
		if ctx.Err() != nil {
			return errCanceled
		}
		if err != nil {
			return fmt.Errorf("the virus definitions could not be loaded: %w", err)
		}
	}
	return nil
}
