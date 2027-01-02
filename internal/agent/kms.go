package agent

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"unsafe"
)

// With a driver for the graphics chip, the agent sets the picture up itself
// through the kernel's mode setting (KMS). The kernel's own framebuffer would
// have the size of the smallest monitor. Several monitors of the same size show
// the same, others stay dark.

type kmsMode struct {
	Clock                                  uint32
	W, HSyncStart, HSyncEnd, HTotal, HSkew uint16
	H, VSyncStart, VSyncEnd, VTotal, VScan uint16
	VRefresh, Flags, Type                  uint32
	Name                                   [32]byte
}

type kmsResources struct {
	FBs, CRTCs, Connectors, Encoders     uint64
	NFBs, NCRTCs, NConnectors, NEncoders uint32
	MinW, MaxW, MinH, MaxH               uint32
}

type kmsConnector struct {
	Encoders, Modes, Props, PropValues      uint64
	NModes, NProps, NEncoders               uint32
	EncoderID, ID, Type, TypeID             uint32
	Connection, MMWidth, MMHeight, Subpixel uint32
	_                                       uint32
}

type kmsEncoder struct{ ID, Type, CRTC, PossibleCRTCs, PossibleClones uint32 }

type kmsCRTC struct {
	Connectors     uint64
	NConnectors    uint32
	ID, FB, X, Y   uint32
	Gamma, HasMode uint32
	Mode           kmsMode
}

type kmsDumb struct {
	H, W, BPP, Flags, Handle, Pitch uint32
	Size                            uint64
}

type kmsMap struct {
	Handle, _ uint32
	Offset    uint64
}

type kmsFB struct{ ID, W, H, Pitch, BPP, Depth, Handle uint32 }

type kmsDirty struct {
	FB, Flags, Color, NClips uint32
	Clips                    uint64
}

const (
	kmsSetMaster     = 0x1e
	kmsGetResources  = 0xa0
	kmsSetCRTC       = 0xa2
	kmsGetEncoder    = 0xa6
	kmsGetConnector  = 0xa7
	kmsAddFB         = 0xae
	kmsDirtyFB       = 0xb1
	kmsCreateDumb    = 0xb2
	kmsMapDumb       = 0xb3
	kmsConnected     = 1
	kmsPreferredMode = 1 << 3
)

func drmCall[T any](f *os.File, nr uintptr, arg *T) error {
	req := 3<<30 | unsafe.Sizeof(*arg)<<16 | 'd'<<8 | nr
	var err error
	for range 100 {
		if err = ioctl(f, req, uintptr(unsafe.Pointer(arg))); !errors.Is(err, syscall.EINTR) && !errors.Is(err, syscall.EAGAIN) {
			break
		}
	}
	runtime.KeepAlive(arg)
	return err
}

func (m *kmsMode) area() int { return int(m.W) * int(m.H) }

// kmsOutput is a connected monitor.
type kmsOutput struct {
	id    uint32
	crtcs uint32 // those that it can use, as bits
	mode  kmsMode
}

// pickOutputs returns the monitors that show the picture, the largest and those
// of the same size, and the number of the CRTC for each.
func pickOutputs(l []kmsOutput, crtcs int) ([]kmsOutput, []int) {
	if len(l) == 0 {
		return nil, nil
	}
	best := slices.MaxFunc(l, func(a, b kmsOutput) int { return a.mode.area() - b.mode.area() }).mode
	var out []kmsOutput
	var on []int
	for _, o := range l {
		if o.mode.W != best.W || o.mode.H != best.H {
			continue
		}
		for i := range crtcs {
			if o.crtcs&(1<<i) != 0 && !slices.Contains(on, i) {
				out, on = append(out, o), append(on, i)
				break
			}
		}
	}
	return out, on
}

// openKMS sets the picture up on the first graphics chip that has a monitor.
func openKMS() (*framebuffer, error) {
	if !monitorConnected() {
		return nil, errors.New("no monitor at a chip with a driver")
	}
	cards, _ := filepath.Glob("/dev/dri/card*")
	err := errors.New("no graphics driver")
	for _, c := range cards {
		var fb *framebuffer
		var f *os.File
		if f, err = os.OpenFile(c, os.O_RDWR|syscall.O_CLOEXEC, 0); err != nil {
			continue
		}
		if fb, err = setKMS(f); err == nil {
			return fb, nil
		}
		err = fmt.Errorf("%s: %w", filepath.Base(c), err)
		f.Close()
	}
	return nil, err
}

