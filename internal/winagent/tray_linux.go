package winagent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/png"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/richardjenniss/orchestration-server/internal/diag"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// On Linux the desktop starts the icon itself, from a file in the folder
// autostart. The icon is a StatusNotifierItem on D-Bus, which KDE, Xfce,
// Cinnamon, MATE, LXQt and Ubuntu show. GNOME needs an extension for it, so there
// is also an entry among the programs.

const (
	trayDir    = "/run/" + proto.LinuxAgentFile
	traySocket = trayDir + "/desktop.sock"
	trayAuto   = "/etc/xdg/autostart/" + proto.LinuxAgentFile + ".desktop"
	trayApp    = "/usr/share/applications/" + proto.LinuxAgentFile + ".desktop"
	trayIcons  = "/usr/share/icons/hicolor"
	trayPNG    = trayIcons + "/128x128/apps/" + proto.LinuxAgentFile + ".png"
)

const appFile = `[Desktop Entry]
Type=Application
Name=` + trayName + `
Comment=Version, connection to the server and diagnostics
Exec=` + linuxProgram + ` about
Icon=` + proto.LinuxAgentFile + `
Categories=System;
Actions=diagnostics;

[Desktop Action diagnostics]
Name=Diagnostics
Exec=` + linuxProgram + ` diagnostics
`

const autoFile = `[Desktop Entry]
Type=Application
Name=` + trayName + `
Exec=` + linuxProgram + ` ` + trayArg + `
Icon=` + proto.LinuxAgentFile + `
NoDisplay=true
`

// ---- the service's side ----

// setupDesktop makes what a desktop needs, if this Linux has one. It runs at
// each start of the service, because an update only replaces the program.
func setupDesktop(root string) error {
	in := func(p string) string { return filepath.Join(root, p) }
	// People start it too. It holds no secrets.
	err := os.Chmod(in(linuxProgram), 0o755)
	x, _ := filepath.Glob(in("/usr/share/xsessions/*.desktop"))
	w, _ := filepath.Glob(in("/usr/share/wayland-sessions/*.desktop"))
	if len(x)+len(w) == 0 {
		return err
	}
	var icon bytes.Buffer
	png.Encode(&icon, trayIcon(128, true))
	for p, b := range map[string][]byte{trayAuto: []byte(autoFile), trayApp: []byte(appFile), trayPNG: icon.Bytes()} {
		p = in(p)
		if old, e := os.ReadFile(p); e == nil && bytes.Equal(old, b) {
			continue
		}
		// The service's umask would hide new folders and files from everybody.
		for d := filepath.Dir(p); ; d = filepath.Dir(d) {
			if _, e := os.Stat(d); e == nil {
				break
			}
			defer os.Chmod(d, 0o755)
		}
		err = errors.Join(err, os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, b, 0o644), os.Chmod(p, 0o644))
		if strings.HasSuffix(p, ".png") { // or the desktop takes its list of icons for a current one
			os.Chtimes(in(trayIcons), time.Time{}, time.Now())
		}
	}
	return err
}

func removeDesktop() {
	for _, p := range []string{trayAuto, trayApp, trayPNG} {
		os.Remove(p)
	}
	os.RemoveAll(trayDir)
}

// serveDesktops waits for the icons of everybody who is signed in.
func (a *Agent) serveDesktops(ctx context.Context) error {
	if err := errors.Join(os.MkdirAll(trayDir, 0o755), os.Chmod(trayDir, 0o755)); err != nil {
		return err
	}
	os.Remove(traySocket)
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: traySocket, Net: "unix"})
	if err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { l.Close() })()
	if err := os.Chmod(traySocket, 0o666); err != nil {
		return err
	}
	var open atomic.Int32
	for {
		c, err := l.AcceptUnix()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		if open.Add(1) > 50 {
			open.Add(-1)
			c.Close()
			continue
		}
		go func() {
			defer open.Add(-1)
			defer c.Close()
			defer context.AfterFunc(ctx, func() { c.Close() })()
			a.serveTray(ctx, c, mayAdmin(c))
		}()
	}
}

