package server

import (
	"bytes"
	"cmp"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Document is a report before it becomes a PDF. Only what is put in here can end
// up on paper, so passwords and keys never do.
type Document struct {
	Title    string       `json:"title"`
	About    string       `json:"about,omitempty"` // the machine or the time it is about
	At       time.Time    `json:"at"`
	Sections []DocSection `json:"sections"`
}

type DocSection struct {
	Title string      `json:"title,omitempty"`
	Text  string      `json:"text,omitempty"`
	Facts [][2]string `json:"facts,omitempty"`
	Head  []string    `json:"head,omitempty"`
	Rows  [][]string  `json:"rows,omitempty"`
	Empty string      `json:"empty,omitempty"` // in place of a table without rows

	Chart      template.HTML `json:"-"` // an SVG that we drew ourselves
	ChartTitle string        `json:"-"`
}

// Kinds of reports.
const (
	ReportHardware = "hardware"
	ReportHealth   = "health"
	ReportTests    = "tests"
	ReportVirus    = "virus"
	ReportBackups  = "backups"
	ReportNetwork  = "network"
	ReportSummary  = "summary"
	ReportVulns    = "vulnerabilities" // also with a dash and the key of a machine, see vulnreport.go
	ReportNetTest  = "nettest-"        // and the ID of the test
)

//go:embed report.html
var reportHTML string

var reportPage = template.Must(template.New("report").Parse(reportHTML))

// html is the document as a page for the browser that makes the PDF.
func (d *Document) html(st *State, paper string) ([]byte, error) {
	var b bytes.Buffer
	err := reportPage.Execute(&b, struct {
		*Document
		Paper, When, Server string
	}{d, paper, d.At.In(st.zone()).Format("January 2, 2006, 15:04 MST"), st.Settings.IP()})
	return b.Bytes(), err
}

// fileName is what the PDF is called in the downloads.
func (d *Document) fileName(st *State) string {
	about := d.About
	if i := strings.Index(about, "("); i >= 0 { // of "Client 100 (reception)" the name is enough
		about = about[i:]
	}
	n := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, strings.ToLower(d.Title+" "+about))
	for strings.Contains(n, "--") {
		n = strings.ReplaceAll(n, "--", "-")
	}
	return strings.Trim(clip(n, 80), "-") + "-" + d.At.In(st.zone()).Format("2006-01-02") + ".pdf"
}

