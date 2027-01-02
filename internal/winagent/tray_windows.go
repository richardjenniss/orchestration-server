package winagent

import (
	"context"
	"errors"
	"fmt"
	"image"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/richardjenniss/orchestration-server/internal/diag"
)

// ---- the service's side ----

const trayHidden = 3 // exit code after "Hide this icon"

// trays keeps one icon in the session of everybody who uses the PC now.
func (a *Agent) trays(ctx context.Context) {
	type entry struct {
		who   string
		next  time.Time // when it may start again
		alive bool
	}
	var mu sync.Mutex
	all := map[uint32]*entry{}
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for ; ctx.Err() == nil; waitFor(ctx, t.C) {
		there := map[uint32]bool{}
		for id, token := range sessions() {
			there[id] = true
			name, admin := whoIs(token)
			mu.Lock()
			e := all[id]
			if e == nil || e.who != name && !e.alive {
				e = &entry{who: name}
				all[id] = e
			}
			if !e.alive && time.Now().After(e.next) && !strings.HasPrefix(name, "defaultuser") { // the one of Windows Setup
				proc, in, out, err := startCopy(token, trayArg)
				if err != nil {
					e.next = time.Now().Add(time.Minute)
				} else {
					e.alive = true
					c := &copyConn{proc: proc, in: in, out: out}
					go func() {
						// At the end of the service, the icon goes too.
						stop := context.AfterFunc(ctx, func() { in.Close() })
						defer stop()
						a.serveTray(ctx, c, admin)
						code := uint32(0)
						if s, _ := windows.WaitForSingleObject(proc, 3000); s == windows.WAIT_OBJECT_0 {
							windows.GetExitCodeProcess(proc, &code)
						}
						c.Close()
						mu.Lock()
						defer mu.Unlock()
						e.alive, e.next = false, time.Now().Add(time.Minute)
						if code == trayHidden {
							e.next = time.Now().AddDate(1, 0, 0) // until the next sign-in
						}
					}()
				}
			}
			mu.Unlock()
			token.Close()
		}
		mu.Lock()
		for id, e := range all {
			if !there[id] && !e.alive {
				delete(all, id)
			}
		}
		mu.Unlock()
	}
}

func waitFor(ctx context.Context, c <-chan time.Time) {
	select {
	case <-ctx.Done():
	case <-c:
	}
}

// sessions lists everybody who is signed in, also while the PC is locked or the
// remote desktop is away. The caller closes the tokens.
func sessions() map[uint32]windows.Token {
	out := map[uint32]windows.Token{}
	var p *windows.WTS_SESSION_INFO
	var n uint32
	if windows.WTSEnumerateSessions(0, 0, 1, &p, &n) != nil {
		return out
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(p)))
	for _, s := range unsafe.Slice(p, n) {
		var t windows.Token
		if windows.WTSQueryUserToken(s.SessionID, &t) == nil {
			out[s.SessionID] = t
		}
	}
	return out
}

// whoIs tells whether somebody is a member of the administrators. Windows
// keeps that in the token, also while the program has no such rights.
func whoIs(t windows.Token) (name string, admin bool) {
	if u, err := t.GetTokenUser(); err == nil {
		if name, _, _, err = u.User.Sid.LookupAccount(""); err != nil {
			name = u.User.Sid.String()
		}
	}
	g, err := t.GetTokenGroups()
	if err != nil {
		return name, false
	}
	for _, x := range g.AllGroups() {
		if x.Sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
			admin = true
		}
	}
	runtime.KeepAlive(g)
	return name, admin
}

// ---- the icon on the desktop ----

