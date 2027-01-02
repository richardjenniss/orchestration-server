package winagent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
	"github.com/richardjenniss/orchestration-server/internal/winread"
)

var (
	kernel32         = windows.NewLazySystemDLL("kernel32.dll")
	getSystemTimes   = kernel32.NewProc("GetSystemTimes")
	globalMemory     = kernel32.NewProc("GlobalMemoryStatusEx")
	getFirmwareTable = kernel32.NewProc("GetSystemFirmwareTable")
)

type windowsPC struct {
	dir string

	mu         sync.Mutex
	idle, busy uint64 // of the last measurement
	net        map[uint64]netCount

	shot screenHelper
}

func (w *windowsPC) tempDir() string { return w.dir }

func (w *windowsPC) record(context.Context) (proto.Windows, []string, error) {
	return winread.ReadLive()
}

func firmwareUUID() string {
	const rsmb = 'R'<<24 | 'S'<<16 | 'M'<<8 | 'B'
	n, _, _ := getFirmwareTable.Call(rsmb, 0, 0, 0)
	if n < 8 {
		return ""
	}
	b := make([]byte, n)
	n, _, _ = getFirmwareTable.Call(rsmb, 0, uintptr(unsafe.Pointer(&b[0])), n)
	if n < 8 || int(n) > len(b) {
		return ""
	}
	return smbiosUUID(b[8:n]) // after a short header
}

func regString(path, name string) string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return ""
	}
	defer k.Close()
	if s, _, err := k.GetStringValue(name); err == nil {
		return s
	}
	if n, _, err := k.GetIntegerValue(name); err == nil {
		return strconv.FormatUint(n, 10)
	}
	return ""
}

func regExists(path string) bool {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err == nil {
		k.Close()
	}
	return err == nil
}

func (w *windowsPC) hello() proto.WinHello {
	const cv = `SOFTWARE\Microsoft\Windows NT\CurrentVersion`
	name, build := regString(cv, "ProductName"), regString(cv, "CurrentBuild")
	if n, _ := strconv.Atoi(build); n >= 22000 {
		name = strings.Replace(name, "Windows 10", "Windows 11", 1) // the registry never learned the new name
	}
	h := proto.WinHello{UUID: firmwareUUID(),
		OS: fmt.Sprintf("%s %s, build %s.%s", name, regString(cv, "DisplayVersion"), build, regString(cv, "UBR"))}
	h.Hostname, _ = os.Hostname()
	l, _ := net.Interfaces()
	for _, i := range l {
		if len(i.HardwareAddr) == 6 && i.Flags&net.FlagLoopback == 0 {
			h.MACs = append(h.MACs, i.HardwareAddr.String())
		}
	}
	return h
}

func (w *windowsPC) cpu() float64 {
	var idle, kernel, user windows.Filetime
	if ok, _, _ := getSystemTimes.Call(uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&user))); ok == 0 {
		return 0
	}
	n := func(f windows.Filetime) uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) }
	i, all := n(idle), n(kernel)+n(user) // kernel time includes the idle time
	w.mu.Lock()
	defer w.mu.Unlock()
	di, da := i-w.idle, all-w.busy
	first := w.busy == 0
	w.idle, w.busy = i, all
	if first || da == 0 || di > da {
		return 0
	}
	return 100 * float64(da-di) / float64(da)
}

