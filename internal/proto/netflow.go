package proto

import (
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
)

// CmdNetFlow sets what a client reports about the traffic at its adapters, see
// docs/DESIGN.md "NetFlow". It gets a NetFlow.
const CmdNetFlow = "netflow.set"

// CmdNetFlowTry sends something to all servers. The error has a line for each one
// that refuses it, with its address first.
const CmdNetFlowTry = "netflow.try"

const (
	FlowV5    = 5
	FlowV9    = 9
	FlowIPFIX = 10
)

// NetFlow is what a client watches, and who gets the reports. Without sources or
// targets it watches nothing.
type NetFlow struct {
	Sources  []FlowSource `json:"sources"`
	Targets  []string     `json:"targets"` // host:port
	Version  int          `json:"version"`
	Sampling int          `json:"sampling"` // one of so many packets, 0 and 1 are all
}

// FlowSource is an adapter of the client, or one of a VM.
type FlowSource struct {
	MAC string `json:"mac,omitempty"` // of the client's own adapter
	// Listen is for an adapter at a mirror port of a switch: it has no other use.
	Listen bool   `json:"listen,omitempty"`
	VM     string `json:"vm,omitempty"`    // the VM
	Guest  string `json:"guest,omitempty"` // and the MAC address of its adapter
}

func (s *FlowSource) Key() string {
	if s.Guest != "" {
		return "vm " + s.VM + " " + s.Guest
	}
	return s.MAC
}

// FlowStatus is how it goes.
type FlowStatus struct {
	Sources []FlowSourceStatus `json:"sources"`
	Targets []FlowTargetStatus `json:"targets"`
}

type FlowSourceStatus struct {
	Key     string `json:"key"`
	NIC     string `json:"nic,omitempty"`   // what Linux calls it
	Error   string `json:"error,omitempty"` // why it isn't watched now
	Packets uint64 `json:"packets"`
	Bytes   uint64 `json:"bytes"`
	Active  int    `json:"active"`  // flows that go on
	Flows   uint64 `json:"flows"`   // that were reported
	Dropped uint64 `json:"dropped"` // packets that came faster than they could be counted
}

type FlowTargetStatus struct {
	Address string `json:"address"`
	Error   string `json:"error,omitempty"`
	Sent    uint64 `json:"sent"` // packets with reports
}

var hostRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)

// CheckTarget is for an address such as 10.77.0.5:9995.
func CheckTarget(s string) error {
	h, p, err := net.SplitHostPort(s)
	if err != nil || !hostRE.MatchString(h) {
		return fmt.Errorf("%q is not an address with a port, such as 10.77.0.5:9995", s)
	}
	n := 0
	if _, err := fmt.Sscan(p, &n); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("%q has no port from 1 to 65535", s)
	}
	return nil
}

func (f *NetFlow) Check() error {
	if f.Version == 0 {
		f.Version = FlowV9
	}
	if !slices.Contains([]int{FlowV5, FlowV9, FlowIPFIX}, f.Version) {
		return errors.New("the version is NetFlow 5, NetFlow 9 or IPFIX")
	}
	if f.Sampling < 0 || f.Sampling > 10000 {
		return errors.New("sampling is a number up to 10000")
	}
	if len(f.Sources) > 16 || len(f.Targets) > 4 {
		return errors.New("up to 16 adapters and 4 servers are possible")
	}
	seen := map[string]bool{}
	for _, s := range f.Sources {
		if k := s.Key(); k == "" || seen[k] {
			return errors.New("an adapter is missing or chosen twice")
		} else {
			seen[k] = true
		}
	}
	for _, t := range f.Targets {
		if err := CheckTarget(t); err != nil {
			return err
		}
	}
	return nil
}
