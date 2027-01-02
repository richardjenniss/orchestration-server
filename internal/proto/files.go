package proto

const (
	CmdTransfer   = "files.open"  // FilesOpen. Windows and Linux agents know it too
	CmdFilesDrive = "files.drive" // FilesDrive
)

// FilesOpen opens a connection for one request about files, see internal/files.
// Without a container or VM, it is about the system that the agent runs in.
type FilesOpen struct {
	Tunnel string  `json:"tunnel"`
	CT     string  `json:"ct,omitempty"`
	VM     *string `json:"vm,omitempty"` // its extra drive, while that is out of the VM
}

// FilesDrive puts the small extra drive into a VM that has no agent, or takes
// it out, so that the client can read and write it.
type FilesDrive struct {
	VM   string `json:"vm"`
	In   bool   `json:"in"`
	Need int64  `json:"need,omitempty"` // space for what is to be copied onto it
}

// States of that drive.
const (
	DriveIn  = "in"  // the VM has it
	DriveOut = "out" // the client has it
)
