package proto

import "time"

// CmdHealth asks a machine for its firmware and hardware state, a *Health.
const (
	CmdHealth   = "health"
	CmdFirmware = "firmware.install"
	JobFirmware = "firmware" // the kind of job
)

const HealthTimeout = 4 * time.Minute

type HealthRequest struct {
	// Quick reads only what changes while a machine runs: drives, memory errors and heat.
	Quick bool `json:"quick"`
}

// Health is what a machine reports about itself. The server judges it.
type Health struct {
	Time     time.Time `json:"time"`
	BIOS     string    `json:"bios"` // vendor and version
	BIOSDate string    `json:"biosDate"`
	Board    string    `json:"board"`
	Firmware string    `json:"firmware"` // uefi or bios

	Security []SecurityFact `json:"security"`
	Devices  []FirmwarePart `json:"devices"`
	HWIDs    []string       `json:"hwids"` // of the mainboard, for updates that need a certain one
	CPU      []string       `json:"cpu"`   // flaws of the processor that nothing protects from
	CPUSafe  int            `json:"cpuSafe"`
	Problem  string         `json:"problem,omitempty"` // why the firmware could not be read

	Drives      []DriveHealth `json:"drives"`
	Corrected   uint64        `json:"corrected"`   // memory errors that ECC corrected since the start
	Uncorrected uint64        `json:"uncorrected"` // and could not correct
	ECC         bool          `json:"ecc"`         // the memory can tell
	Hot         []string      `json:"hot"`         // sensors over their limit
}

// SecurityFact is one of fwupd's host security attributes.
type SecurityFact struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Result string   `json:"result"` // empty when unknown
	Want   string   `json:"want"`
	Flags  []string `json:"flags"`
	URL    string   `json:"url"`
}

// FirmwarePart is a device whose firmware fwupd knows.
type FirmwarePart struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Vendor    string   `json:"vendor"`
	GUIDs     []string `json:"guids"`
	Version   string   `json:"version"`
	Raw       uint64   `json:"raw,omitempty"` // the version as a number
	Format    string   `json:"format"`
	Updatable bool     `json:"updatable"`
}

type DriveHealth struct {
	Path   string `json:"path"`
	Name   string `json:"name"`
	Known  bool   `json:"known"`
	Failed string `json:"failed,omitempty"`
	Note   string `json:"note,omitempty"`
	Temp   int    `json:"temp,omitempty"`
}

// InstallFirmware updates the firmware of one device.
type InstallFirmware struct {
	ID     string `json:"id"`
	Device string `json:"device"` // FirmwarePart.ID
	SHA256 string `json:"sha256"` // names the file on the server
}
