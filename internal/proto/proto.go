// Package proto holds the types that the orchestration server and the client
// agent exchange.
package proto

import (
	"encoding/json"
	"time"
)

// Boot modes, passed to the client on the kernel command line.
const (
	ModeInventory  = "inventory"
	ModeHypervisor = "hypervisor"
	ModeStorage    = "storage" // exports its drives over iSCSI, runs no VM
)

// Message types on the agent's control connection.
const (
	MsgHello   = "hello"   // agent -> server, first message
	MsgWelcome = "welcome" // server -> agent, answer to hello
	MsgStatus  = "status"  // agent -> server, periodic
	MsgVMOff   = "vmoff"   // agent -> server, VMOff
	MsgNVRAM   = "nvram"   // agent -> server, UEFI variables changed. Only from agents up to version 1.9
	MsgVMStore = "vmstore" // agent -> server, what a VM keeps outside of its disks changed (VMStore)
	MsgCommand = "command" // server -> agent
	MsgResult  = "result"  // agent -> server

	MsgInventory     = "inventory" // agent -> server, the hardware changed
	MsgMenu          = "menu"      // agent -> server, somebody chose an entry (MenuPick)
	MsgTerminalCerts = "rdp.certs" // agent -> server, certificates of remote computers that were seen first (map of Terminal.Certs)
)

// Commands the server sends.
const (
	CmdVMStart     = "vm.start"
	CmdVMShutdown  = "vm.shutdown" // VMAction, like the next ones
	CmdVMStop      = "vm.stop"
	CmdVMReset     = "vm.reset"
	CmdVMPause     = "vm.pause"
	CmdVMResume    = "vm.resume"
	CmdVMTestDrive = "vm.testdrive" // VMTestDrive
	CmdVMNet       = "vm.net"       // NetChange
	CmdVNCOpen     = "vnc.open"
	CmdSetDNS      = "dns.set"
	CmdNetTry      = "net.try"   // NetTry
	CmdNetRenew    = "net.renew" // ask DHCP again now
	CmdNetReach    = "net.reach" // list of NetPort, answered with a list of NetReach
	CmdWake        = "net.wake"  // WakeUp: turn on machines in the client's own network
	CmdReboot      = "host.reboot"
	CmdPowerOff    = "host.poweroff"
	CmdRefresh     = "inventory.refresh"
	CmdTest        = "job.test"
	CmdBackup      = "job.backup"
	CmdRestore     = "job.restore"
	CmdBackupTest  = "job.backuptest"     // StartBackupTest
	CmdTestPicture = "backuptest.picture" // the ID of its job, answers with a ScreenPicture
	CmdBackups     = "backup.list"        // answers with a list of image.Found
	CmdJobCancel   = "job.cancel"
	CmdScreen      = "screen.picture" // ScreenRequest, answered with a ScreenPicture. Windows agents know it too
	CmdSAN         = "san.apply"

	CmdBitLockerTest = "bitlocker.test"
	CmdUnlock        = "vm.unlock"      // VMAction: type the BitLocker key now
	CmdType          = "vm.type"        // type a text into the VM
	CmdTypeCancel    = "vm.type.cancel" // VMAction: stop typing
	CmdUSB           = "vm.usb"         // hand a USB device to the VM or take it back
	CmdConsole       = "console.set"    // new console settings

	CmdTerminalHome    = "rdp.home"         // RDP that the client offers whenever nothing else runs, or null
	CmdTerminalStart   = "rdp.start"        // RDP that was chosen in the menu now
	CmdTerminalEnd     = "rdp.end"          // disconnect the remote terminal
	CmdInstallContinue = "install.continue" // InstallContinue
	CmdMenu            = "menu.show"        // Menu for the client's own monitor
	CmdMedia           = "vm.media"         // change or eject the disc in a CD/DVD drive
	CmdDiskTest        = "disk.test"        // open a disk for a moment. Answers with a DiskInfo
	CmdDiskMake        = "disk.make"        // make a disk file on the client's own drive
	CmdFiles           = "disk.list"        // answers with the files in a folder of the client's own drive
	CmdDiskCopy        = "job.copy"         // CopyDisk, as a job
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
	Once      bool      `json:"once"`      // started this way by a "next start only" choice
	Fallback  bool      `json:"fallback"`  // started because the chosen drive could not be started
	Inventory Inventory `json:"inventory"`

	NetTry    string `json:"netTry,omitempty"`    // the NetTry whose address it has now
	NetFailed string `json:"netFailed,omitempty"` // the last one that didn't work
}

