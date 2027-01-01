package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// Console is the welcome dialog on the server's own screen. It talks to the
// running server through its root-only socket.
type console struct{ http *http.Client }

const consoleTitle = "Orchestration Server"

func Console(socket string) {
	c := &console{http: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}}}}
	_, install := bootArg(sysfs("/proc/cmdline"), "orch.install")
	for {
		v, err := c.state()
		if err != nil {
			fmt.Print("\033[H\033[2J\n  Orchestration Server is starting...\n")
			time.Sleep(time.Second)
			continue
		}
		if install { // chosen in the start menu
			install = false
			c.install(v)
			continue
		}
		if !v.SetupDone {
			c.firstBoot(v)
			continue
		}
		if v.Host.StartGUI && firstTime(guiStarted) {
			openGUI()
			continue
		}
		c.welcome(v)
	}
}

func (c *console) call(method, path string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(method, "http://local"+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		var e struct{ Error string }
		json.NewDecoder(res.Body).Decode(&e)
		return errors.New(e.Error)
	}
	if out != nil {
		return json.NewDecoder(res.Body).Decode(out)
	}
	return nil
}

func (c *console) state() (*stateView, error) {
	var v stateView
	return &v, c.call("GET", "/api/state", nil, &v)
}

// dialog runs whiptail and returns what was chosen or typed.
func dialog(args ...string) (string, bool) {
	cmd := exec.Command("whiptail", append([]string{"--title", consoleTitle}, args...)...)
	var out bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, &out
	err := cmd.Run()
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			time.Sleep(time.Second) // whiptail itself is broken: don't spin
		}
		return "", false
	}
	return out.String(), true
}

func say(text string) { dialog("--msgbox", text, "0", "74") }

func specs(v *stateView) string {
	h := v.Host
	name := strings.TrimSpace(h.Vendor + " " + h.Product)
	if name == "" {
		name = "unknown"
	}
	save := "none"
	if !h.NoSave {
		save = fmt.Sprintf("%.1f GB free of %.1f GB", float64(h.SaveFree)/(1<<30), float64(h.SaveSize)/(1<<30))
	}
	return fmt.Sprintf("Machine:    %s\nProcessor:  %s (%d threads)\nMemory:     %.1f GB\nSave area:  %s",
		name, h.CPU, h.Threads, float64(h.MemTotal)/(1<<30), save)
}

func nicLabel(v *stateView, mac string) string {
	for _, n := range v.Host.NICs {
		if n.MAC == mac {
			s := n.Name + "  " + n.MAC + "  " + n.Driver
			if n.Carrier {
				return s + "  (cable connected)"
			}
			return s + "  (no cable)"
		}
	}
	return "missing: " + mac
}

const noSaveText = "this medium can't be written to, so the server forgets all settings at a restart. Write the ISO file to a USB drive to keep them."

func (c *console) firstBoot(v *stateView) {
	warn := ""
	if v.Host.NoSave {
		warn = "\n\nWarning: " + noSaveText
	}
	say("Welcome! This machine is now your orchestration server.\n\n" + specs(v) + warn +
		"\n\nTwo questions finish the setup. Until then the server stays silent on the network.")
	if len(v.Host.NICs) == 0 {
		say("No wired network adapter was found. Add one, or a driver may be missing.\n\nPress Enter to look again.")
		return
	}
	if len(v.Host.NICs) > 1 && !c.chooseAdapter(v) {
		return
	}
	c.changePassword()
}

func (c *console) chooseAdapter(v *stateView) bool {
	args := []string{"--default-item", v.Settings.Interface, "--notags", "--menu",
		"Which network adapter is connected to the clients?\n\nThe server hands out addresses on it, so it must be the isolated network.", "18", "76", "6"}
	for _, n := range v.Host.NICs {
		args = append(args, n.MAC, nicLabel(v, n.MAC))
	}
	mac, ok := dialog(args...)
	if !ok {
		return false
	}
	set := v.Settings
	set.Interface = mac
	if set.Uplink.Interface == mac {
		set.Uplink = Uplink{}
	}
	if err := c.call("PUT", "/api/settings", set, nil); err != nil {
		say(err.Error())
		return false
	}
	return true
}

func (c *console) changePassword() {
	for {
		a, ok := dialog("--passwordbox", fmt.Sprintf("Choose the administrator password for the web interface.\n\nAt least %d characters.", minPassword), "12", "70")
		if !ok {
			return
		}
		if err := checkPassword(a); err != nil {
			say("Sorry, " + err.Error() + ".")
			continue
		}
		b, ok := dialog("--passwordbox", "Type the password again.", "10", "70")
		if !ok {
			return
		}
		if a != b {
			say("The two passwords are different. Please try again.")
			continue
		}
		if err := c.call("POST", "/api/password", map[string]string{"New": a}, nil); err != nil {
			say(err.Error())
			continue
		}
		return
	}
}

