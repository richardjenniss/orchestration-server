package proto

import (
	"cmp"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// Terminal is a connection to the desktop, the text console or a page of another
// computer. The client becomes a thin client with it.
type Terminal struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"` // empty in data from before there were several, see Type

	Host     string `json:"host"` // name or address, with :port if it is not the usual one
	AskHost  bool   `json:"askHost,omitempty"`
	User     string `json:"user"`               // DOMAIN\user, user@domain or only the user
	Password string `json:"password,omitempty"` // empty: the person at the client types it
	Open     bool   `json:"open,omitempty"`     // VNC and SPICE: there is no password

	// The Remote Desktop Gateway of RDP, or the SSH server that VNC goes through.
	// That is the computer itself if it is empty.
	Gateway         string `json:"gateway,omitempty"`
	GatewayUser     string `json:"gatewayUser,omitempty"`
	GatewayPassword string `json:"gatewayPassword,omitempty"` // RDP, both empty: the same account
	SSH             bool   `json:"ssh,omitempty"`             // VNC goes through SSH

	Layout     string `json:"layout"` // of the keyboard at the client
	Sound      bool   `json:"sound,omitempty"`
	Microphone bool   `json:"microphone,omitempty"`
	Monitors   bool   `json:"monitors,omitempty"` // all of them, not only the first
	USBDrives  bool   `json:"usbDrives,omitempty"`
	Printers   bool   `json:"printers,omitempty"`
	// PrinterDriver is the name of a driver on the remote computer. Empty: the one for PostScript.
	PrinterDriver string `json:"printerDriver,omitempty"`

	ViewOnly bool   `json:"viewOnly,omitempty"` // VNC: keys and the mouse do nothing
	VM       string `json:"vm,omitempty"`       // SPICE: number of the VM on a Proxmox server, which Host then is
	XDMCP    bool   `json:"xdmcp,omitempty"`    // X11: the login screen of the computer, in place of SSH
	Desktop  bool   `json:"desktop,omitempty"`  // X11: Command is a whole desktop with windows of its own
	Command  string `json:"command,omitempty"`  // X11 and X2Go: what to run there
	OldSSH   bool   `json:"oldSsh,omitempty"`   // SSH: also the methods of old devices
	URL      string `json:"url,omitempty"`      // web page
	Zoom     int    `json:"zoom,omitempty"`     // web page and SSH, percent

	// Of this client, not of the connection.
	Client  string  `json:"client"` // its name, which the remote computer sees
	Display Display `json:"display"`

	// Certs are the certificates of remote computers as they were seen first, in
	// PEM format, and their SSH keys. The names are those of FreeRDP's files,
	// host_port.pem, and host_port.ssh.
	Certs map[string]string `json:"certs,omitempty"`
}

// Kinds of terminals.
const (
	TerminalRDP   = "rdp"
	TerminalVNC   = "vnc"
	TerminalSPICE = "spice"
	TerminalX11   = "x11"
	TerminalX2Go  = "x2go"
	TerminalSSH   = "ssh"
	TerminalWeb   = "web"
)

// TerminalKinds are their names.
var TerminalKinds = map[string]string{TerminalRDP: "RDP", TerminalVNC: "VNC", TerminalSPICE: "SPICE", TerminalX11: "X11", TerminalX2Go: "X2Go", TerminalSSH: "SSH", TerminalWeb: "Web page"}

func (t *Terminal) Type() string { return cmp.Or(t.Kind, TerminalRDP) }

// UsesSSH tells whether the connection goes over SSH.
func (t *Terminal) UsesSSH() bool {
	switch t.Type() {
	case TerminalSSH, TerminalX2Go:
		return true
	case TerminalX11:
		return !t.XDMCP
	case TerminalVNC:
		return t.SSH
	}
	return false
}

// SignIn says what the other computer wants to know: nothing, a password with or
// without a user name, or both.
func (t *Terminal) SignIn() (user, password bool) {
	switch t.Type() {
	case TerminalWeb:
		return false, false
	case TerminalX11:
		return !t.XDMCP, !t.XDMCP
	case TerminalVNC:
		return false, !t.Open
	case TerminalSPICE:
		return t.VM != "", t.VM != "" || !t.Open
	}
	return true, true
}

// Asks tells whether somebody has to type something before it connects.
func (t *Terminal) Asks() bool {
	user, password := t.SignIn()
	return t.AskHost || user && t.User == "" || password && t.Password == "" || t.AsksSSH()
}

// AsksSSH tells whether the account for the SSH server is asked for too.
func (t *Terminal) AsksSSH() bool {
	return t.Type() == TerminalVNC && t.SSH && (t.GatewayUser == "" || t.GatewayPassword == "")
}

// Port is the usual one of this kind.
func (t *Terminal) Port() int {
	switch t.Type() {
	case TerminalVNC:
		return 5900
	case TerminalSPICE:
		if t.VM != "" {
			return 8006
		}
		return 5900
	case TerminalSSH, TerminalX2Go:
		return 22
	case TerminalX11:
		if t.XDMCP {
			return 177
		}
		return 22
	}
	return 3389
}

// SplitHost takes an address apart. port is the one that counts without its own.
func SplitHost(h string, port int) (string, int) {
	if host, p, err := net.SplitHostPort(h); err == nil {
		n, _ := strconv.Atoi(p)
		return host, n
	}
	return h, port
}

// Address is the computer, and its port. Small numbers mean a screen for VNC.
func (t *Terminal) Address() (string, int) {
	if t.Type() == TerminalWeb {
		u, err := url.Parse(t.URL)
		if err != nil {
			return "", 0
		}
		port := 80
		if u.Scheme == "https" {
			port = 443
		}
		if n, err := strconv.Atoi(u.Port()); err == nil {
			port = n
		}
		return u.Hostname(), port
	}
	host, port := SplitHost(t.Host, t.Port())
	if t.Type() == TerminalVNC && port < 100 {
		port += 5900
	}
	return host, port
}

// Where is the address as people know it.
func (t *Terminal) Where() string {
	if t.Type() == TerminalWeb {
		return strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(t.URL, "https://"), "http://"), "/")
	}
	if t.VM != "" {
		return "VM " + t.VM + " on " + t.Host
	}
	return t.Host
}

// Display says how a client shows terminals.
type Display struct {
	Simple   bool `json:"simple"`   // without the driver of the graphics chip
	Reversed bool `json:"reversed"` // the first monitor is the rightmost one
}

// TerminalStatus says what a client does with a terminal.
type TerminalStatus struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	State     string `json:"state"`
	Host      string `json:"host,omitempty"`
	User      string `json:"user,omitempty"`
	Seconds   int64  `json:"seconds,omitempty"`   // since it is connected
	LastError string `json:"lastError,omitempty"` // why the last one ended
}

// States of a terminal.
const (
	TerminalWaiting    = "waiting"    // for somebody who signs in, or for the next try
	TerminalConnecting = "connecting" // or loading what it needs
	TerminalConnected  = "connected"
)

// Busy tells that somebody uses it, or is about to.
func (s *TerminalStatus) Busy() bool { return s != nil && s.State != TerminalWaiting }
