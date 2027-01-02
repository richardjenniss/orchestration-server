package debinst

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
	"github.com/richardjenniss/orchestration-server/internal/winagent"
)

// This part runs in the Debian installer, on the client.

const (
	setupFile  = "/orch/setup.json"
	failedFile = "/orch/failed" // the reason, for the watcher to report
	syslogFile = "/var/log/syslog"
	target     = "/target"

	// The installer writes to its log all the time. When it stops for this
	// long, it most likely shows a question that nobody answers.
	silence = 30 * time.Minute
)

// Installer runs one of our steps in the installer.
func Installer(step string) error {
	b, err := os.ReadFile(setupFile)
	if err != nil {
		return err
	}
	var c proto.LinuxSetup
	if err := json.Unmarshal(b, &c); err != nil {
		return err
	}
	switch step {
	case "watch":
		return watch(&c)
	case "disk":
		d, err := pickDisk(&c, "/")
		if err != nil {
			os.WriteFile(failedFile, []byte(err.Error()), 0o600)
			return err
		}
		fmt.Println(d)
		return nil
	case "finish":
		err := finish(&c)
		if err != nil {
			os.WriteFile(failedFile, []byte(err.Error()), 0o600)
		}
		return err
	}
	return fmt.Errorf("unknown step %q", step)
}

// errCanceled means that the server does not want this installation any more:
// it was canceled, or another one took its place.
var errCanceled = errors.New("the installation was canceled on the server")

func report(c *proto.LinuxSetup, h *http.Client, r proto.LinuxReport) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", "https://"+c.Server+"/linux/report", bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	res, err := h.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	if res.StatusCode == http.StatusGone || res.StatusCode == http.StatusForbidden {
		return errCanceled
	}
	if res.StatusCode >= 300 {
		return fmt.Errorf("the server answered %s", res.Status)
	}
	return nil
}

// insist reports something that the server must know.
func insist(c *proto.LinuxSetup, h *http.Client, r proto.LinuxReport, tries int) error {
	var err error
	for range tries {
		if err = report(c, h, r); err == nil || err == errCanceled {
			return err
		}
		log.Print("report: ", err)
		time.Sleep(5 * time.Second)
	}
	return err
}

// ---- progress ----

// Progress follows the installer's log.
type Progress struct {
	Step    string
	Percent int
	Failed  string

	item  string
	count int
	steps []proto.TaskCommand // for the task list: each step of the installer
	lines []string            // of the last one
	began time.Time
	n     int
}

// next starts a step for the task list. The installer does not tell which
// programs it runs, so its own lines stand for them.
func (p *Progress) next(item, text string) {
	p.end("")
	p.n++
	p.began, p.lines = time.Now(), nil
	p.steps = append(p.steps, proto.TaskCommand{ID: fmt.Sprintf("step-%d", p.n), Step: text, Line: "main-menu: " + item})
}

func (p *Progress) end(problem string) {
	if x := p.step(); x != nil {
		x.Done, x.Error = true, problem
	}
}

// step is the one that runs, with its newest lines.
func (p *Progress) step() *proto.TaskCommand {
	n := len(p.steps)
	if n == 0 || p.steps[n-1].Done {
		return nil
	}
	x := &p.steps[n-1]
	x.Ms, x.Output = time.Since(p.began).Milliseconds(), strings.Join(p.lines, "\n")
	return x
}

// commands are those that the server does not know the end of yet.
func (p *Progress) commands() []proto.TaskCommand {
	p.step()
	return slices.Clone(p.steps)
}

func (p *Progress) sent(l []proto.TaskCommand) {
	p.steps = slices.DeleteFunc(p.steps, func(x proto.TaskCommand) bool {
		return slices.ContainsFunc(l, func(y proto.TaskCommand) bool { return y.ID == x.ID && y.Done })
	})
}

type stage struct {
	text     string
	from, to int
	lines    int // log lines of this stage in a usual installation
}

var stages = map[string]stage{
	"cdrom-detect":   {"Reading the installer", 2, 3, 0},
	"load-cdrom":     {"Reading the installer", 3, 6, 0},
	"ethdetect":      {"Looking for network adapters", 6, 7, 0},
	"netcfg":         {"Setting up the network", 7, 8, 0},
	"disk-detect":    {"Looking for the drive", 8, 9, 0},
	"partman-base":   {"Partitioning the drive", 9, 12, 0},
	"bootstrap-base": {"Installing the base system", 12, 40, 1450},
	"apt-setup-udeb": {"Setting up the package manager", 40, 42, 0},
	"pkgsel":         {"Installing packages", 42, 72, 1400},
	"grub-installer": {"Installing the boot loader", 72, 76, 0},
	"finish-install": {"Applying the CIS Level 1 settings", 76, 98, 200},
}

