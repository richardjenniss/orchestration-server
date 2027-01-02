package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// errSkip marks a test that can't say anything about this hardware.
type errSkip string

func (e errSkip) Error() string { return string(e) }

// check is one test. It returns what to show next to the result; an error
// means that the hardware failed.
type check struct {
	id, name string
	run      func(ctx context.Context, progress func(float64)) (string, error)
}

func (a *Agent) checks(in *proto.StartTest) ([]check, error) {
	var out []check
	inv := CollectInventory(a.boot.MAC)
	for _, id := range in.Tests {
		kind, arg, _ := strings.Cut(id, ":")
		c := check{id: id}
		switch kind {
		case "cpu":
			c.name = "Processor"
			c.run = func(ctx context.Context, p func(float64)) (string, error) { return testCPU(ctx, p, in.Thorough) }
		case "memory":
			c.name = "Memory"
			c.run = func(ctx context.Context, p func(float64)) (string, error) { return testMemory(ctx, p, in.Thorough) }
		case "log":
			c.name = "Hardware errors since the start"
			c.run = func(context.Context, func(float64)) (string, error) { return testLog(context.Background()) }
		case "disk":
			for _, d := range inv.Disks {
				if d.Path == arg {
					c.name = strings.TrimSpace("Drive " + d.Name + ": " + d.Model)
					c.run = func(ctx context.Context, p func(float64)) (string, error) { return testDisk(ctx, p, d, in.Thorough) }
				}
			}
		case "net":
			for _, n := range inv.NICs {
				if n.MAC == arg {
					c.name = strings.TrimSpace("Network adapter " + n.Name + ": " + n.Model)
					c.run = func(ctx context.Context, p func(float64)) (string, error) {
						return testNIC(ctx, p, n, a.boot.Server, in.Thorough)
					}
				}
			}
		}
		if c.run == nil {
			return nil, fmt.Errorf("this client has no hardware for the test %q. Refresh its hardware", id)
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, errors.New("choose at least one test")
	}
	return out, nil
}

func (a *Agent) runTests(ctx context.Context, j *job, checks []check) error {
	failed := 0
	for i, c := range checks {
		begin := time.Now()
		set := func(f func(*proto.TestResult)) {
			j.update(func(s *proto.JobStatus) {
				f(&s.Tests[i])
				s.Tests[i].Seconds = int64(time.Since(begin).Seconds())
				s.Percent = (float64(i)*100 + s.Tests[i].Percent) / float64(len(checks))
			})
		}
		set(func(t *proto.TestResult) { t.State = proto.JobRunning })
		a.jobs.changed()
		detail, err := c.run(ctx, func(p float64) { set(func(t *proto.TestResult) { t.Percent = min(p, 99) }) })
		set(func(t *proto.TestResult) {
			t.Detail, t.Percent, t.State = detail, 100, proto.JobPassed
			var skip errSkip
			switch {
			case ctx.Err() != nil:
				t.State, t.Detail = proto.JobCanceled, ""
			case errors.As(err, &skip):
				t.State, t.Detail = proto.JobSkipped, err.Error()
			case err != nil:
				t.State, t.Detail = proto.JobFailed, err.Error()
				failed++
			}
		})
		if ctx.Err() != nil {
			j.update(func(s *proto.JobStatus) {
				for k := i + 1; k < len(s.Tests); k++ {
					s.Tests[k].State = proto.JobCanceled
				}
			})
			return errCanceled
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d tests failed", failed, len(checks))
	}
	return nil
}

func join(parts ...string) string {
	var l []string
	for _, p := range parts {
		if p != "" {
			l = append(l, p)
		}
	}
	return strings.Join(l, ", ")
}

// clock reports progress of a test that runs for a fixed time.
func clock(ctx context.Context, d time.Duration, progress func(float64), each func()) func() {
	ctx, cancel := context.WithCancel(ctx)
	begin := time.Now()
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				progress(100 * float64(time.Since(begin)) / float64(d))
				if each != nil {
					each()
				}
			}
		}
	}()
	return cancel
}

// ---- processor and memory ----