func (c *console) changeAddress(v *stateView) {
	set := v.Settings
	in, ok := dialog("--inputbox", "Address of this server on the client network, with its prefix length.\n\nClients that are running must be restarted afterwards.", "12", "70", set.Address)
	if !ok {
		return
	}
	in = strings.TrimSpace(in)
	p, err := netip.ParsePrefix(in)
	if err != nil {
		say("That is not a valid address. It must look like 10.77.0.1/24.")
		return
	}
	set.Address = in
	if set.IP() != v.Settings.IP() || p.String() != v.Settings.Address {
		start, end, err := suggestRange(p)
		if err != nil {
			say(err.Error())
			return
		}
		r, ok := dialog("--inputbox", "Addresses to hand out to clients, first and last:", "10", "70", start+" - "+end)
		if !ok {
			return
		}
		a, b, _ := strings.Cut(r, "-")
		set.DHCPStart, set.DHCPEnd = strings.TrimSpace(a), strings.TrimSpace(b)
		if rt, err := netip.ParseAddr(set.Router); err != nil || !p.Contains(rt) {
			set.Router = ""
		}
	}
	if err := c.call("PUT", "/api/settings", set, nil); err != nil {
		say("Not changed: " + err.Error() + ".")
	}
}

// suggestRange offers the upper part of the network, clear of the server.
func suggestRange(p netip.Prefix) (string, string, error) {
	if !p.Addr().Is4() || p.Bits() < 8 || p.Bits() > 29 {
		return "", "", errors.New("the prefix must be from /8 to /29")
	}
	size := uint32(1) << (32 - p.Bits())
	n := p.Masked().Addr().As4()
	base := uint32(n[0])<<24 | uint32(n[1])<<16 | uint32(n[2])<<8 | uint32(n[3])
	s := p.Addr().As4()
	self := uint32(s[0])<<24 | uint32(s[1])<<16 | uint32(s[2])<<8 | uint32(s[3])
	ip := func(x uint32) string {
		return netip.AddrFrom4([4]byte{byte(x >> 24), byte(x >> 16), byte(x >> 8), byte(x)}).String()
	}
	half := min(size/2, 1000)
	lo, hi := base+size-half, base+size-2
	if self >= lo { // the server sits in the upper part: use the lower one
		lo, hi = base+1, base+half-1
	}
	return ip(lo), ip(hi), nil
}

func (c *console) welcome(v *stateView) {
	online, running := 0, 0
	for _, x := range v.Clients {
		if x.Online {
			online++
		}
		if x.Status != nil && x.Status.VM.State == "running" {
			running++
		}
	}
	text := fmt.Sprintf("Welcome to your orchestration server.\n\n%s\nNetwork:    %s\nClients:    %d known, %d connected, %d VMs running\n\nOpen the web interface from a computer on this network:\n\n        https://%s\n",
		specs(v), nicLabel(v, v.Settings.Interface), len(v.Clients), online, running, v.ServerIP)
	if v.ApplyError != "" {
		text += "\nProblem: " + v.ApplyError + "\n"
	}
	if v.Host.NoSave {
		text += "\nWarning: " + noSaveText + "\n"
	}
	menu := []string{"--nocancel", "--menu", text, "0", "78", "9",
		"refresh", "Update this screen",
		"gui", "Open the web interface on this screen",
		"address", "Change the server's address",
		"adapter", "Choose the client network adapter",
		"password", "Change the administrator password",
		"erase", "Erase all settings and start over",
		"reboot", "Restart the server",
		"poweroff", "Shut down the server"}
	if !v.Host.System.Installed {
		menu = slices.Insert(menu, 14, "install", "Install on a local drive, or repair an installed server")
	}
	k, ok := dialog(menu...)
	if !ok {
		return
	}
	switch k {
	case "address":
		c.changeAddress(v)
	case "adapter":
		c.chooseAdapter(v)
	case "password":
		c.changePassword()
	case "gui":
		openGUI()
	case "install":
		c.install(v)
	case "erase":
		if _, yes := dialog("--defaultno", "--yesno", "This deletes all settings, clients, VM hardware and the password on this server, and restarts it. Files on ISO storages stay.\n\nErase everything?", "12", "70"); yes {
			if err := c.call("POST", "/api/server/erase", nil, nil); err != nil {
				say(err.Error())
				return
			}
			time.Sleep(time.Minute)
		}
	case "reboot", "poweroff":
		if _, yes := dialog("--defaultno", "--yesno", "Clients keep running, but can't be managed until the server is back.\n\nContinue?", "10", "70"); yes {
			if err := c.call("POST", "/api/server/"+k, nil, nil); err != nil {
				say(err.Error())
				return
			}
			time.Sleep(time.Minute)
		}
	}
}