func (s *Server) report(kind string, client int) (*Document, error) {
	st := s.store.Get()
	d := &Document{At: time.Now()}
	add := func(l ...DocSection) { d.Sections = append(d.Sections, l...) }
	day := func(t time.Time) string {
		if t.IsZero() {
			return "Never"
		}
		return t.In(st.zone()).Format("2006-01-02 15:04")
	}
	var c *Client
	if kind == ReportHardware || kind == ReportHealth || kind == ReportTests {
		if c = st.client(client); client == 0 || client == hostID {
			c, client = st.Host, 0
			if c == nil {
				c = newHost()
			}
			d.About = "Orchestration server"
		} else if c == nil {
			return nil, errors.New("no such client")
		} else {
			d.About = fmt.Sprintf("Client %d (%s)", c.ID, c.Name)
		}
	}
	if test, ok := strings.CutPrefix(kind, ReportNetTest); ok {
		return s.netTestReport(test)
	}
	if id, ok := strings.CutPrefix(kind, ReportMaintenance); ok {
		return s.maintenanceReport(st, id)
	}
	if strings.HasPrefix(kind, ReportVulns) {
		return s.vulnReport(st, kind, day)
	}
	if id, ok := strings.CutPrefix(kind, incidentPrefix); ok {
		x, err := s.incidents.get(id)
		if err != nil {
			return nil, err
		}
		return x.document(st), nil
	}
	switch kind {
	case ReportHardware:
		d.Title = "Hardware"
		inv := c.Inventory
		if client == 0 {
			s.host.mu.Lock()
			inv = s.host.inv
			s.host.mu.Unlock()
		}
		if inv == nil {
			return nil, errors.New("the hardware of this machine is not known yet")
		}
		add(hardwareSections(inv)...)
	case ReportHealth:
		d.Title = "Health"
		h := *st.machineHealth(client)
		if h == nil {
			return nil, errors.New("this machine was not checked yet. Press Check again on its Health page first")
		}
		v := s.healthView(h, client)
		add(DocSection{Facts: [][2]string{{"Result", healthWord(v.Level)}, {"Drives, memory and heat checked", day(v.Time)}, {"Firmware checked", day(v.Checked)}, {"BIOS", strings.TrimSpace(v.BIOS + " " + v.Date)}, {"Mainboard", v.Board}}})
		x := DocSection{Title: "What was found", Head: []string{"", "What", "Details"}, Empty: "Nothing that needs attention."}
		for _, i := range v.Items {
			x.Rows = append(x.Rows, []string{healthWord(i.Level), i.Title, i.Text})
		}
		add(x)
		if len(v.Passed) > 0 {
			add(DocSection{Title: "Good", Text: strings.Join(v.Passed, "\n")})
		}
	case ReportTests:
		d.Title = "Hardware test"
		j := c.Test
		if j == nil || j.Running() {
			return nil, errors.New("there is no finished hardware test of this machine")
		}
		how := "Quick"
		if j.Thorough {
			how = "Thorough"
		}
		add(DocSection{Facts: [][2]string{{"Result", stateWord(j.State)}, {"Kind of test", how}, {"Started", day(j.At)}, {"Took", lasted(time.Duration(j.Seconds) * time.Second)}, {"Problem", j.Error}}})
		x := DocSection{Title: "Tests", Head: []string{"Part", "Result", "Details"}}
		for _, t := range j.Tests {
			x.Rows = append(x.Rows, []string{t.Name, stateWord(t.State), t.Detail})
		}
		add(x)
	case ReportVirus:
		d.Title = "Virus findings"
		add(virusSection(st, day, true))
	case ReportBackups:
		d.Title = "Backups"
		add(s.backupSections(st, day)...)
	case ReportNetwork:
		d.Title = "Network map"
		add(s.networkSections(st)...)
	case ReportSummary:
		d.Title = "Summary"
		add(s.summarySections(st, day)...)
	default:
		return nil, errors.New("no such report")
	}
	return d, nil
}

func healthWord(level string) string {
	switch level {
	case "good":
		return "Good"
	case levelWarn:
		return "Needs attention"
	case levelBad:
		return "Act now"
	case levelInfo:
		return "Good to know"
	}
	return "Not checked"
}

func stateWord(state string) string {
	switch state {
	case proto.JobPassed:
		return "OK"
	case proto.JobFailed:
		return "Failed"
	case proto.JobCanceled:
		return "Canceled"
	case proto.JobRunning:
		return "Running"
	case proto.JobWaiting:
		return "Waiting"
	case "":
		return ""
	}
	return strings.ToUpper(state[:1]) + state[1:]
}