type Welcome struct {
	ClientID int    `json:"clientId"`
	Name     string `json:"name"`
	DNS      DNS    `json:"dns"`
	// Usual are the DNS settings for a static address where DNS says nothing.
	Usual DNS `json:"usual"`
	// KeepNet confirms the address in Hello.NetTry.
	KeepNet bool `json:"keepNet,omitempty"`
	// Display says whether the client may use the driver of its graphics chip.
	Display Display `json:"display"`
	// Own is what the client shows on its own monitor.
	Own OwnScreen `json:"own"`
	// Cards are the graphics cards that VMs of this client want.
	Cards []GPURef `json:"cards,omitempty"`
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
	// Cards are the same graphics chips, with what matters for giving one to a VM.
	Cards []GraphicsCard `json:"cards,omitempty"`
	// Monitors are those that are connected now. The first one shows the VMs.
	Monitors []Monitor `json:"monitors,omitempty"`
	// GraphicsProblem says why the client only has the picture that its firmware
	// set up, and no driver. Empty when all is well.
	GraphicsProblem string `json:"graphicsProblem,omitempty"`

	// The rest is only shown, so that the administrator sees everything.
	Board   string         `json:"board"`
	Modules []MemoryModule `json:"modules"`
	Devices []Device       `json:"devices"`

	// What a UEFI machine could start from its own drives, in the firmware's order.
	BootEntries []BootEntry `json:"bootEntries"`

	// WindowsKey is the product key that the PC's maker stored in its firmware.
	// The web interface gets it only when somebody asks for it.
	WindowsKey string `json:"windowsKey,omitempty"`
}

type BootEntry struct {
	Number    string `json:"number"`    // 0001
	Name      string `json:"name"`      // Windows Boot Manager
	Partition string `json:"partition"` // same as Partition.ID
	File      string `json:"file"`      // \EFI\ubuntu\shimx64.efi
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

	// USB only, see USBRef.
	Kind   string `json:"kind,omitempty"`
	Serial string `json:"serial,omitempty"`
}

type Disk struct {
	Name       string      `json:"name"` // sda
	Path       string      `json:"path"` // stable /dev/disk/by-id path when there is one
	Model      string      `json:"model"`
	Serial     string      `json:"serial"`
	SizeBytes  uint64      `json:"sizeBytes"`
	Transport  string      `json:"transport"` // sata, nvme, usb...
	Rotational bool        `json:"rotational"`
	BootDrive  bool        `json:"bootDrive"`          // the client's own iPXE drive
	Borrowed   bool        `json:"borrowed,omitempty"` // a USB drive that is plugged into another machine
	Partitions []Partition `json:"partitions"`

	Table     string `json:"table"`     // partition table: gpt, dos or nothing
	TableID   string `json:"tableId"`   // its GUID, or the disk signature of a dos table
	BIOSBoot  bool   `json:"biosBoot"`  // the first sector holds a program to start
	BIOSDrive string `json:"biosDrive"` // number that the BIOS gave it at this start, such as 0x81
}

// Partition is a file system. A drive without partitions that holds a file
// system directly has one with the drive's own name.
type Partition struct {
	Name      string `json:"name"`
	Path      string `json:"path"` // stable, like Disk.Path
	SizeBytes uint64 `json:"sizeBytes"`
	FSType    string `json:"fsType"`
	Label     string `json:"label"`
	Type      string `json:"type"` // of the partition table entry: a GUID, or 0x7
	ID        string `json:"id"`   // unique GUID, or disk signature and number: 1a2b3c4d-01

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
	MaxMb   int    `json:"maxMb,omitempty"` // the fastest link it can have
	Carrier bool   `json:"carrier"`
	Boot    bool   `json:"boot"` // the adapter the client network-booted from
	Wake    bool   `json:"wake"` // it can turn the client on (Wake-on-LAN)
}

