package winagent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/thumb"
)

// A service has no view of anybody's desktop. So it starts this same program
// once more, as the person who is signed in and on their desktop. That copy
// shows a notice for as long as it runs, and answers each line with a width by
// a line with a picture. It ends when nobody has asked for a while.

const (
	screenArg  = "screen"
	screenIdle = 20 * time.Second
	screenText = "The administrator can see this screen"
)

// ---- the service's side ----

type screenHelper struct {
	mu      sync.Mutex
	session uint32
	proc    windows.Handle
	in, out *os.File
	lines   *bufio.Reader
	idle    *time.Timer
}

// activeSession finds who sits at the PC, or is connected over Remote Desktop.
func activeSession() (uint32, windows.Token, bool) {
	var p *windows.WTS_SESSION_INFO
	var n uint32
	if windows.WTSEnumerateSessions(0, 0, 1, &p, &n) != nil {
		return 0, 0, false
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(p)))
	for _, s := range unsafe.Slice(p, n) {
		var t windows.Token
		if s.State == windows.WTSActive && windows.WTSQueryUserToken(s.SessionID, &t) == nil {
			return s.SessionID, t, true
		}
	}
	return 0, 0, false
}

func (w *windowsPC) screen(ctx context.Context, width int) (*proto.ScreenPicture, error) {
	h := &w.shot
	h.mu.Lock()
	defer h.mu.Unlock()
	id, token, ok := activeSession()
	if !ok {
		h.stop()
		return &proto.ScreenPicture{Note: "Nobody is signed in"}, nil
	}
	defer token.Close()
	if h.proc != 0 && h.session != id {
		h.stop() // somebody else signed in
	}
	p, err := h.ask(ctx, token, id, width)
	if err != nil && ctx.Err() == nil { // it was ended, for example in the Task Manager
		h.stop()
		p, err = h.ask(ctx, token, id, width)
	}
	if err != nil {
		h.stop()
	}
	return p, err
}

func (h *screenHelper) ask(ctx context.Context, token windows.Token, id uint32, width int) (*proto.ScreenPicture, error) {
	if h.proc == 0 {
		if err := h.start(token, id); err != nil {
			return nil, fmt.Errorf("the screen can't be seen: %w", err)
		}
		h.idle = time.AfterFunc(screenIdle, func() { h.mu.Lock(); defer h.mu.Unlock(); h.stop() })
	}
	h.idle.Reset(screenIdle)
	// The person could stop that program in the middle of an answer.
	proc := h.proc
	stop := context.AfterFunc(ctx, func() { windows.TerminateProcess(proc, 1) })
	defer stop()
	if _, err := fmt.Fprintln(h.in, width); err != nil {
		return nil, err
	}
	line, err := readLine(h.lines, 2<<20)
	if err != nil {
		return nil, err
	}
	var p proto.ScreenPicture
	if err := json.Unmarshal(line, &p); err != nil {
		return nil, errors.New("the screen can't be seen")
	}
	return &p, nil
}

// readLine is for what comes from a program that a person controls.
func readLine(r *bufio.Reader, limit int) ([]byte, error) {
	var out []byte
	for {
		b, err := r.ReadSlice('\n')
		if out = append(out, b...); err == nil {
			return out, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
		if len(out) > limit {
			return nil, errors.New("the answer is too long")
		}
	}
}

// startCopy runs the copy in the person's session, with nothing of the service's
// own rights: only the two ends of the pipes are handed over.
func startCopy(token windows.Token, what string) (proc windows.Handle, in, out *os.File, err error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, nil, nil, err
	}
	var inR, inW, outR, outW windows.Handle
	sa := &windows.SecurityAttributes{InheritHandle: 1}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	if err := windows.CreatePipe(&inR, &inW, sa, 0); err != nil {
		return 0, nil, nil, err
	}
	defer windows.CloseHandle(inR)
	if err := windows.CreatePipe(&outR, &outW, sa, 0); err != nil {
		windows.CloseHandle(inW)
		return 0, nil, nil, err
	}
	defer windows.CloseHandle(outW)
	in, out = os.NewFile(uintptr(inW), "in"), os.NewFile(uintptr(outR), "out")
	windows.SetHandleInformation(inW, windows.HANDLE_FLAG_INHERIT, 0)
	windows.SetHandleInformation(outR, windows.HANDLE_FLAG_INHERIT, 0)

	give := []windows.Handle{inR, outW}
	attrs, err := windows.NewProcThreadAttributeList(1)
	if err == nil {
		defer attrs.Delete()
		err = attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&give[0]), uintptr(len(give))*unsafe.Sizeof(give[0]))
	}
	var env *uint16
	if err == nil {
		if err = windows.CreateEnvironmentBlock(&env, token, false); err == nil {
			defer windows.DestroyEnvironmentBlock(env)
		}
	}
	var pi windows.ProcessInformation
	if err == nil {
		si := windows.StartupInfoEx{ProcThreadAttributeList: attrs.List()}
		si.Cb = uint32(unsafe.Sizeof(si))
		si.Desktop, _ = windows.UTF16PtrFromString(`winsta0\default`)
		si.Flags, si.StdInput, si.StdOutput = windows.STARTF_USESTDHANDLES, inR, outW
		cmd, _ := windows.UTF16PtrFromString(syscall.EscapeArg(exe) + " " + what)
		err = windows.CreateProcessAsUser(token, nil, cmd, nil, nil, true,
			windows.CREATE_NO_WINDOW|windows.CREATE_UNICODE_ENVIRONMENT|windows.EXTENDED_STARTUPINFO_PRESENT, env, nil, &si.StartupInfo, &pi)
		runtime.KeepAlive(give)
	}
	if err != nil {
		in.Close()
		out.Close()
		return 0, nil, nil, err
	}
	windows.CloseHandle(pi.Thread)
	return pi.Process, in, out, nil
}