func setKMS(f *os.File) (*framebuffer, error) {
	ioctl(f, 'd'<<8|kmsSetMaster, 0) // whoever opens it first is the master anyway
	var pin runtime.Pinner
	defer pin.Unpin()
	ptr := func(l []uint32) uint64 {
		if len(l) == 0 {
			return 0
		}
		pin.Pin(&l[0])
		return uint64(uintptr(unsafe.Pointer(&l[0])))
	}
	var r kmsResources
	if err := drmCall(f, kmsGetResources, &r); err != nil {
		return nil, err
	}
	crtcs, conns := make([]uint32, r.NCRTCs), make([]uint32, r.NConnectors)
	r = kmsResources{CRTCs: ptr(crtcs), Connectors: ptr(conns), NCRTCs: r.NCRTCs, NConnectors: r.NConnectors}
	if err := drmCall(f, kmsGetResources, &r); err != nil {
		return nil, err
	}
	var found []kmsOutput
	for _, id := range conns {
		c := kmsConnector{ID: id}
		if drmCall(f, kmsGetConnector, &c) != nil || c.Connection != kmsConnected || c.NModes == 0 || c.NEncoders == 0 {
			continue
		}
		modes, encs := make([]kmsMode, c.NModes), make([]uint32, c.NEncoders)
		pin.Pin(&modes[0])
		c = kmsConnector{ID: id, Modes: uint64(uintptr(unsafe.Pointer(&modes[0]))), NModes: c.NModes, Encoders: ptr(encs), NEncoders: c.NEncoders}
		if drmCall(f, kmsGetConnector, &c) != nil || c.NModes == 0 {
			continue
		}
		modes = modes[:min(int(c.NModes), len(modes))]
		o := kmsOutput{id: id, mode: modes[0]}
		if i := slices.IndexFunc(modes, func(m kmsMode) bool { return m.Type&kmsPreferredMode != 0 }); i >= 0 {
			o.mode = modes[i]
		}
		// The one that was set by hand, if the monitor has it.
		if i := slices.IndexFunc(modes, func(m kmsMode) bool { return fmt.Sprintf("%dx%d", m.W, m.H) == ownScreen().Size }); i >= 0 {
			o.mode = modes[i]
		}
		for _, e := range encs {
			x := kmsEncoder{ID: e}
			if drmCall(f, kmsGetEncoder, &x) == nil {
				o.crtcs |= x.PossibleCRTCs
			}
		}
		found = append(found, o)
	}
	outputs, on := pickOutputs(found, len(crtcs))
	if len(outputs) == 0 {
		return nil, errors.New("no monitor is connected")
	}
	w, h := uint32(outputs[0].mode.W), uint32(outputs[0].mode.H)
	d := kmsDumb{W: w, H: h, BPP: 32}
	if err := drmCall(f, kmsCreateDumb, &d); err != nil {
		return nil, err
	}
	b := kmsFB{W: w, H: h, Pitch: d.Pitch, BPP: 32, Depth: 24, Handle: d.Handle}
	if err := drmCall(f, kmsAddFB, &b); err != nil {
		return nil, err
	}
	m := kmsMap{Handle: d.Handle}
	if err := drmCall(f, kmsMapDumb, &m); err != nil {
		return nil, err
	}
	fb := &framebuffer{w: int(w), h: int(h), stride: int(d.Pitch), bytes: 4, f: f, kms: b.ID,
		red: channel{16, 8}, green: channel{8, 8}, blue: channel{0, 8}}
	var err error
	if err = ioctlMap(f, fb, int64(m.Offset), int(d.Size)); err != nil {
		return nil, err
	}
	fb.clear()
	for i, id := range crtcs { // first, because a monitor can be on another one now
		if !slices.Contains(on, i) {
			drmCall(f, kmsSetCRTC, &kmsCRTC{ID: id})
		}
	}
	shown := 0
	for i, o := range outputs {
		c := kmsCRTC{Connectors: ptr([]uint32{o.id}), NConnectors: 1, ID: crtcs[on[i]], FB: b.ID, HasMode: 1, Mode: o.mode}
		if e := drmCall(f, kmsSetCRTC, &c); e != nil {
			err = e
			log.Printf("monitor %d: %v", o.id, e)
			continue
		}
		shown++
	}
	if shown == 0 {
		syscall.Munmap(fb.mem)
		return nil, err
	}
	return fb, nil
}

func ioctlMap(f *os.File, fb *framebuffer, offset int64, size int) error {
	c, err := f.SyscallConn()
	if err != nil {
		return err
	}
	cerr := c.Control(func(fd uintptr) {
		fb.mem, err = syscall.Mmap(int(fd), offset, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	})
	return errors.Join(err, cerr)
}

// flush tells the driver that the picture changed. Some only look then.
func (fb *framebuffer) flush() error {
	if fb.kms == 0 {
		return nil
	}
	return drmCall(fb.f, kmsDirtyFB, &kmsDirty{FB: fb.kms})
}
