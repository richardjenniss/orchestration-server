package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/diag"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// Diagnostics: text about this server, clients and the systems with our agent,
// for somebody who looks for a fault. Secrets and serial numbers are taken out
// here, whatever a program printed. Names and addresses on request.

const (
	diagServer = "server"
	diagClient = "client"
	diagSystem = "system" // Windows or Linux with our agent
)

type diagPart struct {
	Kind string `json:"kind"`
	ID   int    `json:"id,omitempty"`
	// VM is for the system in a VM of the client. Without it, it is the one on the PC.
	VM *string `json:"vm,omitempty"`

	Title string `json:"title"`
	Error string `json:"error,omitempty"` // why a part of it is missing

	sections []diag.Section
}

func (p *diagPart) add(keep string, lines int, name, text string) {
	p.sections = append(p.sections, diag.Section{Name: name, Text: cmp.Or(strings.TrimRight(text, "\n"), "None"), Keep: keep, Lines: lines})
}

// diagTexts are the same facts four times: complete or short, and with or
// without names and addresses.
type diagTexts struct {
	Full       string `json:"full"`
	Short      string `json:"short"`
	FullPlain  string `json:"fullPlain"`
	ShortPlain string `json:"shortPlain"`
}

func (s *Server) diagRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/diagnostics", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Parts []*diagPart `json:"parts"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		if len(in.Parts) == 0 || len(in.Parts) > 20 {
			httpError(w, http.StatusBadRequest, errors.New("choose between 1 and 20 machines"))
			return
		}
		st := s.store.Get()
		for _, p := range in.Parts {
			c := st.client(p.ID)
			if p.Kind == diagServer && p.ID == 0 || c != nil && (p.Kind == diagClient || p.Kind == diagSystem && c.win(p.system().VM) != nil) {
				continue
			}
			httpError(w, http.StatusNotFound, errors.New("that machine does not exist any more"))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), diag.Limit+15*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		for _, p := range in.Parts {
			wg.Go(func() {
				p.Error = ""
				switch p.Kind {
				case diagServer:
					s.diagnoseServer(ctx, st, p)
				case diagClient:
					s.diagnoseClient(ctx, st.client(p.ID), p)
				case diagSystem:
					s.diagnoseSystem(ctx, st.client(p.ID), p.system(), p)
				}
			})
		}
		wg.Wait()
		writeJSON(w, map[string]any{"parts": in.Parts, "texts": s.diagTexts(st, in.Parts)})
	})
	mux.HandleFunc("GET /api/diagnostics/commands", func(w http.ResponseWriter, r *http.Request) {
		base := "http://" + s.store.Get().Settings.IP() + "/diagnostics/"
		writeJSON(w, map[string]string{"linux": diagLinuxCommand(base + "linux.sh"), "windows": diagWindowsCommand(base + "windows.ps1")})
	})
}

func serveDiagScript(w http.ResponseWriter, r *http.Request) {
	b := map[string]string{"linux.sh": diag.LinuxScript, "windows.ps1": diag.WindowsScript}[r.PathValue("file")]
	if b == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(b))
}

func sumOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// diagLinuxCommand is for a machine without our agent. As with the setup of the
// agent, the checksum came over HTTPS, so it doesn't matter that the script doesn't.
func diagLinuxCommand(url string) string {
	return `f=$(mktemp) && { curl -fsSo $f ` + url + ` || wget -qO $f ` + url + `; } && echo "` + sumOf(diag.LinuxScript) + `  $f" | sha256sum -c --status && ` +
		`sudo bash $f | sed -E 's/^@@ (first|last) [0-9]+ (.*)/== \2 ==/' | tee diagnostics.txt || echo "The script could not be loaded."; rm -f $f`
}

func diagWindowsCommand(url string) string {
	return `$b = (New-Object Net.WebClient).DownloadData('` + url + `'); if ([BitConverter]::ToString([Security.Cryptography.SHA256]::Create().ComputeHash($b)).Replace('-', '') -eq '` + strings.ToUpper(sumOf(diag.WindowsScript)) + `') { ` +
		`$t = (& ([scriptblock]::Create([Text.Encoding]::ASCII.GetString($b))) | Out-String -Width 200) -replace '(?m)^@@ (first|last) \d+ ([^\r\n]*)', '== $2 =='; ` +
		`$f = Join-Path ([Environment]::GetFolderPath('Desktop')) 'diagnostics.txt'; $t | Set-Content $f -Encoding UTF8; $t | Set-Clipboard; "The text is copied, and saved as $f" } else { 'The script is damaged. Try again.' }`
}