var stressCPURE = regexp.MustCompile(`metrc:.*\] cpu +\d+ +[\d.]+ +[\d.]+ +[\d.]+ +([\d.]+)`)

func testCPU(ctx context.Context, progress func(float64), thorough bool) (string, error) {
	d := time.Minute
	if thorough {
		d = 15 * time.Minute
	}
	hot, slowed := 0.0, throttled()
	stop := clock(ctx, d, progress, func() { hot = max(hot, temperature()) })
	var out tail
	speed := ""
	err := tool(ctx, "/run", func(l string) {
		out.add(l, false)
		if m := stressCPURE.FindStringSubmatch(l); m != nil {
			speed = strings.SplitN(m[1], ".", 2)[0]
		}
	}, "stress-ng", "--cpu", "0", "--cpu-method", "all", "--verify", "--metrics-brief", "--timeout", fmt.Sprintf("%ds", int(d.Seconds())))
	stop()
	time.Sleep(10 * time.Millisecond) // the clock's last look at the temperature
	if err != nil {
		return "", stressError(err, &out, "a processor core calculated wrong results")
	}
	detail := "All cores calculated correctly"
	if speed != "" {
		detail += ", score " + speed + " to compare machines with"
	}
	if hot > 0 {
		detail += fmt.Sprintf(", up to %.0f °C", hot)
	}
	if n := throttled() - slowed; n > 0 {
		detail += ". It slowed down because of heat, so check the cooling"
	}
	return detail, nil
}

// stressError tells wrong results, which are exit code 2, from a test that
// could not run.
func stressError(err error, out *tail, wrong string) error {
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 2 {
		return errors.New(wrong)
	}
	return fmt.Errorf("the test could not finish (%v): %s", err, out.last())
}

func temperature() float64 {
	hot := 0.0
	for _, g := range []string{"/sys/class/thermal/thermal_zone*/temp", "/sys/class/hwmon/hwmon*/temp1_input"} {
		l, _ := filepath.Glob(g)
		for _, p := range l {
			name := readFile(filepath.Join(filepath.Dir(p), "name")) + readFile(filepath.Join(filepath.Dir(p), "type"))
			if strings.Contains(name, "nvme") || strings.Contains(name, "drivetemp") {
				continue
			}
			if t, err := strconv.ParseFloat(readFile(p), 64); err == nil && t < 150000 {
				hot = max(hot, t/1000)
			}
		}
	}
	return hot
}

func throttled() uint64 {
	var n uint64
	l, _ := filepath.Glob("/sys/devices/system/cpu/cpu*/thermal_throttle/*_throttle_count")
	for _, p := range l {
		n += counter(p)
	}
	return n
}

// memtester prints one line for each of its patterns.
const memPatterns = 18

func testMemory(ctx context.Context, progress func(float64), thorough bool) (string, error) {
	const keep = 512 << 20 // for the client itself, which runs from memory
	free := meminfo()["MemAvailable"]
	if free < keep+128<<20 {
		return "", errSkip("There is not enough free memory to test")
	}
	size := free - keep
	n := min(uint64(numThreads()), max(1, size/(128<<20)))
	total := fmt.Sprintf("%.1f GB of %.1f GB", float64(size)/(1<<30), float64(meminfo()["MemTotal"])/(1<<30))
	if !thorough {
		const d = 90 * time.Second
		stop := clock(ctx, d, progress, nil)
		defer stop()
		var out tail
		err := tool(ctx, "/run", func(l string) { out.add(l, false) }, "stress-ng", "--vm", fmt.Sprint(n), "--vm-bytes", fmt.Sprintf("%dm", size/n>>20),
			"--vm-method", "all", "--vm-keep", "--verify", "--timeout", fmt.Sprintf("%ds", int(d.Seconds())))
		if err != nil {
			return "", stressError(err, &out, "memory returned wrong data. Test the modules one at a time")
		}
		return "No errors while filling and checking " + total + " for 90 seconds", nil
	}
	var done atomic.Int64
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var out tail
			errs[i] = tool(ctx, "/run", func(l string) {
				if name, res, ok := strings.Cut(l, ":"); ok && strings.HasSuffix(strings.TrimSpace(res), "ok") {
					progress(100 * float64(done.Add(1)) / float64(memPatterns*n))
				} else if strings.Contains(l, "FAILURE") {
					out.add(strings.TrimSpace(name)+" "+strings.TrimSpace(res), false)
				}
			}, "memtester", fmt.Sprintf("%dM", size/n>>20), "1")
			var ee *exec.ExitError
			if errors.As(errs[i], &ee) {
				if ee.ExitCode()&6 != 0 {
					errs[i] = errors.New("memory returned wrong data. Test the modules one at a time. " + out.last())
				} else {
					errs[i] = errors.New("the test could not reserve the memory")
				}
			}
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("No errors in %d patterns over %s", memPatterns, total), nil
}