var (
	itemRE   = regexp.MustCompile(`main-menu\[\d+\]: .*Menu item '([^']+)' selected`)
	failedRE = regexp.MustCompile(`main-menu\[\d+\]: .*Configuring '([^']+)' failed with error code (\d+)`)
	// Without anyone there, a step only goes back when it is stuck.
	backRE = regexp.MustCompile(`main-menu\[\d+\]: .*Menu item '([^']+)' succeeded but requested to be left unconfigured`)
)

// Line takes in the next line of the log.
func (p *Progress) Line(l string) {
	what := func(item string) string {
		if s, ok := stages[item]; ok {
			return s.text
		}
		return item
	}
	p.lines = append(p.lines, clip(l, 300))
	p.lines = p.lines[max(0, len(p.lines)-80):]
	if m := failedRE.FindStringSubmatch(l); m != nil {
		p.Failed = fmt.Sprintf("the Debian installer failed at this step: %s (error %s)", what(m[1]), m[2])
		return
	}
	if m := backRE.FindStringSubmatch(l); m != nil {
		p.Failed = "the Debian installer could not go on after this step: " + what(m[1])
		return
	}
	if m := itemRE.FindStringSubmatch(l); m != nil {
		p.item, p.count = m[1], 0
		p.next(m[1], what(m[1]))
		if s, ok := stages[m[1]]; ok && s.from >= p.Percent {
			p.Step, p.Percent = s.text, s.from
		}
		return
	}
	if s := stages[p.item]; s.lines > 0 {
		p.count++
		p.Percent = max(p.Percent, min(s.to-1, s.from+(s.to-s.from)*p.count/s.lines))
	}
}

func clip(s string, n int) string {
	if len(s) > n {
		return strings.ToValidUTF8(s[:n], "") + "..."
	}
	return s
}

// tailer reads what was added to a file.
type tailer struct {
	path string
	at   int64
	rest string
}

func (t *tailer) lines() []string {
	f, err := os.Open(t.path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() < t.at {
		t.at, t.rest = 0, "" // the log was started again
	}
	if _, err := f.Seek(t.at, io.SeekStart); err != nil {
		return nil
	}
	b, _ := io.ReadAll(f)
	t.at += int64(len(b))
	l := strings.Split(t.rest+string(b), "\n")
	t.rest = l[len(l)-1]
	return l[:len(l)-1]
}

func watch(c *proto.LinuxSetup) error {
	h, err := winagent.PinnedClient(c.Fingerprint)
	if err != nil {
		return err
	}
	t, p := tailer{path: syslogFile}, Progress{Step: "Starting the installer", Percent: 1}
	var last []string
	var sent proto.LinuxReport
	heard, told := time.Now(), time.Time{}
	for {
		l := t.lines()
		if len(l) > 0 {
			heard = time.Now()
		}
		for _, x := range l {
			p.Line(x)
		}
		last = append(last, l...)
		last = last[max(0, len(last)-60):]
		if b, err := os.ReadFile(failedFile); err == nil {
			p.Failed = string(b)
		} else if p.Failed == "" && time.Since(heard) > silence {
			p.Failed = "the Debian installer stopped. It may have asked a question on the client's screen that the answers from this server don't cover"
		}
		if p.Failed != "" {
			log.Print(p.Failed)
			p.end(p.Failed)
			if insist(c, h, proto.LinuxReport{State: proto.InstallFailed, Commands: p.commands(), Error: p.Failed, Log: strings.Join(last, "\n")}, 12) != errCanceled {
				time.Sleep(20 * time.Second)
			}
			return restart()
		}
		r := proto.LinuxReport{State: proto.InstallRunning, Step: p.Step, Percent: p.Percent, Commands: p.commands()}
		if r.Step != sent.Step || r.Percent != sent.Percent || time.Since(told) > 5*time.Second { // the answer may be that it was canceled
			if err := report(c, h, r); err == nil {
				sent, told = r, time.Now()
				p.sent(r.Commands)
			} else if err == errCanceled {
				log.Print(err)
				return restart()
			}
		}
		time.Sleep(3 * time.Second)
	}
}

// restart leads to the hypervisor again, so that the server can reach the client.
func restart() error {
	syscall.Sync()
	return syscall.Reboot(syscall.LINUX_REBOOT_CMD_RESTART)
}

// ---- the drive ----

func trimmed(p string) string {
	b, _ := os.ReadFile(p)
	return strings.TrimSpace(string(b))
}

func realDrive(n string) bool {
	return !slices.ContainsFunc([]string{"loop", "ram", "sr", "fd", "dm-", "md", "zram"}, func(p string) bool { return strings.HasPrefix(n, p) })
}

// pickDisk finds the confirmed drive, whatever it is called now. When in
// doubt it finds none.
func pickDisk(c *proto.LinuxSetup, root string) (string, error) {
	sys := filepath.Join(root, "sys/block")
	size := func(name string) uint64 {
		n, _ := strconv.ParseUint(trimmed(filepath.Join(sys, name, "size")), 10, 64)
		return n * 512
	}
	ents, _ := os.ReadDir(sys)
	var names []string
	for _, e := range ents {
		n := e.Name()
		if realDrive(n) && c.Bytes > 0 && size(n) == c.Bytes {
			names = append(names, n)
		}
	}
	if c.Only { // the VM has one drive, which is the confirmed one
		names = nil
		for _, e := range ents {
			if n := e.Name(); realDrive(n) && size(n) > 0 {
				names = append(names, n)
			}
		}
		if len(names) == 1 {
			return "/dev/" + names[0], nil
		}
		return "", errors.New("the installer did not find exactly one drive in the VM. Nothing was erased")
	}
	if real, err := filepath.EvalSymlinks(filepath.Join(root, c.Disk)); err == nil && strings.HasPrefix(c.Disk, "/dev/disk/") {
		if n := filepath.Base(real); slices.Contains(names, n) {
			return "/dev/" + n, nil
		}
		return "", errors.New("the drive has another size than the one you confirmed. Nothing was erased")
	}
	// The installer has fewer names for a drive than the hypervisor.
	serial := func(n string) bool {
		return slices.ContainsFunc([]string{"serial", "device/serial", "device/vpd_pg80"}, func(f string) bool {
			return strings.Trim(trimmed(filepath.Join(sys, n, f)), "\x00 ") == c.Serial || strings.HasSuffix(trimmed(filepath.Join(sys, n, f)), c.Serial)
		})
	}
	if c.Serial != "" {
		if same := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return !serial(n) }); len(same) == 1 {
			return "/dev/" + same[0], nil
		}
		return "", errors.New("the installer did not find the drive that you confirmed. Nothing was erased")
	}
	if len(names) == 1 {
		return "/dev/" + names[0], nil
	}
	return "", errors.New("the installer can't tell for sure which drive you confirmed. Nothing was erased")
}

