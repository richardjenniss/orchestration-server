package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestSecureBootArgs(t *testing.T) {
	c := &proto.VMConfig{Firmware: "uefi", SecureBoot: true}
	a := strings.Join(qemuArgs(c, nil, "/run/orch", true, (&vmManager{}).tap), " ")
	for _, want := range []string{"q35,accel=kvm,smm=on", "OVMF_CODE_4M.secboot.fd", "driver=cfi.pflash01,property=secure,value=on"} {
		if !strings.Contains(a, want) {
			t.Errorf("no %s in %s", want, a)
		}
	}
	c.SecureBoot = false
	if a = strings.Join(qemuArgs(c, nil, "/run/orch", true, (&vmManager{}).tap), " "); strings.Contains(a, "smm") || !strings.Contains(a, "OVMF_CODE_4M.fd") {
		t.Error(a)
	}
}

func TestHostTPM(t *testing.T) {
	sys := t.TempDir()
	if _, err := hostTPM(sys, "/dev/tpm0"); err == nil {
		t.Error("no TPM, and no error")
	}
	for v, want := range map[string]string{"2": "tpm-crb,", "1": "tpm-tis,"} {
		os.WriteFile(filepath.Join(sys, "tpm_version_major"), []byte(v+"\n"), 0o644)
		a, err := hostTPM(sys, "/dev/tpm0")
		if err != nil || !strings.HasPrefix(a[3], want) || !strings.Contains(a[1], "cancel-path=/dev/null") {
			t.Error(a, err)
		}
	}
}

func TestSilentVLAN(t *testing.T) {
	at := time.Now()
	later := at.Add(time.Minute)
	var w netWatch
	if w.silent(100, 7, at) || w.silent(103, 7, later) || !w.silent(110, 7, later) {
		t.Error("nothing came back after 10 packets")
	}
	if w.silent(200, 8, later) || w.silent(900, 8, later.Add(time.Hour)) {
		t.Error("it had an answer")
	}
}
