package proto

import (
	"strings"
	"time"
)

// Virus scans of a client's drives.

// JobScan is the kind of job.
const JobScan = "scan"

const (
	CmdScan    = "scan.start"
	CmdScanAct = "scan.act"
)

// What to do with an infected file.
const (
	ScanReport     = "report"
	ScanQuarantine = "quarantine"
	ScanDelete     = "delete"
	ScanRestore    = "restore" // from quarantine back to its place
	ScanPurge      = "purge"   // from quarantine for good
)

type StartScan struct {
	ID       string   `json:"id"`
	Thorough bool     `json:"thorough"`         // every file, not only the usual places
	Action   string   `json:"action"`           // ScanReport, ScanQuarantine or ScanDelete
	Keys     []string `json:"keys"`             // BitLocker recovery keys
	Allow    []string `json:"allow"`            // SHA-256 of files that the administrator trusts
	Drives   []string `json:"drives,omitempty"` // Disk.Path of the drives to scan. Empty: all but USB drives
}

// States of a finding.
const (
	FoundOpen        = "found"
	FoundQuarantined = "quarantined"
	FoundDeleted     = "deleted"
	FoundRestored    = "restored"
)

// Finding is an infected file.
type Finding struct {
	Volume     string    `json:"volume"`     // path of the partition
	VolumeName string    `json:"volumeName"` // for people
	Path       string    `json:"path"`       // within it, with /
	Virus      string    `json:"virus"`
	Size       int64     `json:"size"`
	SHA256     string    `json:"sha256"`
	State      string    `json:"state"`
	System     bool      `json:"system,omitempty"`     // the system may need it to start, so it isn't removed by itself
	Detail     string    `json:"detail,omitempty"`     // why nothing was done
	Quarantine string    `json:"quarantine,omitempty"` // its name there
	Time       time.Time `json:"time"`
}

// ScanResult is part of the job's status.
type ScanResult struct {
	Files       int       `json:"files"`
	Bytes       uint64    `json:"bytes"`
	Definitions string    `json:"definitions"` // their date
	Findings    []Finding `json:"findings"`
	More        int       `json:"more,omitempty"`  // findings beyond the limit
	Notes       []string  `json:"notes,omitempty"` // what was not scanned
}

// ScanAct does something with one finding later.
type ScanAct struct {
	Finding Finding  `json:"finding"`
	Action  string   `json:"action"`
	Keys    []string `json:"keys"`
}

// SystemFile says whether a system may need a file to start. Such a file is
// never removed by itself. root says what is on the volume.
func SystemFile(root VolumeKind, p string) bool {
	p = strings.ToLower(strings.TrimPrefix(p, "/"))
	in := func(dirs ...string) bool {
		for _, d := range dirs {
			if p == d || strings.HasPrefix(p, d+"/") {
				return true
			}
		}
		return false
	}
	switch root {
	case VolumeEFI:
		return true
	case VolumeLinux:
		return !in("usr/local") && in("usr", "bin", "sbin", "lib", "lib32", "lib64", "boot", "etc")
	case VolumeWindows:
		return !in("windows/temp") && in("windows", "efi", "boot", "recovery", "bootmgr", "bootnxt", "bootmgr.efi")
	}
	return in("efi", "boot", "recovery", "bootmgr", "bootnxt", "bootmgr.efi") // may be a separate start partition
}

type VolumeKind int

const (
	VolumeData VolumeKind = iota
	VolumeWindows
	VolumeLinux
	VolumeEFI
)
