// Package proto holds the types that the orchestration server and the client
// agent exchange.
package proto

import "encoding/json"

// Boot modes, passed to the client on the kernel command line.
const (
	ModeInventory  = "inventory"
	ModeHypervisor = "hypervisor"
)

// Message types on the agent's control connection.
const (
	MsgHello   = "hello"   // agent -> server, first message
	MsgWelcome = "welcome" // server -> agent, answer to hello
	MsgStatus  = "status"  // agent -> server, periodic
	MsgNVRAM   = "nvram"   // agent -> server, UEFI variables changed
	MsgCommand = "command" // server -> agent
	MsgResult  = "result"  // agent -> server

	MsgInventory = "inventory" // agent -> server, the hardware changed
)

// Commands the server sends.
const (
	CmdVMStart    = "vm.start"
	CmdVMShutdown = "vm.shutdown"
	CmdVMStop     = "vm.stop"
	CmdVMReset    = "vm.reset"
	CmdVMPause    = "vm.pause"
	CmdVMResume   = "vm.resume"
	CmdVNCOpen    = "vnc.open"
	CmdSetDNS     = "dns.set"
	CmdReboot     = "host.reboot"
	CmdPowerOff   = "host.poweroff"
	CmdRefresh    = "inventory.refresh"
	CmdTest       = "job.test"
	CmdBackup     = "job.backup"
	CmdJobCancel  = "job.cancel"

	CmdBitLockerTest = "bitlocker.test"
	CmdUnlock        = "vm.unlock"      // type the BitLocker key now
	CmdType          = "vm.type"        // type a text into the VM
	CmdTypeCancel    = "vm.type.cancel" // stop typing
	CmdUSB           = "vm.usb"         // hand a USB device to the VM or take it back
	CmdConsole       = "console.set"    // new console settings
)

// Message is the envelope for everything on the control connection.
type Message struct {
	Type string          `json:"type"`
	ID   string          `json:"id,omitempty"`   // pairs a command with its result
	Name string          `json:"name,omitempty"` // command name
	Data json.RawMessage `json:"data,omitempty"`
	Err  string          `json:"error,omitempty"`
}

// Hello introduces a client. UUID and MAC are what iPXE reported, so they
// match the names of the boot files exactly.
type Hello struct {
	UUID      string    `json:"uuid"`
	MAC       string    `json:"mac"`
	Mode      string    `json:"mode"`
	Version   string    `json:"version"`
	Kernel    string    `json:"kernel"`
	FirstBoot bool      `json:"firstBoot"` // first connection since the client booted
	Inventory Inventory `json:"inventory"`
}

type Welcome struct {
	ClientID int    `json:"clientId"`
	Name     string `json:"name"`
	DNS      DNS    `json:"dns"`
	// Token is the key of a client that was not known before. Its boot file
	// did not have one yet.
	Token string `json:"token,omitempty"`
}

type Inventory struct {
	Vendor      string   `json:"vendor"`
	Product     string   `json:"product"`
	Serial      string   `json:"serial"`
	BIOS        string   `json:"bios"`
	Firmware    string   `json:"firmware"` // "uefi" or "bios"
	CPU         string   `json:"cpu"`
	Sockets     int      `json:"sockets"`
	Cores       int      `json:"cores"`
	Threads     int      `json:"threads"`
	KVM         bool     `json:"kvm"` // hardware virtualization is usable
	MemoryBytes uint64   `json:"memoryBytes"`
	Disks       []Disk   `json:"disks"`
	NICs        []NIC    `json:"nics"`
	GPUs        []string `json:"gpus"`

	// The rest is only shown, so that the administrator sees everything.
	Board   string         `json:"board"`
	Modules []MemoryModule `json:"modules"`
	Devices []Device       `json:"devices"`
}

type MemoryModule struct {
	Slot      string `json:"slot"`
	SizeBytes uint64 `json:"sizeBytes"` // 0 for an empty slot
	Type      string `json:"type"`      // DDR4
	SpeedMT   int    `json:"speedMt"`
	Maker     string `json:"maker"`
	Part      string `json:"part"`
}

