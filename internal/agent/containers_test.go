package agent

import (
	"archive/tar"
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestNeutralTar(t *testing.T) {
	var in, out bytes.Buffer
	w := tar.NewWriter(&in)
	capability := make([]byte, 24)
	capability[3] = 3
	binary.LittleEndian.PutUint32(capability[20:], 196608)
	for _, h := range []*tar.Header{
		{Name: "./bin/ping", Mode: 0o755, Uid: 196608, Gid: 196608 + 1000, Size: 3, PAXRecords: map[string]string{capXattr: string(capability)}},
		{Name: "./etc/machine-id", Mode: 0o644, Uid: 196608, Size: 0},
		{Name: "./etc/ssh/ssh_host_rsa_key", Mode: 0o600, Uid: 196608, Size: 0},
		{Name: "./odd", Mode: 0o644, Uid: 5, Size: 0},
	} {
		h.Format = tar.FormatPAX
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		w.Write(make([]byte, h.Size))
	}
	w.Close()
	if err := neutralTar(&out, &in, 196608); err != nil {
		t.Fatal(err)
	}
	var names []string
	for r := tar.NewReader(&out); ; {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
		if h.Name == "./bin/ping" {
			if c := h.PAXRecords[capXattr]; h.Uid != 0 || h.Gid != 1000 || len(c) != 20 || c[3] != 2 {
				t.Errorf("ping: %d:%d, capability %x", h.Uid, h.Gid, c)
			}
		}
		if h.Name == "./odd" && h.Uid != 0 {
			t.Errorf("odd belongs to %d", h.Uid)
		}
	}
	if s := strings.Join(names, " "); s != "./bin/ping ./odd" {
		t.Error(s)
	}
}

func TestVNCInput(t *testing.T) {
	a, b := net.Pipe()
	in := &vncInput{}
	in.size(1024, 768)
	in.connect(a)
	go func() {
		in.send([]any{obj{"type": "abs", "data": obj{"axis": "x", "value": 32767}}, obj{"type": "abs", "data": obj{"axis": "y", "value": 0}}, buttonEvent("right", true), keyEvent(0xc8, true)})
		a.Close()
	}()
	got, _ := io.ReadAll(b)
	want := []byte{5, 4, 3, 255, 0, 0, 255, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0xc8}
	if !bytes.Equal(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}

func TestTerminalFrames(t *testing.T) {
	r, w, _ := os.Pipe()
	x := &terminal{f: w}
	for _, c := range []byte{proto.TermData, 0, 5, 'h', 'e', 'l', 'l', 'o', proto.TermData, 0, 1, '!'} {
		x.Write([]byte{c})
	}
	w.Close()
	if b, _ := io.ReadAll(r); string(b) != "hello!" {
		t.Errorf("%q", b)
	}
}

func TestFront(t *testing.T) {
	m := newCTManager(newVMSet(newVMManager(t.TempDir(), "", "")), "")
	now := time.Now()
	add := func(id, state string, hidden bool, ago time.Duration) {
		m.list[id] = &container{in: proto.StartCT{ID: id, Config: proto.CTConfig{NoScreen: hidden}}, state: state, since: now.Add(-ago)}
	}
	add("old", proto.CTRunning, false, time.Hour)
	add("new", proto.CTRunning, false, time.Minute)
	add("hidden", proto.CTRunning, true, 0)
	add("failed", proto.CTStopped, false, 0)
	for _, c := range []struct {
		pick string
		vm   bool
		want string
	}{{"", false, "new"}, {"", true, frontVM}, {"old", false, "old"}, {"old", true, "old"}, {"failed", false, "new"}, {"hidden", true, frontVM}, {frontVM, false, "new"}} {
		m.pick = c.pick
		if got := m.frontNow(c.vm); got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
}

func TestSignInHidesContainers(t *testing.T) {
	m := newCTManager(newVMSet(newVMManager(t.TempDir(), "", "")), "")
	mon := &monitor{}
	m.tty, m.signing, m.hold, mon.arrange = "/dev/null", mon.signing, mon.signing, m.arrange
	m.list["a"] = &container{in: proto.StartCT{ID: "a"}, state: proto.CTRunning}
	monitorFree <- struct{}{} // so that nothing touches a real monitor
	m.arrange()
	if !m.onScreen() {
		t.Error("a container is not on the monitor")
	}
	mon.setSign(newSignIn(proto.Terminal{}))
	if m.onScreen() || m.choose("a") == nil {
		t.Error("a container takes the monitor from a remote desktop")
	}
	mon.setSign(nil)
	if !m.onScreen() {
		t.Error("the container does not come back")
	}
	m.mu.Lock()
	m.hide()
	m.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	<-monitorFree
}

func TestLXCError(t *testing.T) {
	log := "lxc-start ca1b2c3d4 20270101120000.123 ERROR    conf - conf.c:lxc_mount_rootfs:1223 - Permission denied - Failed\nlxc-start x y ERROR z - a.c:f:1 - later"
	if s := lxcError(log, io.EOF); s != "Permission denied - Failed" {
		t.Error(s)
	}
	if s := lxcError("", io.EOF); s != "EOF" {
		t.Error(s)
	}
}

func TestListens(t *testing.T) {
	list := "Num       RefCount Protocol Flags    Type St Inode Path\n" +
		"0000000000000000: 00000003 00000000 00000000 0001 03 19251 /run/orch-desktop/old\n" +
		"0000000000000000: 00000002 00000000 00010000 0001 01 19252 /run/orch-desktop/vnc\n"
	if !listens(list, "/run/orch-desktop/vnc") || listens(list, "/run/orch-desktop/old") || listens("", "/x") {
		t.Error("wrong answer")
	}
}
