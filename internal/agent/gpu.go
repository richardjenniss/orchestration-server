package agent

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// A VM can have a graphics card of this client for itself, through the kernel's
// VFIO. The card leaves its driver here, and the client's own picture on it ends.

const (
	pciRoot = "/sys/bus/pci"
	vfio    = "vfio-pci"
)

// pciCard is a graphics chip with the other functions of its card, such as sound.
type pciCard struct {
	addr  string
	parts []string // the chip first
}

func pciClass(root, addr string) string {
	return strings.TrimPrefix(readFile(filepath.Join(root, "devices", addr, "class")), "0x")
}

func isSound(class string) bool { return strings.HasPrefix(class, "0403") }

func pciDriver(root, addr string) string {
	l, err := os.Readlink(filepath.Join(root, "devices", addr, "driver"))
	if err != nil {
		return ""
	}
	return filepath.Base(l)
}

// findCard collects what belongs to the card of a graphics chip. Usually these are
// functions of one device. Intel's Arc cards have a PCIe switch instead, with the
// chip behind one port and the sound behind another.
func findCard(root, addr string) pciCard {
	c := pciCard{addr: addr, parts: []string{addr}}
	dir, err := filepath.EvalSymlinks(filepath.Join(root, "devices", addr))
	if err != nil {
		return c
	}
	slot, _, _ := strings.Cut(addr, ".")
	l, _ := filepath.Glob(filepath.Join(filepath.Dir(dir), slot+".*"))
	for _, p := range l {
		if a := filepath.Base(p); a != addr {
			c.parts = append(c.parts, a)
		}
	}
	sw := filepath.Dir(filepath.Dir(dir))
	if len(c.parts) > 1 || readFile(sw+"/vendor") == "" || readFile(sw+"/vendor") != readFile(dir+"/vendor") {
		return c
	}
	l, _ = filepath.Glob(filepath.Join(sw, "*:*:*.*", "*:*:*.*", "class"))
	for _, p := range l {
		if a := filepath.Base(filepath.Dir(p)); isSound(pciClass(root, a)) {
			c.parts = append(c.parts, a)
		}
	}
	return c
}

// strangers are devices that the IOMMU can't keep apart from this one and that
// don't belong to the card.
func (c *pciCard) strangers(root, addr string) []string {
	var out []string
	l, _ := os.ReadDir(filepath.Join(root, "devices", addr, "iommu_group", "devices"))
	for _, e := range l {
		if !slices.Contains(c.parts, e.Name()) && !strings.HasPrefix(pciClass(root, e.Name()), "06") { // bridges don't count
			out = append(out, e.Name())
		}
	}
	return out
}

// pciAlive tells whether a device answers. One that hangs reads as all ones.
func pciAlive(root, addr string) bool {
	f, err := os.Open(filepath.Join(root, "devices", addr, "config"))
	if err != nil {
		return false
	}
	defer f.Close()
	var b [2]byte
	_, err = f.ReadAt(b[:], 0)
	return err == nil && binary.LittleEndian.Uint16(b[:]) != 0xffff
}

// builtIn tells that the chip is part of the processor or the mainboard.
func (c *pciCard) builtIn(root string) bool {
	switch readFile(filepath.Join(root, "devices", c.addr, "vendor")) {
	case "0x8086":
		return strings.HasPrefix(c.addr, "0000:00:")
	case "0x1002": // AMD's processors have their security processor next to it
		return slices.ContainsFunc(c.parts, func(a string) bool { return strings.HasPrefix(pciClass(root, a), "1080") })
	case "0x1a03", "0x102b": // remote management of servers
		return true
	}
	return false
}

// problem tells why a VM can't have the card. name looks up names of devices.
func (c *pciCard) problem(root, cmdline string, name func(string) string) string {
	if !pciAlive(root, c.addr) {
		return "It does not answer any more. Turn the client off and on again."
	}
	if c.builtIn(root) {
		return "It is built in. Only a card in a slot, or the second graphics chip of a laptop, can go to a VM."
	}
	if _, err := os.Stat(filepath.Join(root, "devices", c.addr, "iommu_group")); err != nil {
		if !strings.Contains(cmdline, "intel_iommu=on") {
			return "This is only known after the client has started as QEMU hypervisor."
		}
		return "The IOMMU is off. Turn on VT-d (Intel) or IOMMU (AMD) in the client's BIOS setup."
	}
	if l := c.strangers(root, c.addr); len(l) > 0 {
		for i := range l {
			l[i] = cmp.Or(name(l[i]), l[i])
		}
		return "The mainboard can't keep it apart from: " + strings.Join(l, ", ") + ". Another slot can help."
	}
	return ""
}

