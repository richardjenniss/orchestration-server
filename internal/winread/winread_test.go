package winread

import (
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/regf/regftest"
)

const (
	keyN   = "BCDFG-HJKMP-QRTVW-XY234-6N789" // Windows 8 and later, with an N
	keyOld = "BCDFG-HJKMP-QRTVW-XY234-67892"
)

// productID packs a key into a DigitalProductId value.
func productID(key string) []byte {
	chars, flag := strings.ReplaceAll(key, "-", ""), byte(0)
	if i := strings.IndexByte(chars, 'N'); i >= 0 {
		chars, flag = string(keyChars[i])+chars[:i]+chars[i+1:], 8
	}
	n := new(big.Int)
	for _, c := range chars {
		n.Add(n.Mul(n, big.NewInt(24)), big.NewInt(int64(strings.IndexRune(keyChars, c))))
	}
	raw := n.FillBytes(make([]byte, 15))
	slices.Reverse(raw)
	raw[14] |= flag
	return append(append(make([]byte, 52), raw...), make([]byte, 97)...)
}

func TestProductKey(t *testing.T) {
	for _, k := range []string{keyN, keyOld} {
		if got := decodeKey(productID(k)); got != k {
			t.Errorf("%s: %s", k, got)
		}
	}
	if decodeKey(nil) != "" || decodeKey(make([]byte, 164)) != "" {
		t.Error("made up a key")
	}
	l := rankKeys([]proto.ProductKey{{Key: "VK7JG-NPHTM-C97JM-9MPGT-3V66T", Source: "installed"}, {Key: keyN, Source: "firmware"}, {Key: strings.ToLower(keyN)}, {Key: "junk"}})
	if len(l) != 2 || l[0].Key != keyN || !l[1].Generic {
		t.Errorf("%+v", l)
	}
	if l := rankKeys([]proto.ProductKey{{Key: keyN, Source: "firmware"}, {Key: keyOld, Source: "registry"}}); len(l) != 2 || l[0].Source != "firmware" {
		t.Errorf("the key of the firmware is not first: %+v", l)
	}
}

func TestFirmwareKey(t *testing.T) {
	// An ACPI header of 36 bytes, then version 1, reserved, type 1, reserved, length 29, key.
	msdm := append([]byte("MSDM\x55\x00\x00\x00\x03\xaaDELL  CBX3   "), make([]byte, 12)...)
	msdm = append(msdm, 1, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 29, 0, 0, 0)
	p := filepath.Join(t.TempDir(), "MSDM")
	write(t, append(msdm, keyN...), p)
	if k := firmwareKey(p); k != keyN {
		t.Errorf("got %q", k)
	}
	if k := firmwareKey(p + "x"); k != "" {
		t.Errorf("made up %q", k)
	}
}

func write(t *testing.T, b []byte, path ...string) {
	t.Helper()
	p := filepath.Join(path...)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRead(t *testing.T) {
	type key = regftest.Key
	root := t.TempDir()
	uninstallKey := func(apps ...key) key {
		return regftest.Path([]string{"Microsoft", "Windows", "CurrentVersion"}, key{Name: "Uninstall", Keys: apps})
	}
	app := func(id, name, version string, more map[string]any) key {
		v := map[string]any{"DisplayName": name, "DisplayVersion": version}
		for k, x := range more {
			v[k] = x
		}
		return key{Name: id, Values: v}
	}
	ms := uninstallKey(app("7z", "7-Zip", "24.09", map[string]any{"InstallDate": "20250131"}), app("sys", "Hidden", "1", map[string]any{"SystemComponent": uint32(1)}),
		app("patch", "Update", "1", map[string]any{"ParentKeyName": "Office"}), key{Name: "{no-name}"})
	ms.Keys = append(ms.Keys, key{Name: "Windows NT", Keys: []key{{Name: "CurrentVersion", Values: map[string]any{
		"ProductName": "Windows 10 Pro", "CurrentBuild": "26100", "CurrentMajorVersionNumber": uint32(10), "CurrentMinorVersionNumber": uint32(0), "UBR": uint32(4061),
		"DisplayVersion": "24H2", "EditionID": "Professional", "ProductId": "00330-80000", "RegisteredOwner": "Rita", "InstallDate": uint32(1738281600), "DigitalProductId": productID(keyN)}}}})
	write(t, regftest.Build(key{Name: "R", Keys: []key{ms, {Name: "WOW6432Node", Keys: []key{uninstallKey(app("7z", "7-zip", "24.09", nil), app("npp", "Notepad++", "8.7", nil))}}}}),
		root, "WINDOWS", "system32", "Config", "SOFTWARE")
	write(t, regftest.Build(key{Name: "R", Keys: []key{{Name: "Select", Values: map[string]any{"Current": uint32(2)}}, {Name: "ControlSet002", Keys: []key{
		regftest.Path([]string{"Services", "Tcpip"}, key{Name: "Parameters", Values: map[string]any{"Hostname": "OFFICE-PC"}}),
		regftest.Path([]string{"Control", "Session Manager"}, key{Name: "Environment", Values: map[string]any{"PROCESSOR_ARCHITECTURE": "AMD64"}})}}}}),
		root, "WINDOWS", "system32", "Config", "SYSTEM")
	write(t, regftest.Build(key{Name: "R", Keys: []key{{Name: "Software", Keys: []key{uninstallKey(app("zoom", "Zoom", "6", nil))}}}}), root, "Users", "rita", "ntuser.dat")
	write(t, []byte("not a hive"), root, "Users", "bob", "NTUSER.DAT")

	if Role(root) != "Windows" {
		t.Error("not seen as Windows")
	}
	w, notes, err := Read(root)
	if err != nil {
		t.Fatal(err)
	}
	if w.Hostname != "OFFICE-PC" || w.Product != "Microsoft Windows 11 Pro" || w.Release != "24H2" || w.Build != "10.0.26100.4061" || w.Arch != "64-bit" ||
		w.Installed != "2025-01-31" || w.Owner != "Rita" || len(w.Keys) == 0 || w.Keys[0].Key != keyN {
		t.Errorf("%+v", w)
	}
	var names []string
	for _, s := range w.Software {
		names = append(names, s.Name)
	}
	if strings.Join(names, ",") != "7-Zip,Notepad++,Zoom" || w.Software[0].Date != "2025-01-31" {
		t.Errorf("%+v", w.Software)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "bob") {
		t.Errorf("%q", notes)
	}
}