func (h *screenHelper) start(token windows.Token, id uint32) error {
	proc, in, out, err := startCopy(token, screenArg)
	if err != nil {
		return err
	}
	log.Print("the administrator looks at the screen")
	h.session, h.proc, h.in, h.out, h.lines = id, proc, in, out, bufio.NewReaderSize(out, 64<<10)
	return nil
}

func (h *screenHelper) stop() {
	if h.proc == 0 {
		return
	}
	h.idle.Stop()
	h.in.Close() // the copy ends by itself
	if s, _ := windows.WaitForSingleObject(h.proc, 2000); s != windows.WAIT_OBJECT_0 {
		windows.TerminateProcess(h.proc, 1)
	}
	h.out.Close()
	windows.CloseHandle(h.proc)
	h.proc = 0
}

// ---- the copy on the desktop ----

var (
	user32 = windows.NewLazySystemDLL("user32.dll")
	gdi32  = windows.NewLazySystemDLL("gdi32.dll")

	setDpiAwareness  = user32.NewProc("SetProcessDpiAwarenessContext")
	dpiForSystem     = user32.NewProc("GetDpiForSystem")
	getSystemMetrics = user32.NewProc("GetSystemMetrics")
	createWindow     = user32.NewProc("CreateWindowExW")
	setLayered       = user32.NewProc("SetLayeredWindowAttributes")
	setWindowPos     = user32.NewProc("SetWindowPos")
	updateWindow     = user32.NewProc("UpdateWindow")
	sendMessage      = user32.NewProc("SendMessageW")
	getMessage       = user32.NewProc("GetMessageW")
	dispatchMessage  = user32.NewProc("DispatchMessageW")
	openInputDesktop = user32.NewProc("OpenInputDesktop")
	closeDesktop     = user32.NewProc("CloseDesktop")
	getDC            = user32.NewProc("GetDC")
	releaseDC        = user32.NewProc("ReleaseDC")
	createCompatDC   = gdi32.NewProc("CreateCompatibleDC")
	deleteDC         = gdi32.NewProc("DeleteDC")
	createDIB        = gdi32.NewProc("CreateDIBSection")
	selectObject     = gdi32.NewProc("SelectObject")
	deleteObject     = gdi32.NewProc("DeleteObject")
	bitBlt           = gdi32.NewProc("BitBlt")
	createFont       = gdi32.NewProc("CreateFontW")
)

func metric(i int) int {
	n, _, _ := getSystemMetrics.Call(uintptr(i))
	return int(int32(n))
}

