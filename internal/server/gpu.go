package server

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// checkGPU checks the graphics card of a VM, or of a profile without a client.
func checkGPU(c *Client, v *proto.VMConfig) error {
	g := v.GPU
	if g == nil {
		return nil
	}
	if v.Firmware != "uefi" {
		return errors.New("a VM with a graphics card needs UEFI")
	}
	if c == nil { // clients differ, so each gives its first one
		g.ID, g.Kind, g.Name = "", "", ""
		return nil
	}
	if c.Inventory == nil || len(c.Inventory.Cards) == 0 {
		return errors.New("no graphics card of this client is known. Restart the client once as QEMU hypervisor")
	}
	if g.ID == "" {
		if !slices.ContainsFunc(c.Inventory.Cards, func(x proto.GraphicsCard) bool { return x.Problem == "" }) {
			return errors.New("this client has no graphics card that a VM can have. The VM's Hardware page says why")
		}
		return nil
	}
	i := slices.IndexFunc(c.Inventory.Cards, func(x proto.GraphicsCard) bool { return x.ID == g.ID })
	if i < 0 || g.Kind != "" && g.Kind != c.Inventory.Cards[i].Kind {
		return fmt.Errorf("the graphics card %s is not in this client any more", cmp.Or(g.Name, g.ID))
	}
	x := c.Inventory.Cards[i]
	if x.Problem != "" {
		return fmt.Errorf("the VM can't have the graphics card %s. %s", x.Name, x.Problem)
	}
	g.Kind, g.Name = x.Kind, x.Name
	return nil
}

// wantedCards are the graphics cards that the client keeps free for its VMs.
func (c *Client) wantedCards() []proto.GPURef {
	var out []proto.GPURef
	for _, r := range c.vms() {
		if g := r.Config.GPU; g != nil && !slices.ContainsFunc(out, func(x proto.GPURef) bool { return x.ID == g.ID }) {
			out = append(out, *g)
		}
	}
	// Those that are named come first, so that "any" doesn't mean one of them too.
	slices.SortStableFunc(out, func(a, b proto.GPURef) int { return cmp.Compare(b.ID, a.ID) })
	return out
}
