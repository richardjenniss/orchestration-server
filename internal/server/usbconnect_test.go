package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

var stick = proto.Device{Bus: "usb", ID: "2-1", Kind: "0781:5581", Serial: "S1", Name: "Stick", Class: "Storage"}

// driveLocal is the server's own Linux, which can use drives of clients.
type driveLocal struct {
	fakeLocal
	got chan string
}

func (d *driveLocal) BorrowDrive(link string, _ proto.USBInfo, t net.Conn) (<-chan struct{}, error) {
	b, ended := make([]byte, 6), make(chan struct{})
	io.ReadFull(t, b)
	d.got <- string(b)
	go func() { io.Copy(io.Discard, t); t.Close(); close(ended) }()
	return ended, nil
}

func usbAsk(t *testing.T, s *Server, what string, client int, user string, d proto.USBRef, more string) error {
	t.Helper()
	b, _ := json.Marshal(d)
	w := do(t, s.localOnly(s.api()), "POST", "/api/usb/"+what, fmt.Sprintf(`{"device":%s,"client":%d,"user":%q%s}`, b, client, user, more))
	if w.Code == 200 {
		return nil
	}
	return errors.New(w.Body.String())
}

func refused(t *testing.T, err error, text string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), text) {
		t.Errorf("got %v instead of %q", err, text)
	}
}

func usedOn(s *Server, port string) string {
	l, _ := s.usbViews(s.store.Get())
	for _, d := range l {
		if d.Port == port && d.Up {
			return fmt.Sprintf("%d|%s", d.Client, d.User)
		}
	}
	return ""
}

func TestConnectUSBForNow(t *testing.T) {
	s, url := usbServer(t)
	a := usbClient(t, s, url, uuidA, macA, serialPort)
	b := usbClient(t, s, url, "", macB)
	c := usbClient(t, s, url, "", macA2)
	ref := refTo(100, serialPort)
	refused(t, usbAsk(t, s, "connect", 101, "", ref, ""), "not running")
	b.run(proto.VMRunning)
	c.run(proto.VMRunning)
	until(t, "no VM runs", func() bool { return s.hub.get(101).usbRuns("") && s.hub.get(102).usbRuns("") })
	if err := usbAsk(t, s, "connect", 101, "", ref, ""); err != nil {
		t.Fatal(err)
	}
	a.expect("usb.share 1-1")
	b.expect("vm.usb.use", "data device")
	until(t, "not connected", func() bool { return usedOn(s, "1-1") == "101|" })
	if len(s.store.Get().client(101).first().Config.USB) != 0 {
		t.Error("it was saved")
	}

	// Another VM takes it over, and keeps it.
	refused(t, usbAsk(t, s, "connect", 102, "", ref, `,"keep":true`), "has this device")
	if err := usbAsk(t, s, "connect", 102, "", ref, `,"keep":true,"take":true`); err != nil {
		t.Fatal(err)
	}
	a.expect("usb.share 1-1")
	c.expect("vm.usb.use", "data device")
	until(t, "not taken over", func() bool { return usedOn(s, "1-1") == "102|" })
	if len(s.store.Get().client(102).first().Config.USB) != 1 {
		t.Error("it was not saved")
	}
	b.quiet()
	if err := usbAsk(t, s, "disconnect", 102, "", ref, ""); err != nil {
		t.Fatal(err)
	}
	until(t, "still connected", func() bool { return usedOn(s, "1-1") == "" })
	if len(s.store.Get().client(102).first().Config.USB) != 0 {
		t.Error("it comes back at the next start")
	}

	// For now ends with the VM.
	if err := usbAsk(t, s, "connect", 101, "", ref, ""); err != nil {
		t.Fatal(err)
	}
	a.expect("usb.share 1-1")
	b.expect("vm.usb.use", "data device")
	b.run(proto.VMStopped)
	until(t, "still connected", func() bool { return usedOn(s, "1-1") == "" })
	until(t, "not forgotten", func() bool { s.usb.mu.Lock(); defer s.usb.mu.Unlock(); return len(s.usb.temp) == 0 })
	b.run(proto.VMRunning)
	b.quiet()
}

