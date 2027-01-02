package netflow

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// packet makes an IPv4 frame with n bytes behind the head of TCP or UDP.
func packet(vlan int, proto byte, sport, dport uint16, flags byte, n int) []byte {
	b := make([]byte, 12)
	if vlan > 0 {
		b = u16(b, 0x8100, vlan)
	}
	b = u16(b, 0x800)
	ip := make([]byte, 20)
	h := 8
	if proto == 6 {
		h = 20
	}
	ip[0], ip[1], ip[8], ip[9] = 0x45, 0x20, 64, proto
	binary.BigEndian.PutUint16(ip[2:], uint16(20+h+n))
	copy(ip[12:], []byte{10, 0, 0, 1, 10, 0, 0, 2})
	l4 := make([]byte, h+n)
	binary.BigEndian.PutUint16(l4, sport)
	binary.BigEndian.PutUint16(l4[2:], dport)
	if proto == 6 {
		l4[13] = flags
	}
	return append(append(b, ip...), l4...)
}

func TestTable(t *testing.T) {
	x := newTable(3, 1)
	at := int64(1e18)
	add := func(b []byte, size int, ns int64) { x.frame(b, max(size, len(b)), at+ns, 0, false, nil) }
	add(packet(7, 6, 1000, 443, 2, 0), 64, 0) // filled up to 64 bytes on the wire
	add(packet(7, 6, 1000, 443, 0x18, 100), 0, 1e9)
	add(packet(0, 6, 1000, 443, 0x10, 2896), 0, 1e9) // two in one
	add(packet(0, 17, 53, 999, 0, 20), 0, 1e9)
	add([]byte{1, 2, 3}, 0, 0)
	if len(x.flows) != 3 || x.packets != 5 {
		t.Fatal(x.flows)
	}
	for k, f := range x.flows {
		want := flow{first: (at + 1e9) / 1e6, last: (at + 1e9) / 1e6, packets: 1, bytes: 48}
		switch {
		case k.vlan == 7:
			want = flow{first: at / 1e6, last: (at + 1e9) / 1e6, packets: 2, bytes: 180, flags: 0x1a}
		case k.proto == 6:
			want.packets, want.bytes, want.flags = 2, 2896+40+52, 0x10
		}
		if *f != want || k.tos != 0x20 {
			t.Errorf("%+v: %+v, want %+v", k, *f, want)
		}
	}
	x.expire((at+10e9)/1e6, false)
	if len(x.take()) != 0 {
		t.Error("reported too early")
	}
	add(packet(7, 6, 1000, 443, 1, 0), 64, 11e9)
	if x.expire((at+14e9)/1e6, false); len(x.take()) != 1 {
		t.Error("the end of a connection was not noticed")
	}
	if x.expire((at+17e9)/1e6, false); len(x.take()) != 2 || len(x.flows) != 0 {
		t.Error("silent flows stay")
	}

	x = newTable(3, 10)
	for range 100 {
		add(packet(0, 17, 1, 2, 0, 20), 0, 0)
	}
	for _, f := range x.flows {
		if f.packets != 10 {
			t.Error(f.packets, "of 100 with a sampling of 10")
		}
	}
}

// The real thing: traffic on the loopback adapter, and nfdump reads what comes out.
func TestWithNfdump(t *testing.T) {
	if _, err := exec.LookPath("nfcapd"); err != nil || os.Getuid() != 0 {
		t.Skip("needs nfdump and root")
	}
	for i, v := range []int{proto.FlowV5, proto.FlowV9, proto.FlowIPFIX} {
		t.Run(fmt.Sprint("v", v), func(t *testing.T) {
			t.Parallel()
			dir, port := t.TempDir(), fmt.Sprint(29950+i)
			c := exec.Command("nfcapd", "-w", dir, "-p", port, "-b", "127.0.0.1")
			var log strings.Builder
			c.Stderr = &log
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			defer c.Process.Kill()
			time.Sleep(300 * time.Millisecond)
			w := New(func(proto.FlowSource) (string, error) { return "lo", nil })
			w.Set(proto.NetFlow{Sources: []proto.FlowSource{{MAC: "x"}}, Targets: []string{"127.0.0.1:" + port, "127.0.0.1:1"}, Version: v})
			ctx, cancel := context.WithCancel(t.Context())
			ended := make(chan bool)
			go func() { w.Run(ctx); close(ended) }()
			time.Sleep(500 * time.Millisecond)
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				x, err := l.Accept()
				if err == nil {
					io.Copy(x, io.LimitReader(x, 1e6))
					x.Close()
				}
			}()
			x, err := net.Dial("tcp", l.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			go x.Write(make([]byte, 1e6))
			io.Copy(io.Discard, x)
			x.Close()
			l.Close()
			w.sources[0].mu.Lock()
			tab := w.sources[0].tab
			now := time.Now().UnixMilli()
			tab.out = append(tab.out, record{key{src: [16]byte{0xfd, 1}, dst: [16]byte{0xfd, 2}, v6: true, proto: 6, dport: 443}, flow{now - 2000, now, 1000, 2e6, 2}, 1})
			w.sources[0].mu.Unlock()
			time.Sleep(3500 * time.Millisecond)
			w.Try()
			s := w.Status()
			t.Logf("%+v", s)
			if s.Targets[0].Error != "" || s.Targets[1].Error == "" || s.Sources[0].Flows == 0 {
				t.Error("wrong status")
			}
			cancel()
			<-ended
			time.Sleep(300 * time.Millisecond)
			c.Process.Signal(os.Interrupt)
			c.Wait()
			out, err := exec.Command("nfdump", "-R", dir, "-q", "-o", "fmt:%pr %sa %da %byt %pkt %flg %in %out %td ", fmt.Sprintf("bytes > 900000 and (port %d or port 443)", l.Addr().(*net.TCPAddr).Port)).CombinedOutput()
			t.Logf("%s\n%s", out, log.String())
			if err != nil {
				t.Fatal(err)
			}
			v4, v6 := strings.Count(string(out), "127.0.0.1"), strings.Count(string(out), "fd01::")
			if v4 != 8 || (v6 == 0) != (v == proto.FlowV5) { // each way is seen going out and coming in
				t.Error("wrong flows", v4, v6)
			}
			if strings.Contains(log.String(), "Sequence Errors: 1") || !regexp.MustCompile(`Bad Packets: 0`).MatchString(log.String()) {
				t.Error("nfcapd complains")
			}
		})
	}
}
