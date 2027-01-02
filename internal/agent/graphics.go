package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// ---- monitors ----

const drmDir = "/sys/class/drm"

// monitors lists what is connected. The one that shows the VMs comes first.
func monitors() []proto.Monitor { return monitorsIn(drmDir, fbPath) }

func monitorsIn(dir, fb string) []proto.Monitor {
	var l []proto.Monitor
	driver := false
	ports, _ := filepath.Glob(filepath.Join(dir, "card*-*"))
	slices.Sort(ports)
	for _, p := range ports {
		_, port, _ := strings.Cut(filepath.Base(p), "-")
		if strings.HasPrefix(port, "Writeback") || strings.HasPrefix(port, "Unknown") { // the second is the firmware's picture
			continue
		}
		driver = true
		var m proto.Monitor
		mode, _, _ := strings.Cut(readFile(filepath.Join(p, "modes")), "\n")
		if n, _ := fmt.Sscanf(mode, "%dx%d", &m.Width, &m.Height); n != 2 || readFile(filepath.Join(p, "status")) != "connected" {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(p, "edid"))
		m.Name, m.Inches = parseEDID(b)
		m.Port = port
		l = append(l, m)
	}
	if !driver {
		if f, err := os.Open(fb); err == nil {
			defer f.Close()
			if x, _, err := fbInfo(f); err == nil {
				return []proto.Monitor{{Width: x.w, Height: x.h}}
			}
		}
	}
	slices.SortStableFunc(l, func(a, b proto.Monitor) int { return b.Width*b.Height - a.Width*a.Height })
	return l
}

var monitorMakers = map[string]string{"ACR": "Acer", "AOC": "AOC", "APP": "Apple", "AUS": "ASUS", "BNQ": "BenQ", "DEL": "Dell", "EIZ": "EIZO", "ENC": "EIZO", "FUS": "Fujitsu",
	"GSM": "LG", "HPN": "HP", "HWP": "HP", "IVM": "iiyama", "LEN": "Lenovo", "MSI": "MSI", "NEC": "NEC", "PHL": "Philips", "SAM": "Samsung", "SNY": "Sony", "VSC": "ViewSonic"}

// parseEDID reads what a monitor says about itself.
func parseEDID(b []byte) (name string, inches int) {
	if len(b) < 128 || string(b[:8]) != "\x00\xff\xff\xff\xff\xff\xff\x00" {
		return "", 0
	}
	id := uint(b[8])<<8 | uint(b[9])
	maker := string([]byte{byte(id>>10&31) + '@', byte(id>>5&31) + '@', byte(id&31) + '@'})
	maker = cmp.Or(monitorMakers[maker], maker)
	for i := 54; i < 126; i += 18 {
		if d := b[i : i+18]; d[0] == 0 && d[1] == 0 && d[3] == 0xfc {
			s, _, _ := strings.Cut(string(d[5:]), "\n")
			name = strings.Map(func(r rune) rune {
				if r < ' ' || r > '~' {
					return -1
				}
				return r
			}, strings.TrimSpace(s))
		}
	}
	if !strings.HasPrefix(strings.ToLower(name), strings.ToLower(maker)) {
		name = strings.TrimSpace(maker + " " + name)
	}
	w, h := float64(b[21]), float64(b[22])
	if w == 0 || h == 0 { // one of them alone is a ratio
		return name, 0
	}
	for inches = 1; float64(inches)*2.54+1.27 < hypot(w, h); inches++ {
	}
	return name, inches
}

func hypot(a, b float64) float64 {
	x := a + b
	for range 20 {
		x = (x + (a*a+b*b)/x) / 2
	}
	return x
}

// monitorSize is the size of the monitor that shows the VMs, empty without one.
func monitorSize() string {
	if s := ownScreen().Size; s != "" {
		return s
	}
	if l := monitors(); len(l) > 0 {
		return l[0].Size()
	}
	return ""
}

// ---- drivers ----

// graphicsDir is where the drivers from the server are mounted.
const graphicsDir = "/var/lib/orch-graphics"

// graphicsPacks are the drivers that the server hands out, by the PCI vendor of
// the chip. NVIDIA's firmware is too large, so those keep the simple picture.
var graphicsPacks = map[string]string{"0x8086": "intel", "0x1002": "amd"}

type displayChip struct{ addr, vendor, modalias string }

func displayChips() []displayChip {
	var out []displayChip
	l, _ := filepath.Glob("/sys/bus/pci/devices/*/class")
	for _, p := range l {
		if strings.HasPrefix(readFile(p), "0x03") {
			d := filepath.Dir(p)
			if pciDriver(pciRoot, filepath.Base(d)) == vfio {
				continue // kept for a VM
			}
			out = append(out, displayChip{filepath.Base(d), readFile(d + "/vendor"), readFile(d + "/modalias")})
		}
	}
	return out
}

func monitorConnected() bool {
	return slices.ContainsFunc(monitorsIn(drmDir, ""), func(m proto.Monitor) bool { return m.Port != "" })
}