type DNS struct {
	Search  string   `json:"search"`
	Servers []string `json:"servers"`
}

// VMConfig is a virtual machine of a client.
type VMConfig struct {
	UUID      string   `json:"uuid"`
	Cores     int      `json:"cores"`
	MemoryMB  int      `json:"memoryMb"`
	Firmware  string   `json:"firmware"` // "bios" or "uefi"
	Disks     []VMDisk `json:"disks"`    // in the order in which the VM tries to start from them
	NICs      []VMNIC  `json:"nics"`
	LocalTime bool     `json:"localTime"` // clock in local time, as Windows expects
	AutoStart bool     `json:"autoStart"`
	Screen    string   `json:"screen"` // one of ScreenSizes, ScreenAuto or ScreenFull
	USB       []USBRef `json:"usb,omitempty"`

	// Both need UEFI.
	TPM        string `json:"tpm,omitempty"`        // TPMVirtual, TPMHost or empty for none
	SecureBoot bool   `json:"secureBoot,omitempty"` // with Microsoft's keys, as on a PC that is sold with Windows

	GPU *GPURef `json:"gpu,omitempty"` // a graphics card of the client, which the VM has for itself. Needs UEFI

	// Only in settings from before CD/DVD drives were part of Disks, see Migrate.
	OldBoot string  `json:"boot,omitempty"`
	OldISO  *ISORef `json:"iso,omitempty"`
}

type ISORef struct {
	Storage string `json:"storage"`
	Path    string `json:"path"`
}

type VMNIC struct {
	Adapter string `json:"adapter"` // MAC of the client's physical adapter it is bridged to
	Model   string `json:"model"`   // "e1000e" or "virtio"
	MAC     string `json:"mac"`
	VLAN    int    `json:"vlan,omitempty"` // 0 for none, see NetChange
	// Switch says whether the server sets the port of the network switch to match
	// the VLAN. The client doesn't use it.
	Switch string `json:"switch,omitempty"`
}

// Where the TPM of a VM comes from.
const (
	TPMVirtual = "virtual" // TPM 2.0 in software, its own for each VM
	TPMHost    = "host"    // the chip of the client, for one VM at a time
)

// VMStore is what a VM keeps outside of its disks. A part that did not change is empty.
type VMStore struct {
	VM         string `json:"vm,omitempty"`
	SecureBoot bool   `json:"secureBoot,omitempty"` // NVRAM belongs to the firmware with Secure Boot
	NVRAM      []byte `json:"nvram,omitempty"`      // UEFI variables
	TPM        []byte `json:"tpm,omitempty"`        // of a virtual TPM
}

// What VMNIC.Switch can be, besides empty for nothing.
const (
	SwitchPort   = "port"   // the port of the client
	SwitchRouter = "router" // and all ports on the way to the router
)