// diagnoseServer starts with what matters most: is everything saved, and what
// do the lamps say.
func (s *Server) diagnoseServer(ctx context.Context, st *State, p *diagPart) {
	p.Title = "Orchestration server"
	h := s.hostInfo()
	var b strings.Builder
	line := func(k, f string, a ...any) { fmt.Fprintf(&b, "%-18s %s\n", k+":", fmt.Sprintf(f, a...)) }
	line("Version", "%s", Version)
	if l := s.missingAdditions(); len(l) > 0 {
		line("Not here", "%s, which clients load when they need them", strings.Join(l, ", "))
	}
	line("Name", "%s", h.Hostname)
	from := "unknown"
	if d := h.Drive; d != nil {
		from = fmt.Sprintf("%s %s, %s", d.Kind, d.Model, gib(d.Size)) + map[bool]string{true: ", a CD or DVD"}[d.Disc]
	}
	line("Runs from", "%s, %s", from, map[bool]string{true: "installed on it", false: "not installed"}[h.System.Installed])
	line("Settings saved", "%s", sysfs("/run/orch-save"))
	if why := sysfs("/run/orch-save-why"); why != "" {
		line("Why not", "%s", why)
	}
	line("Space for them", "%s free of %s in %s", gib(h.SaveFree), gib(h.SaveSize), s.cfg.DataDir)
	lamps := s.lamps()
	for _, k := range []string{"internet", "dns", "saving", "storage"} {
		if l, ok := lamps[k]; ok {
			line("Lamp "+k, "%s, %s", l.Color, l.Text)
		}
	}
	line("Network services", "%s", cmp.Or(s.applyError(), "no error"))
	for _, n := range h.Notices {
		line("Notice", "%s", n.Text)
	}
	p.add(diag.KeepFirst, 25, "Orchestration server", b.String())
	p.add(diag.KeepFirst, 12, "Where the settings are kept", printed(ctx, "findmnt", "-T", s.cfg.DataDir, "-o", "TARGET,SOURCE,FSTYPE,OPTIONS")+printed(ctx, "journalctl", "-b", "-q", "--no-pager", "-o", "cat", "-n", "30", "-u", "orch-setup"))

	b.Reset()
	x := st.Settings
	line("Address", "%s on %s", x.Address, cmp.Or(x.Interface, "no adapter"))
	line("DHCP", "%s to %s, %d minutes", x.DHCPStart, x.DHCPEnd, x.LeaseSeconds/60)
	line("Router", "%s", cmp.Or(x.Router, "none"))
	line("DNS", "domain %s, outside names from %s, secondary %s", x.Domain, cmp.Or(strings.Join(x.UpstreamDNS, " "), "nobody"), cmp.Or(x.DNS2, "none"))
	for _, n := range x.Subnets {
		line("Other network", "%s, %s, router %s, DHCP %s to %s, reached through %s, relay %s", n.Name, n.Network, n.Router, n.DHCPStart, n.DHCPEnd, cmp.Or(n.Via, x.Router), cmp.Or(n.Relay, n.Router))
	}
	line("Second adapter", "%s", cmp.Or(x.Uplink.Interface, "none"))
	for _, e := range h.Services {
		line("Service "+e.Name, "%s", e.State)
	}
	p.add(diag.KeepFirst, 14, "Settings", b.String())

	b.Reset()
	for _, t := range st.Storages {
		l := s.storage.Live(t.ID)
		state := "not available"
		if l.Online {
			state = gib(l.Free) + " free of " + gib(l.Total)
		}
		if l.Error != "" {
			state += ", " + l.Error
		}
		fmt.Fprintf(&b, "%s: %s %s %s, %s\n", t.Name, t.Kind, t.Server, t.Share, state)
	}
	p.add(diag.KeepFirst, 10, "Storage", b.String())

	b.Reset()
	for _, c := range st.Clients {
		state := "offline"
		if a := s.hub.get(c.ID); a != nil {
			state = "connected, version " + a.version
		} else if s.win.pc(c.ID) != nil {
			state = "its own system is connected"
		}
		fmt.Fprintf(&b, "%d %s: %s, boots %s\n", c.ID, c.Name, state, cmp.Or(bootName(c), "nothing"))
	}
	p.add(diag.KeepFirst, 10, "Clients", b.String())
	if h := st.Host; h != nil {
		v := s.hostVMView(st)
		p.add(diag.KeepFirst, 24, "VMs of this server", fmt.Sprintf("Problem: %s\nMemory: %d MB for VMs, %d MB for the server, %d MB for services\n", cmp.Or(v.Problem, "none"), v.RoomMB, v.OwnMB, v.ServedMB)+diagnoseVMs(h, s.hostClientView(st).Status))
	}
	p.add(diag.KeepFirst, 15, "Last tasks", s.lastTasks(taskQuery{Client: -1, Limit: 40}))
	l, err := diag.Linux(ctx)
	if err != nil {
		p.Error = "The system could not be read: " + err.Error()
	}
	p.sections = append(p.sections, l...)
}

