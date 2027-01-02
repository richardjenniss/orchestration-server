package proto

import (
	"fmt"
	"slices"
	"time"
)

// Where a disk of a VM is.
const (
	DiskDrive = "drive" // a whole drive of the client
	DiskFile  = "file"  // a file on a storage of the server's list
	DiskLocal = "local" // a file on a drive of the client
	DiskSAN   = "san"   // block storage, through a saved connection
	DiskClone = "clone" // this client's own copy of a root image
	DiskLent  = "lent"  // on a drive of another client, whose VM runs here for now
)

// VMDisk is a hard disk or CD/DVD drive of a VM.
type VMDisk struct {
	// ID is unique in the VM and never changes. QEMU's device has this name,
	// and its node is called Node().
	ID    string `json:"id"`
	CDROM bool   `json:"cdrom,omitempty"`
	Kind  string `json:"kind,omitempty"` // empty for a CD/DVD drive without a disc
	Bus   string `json:"bus,omitempty"`  // "sata" or "virtio". Only for installations: "nvme"

	Path       string `json:"path,omitempty"`       // DiskDrive: Disk.Path. DiskLocal: Partition.Path
	Storage    string `json:"storage,omitempty"`    // DiskFile
	File       string `json:"file,omitempty"`       // DiskFile and DiskLocal. Can contain placeholders
	Format     string `json:"format,omitempty"`     // of the file, one of DiskFormats
	Bytes      uint64 `json:"bytes,omitempty"`      // size of a file that is made at the first start
	Connection string `json:"connection,omitempty"` // DiskSAN

	// DiskClone. Place is where the copies go: a storage, a thin storage or a
	// connection. Empty is next to the image.
	Image    string `json:"image,omitempty"`
	Place    string `json:"place,omitempty"`
	Via      string `json:"via,omitempty"`      // thin storage only: SANiSCSI or SANNVMe
	Answer   string `json:"answer,omitempty"`   // saved answers for the first start of Windows
	Computer string `json:"computer,omitempty"` // its computer name. Can contain placeholders
}

// DiskFormats are the kinds of files that can be a hard disk.
var DiskFormats = []string{"raw", "qcow2", "vhdx"}

func (d *VMDisk) Node() string { return d.ID + "n" }

// Empty tells that this is a CD/DVD drive without a disc.
func (d *VMDisk) Empty() bool { return d.CDROM && d.Kind == "" }

// SameDisc compares what is in the drive, not the drive itself.
func (d VMDisk) SameDisc(x VMDisk) bool {
	return d.Kind == x.Kind && d.Path == x.Path && d.Storage == x.Storage && d.File == x.File
}

// SetIDs gives every disk without an ID a free one.
func (c *VMConfig) SetIDs() {
	for i := range c.Disks {
		d := &c.Disks[i]
		if d.ID != "" {
			continue
		}
		name := "disk"
		if d.CDROM {
			name = "cd"
		}
		for n := 0; ; n++ {
			id := fmt.Sprint(name, n)
			if !slices.ContainsFunc(c.Disks, func(x VMDisk) bool { return x.ID == id }) {
				d.ID = id
				break
			}
		}
	}
}

func (c *VMConfig) Disk(id string) *VMDisk {
	for i := range c.Disks {
		if c.Disks[i].ID == id {
			return &c.Disks[i]
		}
	}
	return nil
}

// Migrate brings settings from version 1.6 and older to the current form.
func (c *VMConfig) Migrate() {
	for i := range c.Disks {
		if c.Disks[i].Kind == "" && !c.Disks[i].CDROM {
			c.Disks[i].Kind = DiskDrive
		}
	}
	if c.OldBoot != "" {
		cd := VMDisk{CDROM: true}
		if c.OldISO != nil {
			cd.Kind, cd.Storage, cd.File = DiskFile, c.OldISO.Storage, c.OldISO.Path
		}
		if c.OldBoot == "iso" {
			c.Disks = append([]VMDisk{cd}, c.Disks...)
		} else if c.OldISO != nil {
			c.Disks = append(c.Disks, cd)
		}
	}
	c.OldBoot, c.OldISO = "", nil
	c.SetIDs()
}

