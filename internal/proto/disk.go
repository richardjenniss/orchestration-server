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
// Device, SAN and Own is set.
type DiskSource struct {
	Label  string     `json:"label"`            // shown to people
	Share  *ISOSource `json:"share,omitempty"`  // the file is on a share, or a URL
	Device string     `json:"device,omitempty"` // the file is on this file system of the client
	SAN    *SANDisk   `json:"san,omitempty"`
	Own    string     `json:"own,omitempty"` // a file that the agent made itself

	File     string `json:"file,omitempty"` // below Share or Device
	Format   string `json:"format,omitempty"`
	ReadOnly bool   `json:"readOnly,omitempty"`
	// Create makes the file with this size if it does not exist. Only for Device.
	Create uint64 `json:"create,omitempty"`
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
}

// ChangeMedia puts a disc into a CD/DVD drive of the running VM. Without a
// Source the drive is emptied.
type ChangeMedia struct {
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