// Device is any piece of hardware that Linux found.
type Device struct {
	Bus    string `json:"bus"` // pci, usb or other
	ID     string `json:"id"`  // address on the bus, unique together with Bus
	Class  string `json:"class"`
	Name   string `json:"name"`
	Driver string `json:"driver"`
}

type Disk struct {
	Name       string      `json:"name"` // sda
	Path       string      `json:"path"` // stable /dev/disk/by-id path when there is one
	Model      string      `json:"model"`
	Serial     string      `json:"serial"`
	SizeBytes  uint64      `json:"sizeBytes"`
	Transport  string      `json:"transport"` // sata, nvme, usb...
	Rotational bool        `json:"rotational"`
	BootDrive  bool        `json:"bootDrive"` // the client's own iPXE drive
	Partitions []Partition `json:"partitions"`
}

// Partition is a file system. A drive without partitions that holds a file
// system directly has one with the drive's own name.
type Partition struct {
	Name      string `json:"name"`
	Path      string `json:"path"` // stable, like Disk.Path
	SizeBytes uint64 `json:"sizeBytes"`
	FSType    string `json:"fsType"`
	Label     string `json:"label"`

	BitLocker *BitLocker `json:"bitLocker,omitempty"` // only when it is encrypted with BitLocker
}

// BitLocker describes an encrypted partition.
type BitLocker struct {
	// KeyIDs name the recovery keys that open it, in lower case. Windows shows
	// the ID on its recovery screen and stores it next to the key.
	KeyIDs []string `json:"keyIds"`
	// ClearKey means that the protection is suspended or was never finished, so
	// that anyone can open the drive.
	ClearKey bool `json:"clearKey"`
}

// BitLockerTest asks a client whether a recovery key opens a partition.
type BitLockerTest struct {
	Path string `json:"path"`
	Key  string `json:"key"`
}

type NIC struct {
	Name    string `json:"name"`
	MAC     string `json:"mac"`
	Model   string `json:"model"`
	Driver  string `json:"driver"`
	SpeedMb int    `json:"speedMb"`
	Carrier bool   `json:"carrier"`
	Boot    bool   `json:"boot"` // the adapter the client network-booted from
}

type DNS struct {
	Search  string   `json:"search"`
	Servers []string `json:"servers"`
}

// VMConfig is the one virtual machine of a client.
type VMConfig struct {
	UUID      string   `json:"uuid"`
	Cores     int      `json:"cores"`
	MemoryMB  int      `json:"memoryMb"`
	Firmware  string   `json:"firmware"` // "bios" or "uefi"
	Boot      string   `json:"boot"`     // "disk" or "iso": what the VM tries first
	Disks     []VMDisk `json:"disks"`
	ISO       *ISORef  `json:"iso"`
	NICs      []VMNIC  `json:"nics"`
	LocalTime bool     `json:"localTime"` // clock in local time, as Windows expects
	AutoStart bool     `json:"autoStart"`
}

type VMDisk struct {
	Path string `json:"path"`
	Bus  string `json:"bus"` // "sata" or "virtio". Only for installations: "nvme"
}

type ISORef struct {
	Storage string `json:"storage"`
	Path    string `json:"path"`
}

type VMNIC struct {
	Adapter string `json:"adapter"` // MAC of the client's physical adapter it is bridged to
	Model   string `json:"model"`   // "e1000e" or "virtio"
	MAC     string `json:"mac"`
}

// ISOSource tells the client how to reach an ISO.
type ISOSource struct {
	Kind     string `json:"kind"` // nfs, cifs or http
	Server   string `json:"server,omitempty"`
	Share    string `json:"share,omitempty"`
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
	Domain   string `json:"domain,omitempty"`
	Version  string `json:"version,omitempty"`
	Path     string `json:"path,omitempty"`
	URL      string `json:"url,omitempty"`
}