func hardwareSections(inv *proto.Inventory) []DocSection {
	var mem []string
	for _, m := range inv.Modules {
		if m.SizeBytes > 0 {
			mem = append(mem, strings.Join(strings.Fields(fmt.Sprintf("%s: %s %s %d MT/s %s %s", m.Slot, sizeText(m.SizeBytes), m.Type, m.SpeedMT, m.Maker, m.Part)), " "))
		}
	}
	l := []DocSection{{Title: "Machine", Facts: [][2]string{{"Model", strings.TrimSpace(inv.Vendor + " " + inv.Product)}, {"Serial number", inv.Serial}, {"Mainboard", inv.Board},
		{"Firmware", strings.TrimSpace(strings.ToUpper(inv.Firmware) + " " + inv.BIOS)}, {"Processor", inv.CPU}, {"Cores", fmt.Sprintf("%d sockets, %d cores, %d threads", inv.Sockets, inv.Cores, inv.Threads)},
		{"Memory", sizeText(inv.MemoryBytes)}, {"Memory modules", strings.Join(mem, "\n")}, {"Graphics", strings.Join(inv.GPUs, "\n")}}}}
	x := DocSection{Title: "Drives", Head: []string{"Name", "Model", "Serial number", "Size", "Partitions"}, Empty: "No drives."}
	for _, d := range inv.Disks {
		var p []string
		for _, y := range d.Partitions {
			p = append(p, strings.Join(strings.Fields(y.Name+" "+y.FSType+" "+y.Label+" "+sizeText(y.SizeBytes)), " "))
		}
		x.Rows = append(x.Rows, []string{d.Name, d.Model, d.Serial, sizeText(d.SizeBytes), strings.Join(p, "\n")})
	}
	l = append(l, x)
	x = DocSection{Title: "Network adapters", Head: []string{"Name", "Model", "MAC address"}, Empty: "No network adapters."}
	for _, n := range inv.NICs {
		x.Rows = append(x.Rows, []string{n.Name, n.Model, n.MAC})
	}
	l = append(l, x)
	x = DocSection{Title: "USB devices", Head: []string{"Kind", "Name"}, Empty: "No USB devices."}
	for _, d := range inv.Devices {
		if d.Bus == "usb" {
			x.Rows = append(x.Rows, []string{d.Class, d.Name})
		}
	}
	return append(l, x)
}

func virusSection(st *State, day func(time.Time) string, all bool) DocSection {
	x := DocSection{Title: "Infected files", Head: []string{"Machine", "File", "Virus", "State", "Last seen"}, Empty: "No infected files."}
	for _, f := range slices.Backward(st.Findings) {
		if !all && (f.trusted() || f.State != proto.FoundOpen) {
			continue
		}
		state := f.State
		switch state {
		case proto.FoundOpen:
			state = "still there"
		case foundDismissed:
			state = "trusted"
		}
		if x.Rows = append(x.Rows, []string{f.ClientName, f.VolumeName + "\n" + f.Path, f.Virus, state, day(f.Seen)}); len(x.Rows) == 300 {
			x.Text = "Only the newest 300 are listed."
			break
		}
	}
	return x
}

func (s *Server) backupSections(st *State, day func(time.Time) string) []DocSection {
	x := DocSection{Title: "Last backup of each drive", Head: []string{"Machine", "Drive", "When", "Where", "Name"}, Empty: "No machine has drives."}
	machines := slices.Clone(st.Clients)
	if st.Host != nil {
		machines = append(machines, st.Host)
	}
	for _, c := range machines {
		if c.Inventory == nil {
			continue
		}
		for _, d := range c.Inventory.Disks {
			if d.BootDrive {
				continue
			}
			b := c.Backups[d.Path]
			x.Rows = append(x.Rows, []string{reportName(c), diskName(d), day(b.At), b.Target, b.File})
		}
	}
	y := DocSection{Title: "Runs of schedules", Head: []string{"Schedule", "Started", "Result", "Details"}, Empty: "No backup schedule has run yet."}
	for _, r := range slices.Backward(st.Runs) {
		if !r.isBackup() || len(y.Rows) == 30 {
			continue
		}
		var n []string
		for _, i := range r.Items {
			n = append(n, strings.TrimSpace(strings.Join([]string{i.ClientName, i.Name, stateWord(i.State), i.Error}, " ")))
		}
		y.Rows = append(y.Rows, []string{r.Name, day(r.Started), stateWord(r.State), strings.TrimSpace(r.Error + "\n" + strings.Join(n, "\n"))})
	}
	return []DocSection{x, y}
}

func reportName(c *Client) string {
	if c.ID == hostID {
		return "Server"
	}
	return fmt.Sprintf("%d (%s)", c.ID, c.Name)
}

