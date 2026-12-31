package agent

import (
	"encoding/binary"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestParseMemory(t *testing.T) {
	m := parseMemory("# dmidecode 3.6\n\nHandle 0x0011, DMI type 17, 92 bytes\nMemory Device\n\tSize: 16 GB\n\tLocator: DIMM_A1\n\tType: DDR4\n\tSpeed: 3200 MT/s\n\tManufacturer: Kingston\n\tPart Number: KF3200\n\tConfigured Memory Speed: 2666 MT/s\n\n" +
		"Handle 0x0012, DMI type 17, 92 bytes\nMemory Device\n\tSize: No Module Installed\n\tLocator: DIMM_A2\n\tType: Unknown\n")
	if len(m) != 2 || m[0].SizeBytes != 16<<30 || m[0].SpeedMT != 2666 || m[0].Maker != "Kingston" || m[1].SizeBytes != 0 || m[1].Slot != "DIMM_A2" {
		t.Errorf("%+v", m)
	}
}

func TestHardwareEvent(t *testing.T) {
	ev := func(props ...string) []byte {
		b := make([]byte, 40)
		copy(b, "libudev\x00")
		binary.BigEndian.PutUint32(b[8:], 0xfeedcafe)
		binary.NativeEndian.PutUint32(b[16:], 40)
		return append(b, strings.Join(props, "\x00")...)
	}
	for want, l := range map[bool][][]byte{
		true:  {ev("ACTION=add", "DEVPATH=/devices/pci0/usb1/1-1", "SUBSYSTEM=usb"), ev("ACTION=change", "DEVPATH=/devices/pci0/block/sdb", "SUBSYSTEM=block")},
		false: {ev("ACTION=add", "DEVPATH=/devices/virtual/block/loop3", "SUBSYSTEM=block"), ev("ACTION=bind", "DEVPATH=/devices/pci0/usb1/1-1", "SUBSYSTEM=usb"), []byte("add@/devices/x"), nil},
	} {
		for _, b := range l {
			if hardwareEvent(b) != want {
				t.Errorf("%q: want %v", b, want)
			}
		}
	}
}

func TestJudgeDrive(t *testing.T) {
	judge := func(s string) smart {
		var j smartJSON
		if err := json.Unmarshal([]byte(s), &j); err != nil {
			t.Fatal(err)
		}
		return j.judge()
	}
	if r := judge(`{}`); r.known || r.failed != "" {
		t.Errorf("no report: %+v", r)
	}
	if r := judge(`{"smart_status":{"passed":false}}`); r.failed == "" {
		t.Error("a failing drive passed")
	}
	if r := judge(`{"smart_status":{"passed":true},"ata_smart_attributes":{"table":[{"id":197,"raw":{"value":8}}]}}`); !strings.Contains(r.failed, "8 unreadable") {
		t.Errorf("pending sectors: %+v", r)
	}
	if r := judge(`{"smart_status":{"passed":true},"nvme_smart_health_information_log":{"critical_warning":4}}`); r.failed == "" {
		t.Error("an NVMe warning passed")
	}
	if r := judge(`{"smart_status":{"passed":true},"power_on_time":{"hours":12},"ata_smart_data":{"capabilities":{"self_tests_supported":true}}}`); r.failed != "" || !r.test || !strings.Contains(r.note, "12 hours") {
		t.Errorf("good drive: %+v", r)
	}
}

func TestSplitLines(t *testing.T) {
	var got []string
	splitLines(strings.NewReader("    (1.00/100%)\r    (2.00/100%)\r\nabc\b\bx\n\nlast"), func(s string) { got = append(got, s) })
	if !slices.Equal(got, []string{"(1.00/100%)\r", "(2.00/100%)\r", "ax", "last"}) {
		t.Errorf("%q", got)
	}
}

func TestHardwareErrors(t *testing.T) {
	if first, n := hardwareErrors("mce: [Hardware Error]: Machine check events logged\nusb 1-1: new device\n"); n == 0 || first == "" {
		t.Error("a machine check was not found")
	}
	if first, n := hardwareErrors("usb 1-1: new high-speed USB device\nEXT4-fs (sda1): mounted\n"); n != 0 {
		t.Errorf("not an error: %q", first)
	}
}