func bootName(c *Client) string {
	if l := c.startsWith(); c.Orchestration == OrchHypervisor && len(l) > 0 {
		names := []string{}
		for _, r := range l {
			names = append(names, r.Name)
		}
		return "the hypervisor with VM " + strings.Join(names, " and ")
	}
	return c.Orchestration
}

// printed returns what a program printed, or that it failed.
func printed(ctx context.Context, name string, args ...string) string {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil && len(b) == 0 {
		return name + ": " + err.Error() + "\n"
	}
	return strings.TrimRight(string(b), "\n") + "\n"
}

func gib(n uint64) string { return fmt.Sprintf("%.1f GB", float64(n)/(1<<30)) }

// lastTasks lists tasks, the newest first. What failed comes with its reason.
func (s *Server) lastTasks(q taskQuery) string {
	l, _ := s.events.find(q)
	var b strings.Builder
	for _, t := range l {
		fmt.Fprintf(&b, "%s  %s, %s: %s", t.Start.Format("2006-01-02 15:04:05"), cmp.Or(t.Node, "server"), t.What, t.State)
		if t.Error != "" {
			b.WriteString(", " + strings.Join(strings.Fields(t.Error), " "))
		}
		b.WriteString("\n")
	}
	return b.String()
}

func (s *Server) diagnoseClient(ctx context.Context, c *Client, p *diagPart) {
	p.Title = fmt.Sprintf("Client %d, %s", c.ID, c.Name)
	a := s.hub.get(c.ID)
	var st *proto.Status
	var b strings.Builder
	line := func(k, f string, a ...any) { fmt.Fprintf(&b, "%-18s %s\n", k+":", fmt.Sprintf(f, a...)) }
	line("Server", "version %s", Version)
	line("Boots", "%s", cmp.Or(bootName(c), "nothing"))
	if a == nil {
		line("State", "not connected")
	} else {
		a.mu.Lock()
		st = a.status
		a.mu.Unlock()
		line("State", "connected since %s, mode %s, version %s, kernel %s", a.since.Format("2006-01-02 15:04:05"), a.mode, a.version, a.kernel)
	}
	if st != nil {
		x := st.Host
		line("Memory", "%s used of %s, swap %s of %s", gib(x.MemUsed), gib(x.MemTotal), gib(x.SwapUsed), gib(x.SwapTotal))
		line("Processor", "%.0f%%, load %.2f", x.CPUPercent, x.Load)
		if j := st.Job; j != nil {
			line("Job", "%s, %s %s", j.Kind, j.State, j.Error)
		}
		if i := st.Install; i != nil && i.Error != "" {
			line("Installation", "%s", i.Error)
		}
	}
	if inv := c.Inventory; inv != nil {
		line("Machine", "%s %s, BIOS %s, started by %s", inv.Vendor, inv.Product, inv.BIOS, inv.Firmware)
		line("Processor", "%s, %d threads, virtualization %v", inv.CPU, inv.Threads, inv.KVM)
		for _, g := range inv.GPUs {
			line("Graphics", "%s", g)
		}
		if inv.GraphicsProblem != "" {
			line("Graphics problem", "%s", inv.GraphicsProblem)
		}
		for _, m := range inv.Monitors {
			line("Monitor", "%s, %d x %d, %s", m.Name, m.Width, m.Height, m.Port)
		}
		line("VMs can have", "%.1f GB at most, %.1f GB is good", float64(c.maxMemory())/1024, float64(c.goodMemory())/1024)
	}
	line("Monitor last seen", "%s", cmp.Or(c.LastMonitor, "none"))
	p.add(diag.KeepFirst, 22, "Client", b.String())

	p.add(diag.KeepFirst, 24, "Virtual machines", diagnoseVMs(c, st))

	if len(c.Containers) > 0 {
		b.Reset()
		for _, x := range c.Containers {
			fmt.Fprintf(&b, "%s: %d cores, %d MB, desktop %v\n", x.Name, x.Config.Cores, x.Config.MemoryMB, x.Config.Desktop)
			if st != nil {
				for _, r := range st.Containers {
					if r.ID == x.ID {
						fmt.Fprintf(&b, "  now: %s, %s, address %s %s %s\n", r.State, gib(r.Memory), cmp.Or(r.Address, "none"), r.Error, r.SetupError)
					}
				}
			}
		}
		p.add(diag.KeepFirst, 12, "Linux containers", b.String())
	}
	p.add(diag.KeepFirst, 12, "Last tasks", s.lastTasks(taskQuery{Client: c.ID, Limit: 20}))
	if a == nil {
		p.Error = "The client is not connected, so this is only what the server knows."
		return
	}
	s.askDiagnosis(ctx, a, p, "Restart the client, so that it gets the same version as the server")
}