// mayAdmin asks the kernel who is at the other end. Members of these groups can
// become root or read the system's log anyway.
func mayAdmin(c *net.UnixConn) bool {
	raw, err := c.SyscallConn()
	if err != nil {
		return false
	}
	var who *syscall.Ucred
	if raw.Control(func(fd uintptr) { who, err = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED) }) != nil || err != nil {
		return false
	}
	if who.Uid == 0 {
		return true
	}
	u, err := user.LookupId(strconv.Itoa(int(who.Uid)))
	if err != nil {
		return false
	}
	ids, _ := u.GroupIds()
	return slices.ContainsFunc(ids, func(id string) bool {
		g, err := user.LookupGroupId(id)
		return err == nil && slices.Contains([]string{"sudo", "wheel"}, g.Name)
	})
}

// ---- windows ----

// Debian's desktops come with one of these two programs, which show a window for a
// script. Without them, the text is opened as a file.

func have(name string) bool { _, err := exec.LookPath(name); return err == nil }

func showAbout(i trayInfo) {
	title, text := "About "+trayName, i.about()
	switch {
	case have("zenity"):
		exec.Command("zenity", "--info", "--no-markup", "--width=420", "--icon="+proto.LinuxAgentFile, "--title="+title, "--text="+text).Run()
	case have("kdialog"):
		exec.Command("kdialog", "--icon", proto.LinuxAgentFile, "--title", title, "--msgbox", text).Run()
	default:
		openText("about.txt", text)
	}
}

func showError(err error) {
	text := "The diagnostics could not be read: " + err.Error() + "."
	switch {
	case have("zenity"):
		exec.Command("zenity", "--error", "--no-markup", "--title="+trayName, "--text="+text).Run()
	case have("kdialog"):
		exec.Command("kdialog", "--title", trayName, "--error", text).Run()
	default:
		log.Print(text)
	}
}

// waiting shows that something happens, until the function it returns is called.
func waiting() func() {
	if !have("zenity") {
		return func() {}
	}
	cmd := exec.Command("zenity", "--progress", "--pulsate", "--no-cancel", "--auto-close", "--width=360", "--title="+trayName, "--text=Reading the diagnostics...")
	in, err := cmd.StdinPipe()
	if err != nil || cmd.Start() != nil {
		return func() {}
	}
	return func() {
		io.WriteString(in, "100\n")
		in.Close()
		t := time.AfterFunc(3*time.Second, func() { cmd.Process.Kill() })
		cmd.Wait()
		t.Stop()
	}
}

func showDiagnostics(t *trayLink) {
	done := waiting()
	text, err := t.diagnose()
	done()
	if err != nil {
		showError(err)
		return
	}
	title := trayName + ", diagnostics"
	home, _ := os.UserHomeDir()
	name := filepath.Join(home, diagFile())
	var out []byte
	switch {
	case have("zenity"):
		cmd := exec.Command("zenity", "--text-info", "--font=monospace 9", "--width=900", "--height=600", "--title="+title, "--ok-label=Save as...", "--cancel-label=Close")
		cmd.Stdin = strings.NewReader(text)
		if cmd.Run() != nil {
			return // closed
		}
		out, err = exec.Command("zenity", "--file-selection", "--directory", "--title=Folder for "+filepath.Base(name), "--filename="+home+"/").Output()
		if err == nil { // zenity 4 doesn't suggest the name of a new file, so it only asks for the folder
			out = []byte(filepath.Join(strings.TrimRight(string(out), "\n"), filepath.Base(name)))
		}
	case have("kdialog"):
		f, e := os.CreateTemp("", "diagnostics-*.txt")
		if e != nil {
			showError(e)
			return
		}
		defer os.Remove(f.Name())
		f.WriteString(text)
		f.Close()
		exec.Command("kdialog", "--title", title, "--textbox", f.Name(), "900", "600").Run()
		out, err = exec.Command("kdialog", "--title", "Save the diagnostics", "--getsavefilename", name).Output()
	default:
		openText(filepath.Base(name), text)
		return
	}
	if p := strings.TrimRight(string(out), "\n"); err == nil && p != "" {
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			showError(err)
		}
	}
}