var (
	shell32  = windows.NewLazySystemDLL("shell32.dll")
	comdlg32 = windows.NewLazySystemDLL("comdlg32.dll")

	shellNotifyIcon  = shell32.NewProc("Shell_NotifyIconW")
	getSaveFileName  = comdlg32.NewProc("GetSaveFileNameW")
	createActCtx     = kernel32.NewProc("CreateActCtxW")
	activateActCtx   = kernel32.NewProc("ActivateActCtx")
	registerClass    = user32.NewProc("RegisterClassExW")
	defWindowProc    = user32.NewProc("DefWindowProcW")
	destroyWindow    = user32.NewProc("DestroyWindow")
	showWindow       = user32.NewProc("ShowWindow")
	setForeground    = user32.NewProc("SetForegroundWindow")
	setFocus         = user32.NewProc("SetFocus")
	setWindowText    = user32.NewProc("SetWindowTextW")
	enableWindow     = user32.NewProc("EnableWindow")
	getClientRect    = user32.NewProc("GetClientRect")
	moveWindow       = user32.NewProc("MoveWindow")
	translateMessage = user32.NewProc("TranslateMessage")
	isDialogMessage  = user32.NewProc("IsDialogMessageW")
	postMessage      = user32.NewProc("PostMessageW")
	registerMessage  = user32.NewProc("RegisterWindowMessageW")
	createPopupMenu  = user32.NewProc("CreatePopupMenu")
	appendMenu       = user32.NewProc("AppendMenuW")
	trackPopupMenu   = user32.NewProc("TrackPopupMenu")
	destroyMenu      = user32.NewProc("DestroyMenu")
	getCursorPos     = user32.NewProc("GetCursorPos")
	messageBox       = user32.NewProc("MessageBoxW")
	createIcon       = user32.NewProc("CreateIconFromResourceEx")
	destroyIcon      = user32.NewProc("DestroyIcon")
	loadCursor       = user32.NewProc("LoadCursorW")
	setTimer         = user32.NewProc("SetTimer")
	killTimer        = user32.NewProc("KillTimer")
)

const (
	wmDestroy       = 0x2
	wmSize          = 0x5
	wmClose         = 0x10
	wmSetFont       = 0x30
	wmSetIcon       = 0x80
	wmCommand       = 0x111
	wmTimer         = 0x113
	wmCopy          = 0x301
	wmContextMenu   = 0x7B
	wmApp           = 0x8000
	msgIcon         = wmApp + 1 // somebody used the icon
	msgInfo         = wmApp + 2 // the service told something new
	msgText         = wmApp + 3 // the diagnostics are there
	ninSelect       = 0x400
	ninKeySelect    = 0x401
	emSetSel        = 0xB1
	emSetLimit      = 0xC5
	cmdDiag         = 100
	cmdAbout        = 101
	cmdHide         = 102
	idText          = 110
	idCopy          = 111
	idSave          = 112
	idClose         = 2 // also the key Esc
	idNote          = 113
	swShow          = 5
	nimAdd, nimEdit = 0, 1
	nimDelete       = 2
	nimVersion      = 4
)

type notifyIcon struct {
	size     uint32
	hwnd     uintptr
	id       uint32
	flags    uint32
	callback uint32
	icon     uintptr
	tip      [128]uint16
	state    uint32
	mask     uint32
	info     [256]uint16
	version  uint32
	title    [64]uint16
	infoFlag uint32
	guid     windows.GUID
	balloon  uintptr
}

type windowClass struct {
	size, style uint32
	proc        uintptr
	extra, wide int32
	inst, icon  uintptr
	cursor      uintptr
	back        uintptr
	menu, name  *uint16
	small       uintptr
}

type trayApp struct {
	link    *trayLink
	hwnd    uintptr // never seen. It gets the messages of the icon
	restart uint32  // the message of a new taskbar
	icon    uintptr
	shown   bool
	dpi     int
	about   atomic.Bool

	win, text, note uintptr // the window with the diagnostics
	buttons         [3]uintptr
	font, mono      uintptr
	mu              sync.Mutex
	result          string
	err             error
}

func utf16(s string) *uint16 {
	p, err := windows.UTF16PtrFromString(strings.ReplaceAll(s, "\x00", " "))
	if err != nil {
		return windows.StringToUTF16Ptr("")
	}
	return p
}