func (s *Server) networkSections(st *State) []DocSection {
	v := s.networkView()
	names := map[string]string{}
	for _, d := range v.Devices {
		names[d.ID] = d.Name
	}
	x := DocSection{Title: "Connections", Head: []string{"From", "Port", "To", "Speed", "State"}, Empty: "No connections are known yet."}
	for _, l := range v.Links {
		to, state := s.linkName(st, &l), cmp.Or(linkWords[l.Level], l.Level)
		if l.Kind == linkSwitch {
			to = strings.TrimSpace(names[l.Peer] + " " + l.PeerPort)
		} else if l.Kind == linkInternet {
			to = "The internet"
		}
		if l.Slow != "" {
			state += ", " + l.Slow
		}
		speed := ""
		if l.SpeedMb > 0 {
			speed = speedName(l.SpeedMb)
		}
		x.Rows = append(x.Rows, []string{cmp.Or(names[l.Device], "Client network"), l.Port, to, speed, state})
	}
	out := []DocSection{x}
	y := DocSection{Title: "Clients", Head: []string{"Client", "Address", "MAC address", "State"}, Empty: "No clients yet."}
	for _, c := range st.Clients {
		y.Rows = append(y.Rows, []string{reportName(c), c.LastIP, c.BootMAC, s.onlineWord(c)})
	}
	out = append(out, y)
	for _, d := range v.Devices {
		z := DocSection{Title: strings.TrimSpace(d.Name + ", " + d.Address), Text: strings.TrimSpace(d.Model + "\n" + d.Error), Head: []string{"Port", "Machines"}, Empty: "No machine is known at its ports."}
		for _, p := range d.Ports {
			var l []string
			for _, m := range p.MACs[:min(len(p.MACs), 12)] {
				l = append(l, strings.TrimSpace(m.Name+" "+m.MAC))
			}
			if n := p.Machines - len(l); n > 0 && len(l) > 0 {
				l = append(l, fmt.Sprintf("and %d more", n))
			}
			if len(l) > 0 {
				z.Rows = append(z.Rows, []string{p.Name, strings.Join(l, "\n")})
			}
		}
		out = append(out, z)
	}
	return out
}

func (s *Server) onlineWord(c *Client) string {
	if s.hub.get(c.ID) != nil {
		return "Online"
	}
	if s.windowsOnline(c.ID) {
		return "Runs its own system"
	}
	return "Offline"
}

func (s *Server) summarySections(st *State, day func(time.Time) string) []DocSection {
	n := DocSection{Title: "Needs attention", Head: []string{"What"}, Empty: "Nothing."}
	for _, x := range s.notices(st) {
		n.Rows = append(n.Rows, []string{x.Text})
	}
	m := DocSection{Title: "Machines", Head: []string{"Machine", "State", "Health", "Last backup", "Last virus scan"}}
	row := func(c *Client, state string, h *HealthRecord, id int) {
		var b time.Time
		for _, x := range c.Backups {
			if x.At.After(b) {
				b = x.At
			}
		}
		scan := "Never"
		if c.Scan != nil {
			scan = day(c.Scan.At)
		}
		m.Rows = append(m.Rows, []string{reportName(c), state, healthWord(s.healthView(h, id).Level), day(b), scan})
	}
	if st.Host != nil {
		row(st.Host, "Online", st.HostHealth, 0)
	}
	for _, c := range st.Clients {
		row(c, s.onlineWord(c), c.Health, c.ID)
	}
	x := DocSection{Title: "Storage", Head: []string{"Name", "State", "Size", "Free"}, Empty: "No storage."}
	for _, y := range st.Storages {
		l := s.storage.Live(y.ID)
		r := []string{y.Name, "Connected", sizeText(l.Total), sizeText(l.Free)}
		if !l.Online {
			r = []string{y.Name, cmp.Or(l.Error, "Not connected"), "", ""}
		}
		x.Rows = append(x.Rows, r)
	}
	return []DocSection{n, m, x, virusSection(st, day, false)}
}

var linkWords = map[string]string{"ok": "Normal", "amber": "Busy", "red": "Nearly full", "down": "Off", "nodata": "No data"} // as on the map