func (w *windowsPC) status() proto.WinStatus {
	st := proto.WinStatus{UptimeSec: int64(windows.DurationSinceBoot().Seconds()), Threads: runtime.NumCPU(), CPUPercent: w.cpu(),
		Drives: []proto.WinDrive{}, Users: signedIn(), NICs: w.nics(), RestartNeeded: restartPending(), VirtIO: virtioReady(), Domain: domain()}
	var m struct {
		length, load                                                    uint32
		total, avail, pageTotal, pageAvail, virtTotal, virtAvail, extra uint64
	}
	m.length = uint32(unsafe.Sizeof(m))
	if ok, _, _ := globalMemory.Call(uintptr(unsafe.Pointer(&m))); ok != 0 {
		st.MemTotal, st.MemUsed = m.total, m.total-m.avail
	}
	mask, _ := windows.GetLogicalDrives()
	for i := range 26 {
		if mask&(1<<i) == 0 {
			continue
		}
		name := string(rune('A'+i)) + ":"
		root, _ := windows.UTF16PtrFromString(name + `\`)
		if windows.GetDriveType(root) != windows.DRIVE_FIXED {
			continue
		}
		d := proto.WinDrive{Name: name}
		if windows.GetDiskFreeSpaceEx(root, nil, &d.Total, &d.Free) != nil {
			continue
		}
		label := make([]uint16, 64)
		if windows.GetVolumeInformation(root, &label[0], uint32(len(label)), nil, nil, nil, nil, 0) == nil {
			d.Label = windows.UTF16ToString(label)
		}
		st.Drives = append(st.Drives, d)
	}
	const setup = `SYSTEM\Setup`
	st.Setup = regString(setup, "SystemSetupInProgress") == "1" || regString(setup, "OOBEInProgress") == "1"
	return st
}

// signedIn lists the people with a session, also a locked or disconnected one.
func signedIn() []string {
	out := []string{}
	var p *windows.WTS_SESSION_INFO
	var n uint32
	if windows.WTSEnumerateSessions(0, 0, 1, &p, &n) != nil {
		return out
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(p)))
	for _, s := range unsafe.Slice(p, n) {
		var t windows.Token
		if windows.WTSQueryUserToken(s.SessionID, &t) != nil {
			continue // nobody is signed in to this session
		}
		if u, err := t.GetTokenUser(); err == nil {
			name, _, _, err := u.User.Sid.LookupAccount("")
			if err != nil {
				name = u.User.Sid.String()
			}
			if !slices.Contains(out, name) && !strings.HasPrefix(name, "defaultuser") {
				out = append(out, name)
			}
		}
		t.Close()
	}
	return out
}

// virtioReady says whether Windows can start from a VirtIO drive of our VMs.
// It has to load the driver at its start, and to have used such a drive before.
func virtioReady() bool {
	const key = `SYSTEM\CurrentControlSet\Services\viostor`
	start := func(path, name string) (uint64, error) {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE)
		if err != nil {
			return 0, err
		}
		defer k.Close()
		n, _, err := k.GetIntegerValue(name)
		return n, err
	}
	if n, err := start(key, "Start"); err != nil || n != 0 {
		return false
	}
	if n, err := start(key+`\StartOverride`, "0"); err == nil && n != 0 { // Windows turns off drivers that it did not need for a while
		return false
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Enum\PCI`, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return false
	}
	defer k.Close()
	l, _ := k.ReadSubKeyNames(-1)
	return slices.ContainsFunc(l, func(s string) bool { return strings.HasPrefix(strings.ToUpper(s), "VEN_1AF4&DEV_1001&") })
}

func restartPending() bool {
	return regExists(`SOFTWARE\Microsoft\Windows\CurrentVersion\WindowsUpdate\Auto Update\RebootRequired`) ||
		regExists(`SOFTWARE\Microsoft\Windows\CurrentVersion\Component Based Servicing\RebootPending`)
}

func (w *windowsPC) power(ctx context.Context, restart bool, delay time.Duration, why string) error {
	kind := "/s"
	if restart {
		kind = "/r"
	}
	trace.Plain(ctx, "shutdown.exe", "/a").Run() // a restart that was planned earlier gives way
	// Without /hybrid this is a full shutdown, so the drives are left clean.
	out, err := trace.Plain(ctx, "shutdown.exe", kind, "/f", "/t", strconv.Itoa(int(delay.Seconds())), "/d", "p:4:1", "/c", why).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

var packageRE = regexp.MustCompile(`^(.+)_([0-9.]+)_(x64|neutral)_`)

// newest finds the folder of the newest version of a Store package.
func newest(name string) string {
	l, _ := filepath.Glob(filepath.Join(os.Getenv("ProgramFiles"), "WindowsApps", name+"_*_x64__8wekyb3d8bbwe"))
	best, dir := []int(nil), ""
	for _, p := range l {
		m := packageRE.FindStringSubmatch(filepath.Base(p))
		if m == nil {
			continue
		}
		var v []int
		for _, x := range strings.Split(m[2], ".") {
			n, _ := strconv.Atoi(x)
			v = append(v, n)
		}
		if slices.Compare(v, best) > 0 {
			best, dir = v, p
		}
	}
	return dir
}

// wingetPath finds the program itself. The command "winget" only exists for
// people who are signed in. Windows also gives them the libraries it needs;
// here they have to be on the path.
func (w *windowsPC) wingetPath() (string, []string) {
	dir := newest("Microsoft.DesktopAppInstaller")
	exe := filepath.Join(dir, "winget.exe")
	if _, err := os.Stat(exe); dir == "" || err != nil {
		return "", nil
	}
	path := []string{dir}
	for _, n := range []string{"Microsoft.VCLibs.140.00.UWPDesktop", "Microsoft.VCLibs.140.00", "Microsoft.WindowsAppRuntime.1.8", "Microsoft.WindowsAppRuntime.1.7"} {
		if d := newest(n); d != "" {
			path = append(path, d)
		}
	}
	return exe, path
}

// userApps lists what is installed only for the system account.
func (w *windowsPC) userApps() map[string]bool {
	out := map[string]bool{}
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Uninstall`, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return out
	}
	defer k.Close()
	l, _ := k.ReadSubKeyNames(-1)
	for _, n := range l {
		out[n] = true
	}
	return out
}

// run puts the program and everything it starts into a job object, so that
// all of it can be ended.
func (w *windowsPC) run(ctx context.Context, env []string, line func(string), name string, args ...string) (int, error) {
	return runCommand(ctx, env, line, exec.Command(name, args...))
}

func (w *windowsPC) runLine(ctx context.Context, line func(string), name, args string) (int, error) {
	cmd := exec.Command(name)
	cmd.Dir = filepath.Dir(name)
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: strings.TrimSpace(syscall.EscapeArg(name) + " " + args)}
	return runCommand(ctx, nil, line, cmd)
}

func (w *windowsPC) build() int {
	n, _ := strconv.Atoi(regString(`SOFTWARE\Microsoft\Windows NT\CurrentVersion`, "CurrentBuild"))
	return n
}

func runCommand(ctx context.Context, env []string, line func(string), cmd *exec.Cmd) (code int, err error) {
	text := trace.Quote(cmd.Args)
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.CmdLine != "" {
		text = cmd.SysProcAttr.CmdLine
	}
	rec := trace.Begin(ctx, text)
	defer func() { rec.Exit(code, err) }()
	show := line
	line = func(l string) { rec.Line(l); show(l) }
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(job)
	cmd.Env = append(os.Environ(), env...)
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow, cmd.SysProcAttr.CreationFlags = true, windows.CREATE_NO_WINDOW|windows.CREATE_SUSPENDED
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
	if err := startIn(job, cmd.Process.Pid); err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		pw.Close()
		return 0, err
	}
	stop := context.AfterFunc(ctx, func() { windows.TerminateJobObject(job, 1) })
	defer stop()
	err = cmd.Wait()
	pw.Close()
	<-done
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) && !errors.Is(err, exec.ErrWaitDelay) {
		return 0, err
	}
	return cmd.ProcessState.ExitCode(), nil
}

func startIn(job windows.Handle, pid int) error {
	p, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(p)
	if err := windows.AssignProcessToJobObject(job, p); err != nil {
		return err
	}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snap)
	e := windows.ThreadEntry32{}
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Thread32First(snap, &e); err == nil; err = windows.Thread32Next(snap, &e) {
		if e.OwnerProcessID != uint32(pid) {
			continue
		}
		t, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, e.ThreadID)
		if err != nil {
			return err
		}
		_, err = windows.ResumeThread(t)
		windows.CloseHandle(t)
		return err
	}
	return errors.New("the program could not be started")
}

// domain is the name of the Windows domain that this PC is a member of.
func domain() string {
	var short *uint16
	var kind uint32
	if windows.NetGetJoinInformation(nil, &short, &kind) != nil {
		return ""
	}
	windows.NetApiBufferFree((*byte)(unsafe.Pointer(short)))
	if kind != windows.NetSetupDomainName {
		return ""
	}
	b := make([]uint16, 256)
	n := uint32(len(b))
	if windows.GetComputerNameEx(windows.ComputerNameDnsDomain, &b[0], &n) != nil {
		return ""
	}
	return strings.ToLower(windows.UTF16ToString(b))
}