// makeIcon turns a picture into what an .ico file holds, and that into an icon.
func makeIcon(img *image.NRGBA) uintptr {
	n := img.Bounds().Dx()
	maskRow := (n + 31) / 32 * 4
	b := make([]byte, 40, 40+n*n*4+maskRow*n)
	head := (*struct {
		size         uint32
		w, h         int32
		planes, bits uint16
		_            [6]uint32
	})(unsafe.Pointer(&b[0]))
	head.size, head.w, head.h, head.planes, head.bits = 40, int32(n), int32(2*n), 1, 32
	for y := n - 1; y >= 0; y-- {
		for x := range n {
			p := img.Pix[img.PixOffset(x, y):]
			b = append(b, p[2], p[1], p[0], p[3])
		}
	}
	b = append(b, make([]byte, maskRow*n)...) // the other channel has the transparency
	h, _, _ := createIcon.Call(uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), 1, 0x30000, uintptr(n), uintptr(n), 0)
	return h
}

// modernLook asks for the current style of buttons. Windows has the description
// that a program needs for it in one of its own files.
func modernLook() {
	dir, err := windows.GetSystemDirectory()
	if err != nil || createActCtx.Find() != nil {
		return
	}
	c := struct {
		size, flags uint32
		source      *uint16
		arch, lang  uint16
		dir         *uint16
		resource    uintptr
		app         *uint16
		module      uintptr
	}{flags: 0x4 | 0x8, source: utf16("shell32.dll"), dir: utf16(dir), resource: 124} // the folder and the resource count
	c.size = uint32(unsafe.Sizeof(c))
	h, _, _ := createActCtx.Call(uintptr(unsafe.Pointer(&c)))
	if h == 0 || h == ^uintptr(0) {
		return
	}
	var cookie uintptr
	activateActCtx.Call(h, uintptr(unsafe.Pointer(&cookie)))
}

// showTray is the whole work of the copy.
func showTray() error {
	runtime.LockOSThread() // windows belong to the thread that made them
	if setDpiAwareness.Find() == nil {
		setDpiAwareness.Call(^uintptr(1)) // for the whole system, so that Windows scales the rest
	}
	modernLook()
	t := &trayApp{dpi: 96}
	if dpiForSystem.Find() == nil {
		if n, _, _ := dpiForSystem.Call(); n > 0 {
			t.dpi = int(n)
		}
	}
	name := utf16("OrchestrationAgentIcon")
	cursor, _, _ := loadCursor.Call(0, 32512)
	wc := windowClass{proc: syscall.NewCallback(t.message), cursor: cursor, back: 16, name: name}
	wc.size = uint32(unsafe.Sizeof(wc))
	if r, _, err := registerClass.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		return err
	}
	m, _, _ := registerMessage.Call(uintptr(unsafe.Pointer(utf16("TaskbarCreated"))))
	t.restart = uint32(m)
	t.font, _, _ = createFont.Call(uintptr(-t.px(12)), 0, 0, 0, 400, 0, 0, 0, 1, 0, 0, 5, 0, uintptr(unsafe.Pointer(utf16("Segoe UI"))))
	t.mono, _, _ = createFont.Call(uintptr(-t.px(12)), 0, 0, 0, 400, 0, 0, 0, 1, 0, 0, 5, 0, uintptr(unsafe.Pointer(utf16("Consolas"))))
	hwnd, _, err := createWindow.Call(0, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(utf16(trayName))), 0, 0, 0, 0, 0, 0, 0, 0, 0)
	if hwnd == 0 {
		return err
	}
	t.hwnd = hwnd
	t.link = &trayLink{changed: func() { postMessage.Call(hwnd, msgInfo, 0, 0) }}
	t.update()
	go func() {
		t.link.follow(stdio{os.Stdin, os.Stdout})
		// The service has ended. It starts a new icon when it is back.
		t.leave(0)
	}()
	var msg [64]byte
	for {
		if n, _, _ := getMessage.Call(uintptr(unsafe.Pointer(&msg[0])), 0, 0, 0); int32(n) <= 0 {
			return nil
		}
		if t.win != 0 {
			if n, _, _ := isDialogMessage.Call(t.win, uintptr(unsafe.Pointer(&msg[0]))); n != 0 {
				continue
			}
		}
		translateMessage.Call(uintptr(unsafe.Pointer(&msg[0])))
		dispatchMessage.Call(uintptr(unsafe.Pointer(&msg[0])))
	}
}

