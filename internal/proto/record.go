package proto

import "time"

// CmdRecord asks a client for everything that an asset record in GLPI holds.
// The answer is a Record.
const CmdRecord = "record.read"

// Commands for what runs on a client. Each is answered with a Record too, in
// which Hardware has only what the one who answers can see.
const (
	CmdVMRecord     = "record.vm"      // ReadVMRecord
	CmdCTRecord     = "record.ct"      // ReadCTRecord
	CmdSystemRecord = "windows.record" // to the agent in a Windows or Linux, about that system
	CmdDiagnose     = "diagnose"       // to any agent, answers with []diag.Section
)

// RecordTimeout is how long a client may take for it.
const RecordTimeout = 4 * time.Minute

type ReadRecord struct {
	// Keys are BitLocker recovery keys to try on locked drives. They only
	// unlock a drive for reading and are not kept on the client.
	Keys []string `json:"keys,omitempty"`
}

// ReadVMRecord asks for the Windows on the disks of a VM that is off. They are
// only read. In the answer, Hardware.Disks has their sizes, named by VMDisk.ID.
type ReadVMRecord struct {
	VM      string                 `json:"vm"`
	Disks   []VMDisk               `json:"disks"`
	Sources map[string]*DiskSource `json:"sources"`
	Keys    []string               `json:"keys,omitempty"` // like ReadRecord.Keys
}

// ReadCTRecord asks for the Linux in a container. Start opens the files of one
// that does not run and is ignored for one that does.
type ReadCTRecord struct {
	Start StartCT `json:"start"`
	// New means that the container has no files of its own now, so its template is read.
	New bool `json:"new,omitempty"`
}

// Record describes a machine in more detail than its Inventory, together with
// the Windows installations on its drives.
type Record struct {
	Hardware Hardware    `json:"hardware"`
	Volumes  []WinVolume `json:"volumes"`
	Windows  []Windows   `json:"windows"` // or a Linux, in a VM or container
	// DrivesRead is false when the drives were not looked at, because a VM uses them.
	DrivesRead bool     `json:"drivesRead"`
	Notes      []string `json:"notes"` // what could not be read, and why
}

type Hardware struct {
	Manufacturer string        `json:"manufacturer"`
	Model        string        `json:"model"`
	Serial       string        `json:"serial"`
	UUID         string        `json:"uuid"`
	Chassis      string        `json:"chassis"`
	AssetTag     string        `json:"assetTag"`
	Virtual      bool          `json:"virtual,omitempty"` // a VM or a container
	BIOS         HWFirmware    `json:"bios"`
	Board        HWBoard       `json:"board"`
	CPUs         []HWProcessor `json:"cpus"`
	Memory       []HWMemory    `json:"memory"`
	Disks        []HWDisk      `json:"disks"`
	GPUs         []HWCard      `json:"gpus"`
	Sound        []HWCard      `json:"sound"`
	NetCards     []HWCard      `json:"netCards"`
	Controllers  []HWCard      `json:"controllers"`
	Ports        []HWPort      `json:"ports"`
}

type HWFirmware struct {
	Vendor  string `json:"vendor"`
	Version string `json:"version"`
	Date    string `json:"date"` // 2024-05-31
}

type HWBoard struct {
	Vendor string `json:"vendor"`
	Model  string `json:"model"`
	Serial string `json:"serial"`
}

type HWProcessor struct {
	Name    string `json:"name"`
	Vendor  string `json:"vendor"`
	MHz     int    `json:"mhz"`
	CurMHz  int    `json:"curMhz"`
	Cores   int    `json:"cores"`
	Threads int    `json:"threads"`
}

type HWMemory struct {
	MiB    int    `json:"mib"`
	Type   string `json:"type"`
	Form   string `json:"form"`
	MTs    int    `json:"mts"`
	Vendor string `json:"vendor"`
	Part   string `json:"part"`
	Serial string `json:"serial"`
	Slot   string `json:"slot"`
}

type HWDisk struct {
	Name   string `json:"name"` // sda
	Model  string `json:"model"`
	Serial string `json:"serial"`
	MiB    int    `json:"mib"`
	Bus    string `json:"bus"`  // SATA
	Kind   string `json:"kind"` // HDD or SSD
	// Only of a VM or container: its place there, such as disk0, and where the data is.
	Slot  string `json:"slot,omitempty"`
	Place string `json:"place,omitempty"`
}

type HWCard struct {
	Name   string `json:"name"`
	Vendor string `json:"vendor"`
	Class  string `json:"class"`
	Slot   string `json:"slot"`
	MAC    string `json:"mac,omitempty"`
}

type HWPort struct {
	Name string   `json:"name"`
	MAC  string   `json:"mac"`
	WiFi bool     `json:"wifi"`
	IPs  []string `json:"ips"`
}

// WinVolume is a partition that belongs to a Windows installation or holds
// Windows data.
type WinVolume struct {
	Path    string   `json:"path"` // /dev/sda3
	FSType  string   `json:"fsType"`
	MiB     int      `json:"mib"`
	FreeMiB int      `json:"freeMib"`
	Label   string   `json:"label"`
	Role    string   `json:"role"`
	Locked  bool     `json:"locked"`           // BitLocker, and no key fitted
	KeyIDs  []string `json:"keyIds,omitempty"` // of the BitLocker recovery keys
	// Suspended means that BitLocker has no protection now, but the volume can't be read either.
	Suspended bool `json:"suspended,omitempty"`
}

// Windows is an installed system. That can also be a Linux, which has no
// edition, product ID, owner or keys.
type Windows struct {
	Linux     bool   `json:"linux,omitempty"`
	Volume    string `json:"volume"` // path of its WinVolume
	Hostname  string `json:"hostname"`
	Product   string `json:"product"`
	Edition   string `json:"edition"`
	Release   string `json:"release"` // 24H2
	Build     string `json:"build"`
	Arch      string `json:"arch"`
	ProductID string `json:"productId"`
	Owner     string `json:"owner"`
	Company   string `json:"company"`
	Installed string `json:"installed"` // 2025-01-31
	// Only of a Linux: the ID and the number of its version in /etc/os-release, such as debian and 13.
	Distro        string       `json:"distro,omitempty"`
	DistroVersion string       `json:"distroVersion,omitempty"`
	Keys          []ProductKey `json:"keys"`
	Software      []Software   `json:"software"`
}

type ProductKey struct {
	Key     string `json:"key"`
	Source  string `json:"source"`
	Generic bool   `json:"generic"` // Microsoft's default key, the same on every machine
}

type Software struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	Publisher string `json:"publisher"`
	Date      string `json:"date"`
	// Only of a Linux package: the one that it was built from, and the version of that,
	// when they are not the same.
	Source        string `json:"source,omitempty"`
	SourceVersion string `json:"sourceVersion,omitempty"`
}
