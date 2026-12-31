package agent

import (
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestHardwareRecord(t *testing.T) {
	h := hardwareFrom(parseDMI(`# dmidecode 3.6
Handle 0x0000, DMI type 0, 26 bytes
BIOS Information
	Vendor: Dell Inc.
	Version: 1.2.3
	Release Date: 05/31/2024

Handle 0x0100, DMI type 1, 27 bytes
System Information
	Manufacturer: Dell Inc.
	Product Name: OptiPlex 7090
	Serial Number: To be filled by O.E.M.
	UUID: 4c4c4544-0042-3510-8052-b4c04f4d5232

Handle 0x0300, DMI type 3, 22 bytes
Chassis Information
	Type: Desktop
	Serial Number: ABC123

Handle 0x0400, DMI type 4, 48 bytes
Processor Information
	Manufacturer: Intel
	Version: Intel(R) Core(TM) i7-10700
	Max Speed: 4800 MHz
	Status: Populated, Enabled
	Core Count: 8
	Thread Count: 16

Handle 0x1100, DMI type 17, 92 bytes
Memory Device
	Size: 16 GB
	Form Factor: DIMM
	Locator: DIMM1
	Type: DDR4
	Speed: 3200 MT/s
	Configured Memory Speed: 2933 MT/s
	Serial Number: 1234ABCD

Handle 0x1101, DMI type 17, 92 bytes
Memory Device
	Size: No Module Installed
	Locator: DIMM2
`))
	if h.Serial != "ABC123" || h.Model != "OptiPlex 7090" || h.BIOS.Date != "2024-05-31" || h.Chassis != "Desktop" {
		t.Errorf("%+v", h)
	}
	if len(h.CPUs) != 1 || h.CPUs[0].Cores != 8 || h.CPUs[0].Threads != 16 {
		t.Errorf("%+v", h.CPUs)
	}
	if len(h.Memory) != 1 || h.Memory[0] != (proto.HWMemory{MiB: 16384, Type: "DDR4", Form: "DIMM", MTs: 2933, Serial: "1234ABCD", Slot: "DIMM1"}) {
		t.Errorf("%+v", h.Memory)
	}
	addCards(&h, "Slot:\t00:02.0\nClass:\tVGA compatible controller\nVendor:\tIntel Corporation\nDevice:\tUHD Graphics 630\n\nSlot:\t00:1f.3\nClass:\tAudio device\nVendor:\tIntel Corporation\nDevice:\tHD Audio\n\nSlot:\t00:17.0\nClass:\tSATA controller\nVendor:\tIntel Corporation\nDevice:\tAHCI\n")
	if len(h.GPUs) != 1 || len(h.Sound) != 1 || len(h.Controllers) != 1 || h.GPUs[0].Name != "UHD Graphics 630" {
		t.Errorf("%+v", h)
	}
}

func TestOwnDrives(t *testing.T) {
	l := ownDrives([]byte(`{"blockdevices":[
		{"name":"/dev/sda","type":"disk","size":512110190592,"model":"Samsung SSD","serial":"S1","tran":"sata","rota":false,"children":[{"name":"/dev/sda1","type":"part","size":104857600,"fstype":"ntfs"}]},
		{"name":"/dev/sdb","type":"disk","size":16000000000,"tran":"usb"},
		{"name":"/dev/sdc","type":"disk","size":16000000000,"tran":"sata","children":[{"name":"/dev/sdc1","type":"part","size":1,"label":"ORCH-IPXE"}]},
		{"name":"/dev/zram0","type":"disk","size":1000},{"name":"/dev/loop0","type":"loop","size":1000},{"name":"/dev/sdd","type":"disk","size":0}]}`))
	if len(l) != 1 || l[0].Path != "/dev/sda" || len(l[0].Children) != 1 {
		t.Fatalf("%+v", l)
	}
	if d := recordDisks(l)[0]; d.Kind != "SSD" || d.Bus != "SATA" || d.MiB != 488386 || d.Name != "sda" {
		t.Errorf("%+v", d)
	}
}

func TestBitLockerKeyForm(t *testing.T) {
	const want = "235818-357951-253979-013365-241120-245575-342914-591910"
	for in, out := range map[string]string{want: want, " 235818357951253979013365241120245575342914591910\n": want, " a password ": "a password"} {
		if got := bitlockerKey(in); got != out {
			t.Errorf("%q: %q", in, got)
		}
	}
}