// system is the one that a part is about.
func (p *diagPart) system() sysID {
	if p.VM != nil {
		return sysID{p.ID, *p.VM}
	}
	return pcOf(p.ID)
}

func (s *Server) diagnoseSystem(ctx context.Context, c *Client, id sysID, p *diagPart) {
	w := c.win(id.VM)
	p.Title = fmt.Sprintf("%s of client %d, %s", w.system(), c.ID, c.systemName(id.VM))
	a := s.win.get(id)
	var b strings.Builder
	fmt.Fprintf(&b, "Computer: %s, %s\nAgent:    version %s, server %s, last seen %s\n", w.Hostname, w.OS, w.Version, Version, w.LastSeen.Format("2006-01-02 15:04:05"))
	p.add(diag.KeepFirst, 4, "Our agent, as the server sees it", b.String())
	b.Reset()
	for _, j := range slices.Backward(w.Jobs) {
		x := j.Status
		fmt.Fprintf(&b, "%s  %s: %s %s", j.Created.Format("2006-01-02 15:04:05"), j.Name, x.State, x.Error)
		if x.ExitCode != nil {
			fmt.Fprintf(&b, ", exit code %d", *x.ExitCode)
		}
		b.WriteString("\n")
		for _, i := range x.Items {
			if i.State == proto.JobFailed {
				fmt.Fprintf(&b, "  %s: %s\n", cmp.Or(i.Name, i.ID), strings.Join(strings.Fields(i.Detail+" "+endOf(i.Output, 400)), " "))
			}
		}
		if x.State == proto.JobFailed && x.Output != "" {
			b.WriteString("  " + strings.ReplaceAll(strings.TrimSpace(endOf(x.Output, 1500)), "\n", "\n  ") + "\n")
		}
	}
	p.add(diag.KeepFirst, 15, "Last jobs", b.String())
	if a == nil {
		p.Error = "The agent is not connected, so this is only what the server knows."
		return
	}
	s.askDiagnosis(ctx, a.agentConn, p, "The agent replaces itself soon. Try again in a few minutes")
}

func endOf(s string, n int) string {
	if len(s) > n {
		s = strings.ToValidUTF8(s[len(s)-n:], "")
	}
	return s
}

func (s *Server) askDiagnosis(ctx context.Context, a *agentConn, p *diagPart, old string) {
	data, err := a.ask(ctx, proto.CmdDiagnose, struct{}{})
	var l []diag.Section
	if err == nil {
		err = json.Unmarshal(data, &l)
	}
	if err != nil {
		p.Error = "The machine itself could not be asked: " + err.Error()
		if a.version != Version {
			p.Error += ". " + old
		}
		return
	}
	p.sections = append(p.sections, l...)
}