// NetChange puts the network adapters of a VM or container that runs into other
// VLANs. Frames in a VLAN have its tag on the cable, and none in the VM or container.
type NetChange struct {
	ID    string         `json:"id"`    // StartVM.VMID or StartCT.ID
	VLANs map[string]int `json:"vlans"` // by the adapter's MAC address in the VM or container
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

// SourceLocal is the kind of an ISOSource that is a folder on the machine
// itself, in Path. Only the server uses it, for its own drives.
const SourceLocal = "local"

// InstallVM is the VMID that the temporary VM of an installation reports.
const InstallVM = "install"

type StartVM struct {
	VMID   string   `json:"vmId,omitempty"` // tells the VMs of a client apart. One of them can have an empty one
	Config VMConfig `json:"config"`
	// Sources say how to open the disks that are not whole local drives, by VMDisk.ID.
	Sources map[string]*DiskSource `json:"sources,omitempty"`
	NVRAM   []byte                 `json:"nvram,omitempty"`
	TPM     []byte                 `json:"tpm,omitempty"` // contents of the virtual TPM, empty for a new one
	// Install makes this a temporary VM that installs an operating system on
	// the client's own drive, or on a disk of a VM. It ends when the installer wants to restart.
	Install *Install `json:"install,omitempty"`
	// Several allows it while other VMs run on this client.
	Several bool `json:"several,omitempty"`
	// Monitor is the size of the monitor that the client had last, such as
	// 1920x1080. It counts for an automatic screen size when it has none now.
	Monitor string `json:"monitor,omitempty"`

	Console Console        `json:"console"`
	Unlock  []BitLockerKey `json:"unlock,omitempty"` // for the drives of this VM
}

// Menu is shown on the client's own monitor while no VM runs. Without entries there is none.
type Menu struct {
	Entries []MenuEntry `json:"entries"`
	Default string      `json:"default"`           // an entry's ID
	Seconds int         `json:"seconds,omitempty"` // until the default is taken, 0 for no countdown
	Note    string      `json:"note,omitempty"`    // such as why the last choice failed
	Hidden  bool        `json:"hidden,omitempty"`  // it only comes up when somebody presses F12
}

// MenuEntry is one line. The client only sends back its ID.
type MenuEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Hint string `json:"hint,omitempty"`
}

type MenuPick struct {
	ID string `json:"id"`
}

// BitLockerKey is a recovery key that the client may have to type.
type BitLockerKey struct {
	KeyIDs []string `json:"keyIds"`
	Key    string   `json:"key"`
}

// Console says how people use the VM of a client. The zero value is the default.
type Console struct {
	NoScreen bool   `json:"noScreen"` // no VM is shown on the client's own monitor. The server sets it when none is chosen
	NoSound  bool   `json:"noSound"`
	Layout   string `json:"layout"` // keyboard layout set inside the VM
	// Monitor is the VM for the client's own monitor. No other is shown there,
	// except one that has a graphics card of its own.
	Monitor string `json:"monitor,omitempty"`
	// Own comes with it. The server keeps it apart.
	Own OwnScreen `json:"own,omitzero"`
}

// OwnScreen is how a client uses its own monitor.
type OwnScreen struct {
	ShowStart bool   `json:"showStart"` // the text of the start and of this client, otherwise they stay hidden
	PowerOff  bool   `json:"powerOff"`  // turn the client off when the system in its VM was shut down
	Fill      bool   `json:"fill"`      // the picture fills the monitor, also where that changes its shape
	Size      string `json:"size"`      // of the monitor, when it is not found or not the right one. Such as 1920x1080
	// Picture names the picture that is shown while everything starts. Empty for none.
	Picture string `json:"picture,omitempty"`
}

// VMAction is what a command for a VM needs to know: which one.
type VMAction struct {
	VM string `json:"vm,omitempty"` // StartVM.VMID
}

type TypeText struct {
	VM       string `json:"vm,omitempty"`
	Text     string `json:"text"`
	Layout   string `json:"layout"`
	PerSec   int    `json:"perSec"`   // characters per second
	CapsLock bool   `json:"capsLock"` // it is on in the VM
}

type USBAction struct {
	VM     string `json:"vm,omitempty"`
	ID     string `json:"id"` // like Device.ID
	Attach bool   `json:"attach"`
}

type Install struct {
	ID     string `json:"id"`
	Answer []byte `json:"answer"` // autounattend.xml
	// WinAgent asks for the Windows agent next to the answer file. The client
	// gets that program from the server itself.
	WinAgent bool `json:"winAgent,omitempty"`
	// Drivers asks for the chosen drivers on the same CD. The client gets them
	// from the server as a zip file.
	Drivers bool `json:"drivers,omitempty"`
	// Pause means that Setup waits for CmdInstallContinue before it erases the drive.
	Pause bool `json:"pause,omitempty"`
	// VMD lists the Intel VMD controllers that the drivers know, by PCI device ID.
	VMD []string `json:"vmd,omitempty"`
	// Target is the ID of the VM's own disk to install on. Without it, that is
	// the whole drive among the disks.
	Target string `json:"target,omitempty"`
	// Linux starts the Debian installer instead of Windows Setup.
	Linux *InstallLinux `json:"linux,omitempty"`
}

