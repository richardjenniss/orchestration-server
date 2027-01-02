package agent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestVMSet(t *testing.T) {
	s := newVMSet(newVMManager(t.TempDir(), "", ""))
	a, err := s.get("p0000000a")
	if err != nil || a.tap(3) != "otp0000000an3" || len(a.tap(7)) > 15 || a.unit() != "orch-vm-p0000000a" || s.first.unit() != "orch-vm" || s.first.tap(1) != "orchtap1" {
		t.Fatal(err, a.tap(3), a.unit(), s.first.unit())
	}
	if x, _ := s.get(proto.InstallVM); x != s.first {
		t.Error("an installation has no manager")
	}
	if x, _ := s.get("p0000000a"); x != a {
		t.Error("a second manager for the same VM")
	}
	for _, bad := range []string{"../../etc", "p1", "P0000000a", "p0000000a/x"} {
		if _, err := s.get(bad); err == nil {
			t.Error("accepted", bad)
		}
	}
	b, _ := s.get("v0000000b")
	run := func(v *vmManager, ago time.Duration) {
		v.q, v.since = &qmp{}, time.Now().Add(-ago)
		v.st.State, v.cfg = proto.VMRunning, &proto.VMConfig{Disks: []proto.VMDisk{{Kind: proto.DiskDrive, Path: "/dev/" + v.vmID}, {Kind: proto.DiskLocal, Path: "/dev/files", File: v.vmID + ".qcow2"}}}
	}
	if s.onMonitor() != nil || s.off() != nil {
		t.Error("nothing runs yet")
	}
	run(a, time.Minute)
	run(b, time.Hour)
	if l := s.running(); len(l) != 2 || l[0] != b || s.off() == nil {
		t.Error("the order of the running VMs")
	}
	if s.onMonitor() != nil || b.front() {
		t.Error("a VM that is not displayed locally is on the monitor")
	}
	s.setMonitor("p0000000a")
	if s.onMonitor() != a || b.front() {
		t.Error("the chosen one is not on the monitor")
	}
	s.setMonitor("v00000009")
	if s.onMonitor() != nil {
		t.Error("another VM in place of one that does not run")
	}
	var st proto.Status
	s.first.lastError = "no disk"
	s.fill(&st)
	if st.VM.VMID != "v0000000b" || len(st.VMs) != 3 || len(st.Running()) != 2 || st.VMs[0].LastError != "no disk" {
		t.Errorf("%+v", st)
	}
	start := func(several bool, dev string) string {
		if err := s.start(t.Context(), &proto.StartVM{VMID: "v0000000c", Several: several, Config: proto.VMConfig{Disks: []proto.VMDisk{{ID: "disk0", Kind: proto.DiskDrive, Path: dev}}}}); err != nil {
			return err.Error()
		}
		return ""
	}
	if e := start(false, "/dev/x"); !strings.Contains(e, "another VM is running") {
		t.Error(e)
	}
	if e := start(true, "/dev/p0000000a"); !strings.Contains(e, "has the drive") {
		t.Error(e)
	}
	if e := start(true, "/dev/files"); !strings.Contains(e, "has the drive") {
		t.Error("a drive with the disk file of another VM:", e)
	}
	if err := s.start(t.Context(), &proto.StartVM{VMID: "v0000000c", Several: true, Config: proto.VMConfig{Disks: []proto.VMDisk{{ID: "disk0", Kind: proto.DiskLocal, Path: "/dev/files", File: "P0000000a.qcow2"}}}}); err == nil || !strings.Contains(err.Error(), "has the disk file") {
		t.Error(err)
	}
}

func TestMonitors(t *testing.T) {
	dir := t.TempDir()
	put := func(port, status, modes string, edid []byte) {
		d := filepath.Join(dir, "card0-"+port)
		os.Mkdir(d, 0o755)
		os.WriteFile(d+"/status", []byte(status+"\n"), 0o600)
		os.WriteFile(d+"/modes", []byte(modes), 0o600)
		os.WriteFile(d+"/edid", edid, 0o600)
	}
	put("Writeback-1", "unknown", "", nil)
	put("Unknown-1", "connected", "1024x768\n", nil)
	if l := monitorsIn(dir, ""); len(l) != 0 {
		t.Error(l)
	}
	edid := make([]byte, 128)
	copy(edid, "\x00\xff\xff\xff\xff\xff\xff\x00\x10\xac") // DEL
	copy(edid[72:], "\x00\x00\x00\xfc\x00DELL U2419H\n ")
	edid[21], edid[22] = 53, 30
	put("DP-1", "connected", "1920x1080\n1280x720\n", edid)
	put("DP-2", "disconnected", "", nil)
	put("HDMI-A-1", "connected", "3840x2160\n1920x1080\n", []byte("broken"))
	l := monitorsIn(dir, "")
	if len(l) != 2 || l[0] != (proto.Monitor{Port: "HDMI-A-1", Width: 3840, Height: 2160}) || l[1] != (proto.Monitor{Port: "DP-1", Name: "DELL U2419H", Width: 1920, Height: 1080, Inches: 24}) {
		t.Errorf("%+v", l)
	}
}

func TestPickOutputs(t *testing.T) {
	m := func(id, crtcs uint32, w, h uint16) kmsOutput { return kmsOutput{id, crtcs, kmsMode{W: w, H: h}} }
	out, on := pickOutputs([]kmsOutput{m(1, 3, 1920, 1080), m(2, 1, 1920, 1080), m(3, 7, 1280, 1024)}, 3)
	if len(out) != 1 || on[0] != 0 { // the second could only use what the first has
		t.Error(out, on)
	}
	out, on = pickOutputs([]kmsOutput{m(1, 7, 1920, 1080), m(2, 7, 3840, 2160), m(3, 7, 3840, 2160)}, 3)
	if len(out) != 2 || out[0].id != 2 || out[1].id != 3 || on[1] != 1 {
		t.Error(out, on)
	}
}

// The kernel checks the sizes of what it gets.
func TestKMSSizes(t *testing.T) {
	if a := []uintptr{unsafe.Sizeof(kmsMode{}), unsafe.Sizeof(kmsResources{}), unsafe.Sizeof(kmsConnector{}), unsafe.Sizeof(kmsEncoder{}), unsafe.Sizeof(kmsCRTC{}),
		unsafe.Sizeof(kmsDumb{}), unsafe.Sizeof(kmsMap{}), unsafe.Sizeof(kmsFB{}), unsafe.Sizeof(kmsDirty{})}; !slices.Equal(a, []uintptr{68, 64, 80, 20, 104, 32, 16, 28, 24}) {
		t.Error(a)
	}
}
