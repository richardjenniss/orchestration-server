package proto

// RDP is a connection to the remote desktop of another computer. The client
// becomes a thin client with it.
type RDP struct {
	ID   string `json:"id"`
	Name string `json:"name"`

	Host     string `json:"host"` // name or address, with :port if it is not the usual one
	AskHost  bool   `json:"askHost,omitempty"`
	User     string `json:"user"`               // DOMAIN\user, user@domain or only the user
	Password string `json:"password,omitempty"` // empty: the person at the client types it

	Gateway         string `json:"gateway,omitempty"` // Remote Desktop Gateway
	GatewayUser     string `json:"gatewayUser,omitempty"`
	GatewayPassword string `json:"gatewayPassword,omitempty"` // both empty: the same account

	Layout     string `json:"layout"` // of the keyboard at the client
	Sound      bool   `json:"sound,omitempty"`
	Microphone bool   `json:"microphone,omitempty"`
	Monitors   bool   `json:"monitors,omitempty"` // all of them, not only the first
	USBDrives  bool   `json:"usbDrives,omitempty"`
	Printers   bool   `json:"printers,omitempty"`
	// PrinterDriver is the name of a driver on the remote computer. Empty: the one for PostScript.
	PrinterDriver string `json:"printerDriver,omitempty"`

	// Of this client, not of the connection.
	Client  string  `json:"client"` // its name, which the remote computer sees
	Display Display `json:"display"`

	// Certs are the certificates of remote computers as they were seen first, in
	// PEM format. The names are those of FreeRDP's files: host_port.pem
	Certs map[string]string `json:"certs,omitempty"`
}

// Display says how a client shows remote desktops.
type Display struct {
	Simple   bool `json:"simple"`   // without the driver of the graphics chip
	Reversed bool `json:"reversed"` // the first monitor is the rightmost one
}

// Asks tells whether somebody has to type something before it connects.
func (r *RDP) Asks() bool { return r.AskHost || r.User == "" || r.Password == "" }

// RDPStatus says what a client does with a remote desktop.
type RDPStatus struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	State     string `json:"state"`
	Host      string `json:"host,omitempty"`
	User      string `json:"user,omitempty"`
	Seconds   int64  `json:"seconds,omitempty"`   // since it is connected
	LastError string `json:"lastError,omitempty"` // why the last one ended
}

// States of a remote desktop.
const (
	RDPWaiting    = "waiting"    // for somebody who signs in, or for the next try
	RDPConnecting = "connecting" // or loading what it needs
	RDPConnected  = "connected"
)

// Busy tells that the client can do nothing else now.
func (s *RDPStatus) Busy() bool { return s != nil && s.State != RDPWaiting }