func (t *trayApp) px(n int) int { return n * t.dpi / 96 }

func (t *trayApp) notify(what uintptr, n *notifyIcon) bool {
	n.size, n.hwnd, n.id = uint32(unsafe.Sizeof(*n)), t.hwnd, 1
	ok, _, _ := shellNotifyIcon.Call(what, uintptr(unsafe.Pointer(n)))
	return ok != 0
}

func (t *trayApp) leave(code int) {
	t.notify(nimDelete, &notifyIcon{})
	os.Exit(code)
}

// update shows what the service told last. Right after a sign-in there may be
// no taskbar yet, so it tries again.
func (t *trayApp) update() {
	i := t.link.get()
	old := t.icon
	t.icon = makeIcon(trayIcon(max(16, metric(49)), i.Connected))
	n := notifyIcon{flags: 0x1 | 0x2 | 0x4 | 0x80, callback: msgIcon, icon: t.icon} // message, icon, tip, and show it
	tip, _ := windows.UTF16FromString(trayName + " " + i.Version + "\n" + i.state())
	copy(n.tip[:len(n.tip)-1], tip)
	if t.shown {
		t.shown = t.notify(nimEdit, &n)
	}
	if !t.shown {
		if t.shown = t.notify(nimAdd, &n); t.shown {
			t.notify(nimVersion, &notifyIcon{version: 4})
			killTimer.Call(t.hwnd, 1)
		} else {
			setTimer.Call(t.hwnd, 1, 5000, 0)
		}
	}
	if old != 0 {
		destroyIcon.Call(old)
	}
}

func (t *trayApp) message(hwnd uintptr, msg uint32, wp, lp uintptr) uintptr {
	if hwnd == t.win && hwnd != 0 {
		return t.diagMessage(hwnd, msg, wp, lp)
	}
	switch {
	case msg == msgIcon:
		switch uint32(lp) & 0xFFFF {
		case wmContextMenu, ninSelect, ninKeySelect:
			t.menu()
		}
		return 0
	case msg == msgInfo, msg == wmTimer:
		t.update()
		return 0
	case msg == msgText:
		t.showText()
		return 0
	case msg == t.restart && msg != 0:
		t.shown = false
		t.update()
		return 0
	}
	r, _, _ := defWindowProc.Call(hwnd, uintptr(msg), wp, lp)
	return r
}

func (t *trayApp) menu() {
	m, _, _ := createPopupMenu.Call()
	help, _, _ := createPopupMenu.Call()
	add := func(m uintptr, flags, id uintptr, text string) {
		appendMenu.Call(m, flags, id, uintptr(unsafe.Pointer(utf16(text))))
	}
	const grayed, popup, line = 0x1, 0x10, 0x800
	i := t.link.get()
	add(m, grayed, 0, i.state())
	add(m, line, 0, "")
	add(m, 0, cmdDiag, "&Diagnostics...")
	add(help, 0, cmdAbout, "&About")
	add(m, popup, help, "&Help")
	add(m, line, 0, "")
	add(m, 0, cmdHide, "Hide &this icon")
	defer destroyMenu.Call(m) // and the one in it
	var pt [2]int32
	getCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	setForeground.Call(t.hwnd) // so that the menu closes with a click beside it
	const returnCmd, rightButton, bottom = 0x100, 0x2, 0x20
	id, _, _ := trackPopupMenu.Call(m, returnCmd|rightButton|bottom, uintptr(pt[0]), uintptr(pt[1]), 0, t.hwnd, 0)
	postMessage.Call(t.hwnd, 0, 0, 0)
	switch id {
	case cmdDiag:
		t.openDiag()
	case cmdAbout:
		if t.about.CompareAndSwap(false, true) {
			t.box("About "+trayName, i.about(), 0x40)
			t.about.Store(false)
		}
	case cmdHide:
		t.leave(trayHidden)
	}
}

