package agent

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/thumb"
)

func TestScreenPicture(t *testing.T) {
	vm := &vmManager{dir: t.TempDir()}
	set := newVMSet(vm)
	a := &Agent{vm: vm, vms: set, ct: newCTManager(set, "")}
	ask := func() (*proto.ScreenPicture, error) {
		b, err := a.screenPicture(json.RawMessage(`{"width":320}`))
		if err != nil {
			return nil, err
		}
		var p proto.ScreenPicture
		return &p, json.Unmarshal(b, &p)
	}
	if _, err := ask(); err == nil {
		t.Error("a picture without a VM")
	}
	if _, err := exec.LookPath("qemu-system-x86_64"); err != nil {
		t.Skip("QEMU is not installed")
	}
	sock := filepath.Join(a.vm.dir, "q")
	cmd := exec.Command("qemu-system-x86_64", "-display", "none", "-vga", "std", "-m", "32", "-net", "none", "-qmp", "unix:"+sock+",server=on,wait=off")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	var err error
	for range 50 {
		if a.vm.q, err = dialQMP(sock, func(string) {}); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	p, err := ask()
	if err != nil {
		t.Fatal(err)
	}
	if err := thumb.Check(p.JPEG); err != nil {
		t.Error(err)
	}
	a.vm.st.State, a.vm.unlock = proto.VMRunning, &proto.Unlock{State: proto.UnlockTyping}
	if p, err := ask(); err != nil || p.JPEG != nil || p.Note == "" {
		t.Error("the digits of a BitLocker key could be seen")
	}
}