// InstallLinux says where the Debian installer is.
type InstallLinux struct {
	Kernel  string   `json:"kernel"`  // address
	Initrd  []string `json:"initrd"`  // addresses of its parts, in this order
	Command string   `json:"command"` // the kernel's arguments
}

// InstallContinue ends the pause of an installation.
type InstallContinue struct {
	ID      string   `json:"id"`
	Drivers bool     `json:"drivers"` // more drivers were chosen meanwhile
	VMD     []string `json:"vmd"`
}

// Names on the CD with the answer file.
const (
	DriverDir    = "drivers"      // folders with .inf files
	ContinueFile = "continue.txt" // Setup waits for it
)

// DriverLog is on the Windows partition: what DISM said about the drivers.
const DriverLog = `Windows/Panther/orch-drivers.log`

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

	DriversAdded  int      `json:"driversAdded,omitempty"`
	DriversFailed []string `json:"driversFailed,omitempty"`
}

type VNCOpen struct {
	VM     string `json:"vm,omitempty"`
	Own    bool   `json:"own,omitempty"` // whatever is on the client's own monitor
	Tunnel string `json:"tunnel"`
}

type Status struct {
	Host HostStatus `json:"host"`
	VM   VMStatus   `json:"vm"` // the one on the monitor, or else the one that runs longest
	// VMs are all that run, and those whose last start failed.
	VMs      []VMStatus      `json:"vms,omitempty"`
	Install  *InstallStatus  `json:"install,omitempty"` // the last installation since the client started
	Job      *JobStatus      `json:"job,omitempty"`     // the running job, or the last one since the client started
	SAN      *SANStatus      `json:"san,omitempty"`
	Shares   []ShareStatus   `json:"shares,omitempty"`
	Lends    []string        `json:"lends,omitempty"` // IDs of the disks that other clients can use now
	Terminal *TerminalStatus `json:"rdp,omitempty"`
	Net      *NetStatus      `json:"net,omitempty"`

	Containers []CTStatus     `json:"containers,omitempty"`
	NetTest    *NetTestStatus `json:"netTest,omitempty"`
	NetFlow    *FlowStatus    `json:"netFlow,omitempty"`
	Sensors    []SensorStatus `json:"sensors,omitempty"`
}

// Running lists the VMs that run.
func (s *Status) Running() []VMStatus {
	if s == nil {
		return nil
	}
	l := s.VMs
	if len(l) == 0 {
		l = []VMStatus{s.VM}
	}
	var out []VMStatus
	for _, v := range l {
		if v.State != VMStopped && v.State != "" {
			out = append(out, v)
		}
	}
	return out
}

// RunsVM returns the state of a VM that runs, or nil.
func (s *Status) RunsVM(id string) *VMStatus {
	for _, v := range s.Running() {
		if v.VMID == id {
			return &v
		}
	}
	return nil
}

// Kinds of jobs. A client does one at a time, and never while its VMs run.
const (
	JobTest    = "test"
	JobBackup  = "backup"
	JobRestore = "restore"
	JobCopy    = "copy" // of a VM's disk, for root images
	// JobBackupTest restores a backup into a file, starts a VM from it and deletes it again.
	JobBackupTest = "backuptest"
)

// States of a job and of each test in it.
const (
	JobWaiting  = "waiting" // a test, or a backup or restore until the PC has restarted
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
	Output  string       `json:"output,omitempty"` // last lines of the backup or restore command
	Bytes   uint64       `json:"bytes,omitempty"`  // size of the finished backup
	Rate    float64      `json:"rate,omitempty"`   // backup and restore: bytes per second
	Left    int64        `json:"left,omitempty"`   // and the seconds that are left, 0 when unknown
	Boot    string       `json:"boot,omitempty"`   // finished backup: uefi or bios, how its drive starts

	System string      `json:"system,omitempty"` // copy: the Windows that is on the disk
	Scan   *ScanResult `json:"scan,omitempty"`   // virus scan

	Untouched bool `json:"untouched,omitempty"` // restore: nothing was written to the drive

	// Drives are the only ones that the job needs. VMs can go on beside it, unless
	// they use one of them. Empty: it needs the whole machine.
	Drives []string `json:"drives,omitempty"`
}

