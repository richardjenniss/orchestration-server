package debinst

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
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
		return finish(&c)
	}
	return fmt.Errorf("unknown step %q", step)
}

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
	if res.StatusCode >= 300 {
		return fmt.Errorf("the server answered %s", res.Status)
	}
	return nil
}

// insist reports something that the server must know.
func insist(c *proto.LinuxSetup, h *http.Client, r proto.LinuxReport, tries int) error {
	var err error
	for range tries {
		if err = report(c, h, r); err == nil {
			return nil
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
	"bootstrap-base": {"Installing the base system", 12, 40, 600},
	"apt-setup-udeb": {"Setting up the package manager", 40, 42, 0},
	"pkgsel":         {"Installing packages", 42, 72, 900},
	"grub-installer": {"Installing the boot loader", 72, 76, 0},
	"finish-install": {"Applying the CIS Level 1 settings", 76, 98, 400},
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
			insist(c, h, proto.LinuxReport{State: proto.InstallFailed, Error: p.Failed, Log: strings.Join(last, "\n")}, 12)
			// The boot file leads to the hypervisor again, so the server can reach the client.
			time.Sleep(20 * time.Second)
			syscall.Sync()
			return syscall.Reboot(syscall.LINUX_REBOOT_CMD_RESTART)
		}
		r := proto.LinuxReport{State: proto.InstallRunning, Step: p.Step, Percent: p.Percent}
		if r != sent || time.Since(told) > 20*time.Second {
			if err := report(c, h, r); err == nil {
				sent, told = r, time.Now()
			}
		}
		time.Sleep(3 * time.Second)
	}
}

// ---- the drive ----

func trimmed(p string) string {
	b, _ := os.ReadFile(p)
	return strings.TrimSpace(string(b))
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
		if !slices.ContainsFunc([]string{"loop", "ram", "sr", "fd", "dm-", "md", "zram"}, func(p string) bool { return strings.HasPrefix(n, p) }) && c.Bytes > 0 && size(n) == c.Bytes {
			names = append(names, n)
		}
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
	h, err := winagent.PinnedClient(c.Fingerprint)
	if err != nil {
		return err
	}
	disk, err := pickDisk(c, "/")
	if err != nil {
		return err
	}
	if c.Agent != nil {
		self, err := os.ReadFile("/proc/self/exe")
		if err != nil {
			return err
		}
		if err := winagent.InstallInto(target, self, c.Agent); err != nil {
			return fmt.Errorf("the agent could not be installed: %w", err)
		}
	}
	if err := keepBootOrder(); err != nil {
		log.Print("boot order: ", err)
	}
	d, err := describeDisk(disk)
	if err != nil {
		return err
	}
	return insist(c, h, proto.LinuxReport{State: proto.InstallDone, Percent: 100, Disk: d}, 60)
}

func inTarget(stdin string, args ...string) (string, error) {
	cmd := exec.Command("chroot", append([]string{target}, args...)...)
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

var (
	bootOrderRE = regexp.MustCompile(`(?m)^BootOrder: ([0-9A-F,]+)`)
	debianRE    = regexp.MustCompile(`(?mi)^Boot([0-9A-F]{4})\*? debian\b`)
)

// newOrder puts Debian's entries last. It is empty when nothing has to change.
func newOrder(list string) string {
	m := bootOrderRE.FindStringSubmatch(list)
	if m == nil {
		return ""
	}
	var ours, rest []string
	for _, n := range strings.Split(m[1], ",") {
		if slices.ContainsFunc(debianRE.FindAllStringSubmatch(list, -1), func(e []string) bool { return e[1] == n }) {
			ours = append(ours, n)
		} else {
			rest = append(rest, n)
		}
	}
	if o := strings.Join(append(rest, ours...), ","); o != m[1] {
		return o
	}
	return ""
}

// keepBootOrder lets the machine go on starting from the network or the iPXE
// drive first. Debian puts itself first, and then the server would lose the client.
func keepBootOrder() error {
	if _, err := os.Stat("/sys/firmware/efi"); err != nil {
		return nil
	}
	// An update of the boot loader must not do it either.
	if _, err := inTarget("grub-efi-amd64 grub2/update_nvram boolean false\n", "debconf-set-selections"); err != nil {
		log.Print(err)
	}
	out, err := inTarget("", "efibootmgr")
	if err != nil {
		return err
	}
	if o := newOrder(out); o != "" {
		_, err = inTarget("", "efibootmgr", "--quiet", "--bootorder", o)
	}
	return err
}

// describeDisk tells the server what to start, without waiting for the
// client's next hardware list.
func describeDisk(dev string) (*proto.Disk, error) {
	out, err := inTarget("", "lsblk", "-J", "-b", "-o", "NAME,TYPE,SIZE,FSTYPE,LABEL,PTTYPE,PTUUID,PARTTYPE,PARTUUID", dev)
	if err != nil {
		return nil, err
	}
	return parseDisk([]byte(out))
}

func parseDisk(b []byte) (*proto.Disk, error) {
	type node struct {
		Name     string `json:"name"`
		Type     string `json:"type"`
		Size     uint64 `json:"size"`
		FSType   string `json:"fstype"`
		Label    string `json:"label"`
		PTType   string `json:"pttype"`
		PTUUID   string `json:"ptuuid"`
		PartType string `json:"parttype"`
		PartUUID string `json:"partuuid"`
		Children []node `json:"children"`
	}
	var l struct {
		Blockdevices []node `json:"blockdevices"`
	}
	if err := json.Unmarshal(b, &l); err != nil || len(l.Blockdevices) != 1 || l.Blockdevices[0].PTUUID == "" {
		return nil, errors.New("the new partitions can't be read")
	}
	n := l.Blockdevices[0]
	d := &proto.Disk{Table: n.PTType, TableID: strings.ToLower(n.PTUUID), BIOSBoot: true, Partitions: []proto.Partition{}}
	for _, p := range n.Children {
		if p.Type == "part" {
			d.Partitions = append(d.Partitions, proto.Partition{Name: p.Name, Path: "/dev/disk/by-partuuid/" + strings.ToLower(p.PartUUID), SizeBytes: p.Size, FSType: p.FSType, Label: p.Label,
				Type: strings.ToLower(p.PartType), ID: strings.ToLower(p.PartUUID)})
		}
	}
	return d, nil
}