func (t *trayApp) box(title, text string, icon uintptr) {
	const foreground = 0x10000
	messageBox.Call(t.win, uintptr(unsafe.Pointer(utf16(text))), uintptr(unsafe.Pointer(utf16(title))), icon|foreground)
}

// ---- the window with the diagnostics ----

func (t *trayApp) openDiag() {
	if t.win != 0 {
		setForeground.Call(t.win)
		return
	}
	const overlapped, clip, visible = 0xCF0000, 0x2000000, 0x10000000
	w, h := min(t.px(900), metric(0)*9/10), min(t.px(620), metric(1)*8/10)
	win, _, _ := createWindow.Call(0x10000, uintptr(unsafe.Pointer(utf16("OrchestrationAgentIcon"))), uintptr(unsafe.Pointer(utf16(trayName+", diagnostics"))), overlapped|clip,
		uintptr((metric(0)-w)/2), uintptr((metric(1)-h)/2), uintptr(w), uintptr(h), 0, 0, 0, 0)
	if win == 0 {
		return
	}
	child := func(class, text string, ex, style, id, font uintptr) uintptr {
		c, _, _ := createWindow.Call(ex, uintptr(unsafe.Pointer(utf16(class))), uintptr(unsafe.Pointer(utf16(text))), 0x40000000|visible|style, 0, 0, 10, 10, win, id, 0, 0)
		sendMessage.Call(c, wmSetFont, font, 1)
		return c
	}
	const tab, vscroll, hscroll = 0x10000, 0x200000, 0x100000
	t.text = child("EDIT", "", 0x200, tab|vscroll|hscroll|0x4|0x40|0x80|0x800, idText, t.mono) // lines, scrolls by itself, read only
	sendMessage.Call(t.text, emSetLimit, 0, 0)
	t.note = child("STATIC", "Reading. This can take a minute.", 0, 0, idNote, t.font)
	t.buttons = [3]uintptr{child("BUTTON", "&Copy", 0, tab, idCopy, t.font), child("BUTTON", "&Save as...", 0, tab, idSave, t.font), child("BUTTON", "Close", 0, tab, idClose, t.font)}
	enableWindow.Call(t.buttons[0], 0)
	enableWindow.Call(t.buttons[1], 0)
	t.win = win
	for i, n := range []int{49, 11} { // the small and the large one
		sendMessage.Call(win, wmSetIcon, uintptr(i), makeIcon(trayIcon(max(16, metric(n)), t.link.get().Connected)))
	}
	t.layout()
	showWindow.Call(win, swShow)
	setForeground.Call(win)
	go func() {
		text, err := t.link.diagnose()
		t.mu.Lock()
		t.result, t.err = text, err
		t.mu.Unlock()
		postMessage.Call(t.hwnd, msgText, 0, 0)
	}()
}

func (t *trayApp) layout() {
	var r [4]int32
	getClientRect.Call(t.win, uintptr(unsafe.Pointer(&r)))
	w, h, gap, bw, bh := int(r[2]), int(r[3]), t.px(10), t.px(96), t.px(28)
	put := func(c uintptr, x, y, w, h int) {
		moveWindow.Call(c, uintptr(x), uintptr(y), uintptr(max(w, 0)), uintptr(max(h, 0)), 1)
	}
	put(t.text, gap, gap, w-2*gap, h-3*gap-bh)
	y := h - gap - bh
	put(t.note, gap, y, w-3*(bw+gap)-2*gap, bh)
	for i, b := range t.buttons {
		put(b, w-(3-i)*(bw+gap), y, bw, bh)
	}
}

func (t *trayApp) say(s string) { setWindowText.Call(t.note, uintptr(unsafe.Pointer(utf16(s)))) }

