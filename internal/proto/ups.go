package proto

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

// A UPS that is plugged into a machine, or that this machine reads over SNMP.
const (
	CmdUPS   = "ups"    // []UPSConfig: read these and no others
	CmdUPSDo = "ups.do" // UPSDo
	MsgUPS   = "ups"    // agent -> server, []UPSReport
)

// UPSConfig says which driver of Network UPS Tools reads a UPS, and how it finds it.
type UPSConfig struct {
	ID      string            `json:"id"`
	Driver  string            `json:"driver"`
	Options map[string]string `json:"options"` // as in ups.conf
}

var (
	upsIDRE     = regexp.MustCompile(`^[0-9a-f]{1,32}$`)
	upsDriverRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,40}$`)
	upsOptionRE = regexp.MustCompile(`^[A-Za-z_]{1,40}$`)
)

func (c *UPSConfig) Check() error {
	if !upsIDRE.MatchString(c.ID) || !upsDriverRE.MatchString(c.Driver) {
		return errors.New("the settings of the UPS are damaged")
	}
	for k, v := range c.Options {
		if !upsOptionRE.MatchString(k) || len(v) > 500 || strings.ContainsAny(v, "\r\n\x00") {
			return errors.New("the settings of the UPS are damaged")
		}
	}
	return nil
}

// UPSDo sends a command to a UPS, such as test.battery.start.quick.
type UPSDo struct {
	ID      string `json:"id"`
	Command string `json:"command"`
}

// UPSReport is what is known about a UPS.
type UPSReport struct {
	ID       string            `json:"id"`
	Run      string            `json:"run"` // another one after the reader started again
	Up       bool              `json:"up"`  // the values are current
	Error    string            `json:"error,omitempty"`
	Vars     map[string]string `json:"vars"`
	Commands []string          `json:"commands"`
	// Changes are the last ones, the oldest first. A machine that lost the server keeps them until later.
	Changes []UPSChange `json:"changes"`
}

// UPSChange is a change of the state.
type UPSChange struct {
	Seq    int    `json:"seq"`
	AgoMs  int64  `json:"agoMs"` // a length of time, because the clocks of two machines differ
	Up     bool   `json:"up"`
	Status string `json:"status"` // ups.status, such as "OB DISCHRG"
	Volts  string `json:"volts"`  // input.voltage
	Charge string `json:"charge"`
}

// OnBattery tells from ups.status and the voltage of the supply whether a UPS lives
// from its battery. Some models of CyberPower say OL DISCHRG without a supply.
func OnBattery(status, volts string) bool {
	l := strings.Fields(status)
	if slices.Contains(l, "OB") {
		return true
	}
	return slices.Contains(l, "OL") && slices.Contains(l, "DISCHRG") && !slices.Contains(l, "CAL") && (volts == "0" || strings.HasPrefix(volts, "0."))
}
