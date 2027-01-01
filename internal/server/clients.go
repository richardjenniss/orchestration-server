package server

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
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
	if c.VM.UUID == "" {
		c.VM = defaultVM(c)
	}
	return reg, nil
}

// maxVMMemory leaves room for the hypervisor, which runs from memory.
func maxVMMemory(inv *proto.Inventory) int {
	return max(256, int(inv.MemoryBytes>>20)-1536)
}

func defaultVM(c *Client) proto.VMConfig {
	inv := c.Inventory
	fw := "bios"
	if inv.Firmware == "uefi" {
		fw = "uefi"
	}
	return proto.VMConfig{
		UUID: newUUID(), Cores: max(1, inv.Threads), MemoryMB: maxVMMemory(inv) / 256 * 256,
		// Local drives are never given to the VM until the administrator picks them.
		Firmware: fw, Boot: "iso", Screen: proto.DefaultScreen, Disks: []proto.VMDisk{},
		NICs: []proto.VMNIC{{Adapter: c.BootMAC, Model: "e1000e", MAC: newMAC()}},
	}
}

func validateVM(c *Client, v *proto.VMConfig) error {
	inv := c.Inventory
	if inv == nil {
		return errors.New("this client has no hardware inventory yet")
	}
	v.UUID = c.VM.UUID
	if v.Cores < 1 || v.Cores > max(1, inv.Threads) {
		return fmt.Errorf("processors must be between 1 and %d", max(1, inv.Threads))
	}
	if v.MemoryMB < 128 || v.MemoryMB > maxVMMemory(inv) {
		return fmt.Errorf("memory must be between 128 and %d MB on this client", maxVMMemory(inv))
	}
	if v.Firmware != "bios" && v.Firmware != "uefi" {
		return errors.New("firmware must be BIOS or UEFI")
	}
	if v.Boot != "disk" && v.Boot != "iso" {
		return errors.New("choose whether to boot from a local drive or an ISO")
	}
	if v.Screen = cmp.Or(v.Screen, c.VM.Screen, proto.DefaultScreen); !slices.Contains(proto.ScreenSizes, v.Screen) {
		return errors.New("unknown screen size")
	}
	if v.Disks == nil {
		v.Disks = []proto.VMDisk{}
	}
	if v.NICs == nil {
		v.NICs = []proto.VMNIC{}
	}
	if len(v.Disks) > 5 {
		return errors.New("at most five drives are supported")
	}
	seen := map[string]bool{}
	for _, d := range v.Disks {
		i := slices.IndexFunc(inv.Disks, func(x proto.Disk) bool { return x.Path == d.Path })
		if i < 0 {
			return fmt.Errorf("drive %s is not in this client's inventory", d.Path)
		}
		if inv.Disks[i].BootDrive {
			return errors.New("the client's iPXE drive can't be given to the VM")
		}
		if d.Bus != "sata" && d.Bus != "virtio" {
			return errors.New("unknown drive connection type")
		}
		if seen[d.Path] {
			return errors.New("a drive is listed twice")
		}
		seen[d.Path] = true
	}
	if v.ISO != nil && (v.ISO.Storage == "" || !fs.ValidPath(v.ISO.Path) || v.ISO.Path == ".") {
		return errors.New("the ISO path is not valid")
	}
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
