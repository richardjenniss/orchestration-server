package proto

import (
	"encoding/binary"
	"errors"
	"io"
)

// Commands for USB devices that another machine uses, and for shared printers.
const (
	CmdUSBShare = "usb.share" // USBShare, answered with a USBInfo
	CmdUSBUse   = "vm.usb.use"
	CmdCTUSB    = "ct.usb"    // CTUSB
	CmdPrint    = "usb.print" // USBPrint
	CmdUSBIdle  = "usb.idle"  // USBUse with the link of a drive. Fails while something on this machine uses it
)

// USBRef names a USB device so that it is found again after it was unplugged.
type USBRef struct {
	From   int    `json:"from"` // the client that it is plugged into, 0 for the server
	Kind   string `json:"kind"` // maker and product, such as 0403:6001
	Serial string `json:"serial,omitempty"`
	Port   string `json:"port,omitempty"` // tells devices apart that have no serial number
	Name   string `json:"name"`           // only shown
}

// Find looks for the device. Without a serial number it may be in another port
// now, unless there are several of its kind.
func (r *USBRef) Find(l []Device) (*Device, error) {
	var same []*Device
	for i := range l {
		if d := &l[i]; d.Bus == "usb" && d.Kind == r.Kind && d.Serial == r.Serial {
			if d.ID == r.Port {
				return d, nil
			}
			same = append(same, d)
		}
	}
	switch len(same) {
	case 0:
		return nil, errors.New("it is not plugged in")
	case 1:
		return same[0], nil
	}
	return nil, errors.New("several devices of this kind are plugged in, and none of them is in the port where it was")
}

// Same tells that two names mean the same device.
func (r USBRef) Same(x USBRef) bool {
	return r.From == x.From && r.Kind == x.Kind && r.Serial == x.Serial && (r.Serial != "" || r.Port == x.Port)
}

// USBShare asks a client to hand over a device. The client then opens the tunnel,
// which carries the kernel's USB/IP protocol.
type USBShare struct {
	Tunnel string `json:"tunnel"`
	Port   string `json:"port"`
	Kind   string `json:"kind"` // has to be the one in that port
}

// USBInfo is what the other side has to know about the device.
type USBInfo struct {
	ID    uint32 `json:"id"`
	Speed int    `json:"speed"` // as the kernel numbers them
}

// USBUse gives such a device to the running VM, to a container, or to the client's own Linux.
type USBUse struct {
	CT     string  `json:"ct,omitempty"` // the ID of the container
	VM     string  `json:"vm,omitempty"`
	Own    bool    `json:"own,omitempty"`
	Link   string  `json:"link"`
	Tunnel string  `json:"tunnel"`
	Info   USBInfo `json:"info"`
}

// CTUSB has a running container use these of the client's own devices, and no others.
type CTUSB struct {
	ID      string    `json:"id"`
	Devices []USBPort `json:"devices"`
}

// USBPort is a device in a port of the client.
type USBPort struct {
	Port string `json:"port"`
	Kind string `json:"kind"` // has to be the one in that port
}

// USBPrint asks a client to open a tunnel whose frames go to a printer.
type USBPrint struct {
	Tunnel string `json:"tunnel"`
	Port   string `json:"port"`
	Kind   string `json:"kind"`
}

// Frames between the server and the machine with the printer.
const (
	FrameData = 'd' // for the printer, or from it
	FrameWait = 'w' // from the printer's machine: the printer takes nothing at the moment
	FrameEnd  = 'e' // that was all. From the printer's machine, with an error if there was one
)

const maxFrame = 64 << 10

func WriteFrame(w io.Writer, kind byte, b []byte) error {
	if len(b) > maxFrame {
		return errors.New("frame too long")
	}
	out := make([]byte, 5, 5+len(b))
	out[0] = kind
	binary.BigEndian.PutUint32(out[1:], uint32(len(b)))
	_, err := w.Write(append(out, b...))
	return err
}

func ReadFrame(r io.Reader) (byte, []byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(head[1:])
	if n > maxFrame {
		return 0, nil, errors.New("frame too long")
	}
	b := make([]byte, n)
	_, err := io.ReadFull(r, b)
	return head[0], b, err
}
