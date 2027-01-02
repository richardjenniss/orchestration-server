package server

import (
	"cmp"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// oldClient is what version 1 of the saved state had in place of Client.VMs: a
// main VM, which was always there, and others besides it.
type oldClient struct {
	VM          proto.VMConfig `json:"vm"`
	NVRAM       []byte         `json:"nvram"`
	SecureNVRAM []byte         `json:"secureNvram"`
	TPM         []byte         `json:"tpmData"`
	VMName      string         `json:"vmName"`
	MoreVMs     []*ClientVM    `json:"moreVms"`
	MonitorVM   string         `json:"monitorVm"` // a boot choice, empty for the main one
	Windows     *struct {
		VM string `json:"vm"` // UUID of the VM that it ran in last
	} `json:"windows"`
	Deploy *struct {
		InVM bool `json:"inVm"`
	} `json:"deploy"`
}

// migrateVMs brings saved data of version 1, also from a backup, to version 2.
func migrateVMs(s *State, b []byte) error {
	var old struct {
		Clients []*oldClient `json:"clients"`
	}
	if err := json.Unmarshal(b, &old); err != nil {
		return err
	}
	for i, c := range s.Clients {
		if c != nil && i < len(old.Clients) && old.Clients[i] != nil {
			c.takeVMs(old.Clients[i])
			for _, t := range s.ServerTemplates { // a client had one system with our agent
				if t != nil && t.Client == c.ID {
					t.VM = sysPC
					if l := c.systems(); len(l) > 0 {
						t.VM = l[0].VM
					}
				}
			}
		}
	}
	s.Version = stateVersion
	return nil
}

func (c *Client) takeVMs(o *oldClient) {
	first := &ClientVM{Name: cmp.Or(o.VMName, "VM"), Config: o.VM, NVRAM: o.NVRAM, SecureNVRAM: o.SecureNVRAM, TPM: o.TPM}
	first.Config.Migrate()
	first.Config.Screen = cmp.Or(first.Config.Screen, proto.DefaultScreen)
	c.VMs = append([]*ClientVM{first}, o.MoreVMs...)

	pick := func(choice string) *ClientVM {
		if choice == OrchHypervisor {
			return first
		}
		return c.vmOf(choice)
	}
	main := pick(c.Orchestration)
	hypervisor := main != nil
	if strings.HasPrefix(c.Orchestration, choiceVM) {
		c.Orchestration = OrchHypervisor
	}
	if main == nil {
		main = first
	}
	// A choice for the next start named the main VM in another way.
	if c.Next != nil && c.Next.Choice == OrchHypervisor {
		c.Next.Choice = first.choice()
	}
	if !c.Several {
		for _, v := range c.VMs {
			v.Config.AutoStart = v.Config.AutoStart && v == main
		}
	}
	local := pick(o.MonitorVM)
	if local == nil {
		local = main
	}
	if !c.Console.NoScreen {
		local.Local = true
	}
	c.Console.NoScreen = false

	// The system that reported from a VM.
	if w := c.Windows; w != nil {
		if r := c.vmByUUID(o.Windows.VM); r != nil && !c.startsLocally() {
			c.Windows, r.Windows = nil, w
		}
	}
	if d := c.Deploy; d != nil && o.Deploy != nil && o.Deploy.InVM && d.VM == nil {
		// Windows on a drive of the client, which then started in the main VM.
		if d.active() {
			d.fail(errors.New("the server was updated in the meantime"))
		} else {
			d.VM = &DeployVM{Name: first.Name}
			if j := slices.IndexFunc(first.Config.Disks, func(x proto.VMDisk) bool { return x.Kind == proto.DiskDrive && x.Path == d.Disk }); j >= 0 {
				d.VM.Disk = first.Config.Disks[j].ID
			}
		}
	}
	if d := c.Deploy; d != nil && d.VM != nil && d.Stage != DeployFailed && d.Stage != DeployCanceled { // what it installs, or has just installed, reports from there
		if r := c.vm(d.VM.ID); r != nil && c.Windows != nil {
			c.Windows, r.Windows = nil, c.Windows
		}
	}

	// Every client had a main VM, used or not.
	unused := len(first.NVRAM)+len(first.SecureNVRAM)+len(first.TPM) == 0 && first.Windows == nil && o.VMName == "" &&
		!slices.ContainsFunc(first.Config.Disks, func(d proto.VMDisk) bool { return !d.Empty() })
	if unused && !(hypervisor && first.Config.AutoStart) && !(c.Deploy != nil && c.Deploy.VM != nil && c.Deploy.VM.ID == "") {
		c.dropVM("")
		if main == first {
			main = c.usualVM()
		}
		if main != nil && first.Local {
			main.Local = true
		}
	}
}