func (j *JobStatus) Running() bool { return j != nil && j.State == JobRunning }

type TestResult struct {
	ID      string  `json:"id"` // cpu, memory, log, disk:<path> or net:<mac>. Of a backup test: one of the Check constants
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
	// Beside lets VMs go on that don't use the tested drives. For tests of drives only.
	Beside bool `json:"beside,omitempty"`
}

// StartBackup copies a drive with a command that the administrator can edit.
// The client mounts the target first and runs the command in a shell.
type StartBackup struct {
	ID      string     `json:"id"`
	Source  string     `json:"source"`           // the drive, checked before the command runs
	Share   *ISOSource `json:"share,omitempty"`  // target: a share
	Device  string     `json:"device,omitempty"` // or a file system on the client's own drives
	Dir     string     `json:"dir"`              // where the target is mounted, /mnt/<name>
	File    string     `json:"file"`             // name of the backup file, or folder, in Dir
	Command string     `json:"command"`

	// For the description that is saved with the backup.
	Method string    `json:"method"`
	Client string    `json:"client"`
	Drive  string    `json:"drive"`
	Time   time.Time `json:"time"`

	// Scheduled backups. Check reads the backup again and compares it with the drive.
	Check    bool   `json:"check,omitempty"`
	ClientID int    `json:"clientId,omitempty"`
	Schedule string `json:"schedule,omitempty"`

	VMDisk *VMDiskJob `json:"vmDisk,omitempty"` // in place of a drive. Then Source is VMDiskDevice

	TPM []byte `json:"tpm,omitempty"` // of the VM with this drive, encrypted by the server
}

// StartRestore writes a backup to a drive, with a command like StartBackup's.
type StartRestore struct {
	ID        string     `json:"id"`
	Target    string     `json:"target"`      // the drive that is erased
	TargetLen uint64     `json:"targetBytes"` // its size, as the administrator confirmed it
	Share     *ISOSource `json:"share,omitempty"`
	Device    string     `json:"device,omitempty"`
	Dir       string     `json:"dir"`
	File      string     `json:"file"` // below Dir, can be in a folder
	Command   string     `json:"command"`
	VMDisk    *VMDiskJob `json:"vmDisk,omitempty"` // in place of a drive
}

// VMDiskJob is a disk of the VM that a backup reads or a restore writes.
type VMDiskJob struct {
	VM     string      `json:"vm,omitempty"`
	Drive  string      `json:"drive"` // how requests and backups name it
	Disk   VMDisk      `json:"disk"`
	Source *DiskSource `json:"source,omitempty"` // nil while the VM runs
	// Container is set when it is the disk of this container.
	Container string `json:"container,omitempty"`
}

// VMDiskDevice is where the client shows such a disk for the time of the job.
const VMDiskDevice = "/dev/nbd0"

