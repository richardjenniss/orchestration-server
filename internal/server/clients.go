package server

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func newUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// newMAC uses QEMU's own prefix.
func newMAC() string {
	b := make([]byte, 3)
	rand.Read(b)
	return fmt.Sprintf("52:54:00:%02x:%02x:%02x", b[0], b[1], b[2])
}

func helloMACs(h *proto.Hello) []string {
	var out []string
	add := func(m string) {
		m = strings.ToLower(m)
		if macRE.MatchString(m) && !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	add(h.MAC)
	for _, n := range h.Inventory.NICs {
		add(n.MAC)
	}
	return out
}

func overlap(a, b []string) bool {
	return slices.ContainsFunc(a, func(x string) bool { return slices.Contains(b, x) })
}

var errToken = errors.New("this client is already registered with another key. Restart it so that it loads its current boot file")

type registration struct {
	id       int
	created  bool
	mustBoot bool // it has to restart to load its own boot file
}

// findClient looks for a known machine. When only others with the same UUID
// are known, that UUID is shared.
func findClient(s *State, uuid string, macs []string) (c *Client, shared bool) {
	usable := usableUUID(uuid)
	for _, x := range s.Clients {
		if usable {
			if x.UUID != uuid {
				continue
			}
			if overlap(x.MACs, macs) {
				c = x
			} else {
				shared = true
			}
		} else if !usableUUID(x.UUID) && overlap(x.MACs, macs) {
			c = x
		}
	}
	return c, shared
}

func newClient(s *State, uuid string, macs []string, shared bool, now time.Time) *Client {
	c := &Client{ID: s.NextID, UUID: uuid, MACs: macs, BootMAC: macs[0], ByMAC: !usableUUID(uuid) || shared, FirstSeen: now, Token: randomHex(16), Orchestration: OrchDefault}
	c.Name = fmt.Sprintf("client-%d", c.ID)
	c.setStorageKey()
	s.NextID++
	s.Clients = append(s.Clients, c)
	if shared {
		for _, x := range s.Clients {
			if x.UUID == uuid {
				x.ByMAC = true
			}
		}
	}
	return c
}

// register finds or creates the client that sent h and records its hardware.
// New clients get the default orchestration.
func register(s *State, h *proto.Hello, token, ip string, now time.Time) (registration, error) {
	var reg registration
	h.UUID = strings.ToLower(h.UUID)
	macs := helloMACs(h)
	if len(macs) == 0 {
		return reg, errors.New("the client reported no network adapter")
	}
	c, shared := findClient(s, h.UUID, macs)
	if c == nil {
		c = newClient(s, h.UUID, macs, shared, now)
		// A client that was removed from the list keeps working with its key.
		if tokenRE.MatchString(token) && !shared {
			c.Token = token
		}
		// The twin of another machine started from that machine's boot file. And
		// a client that was removed while it waited can move on now.
		reg.mustBoot = shared && token != "" || h.Mode != bootMode(c.Orchestration)
		reg.created = true
	} else if h.Mode != proto.ModeInventory && token == "" {
		// It started as a new client, for example from a new network adapter,
		// but it is a known one. Its own boot file exists from now on.
		reg.mustBoot = true
	} else if h.Mode != proto.ModeInventory && token != c.Token {
		return reg, errToken
	}
	reg.id = c.ID
	c.MACs, c.BootMAC, c.LastIP = macs, macs[0], ip
	inv := h.Inventory
	c.Inventory, c.InventoryAt = &inv, now
	c.seen(&inv)
	s.followProfiles(c, true)
	s.followCTProfiles(c)
	// A VM with an empty disk may start from the network too.
	if reg.created && s.NewClients != "" && !shared && !s.isVM(c.UUID) {
		if choice, err := s.addProfile(c, s.NewClients); err == nil {
			r := c.vmOf(choice)
			c.setEvery(choice)
			c.showLocally(r)
		}
	}
	return reg, nil
}

func (s *State) isVM(uuid string) bool {
	return slices.ContainsFunc(s.machines(), func(c *Client) bool {
		return slices.ContainsFunc(c.VMs, func(r *ClientVM) bool { return r.Config.UUID == uuid })
	})
}

// maxVMMemory is the most that a VM can be set to. It leaves the hypervisor,
// which runs from memory, just enough to go on.
func maxVMMemory(inv *proto.Inventory) int {
	return max(256, int(inv.MemoryBytes>>20)-1536)
}

// goodVMMemory is the most that a VM should have. What is left is for the
// client's own Linux, including QEMU's own needs, which grow with the VM:
// 4 GB on a big PC, an eighth on smaller ones, but never less than 1.5 GB.
func goodVMMemory(inv *proto.Inventory) int {
	total := int(inv.MemoryBytes >> 20)
	return max(256, (total-min(4096, max(1536, total/8)))/256*256)
}

// newVMMemory is what a new VM gets: half of the memory, but 4 GB if the
// client has them, because Windows needs that much.
func newVMMemory(inv *proto.Inventory) int {
	good := goodVMMemory(inv)
	return min(good, max(4096, int(inv.MemoryBytes>>20)/2/256*256))
}

func defaultVM(c *Client) proto.VMConfig {
	inv := c.Inventory
	fw := "bios"
	if inv.Firmware == "uefi" {
		fw = "uefi"
	}
	return proto.VMConfig{
		UUID: newUUID(), Cores: max(1, inv.Threads), MemoryMB: c.newMemory(),
		// Local drives are never given to the VM until the administrator picks them.
		Firmware: fw, Screen: proto.ScreenAuto, Disks: []proto.VMDisk{{ID: "cd0", CDROM: true}},
		NICs: []proto.VMNIC{{Adapter: c.BootMAC, Model: "e1000e", MAC: newMAC()}},
	}
}

// validateVM checks new settings for a VM of a client, whose settings are old now.
func validateVM(st *State, c *Client, old, v *proto.VMConfig) error {
	inv := c.Inventory
	if inv == nil {
		return errors.New("this client has no hardware inventory yet")
	}
	v.UUID = old.UUID
	if v.Cores < 1 || v.Cores > max(1, inv.Threads) {
		return fmt.Errorf("processors must be between 1 and %d", max(1, inv.Threads))
	}
	if v.MemoryMB < 128 || v.MemoryMB > c.maxMemory() {
		return fmt.Errorf("memory must be between 128 and %d MB on this %s", c.maxMemory(), c.kind())
	}
	if v.Firmware != "bios" && v.Firmware != "uefi" {
		return errors.New("firmware must be BIOS or UEFI")
	}
	if v.Screen = cmp.Or(v.Screen, old.Screen, proto.DefaultScreen); !proto.ValidScreen(v.Screen) {
		return errors.New("unknown screen size")
	}
	if c.ID == hostID {
		if err := st.checkHostVM(v); err != nil {
			return err
		}
	}
	if err := st.checkSecurity(c, v); err != nil {
		return err
	}
	// A card can fail until the client restarts. The other settings can still be changed then.
	if old.GPU == nil || v.GPU == nil || v.Firmware != "uefi" || old.GPU.ID != v.GPU.ID {
		if err := checkGPU(c, v); err != nil {
			return err
		}
	} else {
		v.GPU.Kind, v.GPU.Name = old.GPU.Kind, old.GPU.Name
	}
	if v.Disks == nil {
		v.Disks = []proto.VMDisk{}
	}
	if v.NICs == nil {
		v.NICs = []proto.VMNIC{}
	}
	if err := validateDisks(st, c, v); err != nil {
		return err
	}
	if err := validateUSB(v.USB); err != nil {
		return err
	}
	seen := map[string]bool{}
	if len(v.NICs) > 8 {
		return errors.New("at most eight network adapters are supported")
	}
	for i := range v.NICs {
		n := &v.NICs[i]
		if !slices.ContainsFunc(inv.NICs, func(x proto.NIC) bool { return x.MAC == n.Adapter }) {
			return errors.New("a network adapter is not in this client's inventory")
		}
		if n.Model != "e1000e" && n.Model != "virtio" {
			return errors.New("unknown network adapter model")
		}
		if err := checkVLAN(n.VLAN, &n.Switch); err != nil {
			return err
		}
		n.MAC = strings.ToLower(strings.TrimSpace(n.MAC))
		if n.MAC == "" {
			n.MAC = newMAC()
		}
		if !macRE.MatchString(n.MAC) || strings.ContainsRune("13579bdf", rune(n.MAC[1])) {
			return fmt.Errorf("%q is not a valid MAC address for the VM", n.MAC)
		}
		if seen[n.MAC] || slices.Contains(c.MACs, n.MAC) {
			return errors.New("each VM network adapter needs its own MAC address")
		}
		seen[n.MAC] = true
	}
	return nil
}