// ---- the end ----

// finish runs when Debian is installed, before the client restarts.
func finish(c *proto.LinuxSetup) error {
	var ran []proto.TaskCommand
	ctx := trace.With(context.Background(), func(x proto.TaskCommand) {
		if x.Step = stages["finish-install"].text; x.Done {
			ran = append(ran, x)
		}
	})
	h, err := winagent.PinnedClient(c.Fingerprint)
	if err != nil {
		return err
	}
	disk, err := pickDisk(c, "/")
	if err != nil {
		return err
	}
	defer openTarget()()
	if c.Agent != nil {
		self, err := os.ReadFile("/proc/self/exe")
		if err != nil {
			return err
		}
		if err := winagent.InstallInto(target, self, c.Agent); err != nil {
			return fmt.Errorf("the agent could not be installed: %w", err)
		}
	}
	note := ""
	if c.Only { // the VM starts from this drive anyway
	} else if err := keepBootOrder(ctx); err != nil {
		note = err.Error() // the installation is good all the same
	}
	d, err := describeDisk(ctx, disk)
	if err != nil {
		return err
	}
	return insist(c, h, proto.LinuxReport{State: proto.InstallDone, Percent: 100, Disk: d, BootOrder: note, Commands: ran}, 60)
}

// openTarget lets programs in the new system see the hardware.
func openTarget() (undo func()) {
	var done []string
	for _, m := range [][2]string{{"sysfs", "/sys"}, {"efivarfs", efiVars}} {
		if _, err := os.Stat(m[1]); err != nil {
			continue // not a UEFI computer
		}
		if err := syscall.Mount(m[0], target+m[1], m[0], 0, ""); err == nil {
			done = append(done, target+m[1])
		} else if err != syscall.EBUSY { // it is there already
			log.Printf("mount %s: %v", m[1], err)
		}
	}
	return func() {
		for _, p := range slices.Backward(done) {
			syscall.Unmount(p, 0)
		}
	}
}