func openText(name, text string) {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	p := filepath.Join(home, name)
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		log.Print(err)
		return
	}
	exec.Command("xdg-open", p).Run()
}

// ---- the commands ----

func ownDiagnosis(ctx context.Context) ([]diag.Section, error) { return diag.Linux(ctx) }

// once connects to the service for a single window or answer.
func once() *trayLink {
	ready := make(chan struct{}, 1)
	t := &trayLink{changed: func() {
		select {
		case ready <- struct{}{}:
		default:
		}
	}}
	if c, err := net.Dial("unix", traySocket); err == nil {
		go t.follow(c)
		select {
		case <-ready:
		case <-time.After(3 * time.Second):
		}
	}
	return t
}

func onDesktop() bool {
	i, err := os.Stdout.Stat()
	return (err != nil || i.Mode()&os.ModeCharDevice == 0 || os.Getenv("TERM") == "") && (os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "")
}

func aboutCommand() {
	i := once().get()
	if onDesktop() {
		showAbout(i)
		return
	}
	fmt.Println(i.about())
}

func diagCommand() error {
	t := once()
	if onDesktop() {
		showDiagnostics(t)
		return nil
	}
	text, err := t.diagnose()
	if err == nil {
		_, err = io.WriteString(os.Stdout, text)
	}
	return err
}

// ---- the icon ----

const (
	sniIface  = "org.kde.StatusNotifierItem"
	sniPath   = dbus.ObjectPath("/StatusNotifierItem")
	menuIface = "com.canonical.dbusmenu"
	menuPath  = dbus.ObjectPath("/Menu")
	watcher   = "org.kde.StatusNotifierWatcher"
	onlyName  = "org.orchestration.AgentIcon" // one icon per desktop
)

type pixmap struct {
	W, H int32
	Data []byte
}

func pixmaps(on bool) []pixmap {
	var l []pixmap
	for _, n := range []int{16, 22, 24, 32, 48, 64} {
		img := trayIcon(n, on)
		b := make([]byte, 0, n*n*4)
		for i := 0; i < len(img.Pix); i += 4 {
			b = append(b, img.Pix[i+3], img.Pix[i], img.Pix[i+1], img.Pix[i+2]) // ARGB
		}
		l = append(l, pixmap{int32(n), int32(n), b})
	}
	return l
}

type trayItem struct {
	link *trayLink
	bus  *dbus.Conn
	quit chan struct{}
	hide sync.Once
	busy atomic.Bool // the diagnostics are open
	rev  atomic.Uint32
}

const (
	itemState = iota + 1
	itemLine1
	itemDiag
	itemHelp
	itemAbout
	itemLine2
	itemHide
)

type menuNode struct {
	ID       int32
	Props    map[string]dbus.Variant
	Children []dbus.Variant
}

func (t *trayItem) props(id int32) map[string]dbus.Variant {
	v := func(kv ...any) map[string]dbus.Variant {
		m := map[string]dbus.Variant{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = dbus.MakeVariant(kv[i+1])
		}
		return m
	}
	switch id {
	case 0:
		return v("children-display", "submenu")
	case itemState:
		i := t.link.get()
		return v("label", i.state(), "enabled", false)
	case itemDiag:
		return v("label", "Diagnostics...")
	case itemHelp:
		return v("label", "Help", "children-display", "submenu")
	case itemAbout:
		return v("label", "About")
	case itemHide:
		return v("label", "Hide this icon")
	case itemLine1, itemLine2:
		return v("type", "separator")
	}
	return nil
}