func numThreads() int {
	_, _, _, n := parseCPU(readFile("/proc/cpuinfo"))
	return max(1, n)
}

// ---- drives ----

type smart struct {
	known  bool
	failed string // why the drive is bad
	note   string
	test   bool // it can test itself
}

type smartJSON struct {
	Status *struct {
		Passed bool `json:"passed"`
	} `json:"smart_status"`
	ATA struct {
		Capabilities struct {
			SelfTests bool `json:"self_tests_supported"`
		} `json:"capabilities"`
		SelfTest struct {
			Status struct {
				Value  int   `json:"value"`
				Passed *bool `json:"passed"`
			} `json:"status"`
		} `json:"self_test"`
	} `json:"ata_smart_data"`
	Attr struct {
		Table []struct {
			ID  int `json:"id"`
			Raw struct {
				Value uint64 `json:"value"`
			} `json:"raw"`
		} `json:"table"`
	} `json:"ata_smart_attributes"`
	NVMe *struct {
		Critical    int    `json:"critical_warning"`
		Used        int    `json:"percentage_used"`
		MediaErrors uint64 `json:"media_errors"`
	} `json:"nvme_smart_health_information_log"`
	Temperature struct {
		Current int `json:"current"`
	} `json:"temperature"`
	Hours struct {
		Hours int `json:"hours"`
	} `json:"power_on_time"`
}

func smartctl(ctx context.Context, args ...string) (*smartJSON, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	b, _ := trace.Command(ctx, "smartctl", append([]string{"-j"}, args...)...).Output() // the exit code is a bit field
	var s smartJSON
	return &s, json.Unmarshal(b, &s)
}

func (s *smartJSON) judge() smart {
	r := smart{known: s.Status != nil, test: s.ATA.Capabilities.SelfTests}
	if !r.known {
		return r
	}
	if !s.Status.Passed {
		r.failed = "the drive itself reports that it is failing. Replace it"
	}
	var notes []string
	for _, a := range s.Attr.Table {
		switch {
		case (a.ID == 197 || a.ID == 198) && a.Raw.Value > 0 && r.failed == "":
			r.failed = fmt.Sprintf("the drive has %d unreadable sectors", a.Raw.Value)
		case a.ID == 5 && a.Raw.Value > 0:
			notes = append(notes, fmt.Sprintf("%d sectors were replaced by spares", a.Raw.Value))
		}
	}
	if n := s.NVMe; n != nil {
		if n.Critical != 0 && r.failed == "" {
			r.failed = "the drive reports a critical warning"
		}
		if n.MediaErrors > 0 {
			notes = append(notes, fmt.Sprintf("%d media errors in its life", n.MediaErrors))
		}
		notes = append(notes, fmt.Sprintf("%d%% of its rated life used", n.Used))
	}
	if n := s.Hours.Hours; n > 1 {
		notes = append(notes, fmt.Sprintf("%d hours in use", n))
	}
	if s.Temperature.Current > 0 {
		notes = append(notes, fmt.Sprintf("%d °C", s.Temperature.Current))
	}
	r.note = join(notes...)
	return r
}

