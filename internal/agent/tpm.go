package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// The TPM of a VM. The virtual one is swtpm in a systemd unit of its own, which
// ends with QEMU. This client runs from memory, so the server keeps its contents.

// tpmFile has everything that swtpm has to remember. It replaces the file as a
// whole, so it can be read at any time.
const tpmFile = "tpm2-00.permall"

func (v *vmManager) tpmDir() string  { return v.file("tpm") }
func (v *vmManager) tpmUnit() string { return v.unit() + "-tpm" }

// startTPM prepares the TPM and returns what QEMU needs to know about it.
func (v *vmManager) startTPM(ctx context.Context, in *proto.StartVM) ([]string, error) {
	switch in.Config.TPM {
	case "":
		return nil, nil
	case proto.TPMHost:
		return hostTPM("/sys/class/tpm/tpm0", "/dev/tpm0")
	}
	dir, sock := v.tpmDir(), v.file("tpm.sock")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	v.mu.Lock()
	v.tpm, v.tpmNew = in.TPM, nil
	v.mu.Unlock()
	if len(in.TPM) > 0 {
		if err := os.WriteFile(filepath.Join(dir, tpmFile), in.TPM, 0o600); err != nil {
			return nil, err
		}
	} else if err := run(ctx, "swtpm_setup", "--tpm2", "--tpmstate", dir, "--createek", "--create-ek-cert", "--create-platform-cert", "--lock-nvram"); err != nil {
		return nil, fmt.Errorf("the virtual TPM could not be made: %w", err)
	}
	logf := v.file("tpm.log")
	os.Remove(logf)
	if err := run(ctx, "systemd-run", "--quiet", "--collect", "--unit="+v.tpmUnit(), "--description=TPM of a virtual machine",
		"-p", "StandardOutput=file:"+logf, "-p", "StandardError=file:"+logf, "-p", "OOMScoreAdjust=-500", "--",
		"swtpm", "socket", "--tpm2", "--tpmstate", "dir="+dir+",mode=0600", "--ctrl", "type=unixio,path="+sock+",mode=0600", "--terminate"); err != nil {
		return nil, fmt.Errorf("the virtual TPM did not start: %w", err)
	}
	for range 50 {
		if _, err := os.Stat(sock); err == nil {
			v.saveTPM() // a new one
			return []string{"-chardev", "socket,id=tpmc,path=" + sock, "-tpmdev", "emulator,id=tpm0,chardev=tpmc", "-device", "tpm-crb,tpmdev=tpm0"}, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil, fmt.Errorf("the virtual TPM did not start: %s", strings.TrimSpace(readFile(logf)))
}

// hostTPM hands the chip of this client to the VM. Without PPI, the VM can't ask
// its firmware to clear the chip, though it has other ways to do that.
func hostTPM(sys, dev string) ([]string, error) {
	model := ""
	switch readFile(sys + "/tpm_version_major") {
	case "2":
		model = "tpm-crb"
	case "1":
		model = "tpm-tis"
	default:
		return nil, errors.New("this client has no TPM, or it is turned off in the BIOS setup")
	}
	cancel := sys + "/device/cancel" // only TPM 1.2 has it
	if _, err := os.Stat(cancel); err != nil {
		cancel = "/dev/null"
	}
	return []string{"-tpmdev", "passthrough,id=tpm0,path=" + dev + ",cancel-path=" + cancel, "-device", model + ",tpmdev=tpm0,ppi=off"}, nil
}

func (v *vmManager) stopTPM(ctx context.Context) {
	if _, err := os.Stat(v.tpmDir()); err != nil {
		return
	}
	trace.Plain(ctx, "systemctl", "stop", v.tpmUnit()+".service").Run()
	os.Remove(v.file("tpm.sock"))
	os.RemoveAll(v.tpmDir())
}

// saveTPM queues the contents of the virtual TPM for the server when they changed.
func (v *vmManager) saveTPM() {
	b, err := os.ReadFile(filepath.Join(v.tpmDir(), tpmFile))
	if err != nil || len(b) == 0 {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if !bytes.Equal(b, v.tpm) {
		v.tpm, v.tpmNew = b, b
		v.notify()
	}
}

// sendTPM queues them for a new connection. The server knows what it has already.
func (v *vmManager) sendTPM() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.q != nil && v.tpmNew == nil && v.cfg != nil && v.cfg.TPM == proto.TPMVirtual {
		v.tpmNew = v.tpm
	}
}
