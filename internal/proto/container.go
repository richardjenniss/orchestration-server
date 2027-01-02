package proto

// Commands for Linux containers. A client can run several at once, also beside its VM.
const (
	CmdCTStart  = "ct.start"  // StartCT
	CmdCTStop   = "ct.stop"   // CTAction
	CmdCTOpen   = "ct.open"   // CTOpen, like CmdVNCOpen
	CmdCTFront  = "ct.front"  // CTAction: show it on the client's own monitor
	CmdCTSetup  = "ct.setup"  // CTAction: try again to install the desktop and the packages
	CmdCTNet    = "ct.net"    // NetChange
	CmdCTExport = "ct.export" // CTExport, sends the files of a stopped container to the server
)

// CTConfig is a Linux container (LXC).
type CTConfig struct {
	Template string `json:"template"` // its ID on the server
	Cores    int    `json:"cores"`    // 0 for no limit
	MemoryMB int    `json:"memoryMb"` // 0 for no limit
	// Disk holds what the container changed, compared with the template. Without
	// a Kind the changes are in memory and gone when the container stops.
	Disk VMDisk  `json:"disk"`
	NICs []CTNIC `json:"nics"`
	// USB devices of any client or the server, which it gets while it runs.
	USB []USBRef `json:"usb,omitempty"`

	AutoStart  bool `json:"autoStart"`
	Privileged bool `json:"privileged"` // root in the container is root on the client
	NoScreen   bool `json:"noScreen"`   // never on the client's own monitor

	Desktop  bool   `json:"desktop"`
	Screen   string `json:"screen"` // size of the desktop, like VMConfig.Screen
	User     string `json:"user"`   // who the desktop belongs to
	Packages string `json:"packages"`
	Password string `json:"password,omitempty"` // of root and User, as crypt(3) makes it
}

type CTNIC struct {
	Adapter string `json:"adapter"` // like VMNIC.Adapter
	MAC     string `json:"mac"`
	VLAN    int    `json:"vlan,omitempty"` // like VMNIC.VLAN
	Switch  string `json:"switch,omitempty"`
}

type StartCT struct {
	ID       string      `json:"id"`
	Name     string      `json:"name"`
	Host     string      `json:"host"` // the name that the container has for itself
	Config   CTConfig    `json:"config"`
	Template *DiskSource `json:"template"`
	Source   *DiskSource `json:"source,omitempty"`  // of Config.Disk
	Layout   string      `json:"layout"`            // keyboard layout of the desktop
	Monitor  string      `json:"monitor,omitempty"` // like StartVM.Monitor
	// Binds are only for containers of the server itself, so they never travel.
	Binds []CTBind `json:"-"`
}

// CTBind shows a folder of the server in the container.
type CTBind struct {
	From  string // absolute
	To    string // without the first slash
	Write bool
}

type CTAction struct {
	ID   string `json:"id"`
	Kill bool   `json:"kill,omitempty"`
}

// What CTOpen connects to.
const (
	CTShell  = "shell"
	CTScreen = "screen"
)

type CTOpen struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Tunnel string `json:"tunnel"`
}

// CTExport has the client send a tar archive of the container to Path on the server.
type CTExport struct {
	Start StartCT `json:"start"`
	Path  string  `json:"path"`
}

// States of a container.
const (
	CTStarting = "starting"
	CTRunning  = "running"
	CTStopping = "stopping"
	CTStopped  = "stopped"
)

// States of installing the desktop and the packages.
const (
	CTSetupRunning = "running"
	CTSetupDone    = "done"
	CTSetupFailed  = "failed"
)

// CTStatus is one container that runs, or whose last start failed.
type CTStatus struct {
	ID    string `json:"id"`
	State string `json:"state"`
	Error string `json:"error,omitempty"`

	Config    *CTConfig `json:"config,omitempty"` // what it was started with, without the password
	UptimeSec int64     `json:"uptimeSec"`
	CPU       float64   `json:"cpuPercent"` // of the whole client
	Memory    uint64    `json:"memory"`
	RxPS      float64   `json:"netRxPs"`
	TxPS      float64   `json:"netTxPs"`
	DiskSize  uint64    `json:"diskSize"`
	DiskUsed  uint64    `json:"diskUsed"`
	Address   string    `json:"address"`
	USB       []USBPort `json:"usb,omitempty"` // the client's own devices that it has

	Setup      string `json:"setup,omitempty"` // empty when there is nothing to install
	SetupStep  string `json:"setupStep,omitempty"`
	SetupError string `json:"setupError,omitempty"`
	Desktop    bool   `json:"desktop"` // it can be shown now
	Front      bool   `json:"front"`   // it is on the client's own monitor

	SilentVLANs []int `json:"silentVlans,omitempty"` // like VMStatus.SilentVLANs
}

// Terminal input is sent in frames, because it also carries the size of the
// window: one byte for the kind, two for the length, then the data.
const (
	TermData = 0
	TermSize = 1 // columns and rows, two bytes each
)

// RunsCT tells whether a container runs, starts or stops now.
func (s *Status) RunsCT(id string) bool {
	if s != nil {
		for _, c := range s.Containers {
			if c.ID == id && c.State != CTStopped {
				return true
			}
		}
	}
	return false
}