type StartVM struct {
	Config VMConfig   `json:"config"`
	ISO    *ISOSource `json:"iso,omitempty"`
	NVRAM  []byte     `json:"nvram,omitempty"`
	// Install makes this a temporary VM that installs an operating system on
	// the client's own drive. It ends when the installer wants to restart.
	Install *Install `json:"install,omitempty"`

	Console Console        `json:"console"`
	Unlock  []BitLockerKey `json:"unlock,omitempty"` // for the drives of this VM
}

// BitLockerKey is a recovery key that the client may have to type.
type BitLockerKey struct {
	KeyIDs []string `json:"keyIds"`
	Key    string   `json:"key"`
}

// Console says how people use the VM of a client. The zero value is the default.
type Console struct {
	NoScreen bool   `json:"noScreen"` // the VM is not shown on the client's own monitor
	NoSound  bool   `json:"noSound"`
	Layout   string `json:"layout"` // keyboard layout set inside the VM
}

type TypeText struct {
	Text     string `json:"text"`
	Layout   string `json:"layout"`
	PerSec   int    `json:"perSec"`   // characters per second
	CapsLock bool   `json:"capsLock"` // it is on in the VM
}

type USBAction struct {
	ID     string `json:"id"` // like Device.ID
	Attach bool   `json:"attach"`
}

type Install struct {
	ID     string `json:"id"`
	Answer []byte `json:"answer"` // autounattend.xml
}

// InstallMarker is a file on the Windows partition. The answer file has the
// installation's ID written there once everything is copied.
const InstallMarker = `Windows/Panther/orchestration.txt`

// Install states.
const (
	InstallRunning = "running"
	InstallDone    = "done"
	InstallFailed  = "failed"
)

type InstallStatus struct {
	ID        string `json:"id"`
	State     string `json:"state"`
	Error     string `json:"error,omitempty"`
	ESP       string `json:"esp,omitempty"`       // partition UUID of the new EFI system partition
	BIOSDrive string `json:"biosDrive,omitempty"` // the drive's number in the BIOS, such as 0x81
}

type VNCOpen struct {
	Tunnel string `json:"tunnel"`
}

type Status struct {
	Host    HostStatus     `json:"host"`
	VM      VMStatus       `json:"vm"`
	Install *InstallStatus `json:"install,omitempty"` // the last installation since the client started
	Job     *JobStatus     `json:"job,omitempty"`     // the running job, or the last one since the client started
}

// Kinds of jobs. A client does one at a time, and never while its VM runs.
const (
	JobTest   = "test"
	JobBackup = "backup"
)

// States of a job and of each test in it.
const (
	JobWaiting  = "waiting" // tests only
	JobRunning  = "running"
	JobPassed   = "passed"
	JobFailed   = "failed"
	JobSkipped  = "skipped" // tests only
	JobCanceled = "canceled"
)

type JobStatus struct {
	ID      string       `json:"id"`
	Kind    string       `json:"kind"`
	State   string       `json:"state"`
	Seconds int64        `json:"seconds"`
	Percent float64      `json:"percent"`
	Step    string       `json:"step,omitempty"`
	Error   string       `json:"error,omitempty"`
	Tests   []TestResult `json:"tests,omitempty"`
	Output  string       `json:"output,omitempty"` // last lines of the backup command
	Bytes   uint64       `json:"bytes,omitempty"`  // size of the finished backup file
}

func (j *JobStatus) Running() bool { return j != nil && j.State == JobRunning }

type TestResult struct {
	ID      string  `json:"id"` // cpu, memory, log, disk:<path> or net:<mac>
	Name    string  `json:"name"`
	State   string  `json:"state"`
	Percent float64 `json:"percent"`
	Seconds int64   `json:"seconds"`
	Detail  string  `json:"detail"`
}

type StartTest struct {
	ID       string   `json:"id"`
	Tests    []string `json:"tests"`
	Thorough bool     `json:"thorough"`
}

