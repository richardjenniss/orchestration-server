package proto

// A drive of a machine can be shared over the network: its files, or the whole
// drive as a block device.

const (
	CmdShares = "share.apply"

	ShareFiles = "files"
	ShareDrive = "drive"

	ShareNBD = "nbd" // besides SANiSCSI and SANNVMe
)

// ShareDir is where the shared folders are on the machine that shares them. It
// is part of their NFS address.
const ShareDir = "/share"

// Share is one shared folder, or one shared drive.
type Share struct {
	ID    string `json:"id"`
	Name  string `json:"name"`  // of the folder on the network
	Drive string `json:"drive"` // Disk.Path
	What  string `json:"what"`  // ShareFiles or ShareDrive
	Write bool   `json:"write"`

	// User and Password are for SMB, iSCSI and NVMe. Without a user everybody
	// gets in who reaches the machine.
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
	// Allow lists the addresses and networks that may connect over NFS or NBD,
	// which have no password.
	Allow []string `json:"allow,omitempty"`

	Partition string `json:"partition,omitempty"` // of ShareFiles: Partition.Path
	Folder    string `json:"folder,omitempty"`    // below it. Empty: everything
	SMB       bool   `json:"smb,omitempty"`
	NFS       bool   `json:"nfs,omitempty"`

	Via    string `json:"via,omitempty"`    // of ShareDrive: SANiSCSI, SANNVMe or ShareNBD
	Target string `json:"target,omitempty"` // its IQN, NQN or export name
	Port   int    `json:"port,omitempty"`

	Keys []string `json:"keys,omitempty"` // BitLocker recovery keys, only on the way to the machine
}

// States of a share.
const (
	ShareOn      = "on"
	ShareWaiting = "waiting" // the drive is not there
	SharePaused  = "paused"  // a job needs the drive
	ShareFailed  = "failed"
)

type ShareStatus struct {
	ID    string      `json:"id"`
	State string      `json:"state"`
	Error string      `json:"error,omitempty"`
	Users []ShareUser `json:"users"`
}

// ShareUser is a computer that is connected to a share.
type ShareUser struct {
	Address string `json:"address,omitempty"`
	Name    string `json:"name,omitempty"`
	Via     string `json:"via"` // smb, nfs or the kind of block storage
}
