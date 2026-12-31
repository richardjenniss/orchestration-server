package agent

import "testing"

func TestParseBootEntries(t *testing.T) {
	l := parseBootEntries("BootCurrent: 0002\nBootOrder: 0002,0000,0001,0006\n" +
		"Boot0000* Windows Boot Manager\tHD(1,GPT,0A1B2C3D-0000-1111-2222-0123456789ab,0x800,0x82000)/\\EFI\\Microsoft\\Boot\\bootmgfw.efi57494e444f5753\n" +
		"      dp: 04 01 2a 00\n" +
		"Boot0001* ubuntu\tHD(1,MBR,0x1a2b3c4d,0x800,0x100000)/File(\\EFI\\ubuntu\\shimx64.efi)\n" +
		"Boot0002* UEFI: PXE IPv4\tPciRoot(0x0)/Pci(0x3,0x0)/MAC(525400123456,1)/IPv4(0.0.0.0,0,DHCP,0.0.0.0,0.0.0.0,0.0.0.0)\n" +
		"Boot0005  old\tHD(1,GPT,0a1b2c3d-0000-1111-2222-0123456789ab,0x800,0x82000)/\\EFI\\old\\x.efi\n" +
		"Boot0006* UEFI Shell\tFvVol(7cb8bdc9)/FvFile(7c04a583)\n")
	if len(l) != 2 || l[0].Name != "Windows Boot Manager" || l[0].File != `\EFI\Microsoft\Boot\bootmgfw.efi` || l[0].Partition != "0a1b2c3d-0000-1111-2222-0123456789ab" {
		t.Fatalf("%+v", l)
	}
	if l[1].Partition != "1a2b3c4d-01" || l[1].File != `\EFI\ubuntu\shimx64.efi` {
		t.Errorf("%+v", l[1])
	}
}