func graphicsCards() []proto.GraphicsCard {
	names := map[string]string{}
	for _, d := range pciDevices() {
		names[d.slot] = d.name
	}
	return graphicsCardsIn(pciRoot, readFile("/proc/cmdline"), func(a string) string { return names[a] })
}

func graphicsCardsIn(root, cmdline string, name func(string) string) []proto.GraphicsCard {
	var out []proto.GraphicsCard
	l, _ := filepath.Glob(filepath.Join(root, "devices", "*", "class"))
	for _, p := range l {
		d := filepath.Dir(p)
		addr := filepath.Base(d)
		if !strings.HasPrefix(pciClass(root, addr), "03") {
			continue
		}
		c := findCard(root, addr)
		id := func(f string) string { return strings.TrimPrefix(readFile(filepath.Join(d, f)), "0x") }
		out = append(out, proto.GraphicsCard{ID: addr, Kind: id("vendor") + ":" + id("device"), Name: cmp.Or(name(addr), "Graphics card"),
			Main: readFile(filepath.Join(d, "boot_vga")) == "1", Problem: c.problem(root, cmdline, name)})
	}
	if len(out) == 1 { // the only one is ours too, also where the firmware doesn't say so
		out[0].Main = true
	}
	return out
}

// pickCard finds the card that a VM wants. Those in taken belong to other VMs.
func pickCard(cards []proto.GraphicsCard, want *proto.GPURef, taken []string) (*proto.GraphicsCard, error) {
	why := errors.New("this client has no graphics card that a VM can have")
	for i := range cards {
		c := &cards[i]
		if want.ID != "" && c.ID != want.ID {
			continue
		}
		switch {
		case want.ID != "" && want.Kind != "" && c.Kind != want.Kind:
			return nil, fmt.Errorf("the graphics card is another one now: %s. Choose it again under Hardware of the VM", c.Name)
		case slices.Contains(taken, c.ID):
			why = fmt.Errorf("another running VM has the graphics card %s", c.Name)
		case c.Problem != "":
			why = fmt.Errorf("the VM can't have the graphics card %s. %s", c.Name, strings.TrimSuffix(c.Problem, "."))
		default:
			return c, nil
		}
	}
	if want.ID != "" && !slices.ContainsFunc(cards, func(c proto.GraphicsCard) bool { return c.ID == want.ID }) {
		return nil, fmt.Errorf("the graphics card %s is not in this client any more", cmp.Or(want.Name, want.ID))
	}
	return nil, why
}

// ---- handing over ----

// takenCard is a card in the hands of a VM.
type takenCard struct {
	ID    string   `json:"id"`
	Name  string   `json:"name"`
	Parts []string `json:"parts"` // for the VM, the chip first
	Sound []string `json:"sound"` // those of Parts that are its sound
	// Back are the devices that had a driver here, and which.
	Back []cardDriver `json:"back"`
}

type cardDriver struct {
	Addr   string `json:"addr"`
	Driver string `json:"driver"`
}

// writeSysTimed writes to a file of the kernel. Some drivers never return from letting
// go of their device, and then only a restart helps.
func writeSysTimed(path, value string) error {
	done := make(chan error, 1)
	go func() { done <- os.WriteFile(path, []byte(value), 0o200) }()
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
		return errors.New("the driver of the graphics card hangs. Restart the client")
	}
}

// setDriver moves a PCI device to another driver. Without one, Linux chooses.
func setDriver(ctx context.Context, root, addr, driver string) error {
	d := filepath.Join(root, "devices", addr)
	now := pciDriver(root, addr)
	if now == driver && driver != "" {
		return nil
	}
	err := writeSysTimed(d+"/driver_override", driver+"\n")
	if err == nil && now != "" {
		err = writeSysTimed(d+"/driver/unbind", addr)
	}
	if err == nil {
		err = writeSysTimed(root+"/drivers_probe", addr)
	}
	trace.Note(ctx, fmt.Sprintf("PCI device %s: driver %s instead of %s", addr, cmp.Or(driver, "of Linux"), cmp.Or(now, "none")), "", err)
	if err != nil {
		return err
	}
	if got := pciDriver(root, addr); driver != "" && got != driver {
		return fmt.Errorf("device %s did not change to the driver %s", addr, driver)
	}
	return nil
}

