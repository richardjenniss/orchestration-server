package proto

// Messages of a Linux installation. Our program runs in the Debian installer
// and reports to the server over HTTPS.

// LinuxAgentFile is the agent's name in the installer and on the new system.
const LinuxAgentFile = "orch-linux-agent"

// LinuxSetup is what our program in the installer needs to know.
type LinuxSetup struct {
	Server      string `json:"server"`      // address, with a port if it is not 443
	Fingerprint string `json:"fingerprint"` // SHA-256 of the server's certificate
	Token       string `json:"token"`       // of this installation

	// The confirmed drive. Nothing else may ever be erased.
	Disk   string `json:"disk"` // Disk.Path
	Name   string `json:"name"` // what it was called then, such as sda
	Serial string `json:"serial"`
	Bytes  uint64 `json:"bytes"`
	// Only means that it runs in a VM that has no other drive.
	Only bool `json:"only,omitempty"`

	Agent *WinAgentConfig `json:"agent,omitempty"` // the new system gets the agent
}

// LinuxReport is the progress of an installation.
type LinuxReport struct {
	State   string `json:"state"` // InstallRunning, InstallDone or InstallFailed
	Step    string `json:"step,omitempty"`
	Percent int    `json:"percent,omitempty"`
	Error   string `json:"error,omitempty"`
	Log     string `json:"log,omitempty"`  // the installer's last lines, after a failure
	Disk    *Disk  `json:"disk,omitempty"` // its new partitions, in the end

	// Why the network could not be kept first in the UEFI boot order, in the end.
	BootOrder string `json:"bootOrder,omitempty"`

	Commands []TaskCommand `json:"commands,omitempty"` // those since the last report
}
