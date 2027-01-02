package winagent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/richardjenniss/orchestration-server/internal/files"
)

// copyConn is the connection with the copy in the person's session.
type copyConn struct {
	proc    windows.Handle
	in, out *os.File
	once    sync.Once
}

func (c *copyConn) Read(b []byte) (int, error)  { return c.out.Read(b) }
func (c *copyConn) Write(b []byte) (int, error) { return c.in.Write(b) }
func (c *copyConn) Close() error {
	c.once.Do(func() {
		// Closing a pipe waits for whoever reads or writes it now, and only the
		// end of the copy ends that.
		go c.in.Close()
		if s, _ := windows.WaitForSingleObject(c.proc, 3000); s != windows.WAIT_OBJECT_0 {
			windows.TerminateProcess(c.proc, 1)
		}
		c.out.Close()
		windows.CloseHandle(c.proc)
	})
	return nil
}

func (w *windowsPC) files() (io.ReadWriteCloser, error) {
	_, token, ok := activeSession()
	if !ok { // the folders that everybody has
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			s := windowsFiles()
			s.Under, s.Places = nil, func(a *files.Answer) error {
				public := os.Getenv("PUBLIC")
				if public == "" {
					public = `C:\Users\Public`
				}
				a.Places = []files.Place{{Name: "Desktop of all users", Path: filepath.Join(public, "Desktop")}, {Name: "Downloads of all users", Path: filepath.Join(public, "Downloads")}, {Name: "All drives", Path: ""}}
				return nil
			}
			s.Serve(b)
		}()
		return a, nil
	}
	defer token.Close()
	proc, in, out, err := startCopy(token, filesArg)
	if err != nil {
		return nil, err
	}
	return &copyConn{proc: proc, in: in, out: out}, nil
}

// serveFiles is the whole work of the copy.
func serveFiles() error { return windowsFiles().Serve(stdio{os.Stdin, os.Stdout}) }

func windowsFiles() *files.System {
	return &files.System{
		WindowsNames: true,
		Open: func(dir string) (*os.Root, error) {
			if !filepath.IsAbs(dir) {
				return nil, errors.New("enter a whole path, such as C:\\Tools")
			}
			return os.OpenRoot(filepath.Clean(dir))
		},
		Free: func(dir string) int64 {
			p, err := windows.UTF16PtrFromString(dir)
			var free uint64
			if err != nil || windows.GetDiskFreeSpaceEx(p, &free, nil, nil) != nil {
				return 0
			}
			return int64(free)
		},
		Drives: func() []files.Entry {
			l, set := []files.Entry{}, uint32(0)
			set, _ = windows.GetLogicalDrives()
			for i := range 26 {
				if d := string(rune('A'+i)) + `:\`; set>>i&1 != 0 {
					var free uint64
					p, _ := windows.UTF16PtrFromString(d)
					if windows.GetDiskFreeSpaceEx(p, &free, nil, nil) == nil { // one without a disc has none
						l = append(l, files.Entry{Name: d, Dir: true})
					}
				}
			}
			return l
		},
		Places: func(a *files.Answer) error {
			if u, err := windows.GetCurrentProcessToken().GetTokenUser(); err == nil {
				a.User, _, _, _ = u.User.Sid.LookupAccount("")
			}
			for _, k := range []struct {
				name string
				id   *windows.KNOWNFOLDERID
			}{{"Desktop", windows.FOLDERID_Desktop}, {"Downloads", windows.FOLDERID_Downloads}, {"Documents", windows.FOLDERID_Documents}} {
				if p, err := windows.KnownFolderPath(k.id, 0); err == nil && p != "" {
					a.Places = append(a.Places, files.Place{Name: k.name, Path: p})
				}
			}
			a.Places = append(a.Places, files.Place{Name: "All drives", Path: ""})
			return nil
		},
		Under: under,
	}
}

var (
	windowFromPoint = user32.NewProc("WindowFromPoint")
	getAncestor     = user32.NewProc("GetAncestor")
	getWindowText   = user32.NewProc("GetWindowTextW")
)

// under finds the folder that is open at a point of the screen. It is nil
// wherever that is not certain.
func under(p files.Point) *files.Place {
	if d, _, _ := openInputDesktop.Call(0, 0, 1); d == 0 {
		return nil // locked
	} else {
		closeDesktop.Call(d)
	}
	if setDpiAwareness.Find() == nil {
		setDpiAwareness.Call(^uintptr(3))
	}
	w, h := metric(76+2), metric(76+3) // like the picture, which has all monitors
	pt := [2]int32{int32(metric(76)) + int32(p.X*float64(w)), int32(metric(77)) + int32(p.Y*float64(h))}
	hwnd, _, _ := windowFromPoint.Call(uintptr(*(*uint64)(unsafe.Pointer(&pt))))
	if hwnd == 0 {
		return nil
	}
	const root = 2
	top, _, _ := getAncestor.Call(hwnd, root)
	if top == 0 {
		top = hwnd
	}
	var b [256]uint16
	n, _ := windows.GetClassName(windows.HWND(top), &b[0], int32(len(b)))
	switch windows.UTF16ToString(b[:max(n, 0)]) {
	case "Progman", "WorkerW":
		if d, err := windows.KnownFolderPath(windows.FOLDERID_Desktop, 0); err == nil {
			return &files.Place{Name: "Desktop", Path: d}
		}
	case "CabinetWClass":
		var t [1024]uint16
		getWindowText.Call(top, uintptr(unsafe.Pointer(&t[0])), uintptr(len(t)))
		return openFolder(shellWindows(), int64(top), windows.UTF16ToString(t[:]))
	}
	return nil
}

// shellWindows asks the Explorer for its windows. Each tab counts as one.
func shellWindows() []shellWindow {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	const script = `[Console]::OutputEncoding=[Text.Encoding]::UTF8; $l=@((New-Object -ComObject Shell.Application).Windows() | ForEach-Object { try { @{HWND=[long]$_.HWND; Name=[string]$_.LocationName; Path=[string]$_.Document.Folder.Self.Path} } catch {} }); ConvertTo-Json -Compress -InputObject $l`
	cmd := exec.CommandContext(ctx, filepath.Join(os.Getenv("SystemRoot"), `System32\WindowsPowerShell\v1.0\powershell.exe`), "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	out, err := cmd.Output()
	var l []shellWindow
	if err != nil || json.Unmarshal([]byte(strings.TrimPrefix(strings.TrimSpace(string(out)), "\ufeff")), &l) != nil {
		return nil
	}
	return l
}
