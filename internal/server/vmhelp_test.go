package server

import "slices"

// first is the VM without an ID that most tests work with. They get it when they ask for it.
func (c *Client) first() *ClientVM {
	if r := c.vm(""); r != nil {
		return r
	}
	r := &ClientVM{Name: "VM", Local: c.localVM() == nil}
	if c.Inventory != nil {
		r.Config = defaultVM(c)
	}
	c.VMs = slices.Insert(c.VMs, 0, r)
	return r
}

// others are the VMs besides that one.
func (c *Client) others() (l []*ClientVM) {
	for _, r := range c.VMs {
		if r.ID != "" {
			l = append(l, r)
		}
	}
	return l
}