// Who was chosen gets the device, and not somebody else who waits for it.
func TestConnectUSBFirst(t *testing.T) {
	s, url := usbServer(t)
	a := usbClient(t, s, url, uuidA, macA, serialPort)
	b, c, d := usbClient(t, s, url, "", macB), usbClient(t, s, url, "", macA2), usbClient(t, s, url, "", "52:54:00:00:00:77")
	ref := refTo(100, serialPort)
	setUSB(s, 101, ref)
	setUSB(s, 102, ref)
	b.run(proto.VMRunning)
	a.expect("usb.share 1-1")
	b.expect("vm.usb.use", "data device")
	c.run(proto.VMRunning)
	d.run(proto.VMRunning)
	until(t, "no VM runs", func() bool { return s.hub.get(103).usbRuns("") && usedOn(s, "1-1") == "101|" })
	if err := usbAsk(t, s, "connect", 103, "", ref, `,"take":true`); err != nil {
		t.Fatal(err)
	}
	a.expect("usb.share 1-1")
	d.expect("vm.usb.use", "data device")
	c.quiet()
}

func TestConnectUSBToMachine(t *testing.T) {
	s, url := usbServer(t)
	a := usbClient(t, s, url, uuidA, macA, stick, serialPort)
	b := usbClient(t, s, url, "", macB)
	ref := refTo(100, stick)
	refused(t, usbAsk(t, s, "connect", 101, ownUser, refTo(100, serialPort), ""), "only drives")
	refused(t, usbAsk(t, s, "connect", 100, ownUser, ref, ""), "already")
	setCTUSB(s, 101, "aa")
	refused(t, usbAsk(t, s, "connect", 101, "ct:aa", ref, `,"keep":true`), "only in VMs")
	if err := usbAsk(t, s, "connect", 101, ownUser, ref, ""); err != nil { // no VM has to run
		t.Fatal(err)
	}
	a.expect("usb.share 2-1")
	b.expect("vm.usb.use", "data device")
	until(t, "not connected", func() bool { return usedOn(s, "2-1") == "101|own" })

	// It is refused while something there uses the drive.
	b.deny = "a VM uses this drive"
	refused(t, usbAsk(t, s, "disconnect", 101, ownUser, ref, ""), "a VM uses")
	b.expect("usb.idle")
	if len(s.store.Get().client(101).USB) != 1 {
		t.Error("it is gone from the settings")
	}
	b.deny = ""

	// The server takes it over.
	l := &driveLocal{got: make(chan string, 9)}
	s.addLocal(l)
	s.store.Update(func(st *State) error { st.Host = newHost(); return nil })
	if err := usbAsk(t, s, "connect", hostID, ownUser, ref, `,"take":true`); err != nil {
		t.Fatal(err)
	}
	b.expect("usb.idle")
	a.expect("usb.share 2-1")
	if x := <-l.got; x != "device" {
		t.Error(x)
	}
	until(t, "not connected", func() bool { return usedOn(s, "2-1") == "-1|own" })
	if err := usbAsk(t, s, "disconnect", hostID, ownUser, ref, ""); err != nil {
		t.Fatal(err)
	}
	until(t, "still connected", func() bool { return usedOn(s, "2-1") == "" })
}

func TestConnectOwnUSB(t *testing.T) {
	s, url := usbServer(t)
	a := usbClient(t, s, url, uuidA, macA, serialPort)
	ref := refTo(100, serialPort)
	a.run(proto.VMRunning)
	until(t, "no VM runs", func() bool { return s.hub.get(100).usbRuns("") })
	for range 2 { // and again after it was disconnected
		if err := usbAsk(t, s, "connect", 100, "", ref, ""); err != nil {
			t.Fatal(err)
		}
		a.expect("vm.usb 1-1")
		a.run(proto.VMRunning, "1-1")
		until(t, "not connected", func() bool { return usedOn(s, "1-1") == "100|" })
		if err := usbAsk(t, s, "disconnect", 100, "", ref, ""); err != nil {
			t.Fatal(err)
		}
		a.expect("vm.usb 1-1")
		a.run(proto.VMRunning)
		until(t, "still connected", func() bool { return usedOn(s, "1-1") == "" })
		time.Sleep(60 * time.Millisecond)
		for len(a.got) > 0 { // taken back twice does no harm
			<-a.got
		}
	}
}

func TestConnectUSBProfile(t *testing.T) {
	s, url := usbServer(t)
	usbClient(t, s, url, uuidA, macA, serialPort)
	b := usbClient(t, s, url, "", macB)
	ref := refTo(100, serialPort)
	s.store.Update(func(st *State) error {
		c := st.client(101)
		c.VMs = append(c.VMs, &ClientVM{ID: "p1", Name: "Lab", Profile: true})
		return nil
	})
	refused(t, usbAsk(t, s, "connect", 101, "p1", ref, `,"keep":true`), "profile")
	s.store.Update(func(st *State) error { st.client(101).others()[0].Config.USB = []proto.USBRef{ref}; return nil })
	refused(t, usbAsk(t, s, "disconnect", 101, "p1", ref, ""), "Remove it there")
	b.quiet()
}
