package winserver

import (
	"embed"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"strings"
)

//go:embed data
var dataFS embed.FS

func data(name string) string {
	b, err := dataFS.ReadFile("data/" + name)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// Context is what the orchestration server adds to the options.
type Context struct {
	Options *Options `json:"options"`
	Server  string   `json:"server"`  // address of the orchestration server
	Prefix  int      `json:"prefix"`  // of its network
	Gateway string   `json:"gateway"` // or empty
	DNS     []string `json:"dns"`
	Adapter string   `json:"adapter"` // MAC of the adapter for the DHCP role
	Remove  []string `json:"remove,omitempty"`

	Features    []string `json:"features"`
	DHCPNetwork string   `json:"dhcpNetwork"`
	DHCPMask    string   `json:"dhcpMask"`
	DHCPAddress string   `json:"dhcpAddress"` // of this server there, for the ranges of a template
}

// Steps of setting a server up. The server restarts in between when it has to.
const (
	StepFeatures = "features"
	StepDomain   = "domain"
	StepRoles    = "roles"
	StepTemplate = "template" // the settings of another server, see the package wintemplate
)

// Script is one step in PowerShell. The passwords are not in it. They come in
// the environment, as JSON in ORCH_SECRETS.
func Script(step string, c Context) (string, error) {
	c.Features = c.Options.All()
	if c.Features == nil {
		c.Features = []string{}
	}
	if d := c.Options.DHCP; d != nil {
		p, err := netip.ParsePrefix(d.Address)
		if err != nil {
			return "", err
		}
		c.DHCPNetwork, c.DHCPMask = p.Masked().Addr().String(), net.IP(net.CIDRMask(p.Bits(), 32)).String()
	}
	shared := ""
	switch step {
	case StepFeatures, StepDomain:
	case StepRoles, StepTemplate:
		shared = data("shared.ps1") + "\n"
	default:
		return "", fmt.Errorf("there is no step %q", step)
	}
	b, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	// JSON has no line breaks here, so the text can't end early.
	return "$C = ConvertFrom-Json @'\n" + string(b) + "\n'@\n" + strings.TrimSpace(data("common.ps1")) + "\n\n" + shared + data(step+".ps1"), nil
}
