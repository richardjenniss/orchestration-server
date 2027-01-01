package agent

import (
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestParseVHCI(t *testing.T) {
	l := parseVHCI(`hub port sta spd dev      sockfd local_busid
hs  0000 004 000 00000000 000000 0-0
hs  0001 006 003 00010003 000012 5-2
hs  0002 005 003 00010004 000013 0-0
ss  0008 004 000 00000000 000000 0-0
`)
	want := []vhciPort{{num: 0, free: true}, {num: 1, device: "5-2"}, {num: 2}, {num: 8, super: true, free: true}}
	if len(l) != len(want) {
		t.Fatalf("%+v", l)
	}
	for i := range want {
		if l[i] != want[i] {
			t.Errorf("%+v, want %+v", l[i], want[i])
		}
	}
}

func TestUSBSpeed(t *testing.T) {
	for s, want := range map[string]int{"1.5": 1, "12": 2, "480": 3, "5000": 5, "10000": 5, "20000": 5, "": 0, "x": 0} {
		if got := usbSpeed(s); got != want {
			t.Errorf("%q: %d", s, got)
		}
	}
}

// A pipe stands for the printer: it also takes only so much at a time.
func TestPrintTo(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Dup(int(w.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	unix.SetNonblock(fd, true)
	w.Close()
	here, there := net.Pipe()
	done := make(chan struct{})
	go func() { printTo(fd, there); close(done) }()
	page := strings.Repeat("0123456789", 30_000) // more than a pipe holds
	go func() {
		for i := 0; i < len(page); i += 30_000 {
			proto.WriteFrame(here, proto.FrameData, []byte(page[i:min(i+30_000, len(page))]))
		}
		proto.WriteFrame(here, proto.FrameEnd, nil)
	}()
	got := make(chan string)
	go func() {
		time.Sleep(50 * time.Millisecond)
		b := make([]byte, 0, len(page))
		buf := make([]byte, 64<<10)
		for len(b) < len(page) {
			n, err := r.Read(buf)
			if b = append(b, buf[:n]...); err != nil {
				break
			}
		}
		got <- string(b)
	}()
	here.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		kind, b, err := proto.ReadFrame(here)
		if err != nil {
			t.Fatal(err)
		}
		if kind == proto.FrameEnd {
			if len(b) > 0 {
				t.Errorf("%s", b)
			}
			break
		}
	}
	if <-got != page {
		t.Error("the page did not arrive as it was sent")
	}
	here.Close()
	<-done
	r.Close()
}
