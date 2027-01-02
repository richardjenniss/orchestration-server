// Package switches reads which VLANs the ports of a network switch carry, and
// lets a port carry one more or one less. It knows three ways to do that:
// SNMP with the standard tables, the API of MikroTik's RouterOS, and the
// UniFi Network controller, which is in charge of all its switches.
//
// The network without tags of a port, which a client starts from, is never
// changed.
package switches

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"github.com/richardjenniss/orchestration-server/internal/netscan"
)

const (
	KindSNMP     = "snmp"
	KindMikroTik = "mikrotik"
	KindUniFi    = "unifi"
)

// Login is how to change a switch, or all switches of a controller.
type Login struct {
	Kind string `json:"kind"`
	// SNMP is for KindSNMP, with the right to write.
	SNMP *netscan.Access `json:"snmp,omitempty"`

	Address  string `json:"address,omitempty"`
	Port     int    `json:"port,omitempty"`
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
	APIKey   string `json:"apiKey,omitempty"` // UniFi, in place of user and password
	Site     string `json:"site,omitempty"`   // UniFi
	Plain    bool   `json:"plain,omitempty"`  // MikroTik without encryption
	// Cert is the SHA-256 of the certificate. It is trusted when it is first seen.
	Cert string `json:"cert,omitempty"`
}

var (
	hostRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]{0,251}[A-Za-z0-9])?$`)
	siteRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	certRE = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func (l *Login) Validate() error {
	if l.Kind == KindSNMP {
		if l.SNMP == nil {
			return errors.New("enter how to reach the switch over SNMP")
		}
		*l = Login{Kind: l.Kind, SNMP: l.SNMP}
		return l.SNMP.Validate()
	}
	if l.Kind != KindMikroTik && l.Kind != KindUniFi {
		return errors.New("unknown kind of switch")
	}
	l.SNMP = nil
	l.Address = strings.TrimRight(strings.TrimPrefix(strings.TrimSpace(l.Address), "https://"), "/")
	if h, p, err := net.SplitHostPort(l.Address); err == nil && l.Kind == KindUniFi {
		l.Address = h
		fmt.Sscan(p, &l.Port)
	}
	if _, err := netip.ParseAddr(l.Address); err != nil && !hostRE.MatchString(l.Address) {
		return errors.New("enter the address or DNS name")
	}
	if l.Port < 0 || l.Port > 65535 {
		return errors.New("the port is not valid")
	}
	l.User = strings.TrimSpace(l.User)
	if l.Cert != "" && !certRE.MatchString(l.Cert) {
		return errors.New("the fingerprint of the certificate is not valid")
	}
	if l.Kind == KindMikroTik {
		l.APIKey, l.Site = "", ""
		if l.Plain {
			l.Cert = ""
		}
		if l.Port == 0 {
			l.Port = 8729
			if l.Plain {
				l.Port = 8728
			}
		}
		if l.User == "" {
			return errors.New("enter the user name")
		}
		return nil
	}
	l.Plain = false
	l.APIKey = strings.TrimSpace(l.APIKey)
	if l.Site = cmp.Or(strings.TrimSpace(l.Site), "default"); !siteRE.MatchString(l.Site) {
		return errors.New(`enter the ID of the site, as it stands in the address of UniFi's web page. The first one is called "default"`)
	}
	if l.APIKey != "" {
		l.User, l.Password = "", ""
		if strings.ContainsFunc(l.APIKey, func(r rune) bool { return r <= ' ' || r > '~' }) {
			return errors.New("the API key is not valid")
		}
	} else if l.User == "" || l.Password == "" {
		return errors.New("enter an API key, or a user name and password")
	}
	return nil
}

// Host is the address for a message.
func (l *Login) Host() string {
	if l.Kind == KindSNMP && l.SNMP != nil {
		return l.SNMP.Address
	}
	return l.Address
}

// Switch is a connection to a switch or a controller. Its calls may not overlap.
type Switch interface {
	// Read returns the switch, or all of a controller.
	Read(ctx context.Context) ([]*Device, error)
	// Change lets ports of one switch carry a VLAN with its tag, or stop that.
	// It reads what is there right before. When it fails, a part may be done,
	// and Done says which.
	Change(ctx context.Context, c Change) (Done, error)
	// CanWrite checks the right to change something, without changing anything.
	// The text says what could not be found out.
	CanWrite(ctx context.Context) (note string, err error)
	// Login is what it was opened with, and the port and certificate that were found.
	Login() Login
	Close()
}

