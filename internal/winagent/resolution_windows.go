package winagent

import (
	"context"
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	enumDisplaySettings   = user32.NewProc("EnumDisplaySettingsW")
	changeDisplaySettings = user32.NewProc("ChangeDisplaySettingsExW")
)

// devMode is DEVMODEW as far as it is about screens.
type devMode struct {
	device              [32]uint16
	spec, driver        uint16
	size, extra         uint16
	fields              uint32
	x, y                int32
	orientation, output uint32
	_                   [5]int16
	form                [32]uint16
	logPixels           uint16
	bits, width, height uint32
	flags, hertz        uint32
	_                   [8]uint32
}

func (w *windowsPC) noFastStartup() error {
	const name = "HiberbootEnabled"
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Power`, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if v, _, err := k.GetIntegerValue(name); err == nil && v == 0 {
		return nil
	}
	return k.SetDWordValue(name, 0)
}

// resolution changes the desktop of whoever sits at the PC. A remote desktop has
// a size of its own.
func (w *windowsPC) resolution(ctx context.Context, size string) error {
	var token windows.Token
	if err := windows.WTSQueryUserToken(windows.WTSGetActiveConsoleSessionId(), &token); err != nil {
		return errors.New("nobody is signed in at the PC itself")
	}
	defer token.Close()
	proc, in, out, err := startCopy(token, resolutionArg+" "+size)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(proc)
	defer in.Close()
	defer out.Close()
	if s, _ := windows.WaitForSingleObject(proc, 20_000); s != windows.WAIT_OBJECT_0 {
		windows.TerminateProcess(proc, 1)
		return errors.New("Windows did not answer")
	}
	var code uint32
	if err := windows.GetExitCodeProcess(proc, &code); err != nil {
		return err
	}
	if code != 0 {
		return errors.New("Windows did not change it")
	}
	return nil
}

// setResolution is the work of the copy.
func setResolution(size string) error {
	want, err := parseMode(size)
	if err != nil {
		return err
	}
	get := func(i uint32) (devMode, bool) {
		var d devMode
		d.size = uint16(unsafe.Sizeof(d))
		ok, _, _ := enumDisplaySettings.Call(0, uintptr(i), uintptr(unsafe.Pointer(&d)))
		return d, ok != 0
	}
	const current = 0xFFFFFFFF
	now, ok := get(current)
	if !ok {
		return errors.New("there is no screen")
	}
	var l []mode
	for i := uint32(0); i < 10_000; i++ {
		d, ok := get(i)
		if !ok {
			break
		}
		if d.bits == 32 {
			l = append(l, mode{int(d.width), int(d.height)})
		}
	}
	m, ok := nearest(l, want)
	if !ok {
		return errors.New("there is no such size")
	}
	if int(now.width) == m.w && int(now.height) == m.h {
		return nil
	}
	const bitsField, widthField, heightField = 0x40000, 0x80000, 0x100000
	now.fields, now.bits, now.width, now.height = bitsField|widthField|heightField, 32, uint32(m.w), uint32(m.h)
	const updateRegistry = 1
	if r, _, _ := changeDisplaySettings.Call(0, uintptr(unsafe.Pointer(&now)), 0, updateRegistry, 0); int32(r) != 0 {
		return fmt.Errorf("Windows refused the size (%d)", int32(r))
	}
	return nil
}