// diagTexts puts the parts together, without secrets and serial numbers.
func (s *Server) diagTexts(st *State, parts []*diagPart) diagTexts {
	render := func(short bool) string {
		var b strings.Builder
		fmt.Fprintf(&b, "Orchestration Server %s, diagnostics from %s%s\nPasswords, keys and serial numbers are left out.\n", Version, time.Now().Format("2006-01-02 15:04:05 MST"), map[bool]string{true: ", short version"}[short])
		for _, p := range parts {
			fmt.Fprintf(&b, "\n######## %s ########\n", p.Title)
			if p.Error != "" {
				b.WriteString(p.Error + "\n")
			}
			for _, x := range p.sections {
				text, ok := x.Text, true
				if short {
					text, ok = x.Short()
				}
				if ok {
					fmt.Fprintf(&b, "\n== %s ==\n%s\n", x.Name, text)
				}
			}
		}
		return b.String()
	}
	s.host.mu.Lock()
	inv := s.host.inv
	s.host.mu.Unlock()
	facts := []map[string]any{generic(st), generic(inv)}
	secrets := append(slices.Clone((&secretCache{}).get(st)), sysfs("/sys/class/dmi/id/product_uuid"))
	serials := collect(facts, func(k string) bool { return k == "serial" || k == "windowsKey" || k == "uuid" })
	hide := func(t string) string { return hideSerials(trace.Mask(t, secrets), serials) }
	var l []string
	for _, p := range parts {
		for _, x := range p.sections {
			l = append(l, x.Text)
		}
	}
	n := newNameless(facts, hide(strings.Join(l, "\n")))
	out := diagTexts{Full: hide(render(false)), Short: hide(render(true))}
	out.FullPlain, out.ShortPlain = n.replace(out.Full), n.replace(out.Short)
	return out
}

