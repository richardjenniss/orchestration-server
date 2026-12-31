package proto

import "time"

// CmdRecord asks a client for everything that an asset record in GLPI holds.
// The answer is a Record.
const CmdRecord = "record.read"

// RecordTimeout is how long a client may take for it.
const RecordTimeout = 4 * time.Minute

type ReadRecord struct {
	// Keys are BitLocker recovery keys to try on locked drives. They only
	// unlock a drive for reading and are not kept on the client.
	Keys []string `json:"keys,omitempty"`
}

// Record describes a machine in more detail than its Inventory, together with
// the Windows installations on its drives.
type Record struct {
	Hardware Hardware    `json:"hardware"`
	Volumes  []WinVolume `json:"volumes"`
	Windows  []Windows   `json:"windows"`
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

type Windows struct {
	Volume    string       `json:"volume"` // path of its WinVolume
	Hostname  string       `json:"hostname"`
	Product   string       `json:"product"`
	Edition   string       `json:"edition"`
	Release   string       `json:"release"` // 24H2
	Build     string       `json:"build"`
	Arch      string       `json:"arch"`
	ProductID string       `json:"productId"`
	Owner     string       `json:"owner"`
	Company   string       `json:"company"`
	Installed string       `json:"installed"` // 2025-01-31
	Keys      []ProductKey `json:"keys"`
	Software  []Software   `json:"software"`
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
}
