package proto

// CmdDrivers asks a client to look for drivers for devices that have none, and
// to load what it finds. The answer is []DriverFound.
const CmdDrivers = "drivers.search"

// DriverFound is a device that had no driver, and what became of it.
type DriverFound struct {
	Bus    string `json:"bus"`
	ID     string `json:"id"` // like in Device
	Class  string `json:"class"`
	Name   string `json:"name"`
	State  string `json:"state"`
	Driver string `json:"driver,omitempty"`
	Detail string `json:"detail,omitempty"`
	// Windows is how Windows names the device, such as PCI\VEN_8086&DEV_2723.
	Windows string `json:"windows,omitempty"`
}

const (
	DriverLoaded = "loaded" // it works now
	DriverFailed = "failed" // there is one, but it did not take the device
	DriverLater  = "later"  // there may be one, but it can't be tried now
	DriverLeft   = "left"   // Linux has one, which the client's system leaves out
	DriverNone   = "none"   // this Linux has none
)
