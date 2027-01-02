package winagent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/linread"
	"github.com/richardjenniss/orchestration-server/internal/netrate"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

type linuxPC struct {
	dir string
	net *netrate.Reader

	sourcesAt time.Time // when apt read its sources. Only the running job uses it

	mu         sync.Mutex
	idle, busy uint64 // of the last measurement
}

func (l *linuxPC) tempDir() string { return l.dir }

func readTrim(p string) string {
	b, _ := os.ReadFile(p)
	return strings.TrimSpace(string(b))
}

func (l *linuxPC) hello() proto.WinHello {
	h := proto.WinHello{Linux: true, UUID: strings.ToLower(readTrim("/sys/class/dmi/id/product_uuid")), OS: "Linux"}
	for _, x := range strings.Split(readTrim("/etc/os-release"), "\n") {
		if v, ok := strings.CutPrefix(x, "PRETTY_NAME="); ok {
			h.OS = strings.Trim(v, `"'`)
		}
	}
	h.OS += ", kernel " + readTrim("/proc/sys/kernel/osrelease")
	h.Hostname, _ = os.Hostname()
	nics, _ := net.Interfaces()
	for _, i := range nics {
		// Bridges and the like have addresses that other machines may have too.
		if _, err := os.Stat("/sys/class/net/" + i.Name + "/device"); err == nil && len(i.HardwareAddr) == 6 {
			h.MACs = append(h.MACs, i.HardwareAddr.String())
		}
	}
	return h
}