func testDisk(ctx context.Context, progress func(float64), d proto.Disk, thorough bool) (string, error) {
	s, err := smartctl(ctx, "-H", "-A", "-c", d.Path)
	health := smart{}
	if err == nil {
		health = s.judge()
	}
	if health.failed != "" {
		return "", errors.New(join(health.failed, health.note))
	}
	selfTested := ""
	from := 0.0
	if health.test {
		if ok, err := selfTest(ctx, d.Path, func(p float64) { progress(p / 2) }); err != nil {
			return "", err
		} else if ok {
			selfTested, from = "its self-test passed", 50
		}
	}
	speed, err := readDisk(ctx, d.Path, d.SizeBytes, thorough, func(p float64) { progress(from + p*(100-from)/100) })
	if err != nil {
		return "", err
	}
	state := "The drive reports good health"
	if !health.known {
		state = "The drive has no health report"
	}
	read := "samples read without errors"
	if thorough {
		read = "all of it read without errors"
	}
	return join(state, selfTested, fmt.Sprintf("%s at %.0f MB/s", read, speed), health.note), nil
}

// selfTest runs the drive's own short test, which takes about two minutes.
func selfTest(ctx context.Context, path string, progress func(float64)) (bool, error) {
	if trace.Command(ctx, "smartctl", "-t", "short", path).Run() != nil {
		return false, nil // it says it can, but doesn't
	}
	begin := time.Now()
	for time.Since(begin) < 10*time.Minute {
		select {
		case <-ctx.Done():
			trace.Plain(ctx, "smartctl", "-X", path).Run()
			return false, errCanceled
		case <-time.After(3 * time.Second):
		}
		s, err := smartctl(ctx, "-c", path)
		if err != nil {
			continue
		}
		v := s.ATA.SelfTest.Status.Value
		switch v >> 4 { // the low half counts the remaining tenths
		case 15:
			progress(float64(100 - v&15*10))
		case 0:
			return true, nil
		case 1, 2, 3:
			return false, nil // interrupted, which says nothing about the drive
		default:
			return false, errors.New("the drive failed its own self-test. Replace it")
		}
	}
	return false, nil
}

// readDisk reads a drive past the cache and returns the speed in MB/s. It
// never writes. The quick way reads 64 samples spread over the drive.
func readDisk(ctx context.Context, path string, size uint64, all bool, progress func(float64)) (float64, error) {
	const block = 4 << 20
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECT, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	raw := make([]byte, block+4096)
	off := int(4096 - uintptr(unsafe.Pointer(&raw[0]))%4096) // direct reads need an aligned buffer
	buf := raw[off : off+block]
	step, reads := uint64(block), 1
	if !all && size > 64*4*block {
		step, reads = size/64/4096*4096, 4
	}
	var done, bad uint64
	var spent time.Duration
	firstBad := uint64(0)
	for pos := uint64(0); pos < size; pos += step {
		begin := time.Now()
		for i := range reads {
			if ctx.Err() != nil {
				return 0, errCanceled
			}
			n, err := f.ReadAt(buf, int64(pos)+int64(i)*block)
			done += uint64(n)
			if err != nil && !errors.Is(err, io.EOF) {
				if errors.Is(err, syscall.ENXIO) || errors.Is(err, syscall.ENODEV) {
					return 0, errors.New("the drive disappeared during the test")
				}
				if bad == 0 {
					firstBad = pos
				}
				if bad++; bad >= 20 {
					return 0, fmt.Errorf("many parts of the drive can't be read, the first at %.1f GB", float64(firstBad)/1e9)
				}
			}
		}
		spent += time.Since(begin)
		progress(100 * float64(pos+step) / float64(size))
	}
	if bad > 0 {
		return 0, fmt.Errorf("%d parts of the drive can't be read, the first at %.1f GB", bad, float64(firstBad)/1e9)
	}
	return float64(done) / 1e6 / max(spent.Seconds(), 0.001), nil
}

// ---- network ----

var nicErrors = []string{"rx_crc_errors", "rx_frame_errors", "rx_errors", "tx_errors", "tx_carrier_errors"}

