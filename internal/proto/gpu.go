package proto

// GraphicsCard is a graphics chip of a client.
type GraphicsCard struct {
	ID   string `json:"id"`   // PCI address, such as 0000:03:00.0
	Kind string `json:"kind"` // maker and chip, such as 8086:e20b
	Name string `json:"name"`
	// Main is set when the client shows its own screen on it since the start.
	Main    bool   `json:"main,omitempty"`
	Problem string `json:"problem,omitempty"` // why no VM can have it now
}

// GPURef is the graphics card of the client that a VM has for itself. This is
// experimental: many cards don't work again until the client restarts.
type GPURef struct {
	ID   string `json:"id,omitempty"` // like GraphicsCard.ID. Empty for the first one that a VM can have
	Kind string `json:"kind,omitempty"`
	Name string `json:"name,omitempty"` // only shown

	NoSound bool `json:"noSound,omitempty"` // leave out the card's sound for HDMI and DisplayPort
	Only    bool `json:"only,omitempty"`    // no second screen, which the web console shows
}

// OnlyCard tells that the VM has no screen besides the graphics card's.
func (c *VMConfig) OnlyCard() bool { return c != nil && c.GPU != nil && c.GPU.Only }