// prepareGraphics loads the drivers of the graphics chips once after a start,
// so that the monitor can have its best size. Nothing is on the monitor yet
// then but text. Without a driver, the picture of the firmware stays.
//
// What went wrong is kept for the inventory.
func (a *Agent) prepareGraphics(simple bool, cards []proto.GPURef) {
	a.graphicsOnce.Do(func() {
		go func() {
			defer close(a.graphicsDone)
			defer guard("graphics")
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			marker := filepath.Join(a.runDir, "graphics")
			if b, err := os.ReadFile(marker); err == nil || len(a.vms.running()) > 0 { // the agent restarted
				if len(b) > 0 {
					driverError.Store(string(b))
				}
				driverTried.Store(!simple)
				return
			}
			os.WriteFile(marker, nil, 0o600)
			reserveCards(ctx, cards)
			if simple {
				return // the administrator doesn't want it
			}
			for _, c := range displayChips() {
				pack := graphicsPacks[c.vendor]
				if out, _ := exec.Command("modprobe", "-R", c.modalias).Output(); pack == "" || hasDriver(string(out)) {
					continue
				}
				if err := a.installGraphics(ctx, pack); err != nil {
					log.Printf("graphics driver (%s): %v", pack, err)
					driverFailed(err.Error())
				}
			}
			graphics(ctx, false)
			driverTried.Store(true)
			if e, _ := driverError.Load().(string); e != "" {
				os.WriteFile(marker, []byte(e), 0o600)
			}
			for _, m := range monitors() {
				log.Printf("monitor %s: %s, %s", m.Port, m.Name, m.Size())
			}
			select { // the server saves what was found
			case a.rescan <- struct{}{}:
			default:
			}
		}()
	})
}

var (
	driverTried atomic.Bool  // since the start of this client, and not turned off
	driverError atomic.Value // a string
)

// graphicsProblem says why there is no driver for the monitor.
func graphicsProblem() string {
	if !driverTried.Load() || len(displayChips()) == 0 {
		return ""
	}
	l := monitors()
	if len(l) != 1 || l[0].Port != "" {
		return ""
	}
	why := "There is no driver for this graphics chip on the client."
	if e, _ := driverError.Load().(string); e != "" {
		why = "The driver of the graphics chip could not be loaded: " + strings.TrimSuffix(e, ".") + "."
	}
	return why + fmt.Sprintf(" So the client keeps the picture that its BIOS set up, %d x %d, and can't find out the size of its monitor.", l[0].Width, l[0].Height)
}

// hasDriver is whether one of the modules for a chip can set up monitors. The old
// framebuffer drivers, such as radeonfb, can't, and Debian doesn't load them.
func hasDriver(modules string) bool {
	return slices.ContainsFunc(strings.Fields(modules), func(m string) bool { return !strings.HasSuffix(m, "fb") })
}

// driverFailed keeps the first reason, which the others follow from.
func driverFailed(why string) {
	if e, _ := driverError.Load().(string); e == "" && why != "" {
		driverError.Store(why)
	}
}

// kernelReason picks what a driver said last about a chip that it gave up.
func kernelReason(log, addr string) string {
	var l []string
	for s := range strings.Lines(log) {
		if _, text, ok := strings.Cut(s, addr+": "); ok {
			if text = strings.TrimSpace(text); !slices.Contains(l, text) {
				l = append(l, text)
			}
		}
	}
	return strings.Join(l[max(0, len(l)-3):], ", ")
}

// awaitGraphics returns when the size of the monitor is known.
func (a *Agent) awaitGraphics() {
	select {
	case <-a.graphicsDone:
	case <-time.After(100 * time.Second):
	}
}

// installGraphics adds drivers and their firmware to this system, which is in memory.
func (a *Agent) installGraphics(ctx context.Context, pack string) error {
	img, dir := filepath.Join(graphicsDir, pack+".squashfs"), filepath.Join(graphicsDir, pack)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := a.download(ctx, "/agent/graphics/"+pack, img); err != nil {
		return err
	}
	if err := run(ctx, "mount", "-t", "squashfs", "-o", "loop,ro", img, dir); err != nil {
		return err
	}
	// The kernel reads the files through the links.
	if err := linkTree(dir, "/usr"); err != nil {
		return err
	}
	// Not with run, whose time is too short for a slow PC.
	if out, err := trace.Command(ctx, "depmod", "-a").CombinedOutput(); err != nil {
		return fmt.Errorf("depmod: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func linkTree(from, to string) error {
	return filepath.WalkDir(from, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		dst := filepath.Join(to, rel)
		if e.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		if _, err := os.Lstat(dst); err == nil {
			return nil
		}
		return os.Symlink(p, dst)
	})
}

// download gets a file from the server.
func (a *Agent) download(ctx context.Context, path, file string) error {
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+a.boot.Server+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.boot.Token)
	res, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		why, _ := io.ReadAll(io.LimitReader(res.Body, 200))
		return fmt.Errorf("the server answered %s: %s", res.Status, strings.TrimSpace(string(why)))
	}
	f, err := os.Create(file)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, res.Body)
	return errors.Join(err, f.Close())
}