// StartBackup copies a drive with a command that the administrator can edit.
// The client mounts the target first and runs the command in a shell.
type StartBackup struct {
	ID      string     `json:"id"`
	Source  string     `json:"source"`           // the drive, checked before the command runs
	Share   *ISOSource `json:"share,omitempty"`  // target: a share
	Device  string     `json:"device,omitempty"` // or a file system on the client's own drives
	Dir     string     `json:"dir"`              // where the target is mounted, /mnt/<name>
	File    string     `json:"file"`             // name of the backup file in Dir
	Command string     `json:"command"`
}

type HostStatus struct {
	UptimeSec  int64     `json:"uptimeSec"`
	CPUPercent float64   `json:"cpuPercent"`
	Load       float64   `json:"load"`
	MemTotal   uint64    `json:"memTotal"`
	MemUsed    uint64    `json:"memUsed"`
	SwapTotal  uint64    `json:"swapTotal"`
	SwapUsed   uint64    `json:"swapUsed"`
	NICs       []NetRate `json:"nics"`
}

type NetRate struct {
	Name string  `json:"name"`
	MAC  string  `json:"mac"`
	RxPS float64 `json:"rxPs"` // bytes per second
	TxPS float64 `json:"txPs"`
	Up   bool    `json:"up"`
}

// VM states.
const (
	VMStopped = "stopped"
	VMRunning = "running"
	VMPaused  = "paused"
)

type VMStatus struct {
	State      string     `json:"state"`
	Detail     string     `json:"detail,omitempty"` // QEMU's own run state when it is unusual
	LastError  string     `json:"lastError,omitempty"`
	UptimeSec  int64      `json:"uptimeSec"`
	CPUPercent float64    `json:"cpuPercent"` // of the VM's cores
	MemTotal   uint64     `json:"memTotal"`
	MemHost    uint64     `json:"memHost"`   // held by the QEMU process
	GuestInfo  bool       `json:"guestInfo"` // the guest's balloon driver reports the next fields
	GuestTotal uint64     `json:"guestTotal"`
	GuestAvail uint64     `json:"guestAvail"`
	SwapIn     uint64     `json:"swapIn"`
	SwapOut    uint64     `json:"swapOut"`
	Disks      []DiskRate `json:"disks"`
	NetRxPS    float64    `json:"netRxPs"`
	NetTxPS    float64    `json:"netTxPs"`
	Config     *VMConfig  `json:"config,omitempty"` // what the running VM was started with

	USB    []string `json:"usb,omitempty"` // IDs of the client's USB devices that the VM has
	Typing *Typing  `json:"typing,omitempty"`
	Unlock *Unlock  `json:"unlock,omitempty"` // the last BitLocker recovery screen since the VM started
	Screen string   `json:"screen,omitempty"` // the client's own monitor, see below
	Sound  string   `json:"sound,omitempty"`  // name of the client's sound output that the VM uses
}

// What the client's own monitor shows while a VM runs.
const (
	ScreenVM     = "vm"
	ScreenStatus = "status" // somebody at the client switched to the status screen
	ScreenNone   = "none"   // Linux has no picture on this client, only text
)

type Typing struct {
	Done  int `json:"done"`
	Total int `json:"total"`
}

// States of a BitLocker recovery screen.
const (
	UnlockTyping  = "typing"
	UnlockDone    = "done"
	UnlockRefused = "refused"
	UnlockFailed  = "failed"
)

type Unlock struct {
	State string `json:"state"`
	KeyID string `json:"keyId"`
	Error string `json:"error,omitempty"`
}

type DiskRate struct {
	Name     string  `json:"name"` // device path or ISO name
	CDROM    bool    `json:"cdrom"`
	Size     uint64  `json:"size"`
	ReadPS   float64 `json:"readPs"`
	WritePS  float64 `json:"writePs"`
	ReadTot  uint64  `json:"readTotal"`
	WriteTot uint64  `json:"writeTotal"`
}