func testNIC(ctx context.Context, progress func(float64), n proto.NIC, server string, thorough bool) (string, error) {
	if !n.Carrier {
		return "", errSkip("No cable is connected, so there is nothing to test")
	}
	errs := func() (t uint64) {
		for _, e := range nicErrors {
			t += counter("/sys/class/net/" + n.Name + "/statistics/" + e)
		}
		return
	}
	before := errs()
	link := "Link is up"
	if n.SpeedMb > 0 {
		link = fmt.Sprintf("Link at %d Mb/s", n.SpeedMb)
	}
	self := ""
	if out, err := trace.Command(ctx, "ethtool", "-t", n.Name, "online").CombinedOutput(); strings.Contains(string(out), "result is PASS") {
		self = "the adapter's self-test passed"
	} else if strings.Contains(string(out), "result is FAIL") && err != nil {
		return "", errors.New("the adapter failed its own self-test")
	}
	moved := ""
	if n.Boot {
		d := 10 * time.Second
		if thorough {
			d = 2 * time.Minute
		}
		speed, err := download(ctx, "http://"+server+"/boot/filesystem.squashfs", d, progress)
		if err != nil {
			return "", err
		}
		moved = fmt.Sprintf("received %.0f Mb/s from the server", speed)
	} else {
		// Without another machine to talk to, watch the link for a moment.
		stop := clock(ctx, 5*time.Second, progress, nil)
		defer stop()
		for i := 0; i < 10; i++ {
			select {
			case <-ctx.Done():
				return "", errCanceled
			case <-time.After(500 * time.Millisecond):
			}
			if readFile("/sys/class/net/"+n.Name+"/carrier") != "1" {
				return "", errors.New("the link went down during the test. Check the cable")
			}
		}
	}
	if d := errs() - before; d > 0 {
		return "", fmt.Errorf("%d damaged packets during the test. Check the cable and the switch port", d)
	}
	return join(link, self, moved, "no damaged packets"), nil
}

// download loads the client's own boot image for a while and returns Mb/s.
func download(ctx context.Context, url string, d time.Duration, progress func(float64)) (float64, error) {
	c := &http.Client{Transport: &http.Transport{Proxy: nil}}
	begin := time.Now()
	buf := make([]byte, 1<<20)
	var total int64
	for time.Since(begin) < d {
		req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
		if err != nil {
			return 0, err
		}
		res, err := c.Do(req)
		if err != nil {
			return 0, fmt.Errorf("the download from the server broke off: %w", err)
		}
		for time.Since(begin) < d && ctx.Err() == nil {
			n, err := res.Body.Read(buf)
			total += int64(n)
			progress(100 * float64(time.Since(begin)) / float64(d))
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				res.Body.Close()
				return 0, fmt.Errorf("the download from the server broke off: %w", err)
			}
		}
		res.Body.Close()
		if ctx.Err() != nil {
			return 0, errCanceled
		}
	}
	return float64(total) * 8 / 1e6 / time.Since(begin).Seconds(), nil
}

// ---- kernel log ----

var hardwareErrorRE = regexp.MustCompile(`(?i)\[hardware error\]|machine check|\bEDAC\b.*\b[CU]E\b|I/O error, dev (sd|nvme|hd)|uncorrect(able|ed).*error|AER: .*(corrected|fatal|uncorrect)|nvme.*(controller is down|timeout)|ata\d+(\.\d+)?: (failed command|exception emask)|critical (medium|target) error`)

func testLog(ctx context.Context) (string, error) {
	b, err := trace.Plain(ctx, "journalctl", "-k", "-b", "-o", "cat", "--no-pager").Output()
	if err != nil {
		return "", errSkip("The system log can't be read")
	}
	if first, n := hardwareErrors(string(b)); n > 0 {
		return "", fmt.Errorf("the system log has %d hardware errors. The first: %s", n, first)
	}
	return "None in the system log", nil
}

func hardwareErrors(s string) (first string, n int) {
	for _, l := range strings.Split(s, "\n") {
		if hardwareErrorRE.MatchString(l) {
			if n == 0 {
				first = strings.TrimSpace(l)
			}
			n++
		}
	}
	return first, n
}
