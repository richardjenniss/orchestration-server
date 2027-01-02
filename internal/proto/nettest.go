package proto

import (
	"fmt"
	"net"
	"net/netip"
	"slices"
)

// Network tests, see docs/DESIGN.md "Network tests".

const (
	CmdNetTest   = "nettest.start"  // StartNetTest
	CmdNetAnswer = "nettest.answer" // StartNetTest, for the far end: it only does what the other one says
	CmdNetStop   = "nettest.stop"   // NetTestID
	CmdNetDone   = "nettest.done"   // NetTestID: the server has the result
)

type NetTestID struct {
	ID string `json:"id"`
}

// NetTestStatus is how far a network test is. It goes on without the server, which
// gets the result afterwards.
type NetTestStatus struct {
	ID      string     `json:"id"`
	Kind    string     `json:"kind"`
	Answers bool       `json:"answers,omitempty"` // this is the far end
	State   string     `json:"state"`             // of the Job constants
	Seconds int64      `json:"seconds"`
	Percent float64    `json:"percent"`
	Step    string     `json:"step,omitempty"`
	Error   string     `json:"error,omitempty"`
	Result  *NetResult `json:"result,omitempty"`
}

// Short leaves the result out.
func (n *NetTestStatus) Short() *NetTestStatus {
	if n == nil {
		return nil
	}
	x := *n
	x.Result = nil
	return &x
}

func (n *NetTestStatus) Running() bool { return n != nil && n.State == JobRunning }

// The kinds of network tests.
const (
	NetQuick = "quick"
	NetRFC   = "rfc2544"
	NetY1564 = "y1564"
	NetBERT  = "bert"
	NetLoop  = "loop" // sends back what a tester sends
	NetLink  = "link" // cable, speed and error counters
	NetPath  = "path" // largest packet and the way to an address
)

// Which ways the traffic goes.
const (
	WayEach = "each" // one after the other
	WayBoth = "both" // at the same time
	WayOut  = "out"  // from the client to the far end
	WayBack = "back"
)

// The parts of RFC 2544.
const (
	PartThroughput = "throughput"
	PartLatency    = "latency"
	PartLoss       = "loss"
	PartBurst      = "burst"
)

// NetPatterns are the bit patterns of BERT: 2^n-1 bits long.
var NetPatterns = []int{9, 11, 15, 20, 23, 31}

// NetService is one service of Y.1564. Rates are in Mbit/s and count the bytes of
// the frame, from the addresses to the checksum.
type NetService struct {
	Name     string  `json:"name"`
	CIR      float64 `json:"cir"`           // has to get through
	EIR      float64 `json:"eir,omitempty"` // may get through on top
	Size     int     `json:"size"`
	VLAN     int     `json:"vlan,omitempty"`
	Priority int     `json:"priority,omitempty"` // 0 to 7, in the VLAN tag and as DSCP class
	MaxLoss  float64 `json:"max_loss"`           // percent
	MaxDelay float64 `json:"max_delay"`          // ms, there and back
	MaxVar   float64 `json:"max_var"`            // ms, between frames
	Police   bool    `json:"police,omitempty"`   // more than CIR and EIR must be held back
}

// StartNetTest has all kinds of tests. Fields that a kind doesn't use are empty.
type StartNetTest struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	NIC  string `json:"nic"` // MAC address of the adapter

	// The far end. Via is a router's address, for a far end in another subnet:
	// the frames then carry the real addresses.
	Name    string `json:"name"`
	Peer    string `json:"peer,omitempty"` // its name
	PeerMAC string `json:"peer_mac,omitempty"`
	IP      string `json:"ip,omitempty"`
	PeerIP  string `json:"peer_ip,omitempty"`
	Via     string `json:"via,omitempty"`
	Key     []byte `json:"key,omitempty"` // only these two know it

	Way      string `json:"way,omitempty"`
	LimitMb  int    `json:"limit_mb,omitempty"` // never send faster, 0 is the speed of the link
	VLAN     int    `json:"vlan,omitempty"`
	Priority int    `json:"priority,omitempty"`

	Sizes    []int        `json:"sizes,omitempty"`
	Parts    []string     `json:"parts,omitempty"`
	Seconds  int          `json:"seconds,omitempty"`  // of a trial, of a step, of BERT, or of loopback
	MaxLoss  float64      `json:"max_loss,omitempty"` // percent that counts as none
	Services []NetService `json:"services,omitempty"`
	Perform  int          `json:"perform,omitempty"` // Y.1564: seconds of the performance test, 0 is none
	Pattern  int          `json:"pattern,omitempty"`
	Percent  float64      `json:"percent,omitempty"` // BERT: of the speed of the link

	From   string `json:"from,omitempty"`   // loopback: MAC or IP address of the tester
	Target string `json:"target,omitempty"` // path: a name or an address
}

