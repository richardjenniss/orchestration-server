package proto

import (
	"bytes"
	"encoding/hex"
	"errors"
	"net"
	"net/netip"
	"strings"
	"time"
)

// StaticNet is an address that a client has without asking DHCP.
type StaticNet struct {
	Address string `json:"address"` // 10.77.0.20/24
	Gateway string `json:"gateway,omitempty"`
}

// How a client got its address.
const (
	NetDHCP   = "dhcp"
	NetStatic = "static"
)

// NetStatus is the address of the client itself, on the adapter it booted from.
type NetStatus struct {
	Mode string `json:"mode"` // NetDHCP or NetStatic
	// Fallback means that the static address didn't reach the server at the start,
	// so the client asked DHCP.
	Fallback bool      `json:"fallback,omitempty"`
	Adapter  string    `json:"adapter"` // MAC address
	Address  string    `json:"address"` // with the prefix length, empty for none yet
	Gateway  string    `json:"gateway,omitempty"`
	DNS      []string  `json:"dns,omitempty"`
	Search   string    `json:"search,omitempty"`
	Lease    *NetLease `json:"lease,omitempty"`
}

// NetLease is what the DHCP server said.
type NetLease struct {
	Server     string    `json:"server"`
	BootServer string    `json:"bootServer,omitempty"`
	Router     string    `json:"router,omitempty"`
	DNS        []string  `json:"dns,omitempty"`
	Domain     string    `json:"domain,omitempty"`
	MTU        int       `json:"mtu,omitempty"`
	Given      time.Time `json:"given"` // or renewed
	Renew      time.Time `json:"renew"`
	Expires    time.Time `json:"expires"`
}

// NetTry changes the client's address. It goes back to the old one when it
// doesn't reach the server within NetTryTime.
type NetTry struct {
	ID     string     `json:"id"`     // comes back in Hello
	Static *StaticNet `json:"static"` // null for DHCP
}

const NetTryTime = time.Minute

// NetPort is one service of the server that a client should be able to reach.
type NetPort struct {
	Name string `json:"name"`
	Kind string `json:"kind"` // tcp, or dns and tftp, which ask a question over UDP
	Port int    `json:"port"`
}

type NetReach struct {
	Port int     `json:"port"`
	UDP  bool    `json:"udp"`
	Name string  `json:"name"`
	OK   bool    `json:"ok"`
	MS   float64 `json:"ms"`
	Text string  `json:"text,omitempty"` // why not
}

// WakeUp lists the machines to turn on, by MAC address.
type WakeUp struct {
	MACs []string `json:"macs"`
}

// Wake sends the signal that turns machines on to everybody in the network of
// own, from that address.
func Wake(own netip.Prefix, macs []string) error {
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: own.Addr().AsSlice()})
	if err != nil {
		return err
	}
	defer c.Close()
	return WakeThrough(c, LastAddr(own), macs)
}

// WakeThrough sends it to one address.
func WakeThrough(c *net.UDPConn, to netip.Addr, macs []string) error {
	sent := false
	for range 3 { // one can get lost
		for _, m := range macs {
			if b := MagicPacket(m); b != nil {
				if _, err := c.WriteToUDPAddrPort(b, netip.AddrPortFrom(to, 9)); err != nil {
					return err
				}
				sent = true
			}
		}
	}
	if !sent {
		return errors.New("no network adapter of this client is known")
	}
	return nil
}

// MagicPacket turns on the machine with this adapter: six bytes FF, then the
// address 16 times.
func MagicPacket(mac string) []byte {
	m, err := hex.DecodeString(strings.ReplaceAll(mac, ":", ""))
	if err != nil || len(m) != 6 {
		return nil
	}
	return append(bytes.Repeat([]byte{0xff}, 6), bytes.Repeat(m, 16)...)
}

// LastAddr is the broadcast address of an IPv4 network.
func LastAddr(p netip.Prefix) netip.Addr {
	b := p.Masked().Addr().As4()
	for i := p.Bits(); i < 32; i++ {
		b[i/8] |= 1 << (7 - i%8)
	}
	return netip.AddrFrom4(b)
}