type ListBackups struct {
	Device string `json:"device"` // a file system on the client's own drives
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

// ScreenRequest asks for a small picture of a screen.
type ScreenRequest struct {
	VM    *string `json:"vm,omitempty"`  // left out, a VM or a container's desktop
	Own   bool    `json:"own,omitempty"` // whatever is on the client's own monitor, also text
	Width int     `json:"width"`
}

// ScreenPicture is a JPEG, or the reason why there is nothing to see.
type ScreenPicture struct {
	JPEG []byte `json:"jpeg,omitempty"`
	Note string `json:"note,omitempty"`
}

// NetRate is the traffic of one network adapter.
type NetRate struct {
	Name string  `json:"name"`
	MAC  string  `json:"mac"`
	RxPS float64 `json:"rxPs"` // bytes per second
	TxPS float64 `json:"txPs"`
	Up   bool    `json:"up"`
	// SpeedMb is the speed that adapter and switch agreed on, MaxMb the
	// fastest one that the adapter can do. 0 means unknown.
	SpeedMb int `json:"speedMb,omitempty"`
	MaxMb   int `json:"maxMb,omitempty"`
	// Main marks the adapter that leads to the orchestration server.
	Main bool `json:"main,omitempty"`
}

// VM states.
const (
	VMStopped = "stopped"
	VMRunning = "running"
	VMPaused  = "paused"
)

type VMStatus struct {
	VMID       string     `json:"vmId,omitempty"` // StartVM.VMID of the one that runs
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

	Width  int    `json:"width,omitempty"` // of the VM's picture now, 0 when unknown
	Height int    `json:"height,omitempty"`
	Best   string `json:"best,omitempty"` // size that the VM's own monitor asks for, such as 1920x1080

	USB    []string `json:"usb,omitempty"` // IDs of the client's USB devices that the VM has
	Typing *Typing  `json:"typing,omitempty"`
	Files  string   `json:"files,omitempty"`  // where the extra drive for files is, empty without one
	Unlock *Unlock  `json:"unlock,omitempty"` // the last BitLocker recovery screen since the VM started
	Screen string   `json:"screen,omitempty"` // the client's own monitor, see below
	Sound  string   `json:"sound,omitempty"`  // name of the client's sound output that the VM uses

	SilentVLANs []int `json:"silentVlans,omitempty"` // in which it sent something and nothing ever came back
}

// What the client's own monitor shows while a VM runs.
const (
	ScreenVM     = "vm"
	ScreenStatus = "status" // somebody at the client switched to the status screen
	ScreenNone   = "none"   // Linux has no picture on this client, only text
	ScreenCard   = "card"   // the VM has a graphics card, so its picture is on the monitor at that
)

// VMOff tells that the system in a VM turned it off by itself, so not after a
// command of the server.
type VMOff struct {
	VM string `json:"vm"`
}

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
	ID       string  `json:"id"`   // VMDisk.ID
	Name     string  `json:"name"` // device path, or DiskSource.Label
	CDROM    bool    `json:"cdrom"`
	Size     uint64  `json:"size"`
	ReadPS   float64 `json:"readPs"`
	WritePS  float64 `json:"writePs"`
	ReadTot  uint64  `json:"readTotal"`
	WriteTot uint64  `json:"writeTotal"`
}

// SANConfig exports drives over iSCSI. An empty list ends the export.
type SANConfig struct {
	Targets  []SANTarget `json:"targets"`
	ReadOnly bool        `json:"readOnly"`
	Shared   bool        `json:"shared"` // several computers may use a drive at the same time
	User     string      `json:"user"`   // empty: no sign-in
	Password string      `json:"password"`
}

type SANTarget struct {
	IQN  string `json:"iqn"`
	Disk string `json:"disk"` // Disk.Path
	Name string `json:"name"` // model, shown to the computers
}

type SANStatus struct {
	Targets []SANTargetStatus `json:"targets"`
	Peers   []string          `json:"peers"` // addresses of the connected computers
}

type SANTargetStatus struct {
	IQN       string   `json:"iqn"`
	Disk      string   `json:"disk"`
	Error     string   `json:"error,omitempty"`
	Computers []string `json:"computers"` // names of the connected initiators
	ReadPS    float64  `json:"readPs"`
	WritePS   float64  `json:"writePs"`
	ReadTot   uint64   `json:"readTotal"`
	WriteTot  uint64   `json:"writeTotal"`
}

// Connected counts the connections to all targets.
func (s *SANStatus) Connected() int {
	n := 0
	if s != nil {
		for _, t := range s.Targets {
			n += len(t.Computers)
		}
	}
	return n
}

// VMTestDrive adds or removes a small empty VirtIO drive while the VM runs, so
// that its Windows can try the driver.
type VMTestDrive struct {
	VM string `json:"vm,omitempty"`
	On bool   `json:"on"`
}
