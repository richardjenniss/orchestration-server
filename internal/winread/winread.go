// Package winread reads what an asset record needs from the files of a Windows
// installation that is not running: name, version, product keys and installed
// software. It never writes.
package winread

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/regf"
)

var junk = regexp.MustCompile(`(?i)^(to be filled by o\.?e\.?m\.?|default string|system (serial number|product name|` +
	`manufacturer|version)|not specified|not applicable|not available|none|n/?a|unknown|` +
	`no dimm|oem|o\.e\.m\.|chassis serial number|base board serial number|` +
	`invalid|0+|x+|f+|123456789|1234567890?|<out of spec>|-+|\.+)$`)

// Clean collapses white space and drops the filler text that firmware makers leave.
func Clean(s string) string {
	s = strings.Join(strings.Fields(strings.ReplaceAll(s, "\x00", "")), " ")
	if junk.MatchString(s) {
		return ""
	}
	return s
}

// Path finds a file with any spelling of its name, because NTFS keeps
// whatever case a program used.
func Path(root string, parts ...string) string {
	for _, p := range parts {
		ents, err := os.ReadDir(root)
		if err != nil {
			return ""
		}
		i := slices.IndexFunc(ents, func(e fs.DirEntry) bool { return strings.EqualFold(e.Name(), p) })
		if i < 0 {
			return ""
		}
		root = filepath.Join(root, ents[i].Name())
	}
	return root
}

func hive(root, name string) string { return Path(root, "Windows", "System32", "config", name) }

// Role tells what a mounted Windows volume is for.
func Role(root string) string {
	switch {
	case IsSystem(root):
		return "Windows"
	case Path(root, "bootmgr") != "" || Path(root, "Boot", "BCD") != "":
		return "Windows boot (System Reserved)"
	case Path(root, "Recovery", "WindowsRE") != "":
		return "Windows recovery"
	}
	return "Data"
}

func IsSystem(root string) bool { return hive(root, "SOFTWARE") != "" && hive(root, "SYSTEM") != "" }