const (
	NetMinSize = 64
	NetMaxSize = 9018
)

var NetSizes = []int{64, 128, 256, 512, 1024, 1280, 1518}

func between[T int | float64](what string, v, lo, hi T) error {
	if v < lo || v > hi {
		return fmt.Errorf("%s is a number from %v to %v", what, lo, hi)
	}
	return nil
}

// Check fills in what is missing and refuses what makes no sense. Both the server
// and the client use it.
func (t *StartNetTest) Check() error {
	first := func(l ...error) error {
		for _, e := range l {
			if e != nil {
				return e
			}
		}
		return nil
	}
	if !slices.Contains([]string{NetQuick, NetRFC, NetY1564, NetBERT, NetLoop, NetLink, NetPath}, t.Kind) {
		return fmt.Errorf("there is no network test %q", t.Kind)
	}
	if t.Way == "" {
		t.Way = WayEach
	}
	if !slices.Contains([]string{WayEach, WayBoth, WayOut, WayBack}, t.Way) {
		return fmt.Errorf("unknown direction %q", t.Way)
	}
	if err := first(between("the speed limit", t.LimitMb, 0, 400000), between("the priority", t.Priority, 0, 7), checkTag(t.VLAN)); err != nil {
		return err
	}
	size := func(n, vlan int) error {
		if vlan > 0 || t.Priority > 0 {
			return between("with a VLAN, the frame size", n, NetMinSize+4, NetMaxSize)
		}
		return between("the frame size", n, NetMinSize, NetMaxSize)
	}
	switch t.Kind {
	case NetQuick:
		t.Sizes = []int{1518}
	case NetRFC:
		if len(t.Sizes) == 0 {
			t.Sizes = slices.Clone(NetSizes)
		}
		if t.VLAN > 0 || t.Priority > 0 {
			for i, n := range t.Sizes {
				if n == NetMinSize {
					t.Sizes[i] = NetMinSize + 4
				}
			}
		}
		if len(t.Sizes) > 12 {
			return fmt.Errorf("choose at most 12 frame sizes")
		}
		slices.Sort(t.Sizes)
		t.Sizes = slices.Compact(t.Sizes)
		for _, n := range t.Sizes {
			if err := size(n, t.VLAN); err != nil {
				return err
			}
		}
		if len(t.Parts) == 0 {
			t.Parts = []string{PartThroughput, PartLatency, PartLoss, PartBurst}
		}
		for _, p := range t.Parts {
			if !slices.Contains([]string{PartThroughput, PartLatency, PartLoss, PartBurst}, p) {
				return fmt.Errorf("RFC 2544 has no part %q", p)
			}
		}
		if t.Seconds == 0 {
			t.Seconds = 10
		}
		return first(between("the time of a trial", t.Seconds, 1, 300), between("the allowed loss", t.MaxLoss, 0, 10))
	case NetY1564:
		if len(t.Services) == 0 || len(t.Services) > 4 {
			return fmt.Errorf("Y.1564 needs one to four services")
		}
		if t.Seconds == 0 {
			t.Seconds = 10
		}
		if err := first(between("the time of a step", t.Seconds, 1, 300), between("the time of the performance test", t.Perform, 0, 86400)); err != nil {
			return err
		}
		for i := range t.Services {
			s := &t.Services[i]
			if s.Name == "" {
				s.Name = fmt.Sprintf("Service %d", i+1)
			}
			if len(s.Name) > 40 {
				return fmt.Errorf("the name of a service has at most 40 characters")
			}
			if s.Size == 0 {
				s.Size = 1518
			}
			vlan := s.VLAN
			if s.Priority > 0 {
				vlan = max(vlan, 1)
			}
			if err := first(size(s.Size, vlan), checkTag(s.VLAN), between("the priority", s.Priority, 0, 7), between("the committed rate", s.CIR, 0.1, 400000), between("the excess rate", s.EIR, 0, 400000),
				between("the allowed loss", s.MaxLoss, 0, 100), between("the longest delay", s.MaxDelay, 0, 10000), between("the largest delay variation", s.MaxVar, 0, 10000)); err != nil {
				return fmt.Errorf("%s: %w", s.Name, err)
			}
		}
	case NetBERT:
		if t.Pattern == 0 {
			t.Pattern = 31
		}
		if !slices.Contains(NetPatterns, t.Pattern) {
			return fmt.Errorf("unknown bit pattern")
		}
		if len(t.Sizes) == 0 {
			t.Sizes = []int{1518}
		}
		if t.Seconds == 0 {
			t.Seconds = 60
		}
		if t.Percent == 0 {
			t.Percent = 100
		}
		t.Sizes = t.Sizes[:1]
		return first(size(t.Sizes[0], t.VLAN), between("the time", t.Seconds, 5, 86400), between("the speed in percent", t.Percent, 0.1, 100))
	case NetLoop:
		if t.Seconds == 0 {
			t.Seconds = 3600
		}
		if t.From != "" {
			_, e1 := net.ParseMAC(t.From)
			_, e2 := netip.ParseAddr(t.From)
			if e1 != nil && e2 != nil {
				return fmt.Errorf("the tester's address is a MAC address or an IP address")
			}
		}
		return between("the time", t.Seconds, 60, 86400)
	}
	return nil
}