func (t *trayItem) node(id, depth int32) menuNode {
	n := menuNode{ID: id, Props: t.props(id), Children: []dbus.Variant{}}
	kids := map[int32][]int32{0: {itemState, itemLine1, itemDiag, itemHelp, itemLine2, itemHide}, itemHelp: {itemAbout}}[id]
	if depth != 0 {
		for _, k := range kids {
			n.Children = append(n.Children, dbus.MakeVariant(t.node(k, depth-1)))
		}
	}
	return n
}

// dbusMenu has the methods of com.canonical.dbusmenu.
type dbusMenu struct{ t *trayItem }

func (m dbusMenu) GetLayout(parent, depth int32, _ []string) (uint32, menuNode, *dbus.Error) {
	if m.t.props(parent) == nil {
		return 0, menuNode{}, dbus.MakeFailedError(errors.New("no such entry"))
	}
	return m.t.rev.Load(), m.t.node(parent, depth), nil
}

type propsOf struct {
	ID    int32
	Props map[string]dbus.Variant
}

func (m dbusMenu) GetGroupProperties(ids []int32, _ []string) ([]propsOf, *dbus.Error) {
	l := []propsOf{}
	if len(ids) == 0 {
		ids = []int32{0, itemState, itemLine1, itemDiag, itemHelp, itemAbout, itemLine2, itemHide}
	}
	for _, id := range ids {
		if p := m.t.props(id); p != nil {
			l = append(l, propsOf{id, p})
		}
	}
	return l, nil
}

func (m dbusMenu) GetProperty(id int32, name string) (dbus.Variant, *dbus.Error) {
	if v, ok := m.t.props(id)[name]; ok {
		return v, nil
	}
	return dbus.Variant{}, dbus.MakeFailedError(errors.New("no such property"))
}

func (m dbusMenu) Event(id int32, kind string, _ dbus.Variant, _ uint32) *dbus.Error {
	if kind == "clicked" {
		m.t.click(id)
	}
	return nil
}

type menuEvent struct {
	ID   int32
	Kind string
	Data dbus.Variant
	Time uint32
}

func (m dbusMenu) EventGroup(l []menuEvent) ([]int32, *dbus.Error) {
	for _, e := range l {
		m.Event(e.ID, e.Kind, e.Data, e.Time)
	}
	return []int32{}, nil
}

func (m dbusMenu) AboutToShow(int32) (bool, *dbus.Error) { return false, nil }
func (m dbusMenu) AboutToShowGroup([]int32) ([]int32, []int32, *dbus.Error) {
	return []int32{}, []int32{}, nil
}

// statusItem has the methods of org.kde.StatusNotifierItem. The menu opens by itself.
type statusItem struct{ t *trayItem }

func (s statusItem) Activate(_, _ int32) *dbus.Error          { s.t.click(itemAbout); return nil }
func (s statusItem) SecondaryActivate(_, _ int32) *dbus.Error { return nil }
func (s statusItem) ContextMenu(_, _ int32) *dbus.Error       { return nil }
func (s statusItem) Scroll(int32, string) *dbus.Error         { return nil }

// trayProps answers org.freedesktop.DBus.Properties for both.
type trayProps struct{ t *trayItem }

type toolTip struct {
	Icon    string
	Pixmaps []pixmap
	Title   string
	Text    string
}

func (p trayProps) GetAll(iface string) (map[string]dbus.Variant, *dbus.Error) {
	v := dbus.MakeVariant
	switch iface {
	case sniIface:
		i := p.t.link.get()
		return map[string]dbus.Variant{"Category": v("SystemServices"), "Id": v(proto.LinuxAgentFile), "Title": v(trayName), "Status": v("Active"), "WindowId": v(int32(0)),
			"IconName": v(""), "IconPixmap": v(pixmaps(i.Connected)), "OverlayIconName": v(""), "AttentionIconName": v(""), "ItemIsMenu": v(true), "Menu": v(menuPath),
			"ToolTip": v(toolTip{"", []pixmap{}, trayName + " " + i.Version, i.state()})}, nil
	case menuIface:
		return map[string]dbus.Variant{"Version": v(uint32(3)), "TextDirection": v("ltr"), "Status": v("normal"), "IconThemePath": v([]string{})}, nil
	}
	return nil, dbus.MakeFailedError(errors.New("no such interface"))
}

