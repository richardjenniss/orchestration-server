package winagent

import (
	"fmt"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The Explorer tells other programs about its windows over COM. Asking it
// directly takes a moment, where PowerShell needs seconds to start.

var (
	ole32            = windows.NewLazySystemDLL("ole32.dll")
	oleaut32         = windows.NewLazySystemDLL("oleaut32.dll")
	coCreateInstance = ole32.NewProc("CoCreateInstance")
	sysStringLen     = oleaut32.NewProc("SysStringLen")
	variantClear     = oleaut32.NewProc("VariantClear")

	clsidShellWindows = windows.GUID{Data1: 0x9BA05972, Data2: 0xF6A8, Data3: 0x11CF, Data4: [8]byte{0xA4, 0x42, 0x00, 0xA0, 0xC9, 0x0A, 0x8F, 0x39}}
	iidDispatch       = windows.GUID{Data1: 0x00020400, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
)

const (
	vtI4       = 3
	vtBSTR     = 8
	vtDispatch = 9
	vtI8       = 20
)

// variant is a VARIANT of 64-bit Windows.
type variant struct {
	vt    uint16
	_     [3]uint16
	value uint64
	_     uint64
}

func (v *variant) clear() { variantClear.Call(uintptr(unsafe.Pointer(v))) }

func (v *variant) text() string {
	if v.vt != vtBSTR || v.value == 0 {
		return ""
	}
	n, _, _ := sysStringLen.Call(uintptr(v.value))
	return windows.UTF16ToString(unsafe.Slice(*(**uint16)(unsafe.Pointer(&v.value)), n))
}

func (v *variant) number() int64 {
	switch v.vt {
	case vtI4:
		return int64(int32(v.value))
	case vtI8:
		return int64(v.value)
	}
	return 0
}

// dispatch is an IDispatch: an object whose properties are found by name.
type dispatch struct{ methods *[7]uintptr }

func (d *dispatch) release() { syscall.SyscallN(d.methods[2], uintptr(unsafe.Pointer(d))) }

// get reads a property, or calls a method that only answers. The caller clears the answer.
func (d *dispatch) get(name string, args ...variant) (variant, error) {
	var (
		out  variant
		id   int32
		none windows.GUID
	)
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return out, err
	}
	if r, _, _ := syscall.SyscallN(d.methods[5], uintptr(unsafe.Pointer(d)), uintptr(unsafe.Pointer(&none)), uintptr(unsafe.Pointer(&n)), 1, 0, uintptr(unsafe.Pointer(&id))); int32(r) < 0 {
		return out, fmt.Errorf("%s: %w", name, syscall.Errno(r))
	}
	var p struct {
		args        *variant
		names       *int32
		count, left uint32
	}
	if len(args) > 0 {
		p.args, p.count = &args[0], uint32(len(args))
	}
	const methodOrGet = 1 | 2
	if r, _, _ := syscall.SyscallN(d.methods[6], uintptr(unsafe.Pointer(d)), uintptr(id), uintptr(unsafe.Pointer(&none)), 0, methodOrGet, uintptr(unsafe.Pointer(&p)), uintptr(unsafe.Pointer(&out)), 0, 0); int32(r) < 0 {
		return out, fmt.Errorf("%s: %w", name, syscall.Errno(r))
	}
	return out, nil
}

// with calls f with the object that a property holds.
func (d *dispatch) with(name string, f func(*dispatch), args ...variant) {
	v, err := d.get(name, args...)
	if err != nil {
		return
	}
	defer v.clear()
	if v.vt == vtDispatch && v.value != 0 {
		f(*(**dispatch)(unsafe.Pointer(&v.value)))
	}
}

func (d *dispatch) text(name string) string {
	v, err := d.get(name)
	if err != nil {
		return ""
	}
	defer v.clear()
	return v.text()
}

func (d *dispatch) number(name string) int64 {
	v, err := d.get(name)
	if err != nil {
		return 0
	}
	defer v.clear()
	return v.number()
}

// shellWindows asks the Explorer for its windows. Each tab counts as one.
// An Explorer that hangs must not hold up a transfer.
func shellWindows() []shellWindow {
	done := make(chan []shellWindow, 1)
	go func() {
		runtime.LockOSThread() // COM belongs to a thread
		defer runtime.UnlockOSThread()
		if err := windows.CoInitializeEx(0, windows.COINIT_MULTITHREADED); err != nil {
			done <- nil
			return
		}
		defer windows.CoUninitialize()
		done <- listShellWindows()
	}()
	select {
	case l := <-done:
		return l
	case <-time.After(8 * time.Second):
		return nil
	}
}

func listShellWindows() []shellWindow {
	const anywhere = 1 | 2 | 4 | 16 // CLSCTX_ALL
	var all *dispatch
	if r, _, _ := coCreateInstance.Call(uintptr(unsafe.Pointer(&clsidShellWindows)), 0, anywhere, uintptr(unsafe.Pointer(&iidDispatch)), uintptr(unsafe.Pointer(&all))); int32(r) < 0 || all == nil {
		return nil
	}
	defer all.release()
	var l []shellWindow
	for i := range all.number("Count") {
		all.with("Item", func(w *dispatch) {
			x := shellWindow{HWND: w.number("HWND"), Name: w.text("LocationName")}
			w.with("Document", func(d *dispatch) {
				d.with("Folder", func(f *dispatch) {
					f.with("Self", func(s *dispatch) { x.Path = s.text("Path") })
				})
			})
			l = append(l, x)
		}, variant{vt: vtI4, value: uint64(i)})
	}
	return l
}
