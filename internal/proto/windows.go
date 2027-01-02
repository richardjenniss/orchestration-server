package proto

import (
	"path"
	"strings"
)

// Messages between the server and the agent that runs inside Windows. They
// use the same envelope as those of the Linux client, on their own address.

// Commands for the Windows agent.
const (
	CmdWinJob    = "windows.job"    // WinJob, which the agent then runs on its own
	CmdWinCancel = "windows.cancel" // WinCancel
	CmdWinPower  = "windows.power"  // WinPower
)

// Kinds of Windows jobs. A PC does one at a time.
const (
	WinSoftware = "software"
	WinUpdates  = "updates"
	WinCommand  = "command"
)

// WinHello introduces a PC. The key of the connection is in the request's
// Authorization header.
type WinHello struct {
	EnrollKey string   `json:"enrollKey"`       // proves that the agent came from this server
	Linux     bool     `json:"linux,omitempty"` // the same agent, on a Linux that this server installed
	Hostname  string   `json:"hostname"`
	UUID      string   `json:"uuid"` // as the firmware reports it, like iPXE does
	MACs      []string `json:"macs"`
	OS        string   `json:"os"` // Windows 11 Pro 25H2, build 26200.1234
	Version   string   `json:"version"`
	SHA256    string   `json:"sha256"` // of the agent's own program
}

type WinWelcome struct {
	ClientID int    `json:"clientId"`
	Name     string `json:"name"`
	Token    string `json:"token,omitempty"` // the PC's own key, when it had none
	Domain   string `json:"domain"`          // the server is also found as server.<domain>
	SHA256   string `json:"sha256"`          // of the agent that the server has. The PC updates itself to it
	// Screen is the size of the VM's monitor when Windows runs in our VM, such as 1920x1080.
	Screen  string `json:"screen,omitempty"`
	Version string `json:"version,omitempty"` // of the server
}

type WinStatus struct {
	UptimeSec     int64         `json:"uptimeSec"`
	CPUPercent    float64       `json:"cpuPercent"`
	Threads       int           `json:"threads"`
	MemTotal      uint64        `json:"memTotal"`
	MemUsed       uint64        `json:"memUsed"`
	Drives        []WinDrive    `json:"drives"`
	Users         []string      `json:"users"` // who is signed in
	RestartNeeded bool          `json:"restartNeeded"`
	Setup         bool          `json:"setup"`         // Windows is still setting itself up
	VirtIO        bool          `json:"virtio"`        // it can start from a VirtIO drive
	Job           *WinJobStatus `json:"job,omitempty"` // the running job, or the last one
	NICs          []NetRate     `json:"nics,omitempty"`
	Domain        string        `json:"domain,omitempty"` // the Windows domain that it is a member of
}

type WinDrive struct {
	Name  string `json:"name"` // C:
	Label string `json:"label"`
	Total uint64 `json:"total"`
	Free  uint64 `json:"free"`
}

type WinJob struct {
	ID       string            `json:"id"`
	Kind     string            `json:"kind"`
	Packages []WinPackage      `json:"packages,omitempty"`
	Updates  *WinUpdateOptions `json:"updates,omitempty"`
	Script   string            `json:"script,omitempty"`  // PowerShell
	Minutes  int               `json:"minutes,omitempty"` // time limit of a command
	// Builtin names a command that comes with the server. The script is only
	// filled in when the PC gets the job.
	Builtin   string `json:"builtin,omitempty"`
	CheckOnly bool   `json:"checkOnly,omitempty"` // of a built-in command
	// Settings means that the command reports single settings, as lines such
	// as "[changed] Name | detail". They become the job's items.
	Settings bool `json:"settings,omitempty"`
	// Secrets are for the environment of the script, as ORCH_SECRETS. The agent
	// never writes them to the drive.
	Secrets string `json:"secrets,omitempty"`
	// VirtIO means that the script needs the server's VirtIO drivers. They are
	// in the folder that ORCH_DRIVERS names.
	VirtIO bool `json:"virtio,omitempty"`
	// Input means that the server has a file for the script, which ORCH_DATA names.
	// Output is the reverse: the script writes the file that ORCH_RESULT names, and
	// the server gets it afterwards. Both are text, and only exist while the job runs.
	Input  bool `json:"input,omitempty"`
	Output bool `json:"output,omitempty"`
	// Restart is what to do when packages from files need a restart, or when a
	// script ends with the exit code 3010, which says the same.
	Restart string `json:"restart,omitempty"`
}