// collect finds all values of some keys, however deep they are.
func collect(facts []map[string]any, want func(key string) bool) []string {
	seen := map[string]bool{}
	var walk func(k string, v any)
	walk = func(k string, v any) {
		switch x := v.(type) {
		case string:
			if x = strings.TrimSpace(x); x != "" && want(k) {
				seen[x] = true
			}
		case []any:
			for _, y := range x {
				walk(k, y)
			}
		case map[string]any:
			for k, y := range x {
				walk(k, y)
			}
		}
	}
	for _, f := range facts {
		walk("", f)
	}
	out := []string{}
	for k := range seen {
		out = append(out, k)
	}
	// The longest first, because one can be part of another.
	slices.SortFunc(out, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
	return out
}

const noSerial = "(serial)"

var serialREs = []struct {
	re *regexp.Regexp
	to string
}{
	{regexp.MustCompile(`(?i)(\bserial ?(?:number|no\.?|num)?["']?\s*[:=]\s*)["']?[^\s,;"']*\d[^\s,;"']*["']?`), "${1}" + noSerial},
	{regexp.MustCompile(`(?i)(\bUSB(?:STOR)?\\[^\\\s]+\\)[^\s\\,;)'"]+`), "${1}" + noSerial}, // how Windows names a device
	{regexp.MustCompile(`(?i)\b(wwn-0x|eui\.|naa\.|nvme\.)[0-9a-f-]{12,}`), "${1}" + noSerial},
	{regexp.MustCompile(`(/dev/disk/by-id/|\b)((?:ata|usb|scsi-S[A-Za-z]+|nvme)-[^\s/]*_)[A-Za-z0-9.:-]{5,}`), "${1}${2}" + noSerial},
}

func hideSerials(t string, serials []string) string {
	for _, x := range serials {
		if len(x) < 5 || !strings.ContainsAny(x, "0123456789") {
			continue // "None", "To be filled by O.E.M."
		}
		for _, y := range []string{x, strings.ReplaceAll(x, " ", "_"), strings.ToUpper(x), strings.ToLower(x)} {
			t = strings.ReplaceAll(t, y, noSerial)
		}
	}
	for _, x := range serialREs {
		t = x.re.ReplaceAllString(t, x.to)
	}
	return t
}

// nameless replaces names and addresses. The same name gets the same number
// everywhere, so that the text still makes sense.
type nameless struct {
	names map[string]string // in lower case
	re    *regexp.Regexp
	addr  map[string]string
}

// What a name is called that says nothing about anybody.
var openNames = []string{"windows", "linux", "debian", "ubuntu", "server", "client", "storage", "backup", "backups", "files", "iso", "isos", "local", "localhost", "root", "admin", "administrator", "user", "users", "public", "default", "system", "memory", "drive", "network", "container", "desktop", "none", "unknown", "all users", "default user", "shared", "name", "usb", "nas", "lan", "home.arpa", "orchestrator", "orch", "microsoft", "workgroup"}

var (
	nameKeyRE = regexp.MustCompile(`^(name|hostname|user|username|users|vmName|domain|server|share|computer|computerName|label|organization|owner|email|from|to|mail|rootName|baseDn)$`)
	homeRE    = regexp.MustCompile(`(?i)(?:[A-Z]:\\Users\\|/home/)([^\\/\s:"',;]+)`)
	ownNameRE = regexp.MustCompile(`(?m)^(?:Name: +|Computer: )([^,\s]+)`)
)

func newNameless(facts []map[string]any, text string) *nameless {
	n := &nameless{names: map[string]string{}, addr: map[string]string{}}
	// Names of devices and programs in an inventory are no secret.
	var own []map[string]any
	for _, f := range facts {
		own = append(own, withoutParts(f))
	}
	l := collect(own, nameKeyRE.MatchString)
	for _, re := range []*regexp.Regexp{homeRE, ownNameRE} {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			l = append(l, m[1])
		}
	}
	slices.SortStableFunc(l, func(a, b string) int { return len(b) - len(a) })
	var res []string
	for _, x := range l {
		k := strings.ToLower(x)
		if _, err := netip.ParseAddr(x); err == nil || len([]rune(x)) < 3 || n.names[k] != "" || slices.Contains(openNames, k) || !strings.ContainsFunc(x, isLetter) {
			continue
		}
		n.names[k] = fmt.Sprintf("name-%d", len(n.names)+1)
		res = append(res, regexp.QuoteMeta(x))
	}
	if len(res) > 0 {
		n.re = regexp.MustCompile(`(?i)` + strings.Join(res, "|"))
	}
	return n
}

// withoutParts leaves out what describes hardware, software and our own lists.
func withoutParts(m map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		switch k {
		case "inventory", "disks", "nics", "devices", "modules", "software", "linuxSoftware", "packages", "test", "backup", "restore", "scan", "firmwareJob", "health", "hostHealth", "hostFirmware", "status", "job", "items", "deploy", "answers", "linuxProfiles", "bootEntries", "monitors", "cards", "templates", "findings", "copy", "runs", "labels":
			continue
		}
		switch x := v.(type) {
		case map[string]any:
			v = withoutParts(x)
		case []any:
			l := make([]any, len(x))
			for i, y := range x {
				if z, ok := y.(map[string]any); ok {
					y = withoutParts(z)
				}
				l[i] = y
			}
			v = l
		}
		out[k] = v
	}
	return out
}

func isLetter(r rune) bool { return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r > 127 }
func inWord(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b >= 128
}

var (
	diagMAC       = regexp.MustCompile(`(?i)\b[0-9a-f]{2}(?:[:-][0-9a-f]{2}){5}\b`)
	enxRE         = regexp.MustCompile(`\benx[0-9a-f]{12}\b`)
	ipv4RE        = regexp.MustCompile(`[\d.]*\d`)
	beforeVersion = regexp.MustCompile(`(?i)(version|driver|bios|build|firmware|revision)[: ]+v?$`)
	ipv6RE        = regexp.MustCompile(`(?i)[0-9a-f]{0,4}(?::[0-9a-f]{0,4}){2,7}`)
)

func (n *nameless) number(kind, x string) string {
	k := kind + strings.ToLower(x)
	if n.addr[k] == "" {
		c := 1
		for o := range n.addr {
			if strings.HasPrefix(o, kind) {
				c++
			}
		}
		n.addr[k] = fmt.Sprintf("%s-%d", kind, c)
	}
	return n.addr[k]
}

