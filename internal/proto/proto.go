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

type Partition struct {
	Name      string `json:"name"`
	SizeBytes uint64 `json:"sizeBytes"`
	FSType    string `json:"fsType"`
	Label     string `json:"label"`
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
	Host HostStatus `json:"host"`
	VM   VMStatus   `json:"vm"`

	Install *InstallStatus `json:"install,omitempty"` // the last installation since the client started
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
