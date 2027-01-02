package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestBareDevices(t *testing.T) {
	sys := t.TempDir()
	put := func(dir string, files map[string]string) {
		os.MkdirAll(filepath.Join(sys, "bus", dir), 0o755)
		for n, v := range files {
			os.WriteFile(filepath.Join(sys, "bus", dir, n), []byte(v+"\n"), 0o644)
		}
	}
	const wifi = "pci:v00008086d00002723sv00008086sd00000084bc02sc80i00"
	put("pci/devices/0000:02:00.0", map[string]string{"class": "0x028000", "vendor": "0x8086", "device": "0x2723", "modalias": wifi})
	put("pci/devices/0000:05:00.0", map[string]string{"class": "0x030000", "vendor": "0x1002", "device": "0x1681", "modalias": "pci:v00001002d00001681sv0sd0bc03sc00i00"})
	put("pci/devices/0000:00:18.0", map[string]string{"class": "0x060000", "vendor": "0x1022", "device": "0x1679"})
	put("usb/devices/1-2/1-2:1.0", map[string]string{"modalias": "usb:v046Dp0825d0012dcEFdsc02dp01ic0Eisc01ip00in00"})
	l := bareDevices(sys, []proto.Device{
		{Bus: "pci", ID: "0000:02:00.0", Name: "Wi-Fi 6 AX200"}, {Bus: "pci", ID: "0000:05:00.0", Name: "Radeon 680M"}, {Bus: "pci", ID: "0000:00:18.0", Class: "Host bridge"},
		{Bus: "pci", ID: "0000:03:00.0", Driver: "r8169"}, {Bus: "usb", ID: "1-2", Kind: "046d:0825"}, {Bus: "usb", ID: "1-3", Class: "Hub"}, {Bus: "other", ID: "tpm0"}})
	if len(l) != 3 || l[0].Windows != `PCI\VEN_8086&DEV_2723` || l[0].display || !l[1].display || l[1].vendor != "0x1002" || l[2].Windows != `USB\VID_046D&PID_0825` || len(l[2].aliases) != 1 {
		t.Fatalf("%+v", l)
	}
	list := "alias pci:v000014E4d*sv*sd*bc02sc80i* brcmfmac\nalias pci:v00008086d00002723sv*sd*bc*sc*i* iwlwifi\nalias usb:v*p*d*dc*dsc*dp*ic0Eisc01ip00in* uvcvideo\n"
	for i, want := range []string{"iwlwifi", "", "uvcvideo"} {
		if m := leftOut(list, l[i].aliases); m != want {
			t.Errorf("%s: %q", l[i].Name, m)
		}
	}
	if s := leftOutDetail(&l[2], "uvcvideo"); !strings.Contains(s, "VM can use") {
		t.Error(s)
	}
	if l[0].driver() != "" {
		t.Error("a driver out of nowhere")
	}
	os.Symlink("../../drivers/iwlwifi", filepath.Join(l[0].dir, "driver"))
	os.Symlink("../../../drivers/uvcvideo", filepath.Join(l[2].dir, "1-2:1.0", "driver"))
	if l[0].driver() != "iwlwifi" || l[2].driver() != "uvcvideo" {
		t.Error(l[0].driver(), l[2].driver())
	}
	l[0].settle(t.Context(), "iwlwifi", "")
	if l[0].State != proto.DriverLoaded {
		t.Error(l[0].DriverFound)
	}
}