const (
	uninstall  = `Microsoft\Windows\CurrentVersion\Uninstall`
	currentNT  = `Microsoft\Windows NT\CurrentVersion`
	wow        = `WOW6432Node\`
	firmwareSL = "/sys/firmware/acpi/tables/MSDM"
)

// registry is a part of the registry: a file, or that of the running Windows.
type registry interface {
	key(path string) regKey
}

type regKey interface {
	Exists() bool
	Text(name string) string
	Number(name string) (uint64, bool)
	data(name string) []byte
	subkeys(f func(regKey) bool)
}

type hiveFile struct{ *regf.Hive }

func (h hiveFile) key(path string) regKey { return hiveKey{h.Key(path)} }

type hiveKey struct{ regf.Key }

func (k hiveKey) data(name string) []byte { v, _ := k.Value(name); return v.Data }
func (k hiveKey) subkeys(f func(regKey) bool) {
	k.Subkeys(func(x regf.Key) bool { return f(hiveKey{x}) })
}

// Read collects the details of the Windows installation below root. notes says
// what could not be read without failing the rest.
func Read(root string) (w proto.Windows, notes []string, err error) {
	return readFiles(root, FirmwareKey())
}

// ReadGuest is Read for the Windows of a VM, which the product key in the
// firmware of this machine does not belong to.
func ReadGuest(root string) (w proto.Windows, notes []string, err error) { return readFiles(root, "") }

func readFiles(root, firmwareKey string) (w proto.Windows, notes []string, err error) {
	soft, err := regf.Open(hive(root, "SOFTWARE"))
	if err != nil {
		return w, nil, fmt.Errorf("SOFTWARE: %w", err)
	}
	system, err := regf.Open(hive(root, "SYSTEM"))
	if err != nil {
		return w, nil, fmt.Errorf("SYSTEM: %w", err)
	}
	var people []registry
	users := Path(root, "Users")
	ents, _ := os.ReadDir(users)
	for _, e := range ents {
		if !e.IsDir() { // links to other profiles
			continue
		}
		p := Path(users, e.Name(), "NTUSER.DAT")
		if p == "" {
			continue
		}
		h, err := regf.Open(p)
		if err != nil {
			notes = append(notes, userNote(e.Name(), err))
			continue
		}
		people = append(people, hiveFile{h})
	}
	w, err = read(hiveFile{soft}, hiveFile{system}, people, firmwareKey)
	return w, notes, err
}

func userNote(name string, err error) string {
	return fmt.Sprintf("The software that only user %s has could not be read: %v", name, err)
}

// read collects the details from the machine's SOFTWARE and SYSTEM and from
// what belongs to each user.
func read(soft, system registry, people []registry, firmwareKey string) (w proto.Windows, err error) {
	cur, ok := system.key("Select").Number("Current")
	if !ok {
		cur = 1
	}
	set := fmt.Sprintf(`ControlSet%03d\`, cur)
	tcp := system.key(set + `Services\Tcpip\Parameters`)
	w.Hostname = cmp.Or(tcp.Text("NV Hostname"), tcp.Text("Hostname"),
		system.key(set+`Control\ComputerName\ComputerName`).Text("ComputerName"))
	w.Arch = system.key(set + `Control\Session Manager\Environment`).Text("PROCESSOR_ARCHITECTURE")
	if n := map[string]string{"AMD64": "64-bit", "ARM64": "ARM 64-bit", "x86": "32-bit"}[w.Arch]; n != "" {
		w.Arch = n
	}

	nt := soft.key(currentNT)
	if !nt.Exists() {
		return w, errors.New("SOFTWARE: the Windows version is missing")
	}
	build := cmp.Or(nt.Text("CurrentBuild"), nt.Text("CurrentBuildNumber"))
	num, _ := strconv.Atoi(build)
	w.Product = cmp.Or(nt.Text("ProductName"), "Windows")
	if rest, ok := strings.CutPrefix(w.Product, "Windows 10"); ok && num >= 22000 {
		w.Product = "Windows 11" + rest // Microsoft never updated the name
	}
	if !strings.HasPrefix(w.Product, "Microsoft") {
		w.Product = "Microsoft " + w.Product
	}
	ver := nt.Text("CurrentVersion")
	if major, ok := nt.Number("CurrentMajorVersionNumber"); ok {
		minor, _ := nt.Number("CurrentMinorVersionNumber")
		ver = fmt.Sprintf("%d.%d", major, minor)
	}
	w.Build = ver + "." + build
	if ubr, _ := nt.Number("UBR"); ubr != 0 {
		w.Build += fmt.Sprintf(".%d", ubr)
	}
	w.Release = cmp.Or(nt.Text("DisplayVersion"), nt.Text("ReleaseId"), nt.Text("CSDVersion"))
	w.Edition, w.ProductID = nt.Text("EditionID"), nt.Text("ProductId")
	w.Owner, w.Company = nt.Text("RegisteredOwner"), nt.Text("RegisteredOrganization")
	if t, _ := nt.Number("InstallDate"); t != 0 {
		w.Installed = time.Unix(int64(t), 0).UTC().Format(time.DateOnly)
	}

	w.Keys = rankKeys([]proto.ProductKey{
		{Source: "built into the PC", Key: firmwareKey},
		{Source: "registry of this Windows", Key: decodeKey(nt.data("DigitalProductId"))},
		{Source: "backup in the registry", Key: soft.key(currentNT + `\SoftwareProtectionPlatform`).Text("BackupProductKeyDefault")}})

	apps := append(software(soft.key(uninstall)), software(soft.key(wow+uninstall))...)
	for _, h := range people {
		apps = append(apps, software(h.key(`Software\`+uninstall))...)
	}
	seen := map[string]bool{}
	w.Software = []proto.Software{}
	for _, a := range apps {
		k := strings.ToLower(a.Name + "\x00" + a.Version + "\x00" + a.Publisher)
		if !seen[k] {
			seen[k] = true
			w.Software = append(w.Software, a)
		}
	}
	slices.SortStableFunc(w.Software, func(a, b proto.Software) int {
		return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return w, nil
}

var dateRE = regexp.MustCompile(`^((?:19|20)\d\d)(0[1-9]|1[0-2])(0[1-9]|[12]\d|3[01])$`)

func software(k regKey) (out []proto.Software) {
	k.subkeys(func(a regKey) bool {
		// Windows' own list of installed apps leaves these out too.
		if n, _ := a.Number("SystemComponent"); n == 1 {
			return true
		}
		if len(a.data("ParentKeyName")) > 2 {
			return true
		}
		s := proto.Software{Name: Clean(a.Text("DisplayName")), Version: Clean(a.Text("DisplayVersion")), Publisher: Clean(a.Text("Publisher"))}
		if m := dateRE.FindStringSubmatch(a.Text("InstallDate")); m != nil {
			s.Date = m[1] + "-" + m[2] + "-" + m[3]
		}
		if s.Name != "" {
			out = append(out, s)
		}
		return true
	})
	return out
}

// ---- product keys ----

const keyChars = "BCDFGHJKMPQRTVWXY2346789"

// The ends of Microsoft's published default keys. Every machine of that
// edition shows the same one, so they identify nothing.
var generic = []string{"3V66T", "8HVX7", "WXCHW", "6F4BT", "8HV2C", "7CFBY", "T83GX", "2YT43", "H8Q99", "VCFB2"}

// decodeKey reads the product key in a DigitalProductId registry value.
func decodeKey(blob []byte) string {
	if len(blob) < 67 {
		return ""
	}
	raw := slices.Clone(blob[52:67])
	win8 := raw[14]&8 != 0
	raw[14] &^= 8
	if !slices.ContainsFunc(raw, func(b byte) bool { return b != 0 }) {
		return ""
	}
	chars, last := make([]byte, 25), 0
	for i := 24; i >= 0; i-- {
		cur := 0
		for j := 14; j >= 0; j-- {
			cur = cur<<8 + int(raw[j])
			raw[j], cur = byte(cur/24), cur%24
		}
		chars[i], last = keyChars[cur], cur
	}
	if win8 { // Windows 8 and later hide an N at the place that the first character gives
		chars = slices.Insert(chars[1:], last, 'N')
	}
	s := string(chars)
	return s[:5] + "-" + s[5:10] + "-" + s[10:15] + "-" + s[15:20] + "-" + s[20:]
}

var (
	keyRE      = regexp.MustCompile(`^[A-Z0-9]{5}(-[A-Z0-9]{5}){4}$`)
	keyInDumpR = regexp.MustCompile(`[A-Z0-9]{5}(?:-[A-Z0-9]{5}){4}`)
)

// FirmwareKey is the key that the PC's maker stored in its firmware, or nothing.
func FirmwareKey() string { return firmwareKey(firmwareSL) }

// Generic tells whether a key is one of Microsoft's default keys, which are the
// same on every machine and don't activate Windows.
func Generic(key string) bool { return len(key) == 29 && slices.Contains(generic, key[24:]) }

func firmwareKey(table string) string {
	b, _ := os.ReadFile(table)
	return string(keyInDumpR.Find(b))
}

// rankKeys drops duplicates and puts the generic keys last. The first one is
// what GLPI gets, unless somebody picks another.
func rankKeys(in []proto.ProductKey) []proto.ProductKey {
	out := []proto.ProductKey{}
	for _, k := range in {
		k.Key = strings.ToUpper(strings.TrimSpace(k.Key))
		if !keyRE.MatchString(k.Key) || slices.ContainsFunc(out, func(x proto.ProductKey) bool { return x.Key == k.Key }) {
			continue
		}
		k.Generic = Generic(k.Key)
		out = append(out, k)
	}
	slices.SortStableFunc(out, func(a, b proto.ProductKey) int {
		switch {
		case a.Generic == b.Generic:
			return 0
		case a.Generic:
			return 1
		}
		return -1
	})
	return out
}