// dropFirmwareScreen ends the picture that the PC's firmware left on the card. A
// client without a driver for the card uses it for its own screen, and the VM
// can't have the card's memory as long as it is there. It doesn't come back.
func dropFirmwareScreen(ctx context.Context, root, addr string) error {
	l, _ := filepath.Glob(filepath.Join(root, "devices", addr, "*-framebuffer.*"))
	for _, d := range l {
		if _, err := os.Stat(d + "/driver"); err != nil {
			continue
		}
		err := writeSysTimed(d+"/driver/unbind", filepath.Base(d))
		trace.Note(ctx, "Firmware's picture on "+addr+" ended", "", err)
		if err != nil {
			return fmt.Errorf("the client's own screen did not let go of the graphics card: %w", err)
		}
	}
	return nil
}

func loadVFIO(ctx context.Context) error {
	// Several cards don't wake up again from the deepest sleep.
	return run(ctx, "modprobe", vfio, "disable_idle_d3=1", "disable_vga=1")
}

// takeCard gives the card that the VM wants to VFIO. vmSet chose which one it is.
func (v *vmManager) takeCard(ctx context.Context, want *proto.GPURef) error {
	if want.ID == "" {
		return errors.New("no graphics card was chosen")
	}
	if err := loadVFIO(ctx); err != nil {
		return err
	}
	c := findCard(pciRoot, want.ID)
	t := &takenCard{ID: c.addr, Name: want.Name}
	var hold []string
	for _, a := range c.parts {
		if len(c.strangers(pciRoot, a)) > 0 { // the sound can be in a group with something else
			continue
		}
		hold = append(hold, a)
		t.Parts = append(t.Parts, a)
		if isSound(pciClass(pciRoot, a)) {
			t.Sound = append(t.Sound, a)
		}
		if d := pciDriver(pciRoot, a); d != "" && d != vfio {
			t.Back = append(t.Back, cardDriver{a, d})
		}
	}
	b, _ := json.Marshal(t)
	if err := os.WriteFile(v.file("card.json"), b, 0o600); err != nil {
		return err
	}
	v.mu.Lock()
	v.card = t
	v.mu.Unlock()
	select { // nothing of this client may draw on it any more
	case monitorFree <- struct{}{}:
		defer func() { <-monitorFree }()
	case <-time.After(15 * time.Second):
		return errors.New("the client's own screen did not let go of the graphics card")
	}
	if err := dropFirmwareScreen(ctx, pciRoot, c.addr); err != nil {
		return err
	}
	slices.Reverse(hold) // the sound needs the chip, so it goes first
	for _, a := range hold {
		if err := setDriver(ctx, pciRoot, a, vfio); err != nil {
			return fmt.Errorf("the graphics card %s could not be given to the VM: %w", want.Name, err)
		}
	}
	if v.cardMoved != nil { // its monitors are not ours now
		v.cardMoved()
	}
	return nil
}

// cardID is the graphics card that the VM has, or empty.
func (v *vmManager) cardID() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.card == nil {
		return ""
	}
	return v.card.ID
}

func (v *vmManager) loadCard() {
	var t takenCard
	if b, err := os.ReadFile(v.file("card.json")); err == nil && json.Unmarshal(b, &t) == nil {
		v.mu.Lock()
		v.card = &t
		v.mu.Unlock()
	}
}

// returnCard gives the card back to the drivers that it had. One that had none
// stays away from them, and its monitor dark.
func (v *vmManager) returnCard(ctx context.Context) {
	v.mu.Lock()
	t := v.card
	v.card = nil
	v.mu.Unlock()
	if t == nil {
		return
	}
	os.Remove(v.file("card.json"))
	if !pciAlive(pciRoot, t.ID) {
		log.Printf("graphics card %s does not answer after the VM", t.ID)
	} else {
		for _, b := range t.Back {
			if err := setDriver(ctx, pciRoot, b.Addr, ""); err != nil {
				log.Printf("graphics card %s: %v", b.Addr, err)
			}
		}
	}
	if v.cardMoved != nil {
		v.cardMoved()
	}
}