// WinPackage is something to install: a winget package, or files from a storage.
type WinPackage struct {
	ID      string `json:"id"` // winget's, such as 7zip.7zip, or one that the server made for files
	Name    string `json:"name"`
	Version string `json:"version,omitempty"` // empty for the newest
	// Files are updates in the order of their installation, or an installer
	// followed by other files that it needs next to it.
	Files []WinFile `json:"files,omitempty"`
	Args  string    `json:"args,omitempty"` // for the installer
}

type WinFile struct {
	Storage string `json:"storage"`
	Path    string `json:"path"`
}

func (f WinFile) Name() string { return path.Base(f.Path) }

// Kinds of files that Windows can install.
const (
	FileUpdate = "update" // .msu or .cab, for Windows itself
	FileMSI    = "msi"
	FileEXE    = "exe"
)

// FileKind is empty for files that can't be installed.
func FileKind(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".msu", ".cab":
		return FileUpdate
	case ".msi":
		return FileMSI
	case ".exe":
		return FileEXE
	}
	return ""
}

// IsUpdate says whether the package is an update for Windows.
func (p WinPackage) IsUpdate() bool {
	return len(p.Files) > 0 && FileKind(p.Files[0].Path) == FileUpdate
}

// ItemDiffers is the state of a setting that a check found to be different.
const ItemDiffers = "differs"

// What to do when updates need a restart.
const (
	RestartAuto   = "auto"   // when nobody is signed in, otherwise wait
	RestartAlways = "always" // after a minute's warning
	RestartWait   = "wait"
	RestartAt     = "at" // at a time of day
)

type WinUpdateOptions struct {
	CheckOnly bool `json:"checkOnly,omitempty"`
	Optional  bool `json:"optional"`
	Drivers   bool `json:"drivers"`
	// OnlyDrivers leaves everything else out. Older agents don't know it.
	OnlyDrivers bool   `json:"onlyDrivers,omitempty"`
	Restart     string `json:"restart"`
	At          string `json:"at,omitempty"` // 03:00, by the PC's clock
}

// What happened about a restart after updates.
const (
	RestartStarted   = "started"
	RestartNeeded    = "needed"
	RestartScheduled = "scheduled"
)

type WinJobStatus struct {
	ID       string    `json:"id"`
	Kind     string    `json:"kind"`
	State    string    `json:"state"` // of the Job constants
	Seconds  int64     `json:"seconds"`
	Step     string    `json:"step,omitempty"`
	Error    string    `json:"error,omitempty"`
	Items    []WinItem `json:"items,omitempty"`
	Output   string    `json:"output,omitempty"`
	ExitCode *int      `json:"exitCode,omitempty"`
	Restart  string    `json:"restart,omitempty"`
}

func (j *WinJobStatus) Running() bool { return j != nil && j.State == JobRunning }

// WinItem is one package or one update.
type WinItem struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	Output string `json:"output,omitempty"`
	Bytes  uint64 `json:"bytes,omitempty"`
}

type WinCancel struct {
	ID string `json:"id"`
}

type WinPower struct {
	Restart bool `json:"restart"`      // otherwise turn off
	Delay   int  `json:"delaySeconds"` // people at the PC see a warning meanwhile
}

// WinAgentConfig is what an agent needs to find and trust its server.
type WinAgentConfig struct {
	Server      string `json:"server"`      // address, with a port if it is not 443
	Fingerprint string `json:"fingerprint"` // SHA-256 of the server's certificate
	EnrollKey   string `json:"enrollKey"`
	Token       string `json:"token,omitempty"`
	Domain      string `json:"domain,omitempty"`
}

// WinAgentName is the name of the agent's folders.
const WinAgentName = "Orchestration Agent"

// WinAgentFile is the agent's name on the CD with the answer file.
const WinAgentFile = "orch-agent.exe"