func checkTag(v int) error {
	if v < 0 || v > 4094 {
		return fmt.Errorf("a VLAN is a number from 1 to 4094, or empty for none")
	}
	return nil
}

// TwoEnds says whether a far end has to answer.
func (t *StartNetTest) TwoEnds() bool {
	return t.Kind == NetQuick || t.Kind == NetRFC || t.Kind == NetY1564 || t.Kind == NetBERT
}

// NetResult is what a test found, and while it runs what is known so far. Its
// tables are shown, printed and compared as they are.
type NetResult struct {
	Kind    string      `json:"kind"`
	State   string      `json:"state"` // JobPassed, JobFailed or empty for a test that only measures
	Text    string      `json:"text"`  // the outcome in a sentence
	Notes   []string    `json:"notes,omitempty"`
	Facts   [][2]string `json:"facts,omitempty"`
	Tables  []NetTable  `json:"tables,omitempty"`
	Live    []NetSample `json:"live,omitempty"`
	LinkMb  int         `json:"link_mb,omitempty"`
	Forward string      `json:"forward,omitempty"` // names of the two ways
	Reverse string      `json:"reverse,omitempty"`
}

type NetTable struct {
	Title string   `json:"title"`
	Text  string   `json:"text,omitempty"`
	Head  []string `json:"head"`
	Keys  int      `json:"keys"` // this many columns name the row
	Rows  []NetRow `json:"rows"`
}

type NetRow struct {
	Cells []string `json:"cells"`
	State string   `json:"state,omitempty"`
}

// NetSample is one point of the graph. -1 is not measured.
type NetSample struct {
	At    float64 `json:"at"`  // seconds since the start
	Out   float64 `json:"out"` // Mbit/s that arrived, on the wire
	Back  float64 `json:"back"`
	Delay float64 `json:"delay"` // ms, there and back
	Lost  uint64  `json:"lost"`  // since the sample before
}
