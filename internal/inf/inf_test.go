package inf

import (
	"encoding/binary"
	"testing"
	"unicode/utf16"
)

const sample = `; a driver
[Version]
Signature="$WINDOWS NT$"
Class=SCSIAdapter
Provider=%VENDOR% ; the maker
DriverVer = 7/2/2026,100.1.2.3
[Manufacturer]
%VENDOR% = Storage, NTamd64.10.0...22000, NTarm64
[Storage.NTamd64.10.0...22000]
%Dev.Desc% = inst, PCI\VEN_8086&DEV_A77F&CC_0104
%Other% = inst, PCI\VEN_8086&DEV_9a0b&CC_0104, PCI\VEN_1AF4&DEV_1001
[Strings]
VENDOR = "Ma;ker"
Dev.Desc = "RST VMD Controller"
`

func TestParse(t *testing.T) {
	u := utf16.Encode([]rune("\ufeff" + sample))
	wide := make([]byte, 2*len(u))
	for i, x := range u {
		binary.LittleEndian.PutUint16(wide[2*i:], x)
	}
	for _, b := range [][]byte{[]byte(sample), wide} {
		d := Parse(b)
		if d == nil || d.Name != "RST VMD Controller" || d.Provider != "Ma;ker" || d.Version != "100.1.2.3" || d.Date != "2026-07-02" ||
			!d.X64() || !d.Storage() || len(d.IntelIDs) != 2 || d.IntelIDs[0] != "a77f" {
			t.Fatalf("%+v", d)
		}
	}
	if d := Parse([]byte("[Version]\nClass=Net\n[Manufacturer]\n\"Old\" = X\n[X]\n\"Card\"=a,PCI\\VEN_1\n")); d == nil || d.X64() || d.Name != "Card" {
		t.Errorf("%+v", d)
	}
	for _, b := range []string{"", "[autorun]\nopen=setup.exe", "\xff\xfe\x00", "[Manufacturer]"} {
		if d := Parse([]byte(b)); d != nil {
			t.Errorf("%q: %+v", b, d)
		}
	}
}