// reserveCards keeps the cards of VMs away from our drivers, so that these never
// have to let go of them. The card with the client's own picture is left alone.
func reserveCards(ctx context.Context, want []proto.GPURef) {
	if len(want) == 0 {
		return
	}
	cards := graphicsCards()
	var got []string
	for _, w := range want {
		c, err := pickCard(cards, &w, got)
		if err != nil {
			log.Print("reserving a graphics card: ", err)
			continue
		}
		got = append(got, c.ID)
		if c.Main {
			continue
		}
		if err := loadVFIO(ctx); err != nil {
			log.Print(err)
			return
		}
		card := findCard(pciRoot, c.ID)
		for _, a := range slices.Backward(card.parts) {
			if len(card.strangers(pciRoot, a)) > 0 {
				continue
			}
			if err := setDriver(ctx, pciRoot, a, vfio); err != nil {
				log.Printf("reserving the graphics card %s: %v", a, err)
			}
		}
	}
}

// ---- what QEMU has to know ----

// webScreen is the ID of the graphics card that QEMU makes, for the web console.
const webScreen = "webvga"

const usbTablet = "usb-tablet,bus=usb.0"

// args puts the card into the VM like in the real PC: what is one device here
// is one there.
func (t *takenCard) args(g *proto.GPURef) []string {
	var out []string
	slots := map[string]string{}
	for _, a := range t.Parts {
		if g.NoSound && slices.Contains(t.Sound, a) {
			continue
		}
		slot, f, _ := strings.Cut(a, ".")
		if slots[slot] == "" {
			n := len(slots)
			slots[slot] = fmt.Sprintf("card%d", n)
			out = append(out, "-device", jsonArg(obj{"driver": "pcie-root-port", "id": slots[slot], "chassis": 21 + n, "slot": 21 + n}))
		}
		dev := obj{"driver": vfio, "id": "gpu" + strconv.Itoa(len(out)), "host": a, "bus": slots[slot], "addr": "0." + f}
		if f == "0" {
			dev["multifunction"] = true
		}
		out = append(out, "-device", jsonArg(dev))
	}
	// People at the client see the picture of the card, but the screen for the web
	// console may be next to it. So their mouse only says how far it moved, and the
	// one that knows positions belongs to the web console.
	out = append(out, "-device", "usb-mouse,bus=usb.0")
	if !g.Only {
		out = append(out, "-device", usbTablet+",display="+webScreen)
	}
	return out
}

// cardCPU adds what the drivers of graphics cards want. They refuse some VMs
// that say who made them, and Windows is faster when it knows that it is in one.
func cardCPU(cpu string, bits int) string {
	if cpu != "host" {
		return cpu
	}
	cpu += ",hv-relaxed=on,hv-vapic=on,hv-spinlocks=0x1fff,hv-time=on,hv-vendor-id=orchestrate,host-phys-bits=on"
	if bits > 0 { // the VM must not put the card's memory where the IOMMU can't reach
		cpu += fmt.Sprintf(",host-phys-bits-limit=%d", bits)
	}
	return cpu
}

// iommuBits is how long the addresses are that Intel's IOMMU can handle, 0 when unknown.
func iommuBits(dir string) int {
	bits := 0
	l, _ := filepath.Glob(filepath.Join(dir, "*", "intel-iommu", "cap"))
	for _, p := range l {
		if n, err := strconv.ParseUint(strings.TrimPrefix(readFile(p), "0x"), 16, 64); err == nil {
			if b := int(n>>16&63) + 1; bits == 0 || b < bits {
				bits = b
			}
		}
	}
	return bits
}

// runCard gives the keyboard and mouse of the client to a VM whose picture is on
// a graphics card of its own.
func (s *localScreen) runCard(ctx context.Context) {
	defer s.state("")
	in := newLocalInput(s.send, s.toggle)
	in.relative = true
	defer in.close()
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		status, blank := s.mode()
		in.setActive(!status && !blank)
		if status {
			s.state(proto.ScreenStatus)
		} else {
			s.state(proto.ScreenCard)
		}
		in.scan()
		select {
		case <-ctx.Done():
			return
		case <-s.redraw:
		case <-t.C:
		}
	}
}