func (n *nameless) replace(t string) string {
	if n.re != nil {
		// Only whole words. Go's \b knows no letters beyond ASCII.
		var b strings.Builder
		at := 0
		for _, m := range n.re.FindAllStringIndex(t, -1) {
			if m[0] > 0 && inWord(t[m[0]-1]) && inWord(t[m[0]]) || m[1] < len(t) && inWord(t[m[1]]) && inWord(t[m[1]-1]) {
				continue
			}
			b.WriteString(t[at:m[0]] + n.names[strings.ToLower(t[m[0]:m[1]])])
			at = m[1]
		}
		t = b.String() + t[at:]
	}
	t = diagMAC.ReplaceAllStringFunc(t, func(x string) string {
		if x = strings.ReplaceAll(x, "-", ":"); x == "00:00:00:00:00:00" || strings.EqualFold(x, "ff:ff:ff:ff:ff:ff") {
			return x
		}
		return n.number("mac", x)
	})
	t = enxRE.ReplaceAllStringFunc(t, func(x string) string {
		x = x[3:]
		return "enx-" + n.number("mac", strings.Join([]string{x[:2], x[2:4], x[4:6], x[6:8], x[8:10], x[10:]}, ":"))
	})
	var b strings.Builder
	at := 0
	for _, m := range ipv4RE.FindAllStringIndex(t, -1) {
		x := t[m[0]:m[1]]
		a, err := netip.ParseAddr(x)
		if err != nil || a.IsLoopback() || a.IsUnspecified() || a.As4()[0] == 255 || beforeVersion.MatchString(t[max(0, m[0]-12):m[0]]) {
			continue // a driver's version can look like an address too
		}
		b.WriteString(t[at:m[0]] + n.number("address", x))
		at = m[1]
	}
	t = b.String() + t[at:]
	return ipv6RE.ReplaceAllStringFunc(t, func(x string) string {
		if a, err := netip.ParseAddr(x); err != nil || a.IsLoopback() || a.IsUnspecified() || !strings.ContainsAny(x, "0123456789abcdefABCDEF") {
			return x
		}
		return n.number("address6", x)
	})
}

// diagnoseVMs tells how the VMs of a machine are set up and what they do.
func diagnoseVMs(c *Client, st *proto.Status) string {
	var b strings.Builder
	for _, v := range c.VMs {
		x := v.Config
		fmt.Fprintf(&b, "%s: %d cores, %d MB, %s, screen %s, starts by itself %v, TPM %s, Secure Boot %v, local time %v\n", v.Name, x.Cores, x.MemoryMB, x.Firmware, cmp.Or(v.Screen, x.Screen), x.AutoStart, cmp.Or(x.TPM, "none"), x.SecureBoot, x.LocalTime)
		if x.GPU != nil {
			b.WriteString("  has a graphics card of the client\n")
		}
		for _, d := range x.Disks {
			fmt.Fprintf(&b, "  drive %s: %s %s %s\n", d.ID, cmp.Or(d.Kind, "empty"), d.Bus, strings.TrimSpace(d.Path+" "+d.File+" "+d.Image+" "+d.Format))
		}
		for _, n := range x.NICs {
			fmt.Fprintf(&b, "  network: %s, %s on %s, VLAN %d\n", n.Model, n.MAC, n.Adapter, n.VLAN)
		}
		var l []proto.VMStatus
		if st != nil {
			if l = st.VMs; len(l) == 0 {
				l = []proto.VMStatus{st.VM}
			}
		}
		for _, r := range l {
			if r.VMID != v.ID {
				continue
			}
			fmt.Fprintf(&b, "  now: %s %s, %d s, processor %.0f%%, QEMU holds %s, picture %d x %d, client's monitor %s, sound %s\n", r.State, r.Detail, r.UptimeSec, r.CPUPercent, gib(r.MemHost), r.Width, r.Height, cmp.Or(r.Screen, "no"), cmp.Or(r.Sound, "none"))
			if r.GuestInfo {
				fmt.Fprintf(&b, "  the system in it: %s available of %s\n", gib(r.GuestAvail), gib(r.GuestTotal))
			}
			if r.LastError != "" {
				fmt.Fprintf(&b, "  last error: %s\n", r.LastError)
			}
			break
		}
	}
	return b.String()
}
