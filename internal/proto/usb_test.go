package proto

import (
	"bytes"
	"testing"
)

func TestUSBRef(t *testing.T) {
	l := []Device{
		{Bus: "usb", ID: "1-1", Kind: "0403:6001", Serial: "A1"},
		{Bus: "usb", ID: "1-2", Kind: "04b8:0005"},
		{Bus: "usb", ID: "1-3", Kind: "04b8:0005"},
		{Bus: "pci", ID: "1-4", Kind: "1a86:7523"},
		{Bus: "usb", ID: "1-5", Kind: "1a86:7523"},
	}
	for _, c := range []struct {
		r    USBRef
		want string
	}{
		{USBRef{Kind: "0403:6001", Serial: "A1", Port: "3-1"}, "1-1"}, // moved
		{USBRef{Kind: "0403:6001", Serial: "B2", Port: "1-1"}, ""},    // another one in its port
		{USBRef{Kind: "0403:6001", Port: "1-1"}, ""},
		{USBRef{Kind: "04b8:0005", Port: "1-3"}, "1-3"},
		{USBRef{Kind: "04b8:0005", Port: "1-9"}, ""}, // which of the two?
		{USBRef{Kind: "1a86:7523", Port: "1-9"}, "1-5"},
	} {
		d, err := c.r.Find(l)
		if got := ""; err == nil {
			got = d.ID
			if got != c.want {
				t.Errorf("%+v: %s", c.r, got)
			}
		} else if c.want != "" {
			t.Errorf("%+v: %v", c.r, err)
		}
	}
	a, b := USBRef{From: 1, Kind: "04b8:0005", Port: "1-2"}, USBRef{From: 1, Kind: "04b8:0005", Port: "1-3"}
	if a.Same(b) {
		t.Error("two devices without serial number are the same")
	}
	if a.Serial, b.Serial = "x", "x"; !a.Same(b) {
		t.Error("a device that moved is another one")
	}
	if b.From = 2; a.Same(b) {
		t.Error("devices of two clients are the same")
	}
}

func TestFrames(t *testing.T) {
	var b bytes.Buffer
	WriteFrame(&b, FrameData, []byte("page"))
	WriteFrame(&b, FrameEnd, nil)
	if k, d, err := ReadFrame(&b); k != FrameData || string(d) != "page" || err != nil {
		t.Error(k, d, err)
	}
	if k, d, err := ReadFrame(&b); k != FrameEnd || len(d) != 0 || err != nil {
		t.Error(k, d, err)
	}
	if WriteFrame(&b, FrameData, make([]byte, maxFrame+1)) == nil {
		t.Error("a frame that is too long was sent")
	}
	if _, _, err := ReadFrame(bytes.NewReader([]byte{'d', 255, 255, 255, 255})); err == nil {
		t.Error("a frame that is too long was accepted")
	}
}
