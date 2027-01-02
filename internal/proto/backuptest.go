package proto

// StartBackupTest proves that a backup can be restored: it goes into a file that is
// deleted again, its files are read, and a VM without network starts from it.
type StartBackupTest struct {
	ID      string     `json:"id"`
	Share   *ISOSource `json:"share,omitempty"` // where the backup is
	Dir     string     `json:"dir"`             // and where that gets mounted, /mnt/<name>
	File    string     `json:"file"`            // below Dir
	Command string     `json:"command"`         // restores it to VMDiskDevice
	Bytes   uint64     `json:"bytes"`           // size of the drive that it is from
	Total   uint64     `json:"total"`           // what 100% of the command's progress stand for
	Need    uint64     `json:"need"`            // space that the restored drive takes at most, 0 when unknown

	Device string `json:"device,omitempty"` // file system of the client for the restored drive. Empty: next to the backup
	Folder string `json:"folder"`           // name of the folder that is made there

	Boot   string         `json:"boot,omitempty"` // "uefi" or "bios": how a VM starts from it. Empty: only its files are read
	TPM    []byte         `json:"tpm,omitempty"`  // of the VM that had the drive
	Keys   []string       `json:"keys,omitempty"` // BitLocker recovery keys, to read the files
	Unlock []BitLockerKey `json:"unlock,omitempty"`
}

// The steps of a backup test, by TestResult.ID.
const (
	CheckRestore = "restore"
	CheckFiles   = "files"
	CheckStart   = "start"
	CheckOff     = "off" // the system that started turns itself off when its power button is pressed
)