// notice puts the text on top of everything, at the upper edge of the main
// screen. Clicks go through it.
func notice(ready chan<- error) {
	runtime.LockOSThread() // a window belongs to the thread that made it
	dpi := 96
	if dpiForSystem.Find() == nil {
		if n, _, _ := dpiForSystem.Call(); n > 0 {
			dpi = int(n)
		}
	}
	p := windows.StringToUTF16Ptr
	width, height := 330*dpi/96, 30*dpi/96
	const exStyle = 0x8 | 0x20 | 0x80 | 0x80000 | 0x8000000 // topmost, transparent, tool window, layered, no activate
	const style = 0x80000000 | 0x800000 | 0x1 | 0x200       // popup, border, centered text in both directions
	hwnd, _, err := createWindow.Call(exStyle, uintptr(unsafe.Pointer(p("STATIC"))), uintptr(unsafe.Pointer(p(screenText))), style,
		uintptr((metric(0)-width)/2), 0, uintptr(width), uintptr(height), 0, 0, 0, 0)
	if hwnd == 0 {
		ready <- fmt.Errorf("the notice can't be shown: %w", err)
		return
	}
	setLayered.Call(hwnd, 0, 235, 2)
	font, _, _ := createFont.Call(uintptr(-16*dpi/96), 0, 0, 0, 600, 0, 0, 0, 1, 0, 0, 5, 0, uintptr(unsafe.Pointer(p("Segoe UI"))))
	sendMessage.Call(hwnd, 0x30, font, 1)
	top := func() { setWindowPos.Call(hwnd, ^uintptr(0), 0, 0, 0, 0, 0x1|0x2|0x10|0x40) } // topmost, and only that
	top()
	updateWindow.Call(hwnd)
	onTop = top
	ready <- nil
	var msg [64]byte
	for {
		if n, _, _ := getMessage.Call(uintptr(unsafe.Pointer(&msg[0])), 0, 0, 0); int32(n) <= 0 {
			return
		}
		dispatchMessage.Call(uintptr(unsafe.Pointer(&msg[0])))
	}
}

var onTop func()

// grab takes a picture of all monitors.
func grab(width int) (*proto.ScreenPicture, error) {
	const readObjects = 1
	if d, _, _ := openInputDesktop.Call(0, 0, readObjects); d == 0 {
		// Windows keeps the sign-in and its own questions on a desktop where
		// nobody else can look.
		return &proto.ScreenPicture{Note: "The screen is locked"}, nil
	} else {
		closeDesktop.Call(d)
	}
	x, y, w, h := metric(76), metric(77), metric(78), metric(79)
	if w < 1 || h < 1 || w > 1<<15 || h > 1<<15 {
		return nil, errors.New("there is no monitor")
	}
	screen, _, _ := getDC.Call(0)
	if screen == 0 {
		return nil, errors.New("the screen can't be read")
	}
	defer releaseDC.Call(0, screen)
	mem, _, _ := createCompatDC.Call(screen)
	defer deleteDC.Call(mem)
	head := struct {
		size          uint32
		w, h          int32
		planes, bits  uint16
		comp, sizeImg uint32
		xppm, yppm    int32
		used, imp     uint32
		colors        uint32
	}{w: int32(w), h: int32(-h), planes: 1, bits: 32} // from the top down
	head.size = 40
	var bits unsafe.Pointer
	dib, _, _ := createDIB.Call(screen, uintptr(unsafe.Pointer(&head)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if dib == 0 || bits == nil {
		return nil, errors.New("there is not enough memory for a picture of the screen")
	}
	defer deleteObject.Call(dib)
	old, _, _ := selectObject.Call(mem, dib)
	defer selectObject.Call(mem, old)
	const srcCopy = 0xCC0020
	if ok, _, _ := bitBlt.Call(mem, 0, 0, uintptr(w), uintptr(h), screen, uintptr(x), uintptr(y), srcCopy); ok == 0 {
		return &proto.ScreenPicture{Note: "The screen is locked"}, nil
	}
	src, pix := unsafe.Slice((*byte)(bits), w*h*4), make([]byte, w*h*3)
	for i, o := 0, 0; i < len(src); i, o = i+4, o+3 {
		pix[o], pix[o+1], pix[o+2] = src[i+2], src[i+1], src[i]
	}
	img, err := thumb.Scale(pix, w, h, width)
	if err != nil {
		return nil, err
	}
	b, err := thumb.JPEG(img)
	return &proto.ScreenPicture{JPEG: b}, err
}

// showScreen is the whole work of the copy.
func showScreen() error {
	if setDpiAwareness.Find() == nil {
		setDpiAwareness.Call(^uintptr(3)) // per monitor, so that all dots are seen
	}
	ready := make(chan error, 1)
	go notice(ready)
	if err := <-ready; err != nil {
		return err
	}
	time.Sleep(300 * time.Millisecond) // the notice is there before the first picture
	s := bufio.NewScanner(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	for s.Scan() {
		width, err := strconv.Atoi(strings.TrimSpace(s.Text()))
		if err != nil {
			return err
		}
		onTop()
		p, err := grab(width)
		if err != nil {
			p = &proto.ScreenPicture{Note: err.Error()}
		}
		if err := out.Encode(p); err != nil {
			return err
		}
	}
	return nil
}