func (t *trayApp) showText() {
	if t.win == 0 {
		return // closed meanwhile
	}
	t.mu.Lock()
	text, err := t.result, t.err
	t.mu.Unlock()
	if err != nil {
		t.say("The diagnostics could not be read: " + err.Error() + ".")
		return
	}
	setWindowText.Call(t.text, uintptr(unsafe.Pointer(utf16(crlf(text)))))
	t.say(diagHint)
	enableWindow.Call(t.buttons[0], 1)
	enableWindow.Call(t.buttons[1], 1)
	setFocus.Call(t.buttons[0])
}

func crlf(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
}

func (t *trayApp) diagMessage(hwnd uintptr, msg uint32, wp, lp uintptr) uintptr {
	switch msg {
	case wmSize:
		t.layout()
		return 0
	case wmCommand:
		switch wp & 0xFFFF {
		case idCopy:
			sendMessage.Call(t.text, emSetSel, 0, ^uintptr(0))
			sendMessage.Call(t.text, wmCopy, 0, 0)
			setFocus.Call(t.text) // it shows what was marked
			t.say("Copied.")
		case idSave:
			t.save()
		case idClose:
			destroyWindow.Call(hwnd)
		}
		return 0
	case wmClose:
		destroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		t.win = 0
		return 0
	}
	r, _, _ := defWindowProc.Call(hwnd, uintptr(msg), wp, lp)
	return r
}

func (t *trayApp) save() {
	var name [1024]uint16
	first, _ := windows.UTF16FromString(diagFile())
	copy(name[:], first)
	dir, _ := windows.KnownFolderPath(windows.FOLDERID_Desktop, 0)
	filter, _ := windows.UTF16FromString("Text")
	kind, _ := windows.UTF16FromString("*.txt")
	filter = append(append(filter, kind...), 0)
	o := struct {
		size                   uint32
		owner, inst            uintptr
		filter, custom         *uint16
		maxCustom, filterIndex uint32
		file                   *uint16
		maxFile                uint32
		title                  *uint16
		maxTitle               uint32
		dir, caption           *uint16
		flags                  uint32
		fileOffset, extOffset  uint16
		ext                    *uint16
		data, hook, template   uintptr
		reserved               uintptr
		reserved2, flagsEx     uint32
	}{owner: t.win, filter: &filter[0], filterIndex: 1, file: &name[0], maxFile: uint32(len(name)), dir: utf16(dir), ext: utf16("txt"),
		flags: 0x2 | 0x4 | 0x8 | 0x800} // ask before overwriting, no read-only box, keep the folder, the path must exist
	o.size = uint32(unsafe.Sizeof(o))
	if ok, _, _ := getSaveFileName.Call(uintptr(unsafe.Pointer(&o))); ok == 0 {
		return
	}
	t.mu.Lock()
	text := t.result
	t.mu.Unlock()
	p := windows.UTF16ToString(name[:])
	if err := os.WriteFile(p, []byte(crlf(text)), 0o600); err != nil {
		t.box(trayName, "The file could not be saved: "+err.Error()+".", 0x10)
		return
	}
	t.say("Saved as " + p)
}

// ownDiagnosis runs the script with the rights of whoever is signed in.
func ownDiagnosis(ctx context.Context) ([]diag.Section, error) {
	dir, err := os.MkdirTemp("", "orch-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	p := filepath.Join(dir, "diagnostics.ps1")
	if err := os.WriteFile(p, []byte("\ufeff"+diag.WindowsScript), 0o600); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "powershell.exe", append(append([]string{}, powershellArgs...), utf8Prefix+"& '"+strings.ReplaceAll(p, "'", "''")+"' *>&1 | Out-String -Stream -Width 200")...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	cmd.WaitDelay = time.Second
	b, err := cmd.Output()
	l := diag.Parse(string(b))
	if len(l) == 0 {
		if err == nil {
			err = errors.New("PowerShell printed nothing")
		}
		return nil, fmt.Errorf("PowerShell may be blocked for this account: %w", err)
	}
	return l, nil
}
