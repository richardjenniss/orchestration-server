package agent

import (
	"context"
	"encoding/binary"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestKeyReader(t *testing.T) {
	event := func(kind, code uint16, val uint32) []byte {
		b := make([]byte, 16)
		b = binary.NativeEndian.AppendUint16(b, kind)
		b = binary.NativeEndian.AppendUint16(b, code)
		return binary.NativeEndian.AppendUint32(b, val)
	}
	// 0 1 A, number pad 7, a repeat of it and the release, then Enter.
	l := keyPresses(slices.Concat(event(1, 11, 1), event(0, 0, 0), event(1, 2, 1), event(1, 30, 1), event(1, 71, 1), event(1, 71, 2), event(1, 71, 0), event(1, 28, 1)))
	var r typed
	for i, c := range l {
		s, done := r.key(c)
		if done != (i == len(l)-1) || done && s != "01A7" {
			t.Errorf("key %d: %q %v", i, s, done)
		}
	}
	if s, done := r.key(28); done {
		t.Errorf("Enter alone gives %q", s)
	}
}

func TestSensorLines(t *testing.T) {
	var got []string
	sensorLines(strings.NewReader("door open\r\n\x020A00C2F1D3EA\x03\x02\n  21.5 \x00\xff\nrest"), func(s string) { got = append(got, s) })
	if !slices.Equal(got, []string{"door open", "0A00C2F1D3EA", "21.5"}) {
		t.Errorf("%q", got)
	}
}

func TestSerialPort(t *testing.T) {
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skip(err)
	}
	defer m.Close()
	n, err := unix.IoctlGetInt(int(m.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Skip(err)
	}
	unix.IoctlSetPointerInt(int(m.Fd()), unix.TIOCSPTLCK, 0)
	s, err := os.OpenFile("/dev/pts/"+strconv.Itoa(n), os.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Skip(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	up, got, end := make(chan bool, 1), make(chan proto.SensorEvent, 5), make(chan error, 1)
	go func() {
		end <- serialPort(ctx, s, proto.USBSensor{Mode: proto.SensorSerial, Baud: 115200}, func() { up <- true }, func(e proto.SensorEvent) { got <- e })
	}()
	<-up
	m.WriteString("motion\r\n")
	select {
	case e := <-got:
		if e.What != proto.SensorText || e.Text != "motion" {
			t.Error(e)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("nothing arrived")
	}
	cancel()
	select {
	case <-end:
	case <-time.After(3 * time.Second):
		t.Fatal("it does not stop")
	}
}

func TestSensorQueue(t *testing.T) {
	s := NewSensors(nil)
	for i := range maxSensorWait + 3 {
		s.put(proto.SensorEvent{ID: "a", What: proto.SensorText, Text: strconv.Itoa(i)})
	}
	e, done, _ := s.Next(context.Background())
	if e.Text != "3" { // the oldest ones went
		t.Error(e)
	}
	done(false)
	if e, _, _ = s.Next(context.Background()); e.Text != "3" {
		t.Error("an event that did not arrive is lost:", e)
	}
	if s.Set([]proto.USBSensor{{ID: "a", Port: "1-1"}, {ID: "b", Port: "1-1"}}) == nil {
		t.Error("one port for two sensors")
	}
	if s.Set([]proto.USBSensor{{ID: "a", Port: "9-9", Kind: "1:1", Mode: proto.SensorReader}}) != nil || !s.hasPort("9-9") {
		t.Error("the sensor is not there")
	}
	time.Sleep(50 * time.Millisecond)
	if l := s.Status(); len(l) != 1 || l[0].Error == "" {
		t.Error(l)
	}
	s.Set(nil)
	if s.hasPort("9-9") || len(s.Status()) != 0 {
		t.Error("the sensor is still there")
	}
}

func (s *Sensors) hasPort(p string) bool { _, ok := sensorPorts.Load(p); return ok }