type Change struct {
	Device string   // its ID
	Ports  []string // their IDs
	VLAN   int
	Name   string // for a VLAN that has to be created
	On     bool
	// Undo takes back what an earlier change did, and only that.
	Undo *Done
}

// Done is what a change really did.
type Done struct {
	Ports   []string          `json:"ports,omitempty"`
	Created bool              `json:"created,omitempty"` // the VLAN was new to the switch
	Was     map[string]string `json:"was,omitempty"`     // another setting of a port that was in the way
}

func (d *Done) Any() bool { return d.Created || len(d.Ports) > 0 || len(d.Was) > 0 }

// Device is one switch.
type Device struct {
	ID      string // within the login. Empty when there is only one
	Name    string
	Model   string
	Version string
	Address string
	Own     []string       // its own MAC addresses
	VLANs   map[int]string // that it knows
	// Router is a port without a socket that leads to the device itself, when
	// it is a router too.
	Router  string
	MaxVLAN int
	// Spreads are the ports that will carry every new VLAN by themselves.
	Spreads []string
	Ports   []Port
}

// Port is a port of a switch.
type Port struct {
	ID       string
	Index    int // of SNMP, 0 when unknown
	Name     string
	Alias    string
	Up       bool
	Enabled  bool
	SpeedMb  int
	Open     bool  // it passes on every tag, because nobody looks at them
	All      bool  // it carries every VLAN that the switch knows
	Tagged   []int // when it doesn't
	Untagged int
	Blocked  string // another setting that keeps frames with a tag out. A change puts it right
	Fixed    string // why its VLANs can't be changed here

	MACs             []string // the machines behind it
	RxBytes, TxBytes uint64
	Errors, Drops    uint64
}

func (d *Device) Port(id string) *Port {
	for i := range d.Ports {
		if d.Ports[i].ID == id {
			return &d.Ports[i]
		}
	}
	return nil
}

// Find finds a port by what SNMP calls it.
func (d *Device) Find(index int, name string) *Port {
	for i := range d.Ports {
		if p := &d.Ports[i]; p.Index != 0 && p.Index == index || p.Index == 0 && p.Name == name {
			return p
		}
	}
	return nil
}

// Carries says whether frames with the tag of a VLAN pass the port.
func (d *Device) Carries(p *Port, vlan int) bool {
	if p.Open {
		return true
	}
	if _, ok := d.VLANs[vlan]; !ok || p.Blocked != "" || p.Untagged == vlan {
		return false
	}
	return p.All || slices.Contains(p.Tagged, vlan)
}

// Refuses says why a port can't be made to carry a VLAN with its tag.
func (d *Device) Refuses(p *Port, vlan int) error {
	_, known := d.VLANs[vlan]
	switch {
	case d.Carries(p, vlan), p.All && !known && vlan <= d.MaxVLAN: // it will carry it by itself
		return nil
	case p.Untagged == vlan:
		return fmt.Errorf("%s of %s has VLAN %d as its network without a tag, which is not changed here", p.Name, d.Name, vlan)
	case p.Fixed != "":
		return errors.New(p.Fixed)
	case d.MaxVLAN > 0 && vlan > d.MaxVLAN:
		return fmt.Errorf("%s allows VLANs only up to %d", d.Name, d.MaxVLAN)
	}
	return nil
}

// Open connects to what a login is for.
func Open(ctx context.Context, l Login) (Switch, error) {
	switch l.Kind {
	case KindSNMP:
		return openSNMP(ctx, l)
	case KindMikroTik:
		return openMikroTik(ctx, l)
	case KindUniFi:
		return openUniFi(ctx, l)
	}
	return nil, errors.New("unknown kind of switch")
}

// named is the name of a VLAN that is created.
func named(c Change) string {
	return cmp.Or(c.Name, fmt.Sprintf("VLAN %d", c.VLAN))
}