func (l *linuxPC) cpu() float64 {
	line, _, _ := strings.Cut(readTrim("/proc/stat"), "\n")
	f := strings.Fields(line)
	if len(f) < 9 || f[0] != "cpu" {
		return 0
	}
	var all, idle uint64
	for i, x := range f[1:9] { // the rest is part of the first two
		n, _ := strconv.ParseUint(x, 10, 64)
		all += n
		if i == 3 || i == 4 { // idle, and waiting for a drive
			idle += n
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	di, da, first := idle-l.idle, all-l.busy, l.busy == 0
	l.idle, l.busy = idle, all
	if first || da == 0 || di > da {
		return 0
	}
	return 100 * float64(da-di) / float64(da)
}

func (l *linuxPC) status() proto.WinStatus {
	st := proto.WinStatus{Threads: runtime.NumCPU(), CPUPercent: l.cpu(), Drives: drives(), Users: loggedIn("/proc")}
	up, _, _ := strings.Cut(readTrim("/proc/uptime"), ".")
	st.UptimeSec, _ = strconv.ParseInt(up, 10, 64)
	mem := map[string]uint64{}
	for _, x := range strings.Split(readTrim("/proc/meminfo"), "\n") {
		if k, v, ok := strings.Cut(x, ":"); ok {
			n, _ := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 10, 64)
			mem[k] = n << 10
		}
	}
	st.MemTotal = mem["MemTotal"]
	st.MemUsed = st.MemTotal - min(st.MemTotal, mem["MemAvailable"])
	st.NICs = l.net.Read()
	_, err := os.Stat("/run/reboot-required")
	st.RestartNeeded = err == nil || newKernel("/boot", readTrim("/proc/sys/kernel/osrelease"), time.Now().Add(-time.Duration(st.UptimeSec)*time.Second))
	return st
}

var realFS = []string{"ext2", "ext3", "ext4", "xfs", "btrfs", "vfat", "f2fs"}

func drives() []proto.WinDrive {
	out, seen := []proto.WinDrive{}, map[string]bool{}
	for _, x := range strings.Split(readTrim("/proc/self/mounts"), "\n") {
		f := strings.Fields(x)
		if len(f) < 3 || !strings.HasPrefix(f[0], "/dev/") || !slices.Contains(realFS, f[2]) || seen[f[0]] {
			continue
		}
		seen[f[0]] = true // the same one can be mounted in several places
		var s syscall.Statfs_t
		name := strings.ReplaceAll(f[1], `\040`, " ")
		if syscall.Statfs(name, &s) == nil && s.Blocks > 0 {
			b := uint64(s.Bsize)
			// What is kept for root counts as used, like in df.
			out = append(out, proto.WinDrive{Name: name, Total: s.Blocks * b, Free: s.Bavail * b})
		}
	}
	return out
}

// loggedIn lists the people with a running program in a session of their own.
// The kernel keeps the account that signed in, also after sudo.
func loggedIn(proc string) []string {
	out, ids := []string{}, map[string]bool{}
	l, _ := filepath.Glob(filepath.Join(proc, "[0-9]*", "loginuid"))
	for _, p := range l {
		ids[readTrim(p)] = true
	}
	for id := range ids {
		if n, err := strconv.ParseUint(id, 10, 32); err != nil || n < 1000 || n >= 60000 {
			continue
		}
		name := id
		if u, err := user.LookupId(id); err == nil {
			name = u.Username
		}
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

const powerUnit = "orch-power" // the timer for a planned restart

func (l *linuxPC) power(ctx context.Context, restart bool, delay time.Duration, why string) error {
	kind, verb := "--poweroff", "poweroff"
	if restart {
		kind, verb = "--reboot", "reboot"
	}
	// One that was planned earlier gives way.
	trace.Plain(ctx, "systemctl", "stop", powerUnit+".timer").Run()
	_, err := os.Stat("/run/dbus/system_bus_socket")
	bus := err == nil
	if bus {
		trace.Plain(ctx, "shutdown", "-c").Run()
	}
	if delay < time.Minute {
		// The answer reaches the server first.
		trace.Note(ctx, "systemctl "+verb, "", nil)
		time.AfterFunc(delay, func() {
			if out, err := exec.Command("systemctl", verb).CombinedOutput(); err != nil {
				log.Printf("%s: %v: %s", verb, err, out)
			}
		})
		return nil
	}
	cmd := trace.Plain(ctx, "shutdown", kind, "+"+strconv.Itoa(int(delay.Minutes())), why) // also tells the people who are signed in
	if !bus {
		// On a small Linux without D-Bus, shutdown does not wait at all.
		cmd = trace.Plain(ctx, "systemd-run", "--quiet", "--unit="+powerUnit, "--on-active="+strconv.Itoa(int(delay.Seconds())), "--timer-property=AccuracySec=1s", "systemctl", verb)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// The rest of machine is for Windows. Packages and updates are in apt_linux.go.
func (l *linuxPC) build() int { return 0 }
func (l *linuxPC) runLine(context.Context, func(string), string, string) (int, error) {
	return 0, errors.New("this agent can't install files")
}
func (l *linuxPC) wingetPath() (string, []string)           { return "", nil }
func (l *linuxPC) userApps() map[string]bool                { return nil }
func (l *linuxPC) noFastStartup() error                     { return nil }
func (l *linuxPC) resolution(context.Context, string) error { return nil } // it follows by itself
func (l *linuxPC) screen(context.Context, int) (*proto.ScreenPicture, error) {
	return &proto.ScreenPicture{Note: "Linux shows no picture here"}, nil
}

func (l *linuxPC) record(ctx context.Context) (proto.Windows, []string, error) {
	w, notes, err := linread.Read(os.DirFS("/"), func() ([]byte, error) {
		return linread.Output(ctx, exec.CommandContext(ctx, linread.RPMQuery[0], linread.RPMQuery[1:]...))
	})
	w.Build, w.Arch = linread.Kernel()
	if n, err := os.Hostname(); err == nil {
		w.Hostname = n
	}
	return w, notes, err
}

// script runs the administrator's own command.
func (l *linuxPC) script(ctx context.Context, text string, line func(string)) (int, error) {
	dir, err := os.MkdirTemp(l.dir, "job-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	p := filepath.Join(dir, "job.sh")
	if err := os.WriteFile(p, []byte(strings.ReplaceAll(text, "\r\n", "\n")+"\n"), 0o600); err != nil {
		return 0, err
	}
	return l.run(trace.Script(ctx, text), []string{"HOME=/root", "LANG=C.UTF-8", "DEBIAN_FRONTEND=noninteractive", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}, line, "/bin/bash", p)
}

func (l *linuxPC) run(ctx context.Context, env []string, line func(string), name string, args ...string) (code int, err error) {
	cmd := exec.Command(name, args...)
	rec := trace.Begin(ctx, trace.Quote(cmd.Args))
	defer func() { rec.Exit(code, err) }()
	show := line
	line = func(l string) { rec.Line(l); show(l) }
	cmd.Env, cmd.Dir = append(os.Environ(), env...), "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // a group of its own, so that all of it can be ended
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	cmd.WaitDelay = 5 * time.Second // a program it left behind may still hold the output
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s := bufio.NewScanner(pr)
		s.Buffer(nil, 1<<20)
		s.Split(splitLines)
		for s.Scan() {
			line(s.Text())
		}
		io.Copy(io.Discard, pr)
	}()
	stop := context.AfterFunc(ctx, func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	defer stop()
	err = cmd.Wait()
	pw.Close()
	<-done
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) && !errors.Is(err, exec.ErrWaitDelay) {
		return 0, err
	}
	if s, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && s.Signaled() {
		return 128 + int(s.Signal()), nil
	}
	return cmd.ProcessState.ExitCode(), nil
}