func inTarget(ctx context.Context, stdin string, args ...string) (string, error) {
	cmd := trace.Plain(ctx, "chroot", append([]string{target}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	var bad bytes.Buffer
	cmd.Stderr = &bad
	out, err := cmd.Output()
	if err != nil {
		err = fmt.Errorf("%s: %w: %s", args[0], err, strings.TrimSpace(bad.String()))
	}
	return string(out), err
}

const (
	efiVars   = "/sys/firmware/efi/efivars"
	efiGlobal = "-8be4df61-93ca-11d2-aa0d-00e098032b8c"
)

// bootName reads the description of a UEFI boot entry, as the kernel shows it:
// four bytes in front, then the attributes, the length of the path and the
// name in UTF-16.
func bootName(b []byte) string {
	if len(b) < 10 {
		return ""
	}
	var u []uint16
	for b = b[10:]; len(b) >= 2 && (b[0] != 0 || b[1] != 0); b = b[2:] {
		u = append(u, binary.LittleEndian.Uint16(b))
	}
	return string(utf16.Decode(u))
}

// serverFirst puts the entry that the client started from now in front, which
// is the network or the iPXE drive, and Debian's entries behind all others. An
// empty drive may have been first until now, without anyone noticing.
func serverFirst(vars string) error {
	p := filepath.Join(vars, "BootOrder"+efiGlobal)
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	if len(b) < 4 || len(b)%2 != 0 {
		return errors.New("the boot order can't be read")
	}
	cur, _ := os.ReadFile(filepath.Join(vars, "BootCurrent"+efiGlobal))
	order := slices.Clone(b[:4])
	var ours []byte
	for e := b[4:]; len(e) >= 2; e = e[2:] {
		x, _ := os.ReadFile(filepath.Join(vars, fmt.Sprintf("Boot%04X%s", binary.LittleEndian.Uint16(e), efiGlobal)))
		if strings.EqualFold(strings.TrimSpace(bootName(x)), "debian") {
			ours = append(ours, e[:2]...)
		} else if len(cur) == 6 && bytes.Equal(cur[4:], e[:2]) {
			order = slices.Insert(order, 4, e[:2]...)
		} else {
			order = append(order, e[:2]...)
		}
	}
	if order = append(order, ours...); bytes.Equal(order, b) {
		return nil
	}
	f, err := os.OpenFile(p, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.Write(order) // the firmware takes it in one piece only
	return errors.Join(err, f.Close())
}

// keepBootOrder lets the machine start from the network or the iPXE drive
// first. Debian puts itself first, and then the server would lose the client.
func keepBootOrder(ctx context.Context) error {
	if _, err := os.Stat("/sys/firmware/efi"); err != nil {
		return nil
	}
	// An update of the boot loader must not do it either.
	if _, err := inTarget(ctx, "grub-efi-amd64 grub2/update_nvram boolean false\n", "debconf-set-selections"); err != nil {
		log.Print(err)
	}
	return serverFirst(target + efiVars)
}

// describeDisk tells the server what to start, without waiting for the
// client's next hardware list. It reads the drive itself, because lsblk in the
// new system knows only what udev told it.
func describeDisk(ctx context.Context, dev string) (*proto.Disk, error) {
	sys := filepath.Join("/sys/block", filepath.Base(dev))
	paths := []string{dev}
	sizes := map[string]uint64{}
	parts, _ := filepath.Glob(filepath.Join(sys, filepath.Base(dev)+"*", "partition"))
	for _, p := range parts {
		n, _ := strconv.ParseUint(trimmed(filepath.Join(filepath.Dir(p), "size")), 10, 64)
		name := filepath.Base(filepath.Dir(p))
		paths = append(paths, "/dev/"+name)
		sizes[name] = n * 512
	}
	// An error is normal when one of them has nothing that blkid knows.
	out, err := inTarget(ctx, "", append([]string{"blkid", "-p", "-o", "export"}, paths...)...)
	d, bad := parseDisk(out, sizes)
	if bad != nil && err != nil {
		return nil, err
	}
	return d, bad
}

func parseDisk(out string, sizes map[string]uint64) (*proto.Disk, error) {
	d := &proto.Disk{BIOSBoot: true, Partitions: []proto.Partition{}}
	for _, block := range strings.Split(out, "\n\n") {
		v := map[string]string{}
		for _, l := range strings.Split(block, "\n") {
			if k, x, ok := strings.Cut(l, "="); ok {
				v[k] = x
			}
		}
		name := filepath.Base(v["DEVNAME"])
		if v["PTUUID"] != "" && v["PART_ENTRY_UUID"] == "" {
			d.Table, d.TableID = v["PTTYPE"], strings.ToLower(v["PTUUID"])
		} else if id := strings.ToLower(v["PART_ENTRY_UUID"]); id != "" {
			d.Partitions = append(d.Partitions, proto.Partition{Name: name, Path: "/dev/disk/by-partuuid/" + id, SizeBytes: sizes[name], FSType: v["TYPE"], Label: v["LABEL"],
				Type: strings.ToLower(v["PART_ENTRY_TYPE"]), ID: id})
		}
	}
	if d.TableID == "" || len(d.Partitions) == 0 {
		return nil, errors.New("the new partitions can't be read")
	}
	return d, nil
}