// DiskSource tells the client how to reach a disk. Exactly one of Share,
// Device, SAN, NBD and Own is set.
type DiskSource struct {
	Label  string     `json:"label"`            // shown to people
	Share  *ISOSource `json:"share,omitempty"`  // the file is on a share, or a URL
	Device string     `json:"device,omitempty"` // the file is on this file system of the client
	SAN    *SANDisk   `json:"san,omitempty"`
	NBD    *NBDDisk   `json:"nbd,omitempty"`   // another client lends it
	Own    string     `json:"own,omitempty"`   // a file that the agent made itself
	Local  string     `json:"local,omitempty"` // the file is in this folder. Only for VMs and containers of the server itself

	File     string `json:"file,omitempty"` // below Share, Device or Local
	Format   string `json:"format,omitempty"`
	ReadOnly bool   `json:"readOnly,omitempty"`
	// Create makes the file with this size if it does not exist. Only for Device and Local.
	Create uint64 `json:"create,omitempty"`
	// Prepare is done once, before the first start of a copy of a root image.
	Prepare *Prepare `json:"prepare,omitempty"`
}

// Prepare gives the Windows on a copied disk an identity of its own.
type Prepare struct {
	Answer []byte `json:"answer"` // unattend.xml, which Windows reads at its first start
}

// CopyDisk copies a whole disk to another one. Both are opened like those of a VM.
type CopyDisk struct {
	ID    string     `json:"id"`
	From  VMDisk     `json:"from"`
	Read  DiskSource `json:"read"`
	To    DiskSource `json:"to"`
	Bytes uint64     `json:"bytes"`
	Blank bool       `json:"blank"` // the target is new and reads as zeros
	// Sysprep refuses a Windows that sysprep did not prepare.
	Sysprep bool `json:"sysprep"`
	// Plain copies without a look at what is on the disk. The target is a new
	// file, which goes away again when the copy fails.
	Plain bool `json:"plain,omitempty"`
}

// CmdLend lends disks of this client to another one. It always has the full
// list. What is lent already stays as it is.
const CmdLend = "lend.apply"

// LendUser is the name that belongs to the key of every lent disk.
const LendUser = "client"

// Lend is a disk of this client that a VM on another client uses.
type Lend struct {
	ID     string     `json:"id"`
	Disk   VMDisk     `json:"disk"`
	Source DiskSource `json:"source"`
	Port   int        `json:"port"`
	Key    string     `json:"key"` // hex, made anew for every start
}

// NBDDisk is how the other client reaches it.
type NBDDisk struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	Key  string `json:"key"`
}

// Kinds of block storage.
const (
	SANiSCSI = "iscsi"
	SANNVMe  = "nvme"
	SANCeph  = "ceph"
)

// SANDisk is one disk on block storage, with everything that is needed to open it.
type SANDisk struct {
	Kind      string   `json:"kind"`
	Hosts     []string `json:"hosts"`            // host:port. Several only for Ceph's monitors
	Target    string   `json:"target,omitempty"` // IQN, or NQN of the subsystem
	LUN       int      `json:"lun,omitempty"`    // or the number of the NVMe namespace
	Initiator string   `json:"initiator,omitempty"`
	HostID    string   `json:"hostId,omitempty"` // UUID, NVMe only
	User      string   `json:"user,omitempty"`
	Password  string   `json:"password,omitempty"`
	Pool      string   `json:"pool,omitempty"`
	Namespace string   `json:"namespace,omitempty"` // of the Ceph pool
	Image     string   `json:"image,omitempty"`
	Snapshot  string   `json:"snapshot,omitempty"` // of the Ceph image, which is then only read
}

// ChangeMedia puts a disc into a CD/DVD drive of the running VM. Without a
// Source the drive is emptied.
type ChangeMedia struct {
	VM     string      `json:"vm,omitempty"`
	Disk   VMDisk      `json:"disk"`
	Source *DiskSource `json:"source,omitempty"`
}

// DiskInfo is what a client sees when it opens a disk.
type DiskInfo struct {
	Bytes  uint64 `json:"bytes"`
	Format string `json:"format"`
}

// LocalFile asks for a file or folder on a file system of the client.
type LocalFile struct {
	Device string `json:"device"`
	Path   string `json:"path"`
	Format string `json:"format,omitempty"` // for CmdDiskMake
	Bytes  uint64 `json:"bytes,omitempty"`
}

type FileEntry struct {
	Name     string    `json:"name"`
	Dir      bool      `json:"dir"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
}
