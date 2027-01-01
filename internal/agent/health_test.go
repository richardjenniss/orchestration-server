package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestParseFwupd(t *testing.T) {
	h := &proto.Health{}
	err := parseFwupd([]byte(`Loading…
{"SecurityAttributes":[{"AppstreamId":"org.fwupd.hsi.Spi.Ble","HsiLevel":2,"HsiResult":"not-enabled","HsiResultSuccess":"enabled","Name":"SPI lock","Uri":"https://x/","Flags":["action-contact-oem"]}],
"Devices":[{"Name":"System Firmware","DeviceId":"ab","Guid":["11"],"Version":"1.2","VersionRaw":258,"VersionFormat":"pair","Flags":["internal","updatable"]},{"Name":"no version","DeviceId":"cd","Guid":["12"]}]}`), h)
	if err != nil || len(h.Security) != 1 || h.Security[0].ID != "Spi.Ble" || h.Security[0].Result != "not-enabled" || len(h.Devices) != 1 || !h.Devices[0].Updatable || h.Devices[0].Raw != 258 {
		t.Fatalf("%v %+v", err, h)
	}
	if parseFwupd([]byte("failed"), h) == nil {
		t.Error("accepted nonsense")
	}
	l := hwidRE.FindAllSubmatch([]byte("Hardware IDs\n------------\n{6de5d951-d755-576b-bd09-c5cf66b27234}   <- Manufacturer\n4c8ba0b4-1111-5222-8333-944444444444 <- x\n"), -1)
	if len(l) != 2 || string(l[0][1]) != "6de5d951-d755-576b-bd09-c5cf66b27234" {
		t.Errorf("%q", l)
	}
}

func TestSensorsAndFlaws(t *testing.T) {
	d := t.TempDir()
	put := func(n, v string) {
		os.MkdirAll(filepath.Dir(filepath.Join(d, n)), 0o755)
		os.WriteFile(filepath.Join(d, n), []byte(v+"\n"), 0o644)
	}
	put("hwmon0/name", "coretemp")
	put("hwmon0/temp1_input", "101000")
	put("hwmon0/temp1_crit", "100000")
	put("hwmon0/temp1_label", "Package id 0")
	put("hwmon0/temp2_input", "50000")
	put("hwmon0/temp2_crit", "100000")
	put("hwmon1/temp1_input", "30000") // a limit of zero is none
	put("hwmon1/temp1_max", "0")
	if l := hotSensors(d); len(l) != 1 || !strings.HasPrefix(l[0], "coretemp Package id 0: 101") {
		t.Errorf("%q", l)
	}
	put("cpu/mds", "Vulnerable: Clear CPU buffers attempted, no microcode")
	put("cpu/meltdown", "Not affected")
	put("cpu/spectre_v1", "Mitigation: usercopy")
	if open, safe := cpuFlaws(d + "/cpu"); len(open) != 1 || safe != 2 || !strings.HasPrefix(open[0], "mds: ") {
		t.Errorf("%q %d", open, safe)
	}
}
