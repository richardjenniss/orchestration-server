package proto

import "time"

// What is on a drive, and how full it is. Nothing is changed for that.
const (
	CmdLayout  = "drive.layout"  // ReadLayout, answered with a list of DriveLayout
	CmdFolders = "drive.folders" // ReadFolders, answered with a FolderSizes

	LayoutTimeout  = 3 * time.Minute
	FoldersTimeout = 10 * time.Minute
)

// ReadLayout asks about drives of the client, or about one disk of a VM.
type ReadLayout struct {
	Paths []string `json:"paths,omitempty"` // Disk.Path
	Keys  []string `json:"keys,omitempty"`  // of BitLocker

	VM     string      `json:"vm,omitempty"`
	Disk   *VMDisk     `json:"disk,omitempty"`
	Source *DiskSource `json:"source,omitempty"` // only needed while the VM is off
}

// DriveLayout is a drive with everything on it, in the order of the drive.
type DriveLayout struct {
	Path  string       `json:"path"`
	Size  uint64       `json:"size"`
	Table string       `json:"table"` // gpt, dos or nothing
	Parts []LayoutPart `json:"parts"`
	Error string       `json:"error,omitempty"` // why there is nothing to show
	At    time.Time    `json:"at"`              // when the server got it
	Live  bool         `json:"live"`            // a VM was using the drive
}

// LayoutPart is a partition, or free space between partitions.
type LayoutPart struct {
	Free   bool   `json:"free,omitempty"`
	Number int    `json:"number,omitempty"` // 0 for a file system without a partition
	Name   string `json:"name,omitempty"`   // sda1
	Path   string `json:"path,omitempty"`   // Partition.Path
	ID     string `json:"id,omitempty"`     // Partition.ID
	Start  uint64 `json:"start"`            // in bytes
	Size   uint64 `json:"size"`
	FSType string `json:"fsType,omitempty"`
	Label  string `json:"label,omitempty"`
	Role   string `json:"role,omitempty"` // what the partition table says about it

	// Total is the size of the file system, or 0 when it is not known. Note says why.
	Total uint64 `json:"total,omitempty"`
	Used  uint64 `json:"used"`
	Note  string `json:"note,omitempty"`

	Group   string         `json:"group,omitempty"` // the volume group of LVM
	Volumes []LayoutVolume `json:"volumes,omitempty"`
}

// LayoutVolume is a logical volume. In a thin pool it can be larger than the drive.
type LayoutVolume struct {
	Name string `json:"name"`
	What string `json:"what,omitempty"` // filled in by the server, which made it
	Size uint64 `json:"size"`
	Used uint64 `json:"used"`
	Thin bool   `json:"thin,omitempty"`
	Pool bool   `json:"pool,omitempty"`
}

// ReadFolders asks for the biggest folders of a partition.
type ReadFolders struct {
	Drive     string   `json:"drive"`     // Disk.Path
	Partition string   `json:"partition"` // Partition.Path
	Keys      []string `json:"keys,omitempty"`
}

// FolderSizes are the biggest folders, the biggest one first. Folders in other
// folders count in both.
type FolderSizes struct {
	Folders []FolderSize `json:"folders"`
	Total   uint64       `json:"total"` // of all files
	Files   int          `json:"files"`
	Partial bool         `json:"partial"` // time ran out
	Skipped int          `json:"skipped"` // folders that can't be read
}

type FolderSize struct {
	Path  string `json:"path"`
	Bytes uint64 `json:"bytes"`
}