func (p trayProps) Get(iface, name string) (dbus.Variant, *dbus.Error) {
	m, err := p.GetAll(iface)
	if err != nil {
		return dbus.Variant{}, err
	}
	if v, ok := m[name]; ok {
		return v, nil
	}
	return dbus.Variant{}, dbus.MakeFailedError(errors.New("no such property"))
}

func (trayProps) Set(string, string, dbus.Variant) *dbus.Error {
	return dbus.MakeFailedError(errors.New("read only"))
}

func (t *trayItem) click(id int32) {
	switch id {
	case itemAbout:
		go showAbout(t.link.get())
	case itemDiag:
		if t.busy.CompareAndSwap(false, true) {
			go func() { defer t.busy.Store(false); showDiagnostics(t.link) }()
		}
	case itemHide:
		t.hide.Do(func() { close(t.quit) })
	}
}

func (t *trayItem) refresh() {
	for _, n := range []string{"NewIcon", "NewToolTip"} {
		t.bus.Emit(sniPath, sniIface+"."+n)
	}
	t.bus.Emit(menuPath, menuIface+".LayoutUpdated", t.rev.Add(1), int32(0))
}

func (t *trayItem) register() {
	t.bus.Object(watcher, "/StatusNotifierWatcher").Call(watcher+".RegisterStatusNotifierItem", 0, t.bus.Names()[0])
}

// showTray is the whole work of the icon.
func showTray() error {
	bus, err := dbus.ConnectSessionBus()
	if err != nil {
		return fmt.Errorf("this is for a desktop: %w", err)
	}
	defer bus.Close()
	if r, err := bus.RequestName(onlyName, dbus.NameFlagDoNotQueue); err != nil || r != dbus.RequestNameReplyPrimaryOwner {
		return err // there is one already
	}
	t := &trayItem{bus: bus, quit: make(chan struct{})}
	t.link = &trayLink{changed: t.refresh}
	const propIface = "org.freedesktop.DBus.Properties"
	if err := errors.Join(bus.Export(statusItem{t}, sniPath, sniIface), bus.Export(trayProps{t}, sniPath, propIface),
		bus.Export(dbusMenu{t}, menuPath, menuIface), bus.Export(trayProps{t}, menuPath, propIface)); err != nil {
		return err
	}
	// The panel can start later than this, or again.
	if err := bus.AddMatchSignal(dbus.WithMatchInterface("org.freedesktop.DBus"), dbus.WithMatchMember("NameOwnerChanged"), dbus.WithMatchArg(0, watcher)); err != nil {
		return err
	}
	sig := make(chan *dbus.Signal, 8)
	bus.Signal(sig)
	t.register()
	go t.keep()
	for {
		select {
		case s, ok := <-sig:
			if !ok {
				return nil // signed out
			}
			if s.Name == "org.freedesktop.DBus.NameOwnerChanged" && len(s.Body) == 3 && s.Body[2] != "" {
				t.register()
			}
		case <-t.quit:
			return nil
		}
	}
}

const againVar = "ORCH_TRAY_VERSION"

// keep stays connected with the service. After an update of the agent, this
// program becomes the new version too.
func (t *trayItem) keep() {
	for {
		if c, err := net.Dial("unix", traySocket); err == nil {
			t.link.follow(c)
			c.Close()
		} else if _, err := os.Stat(linuxProgram); os.IsNotExist(err) {
			os.Exit(0) // it was removed
		}
		time.Sleep(3 * time.Second)
		if v := t.link.get().Version; v != Version && os.Getenv(againVar) != v && !t.busy.Load() {
			os.Setenv(againVar, v)
			t.bus.Close()
			syscall.Exec(linuxProgram, []string{linuxProgram, trayArg}, os.Environ())
			os.Exit(1)
		}
	}
}
