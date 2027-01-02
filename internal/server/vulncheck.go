package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/agent"
	"github.com/richardjenniss/orchestration-server/internal/glpi"
	"github.com/richardjenniss/orchestration-server/internal/linread"
	"github.com/richardjenniss/orchestration-server/internal/netscan"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/vulns"
)

// The check of every machine for known vulnerabilities and ends of support.
// Only versions are compared. Nothing is tried out on a machine.

// Kinds of machines that are checked.
const (
	vulnServer  = "server"
	vulnPC      = "pc"
	vulnVM      = "vm"
	vulnCT      = "container"
	vulnService = "service" // a container of this server
	vulnDevice  = "device"  // in the network, over SNMP
)

// vulnTarget is a machine that can be checked.
type vulnTarget struct {
	Key    string // also the name of its file, such as 100-vm-1a2b
	Kind   string
	Client int
	Guest  string // like machineKey.guest
	ID     string // of a service or a network device
	Name   string
}

func (s *State) vulnTargets() []vulnTarget {
	out := []vulnTarget{{Key: vulnServer, Kind: vulnServer, Name: "This server"}}
	for _, v := range s.Services {
		out = append(out, vulnTarget{Key: "service-" + v.ID, Kind: vulnService, ID: v.ID, Name: v.name()})
	}
	for _, c := range s.Clients {
		id := fmt.Sprint(c.ID)
		out = append(out, vulnTarget{Key: id, Kind: vulnPC, Client: c.ID, Name: cmp.Or(c.Name, "Client "+id)})
		for _, r := range c.VMs {
			if r.Config.UUID != "" {
				out = append(out, vulnTarget{Key: id + "-vm-" + r.ID, Kind: vulnVM, Client: c.ID, Guest: guestVM + r.ID, Name: r.Name})
			}
		}
		for _, x := range c.containers() {
			out = append(out, vulnTarget{Key: id + "-ct-" + x.ID, Kind: vulnCT, Client: c.ID, Guest: guestCT + x.ID, Name: x.Name})
		}
	}
	for _, d := range s.NetDevices {
		out = append(out, vulnTarget{Key: "net-" + d.ID, Kind: vulnDevice, ID: d.ID, Name: cmp.Or(d.Name, d.Address)})
	}
	return out
}

// vulnRun lists what a run does. The last item is the comparison.
func (s *State) vulnRun(only []string) (out []*RunItem) {
	for _, t := range s.vulnTargets() {
		if len(only) == 0 || slices.Contains(only, t.Key) {
			i := &RunItem{Client: t.Client, Drive: t.Key, Name: t.Name, State: proto.JobWaiting}
			if c := s.client(t.Client); c != nil {
				i.ClientName = c.Name
				if t.Kind == vulnPC {
					i.Name = "This PC"
				}
			}
			out = append(out, i)
		}
	}
	return append(out, &RunItem{Drive: vulnCompare, Name: "Compare with the known vulnerabilities", State: proto.JobWaiting})
}

// Assessment is what is known about a machine: what it is, what runs on it, and
// what was found out about that. A later assessment of the whole network can
// build on these files, without asking the machines again.
type Assessment struct {
	Key      string          `json:"key"`
	Kind     string          `json:"kind"`
	Client   int             `json:"client,omitempty"`
	Name     string          `json:"name"`
	Read     time.Time       `json:"read"`             // when its software was read
	Missed   string          `json:"missed,omitempty"` // why it could not be read the last time
	Checked  time.Time       `json:"checked,omitzero"` // when it was compared with the lists
	Data     time.Time       `json:"data,omitzero"`    // how new these were
	Hardware *proto.Hardware `json:"hardware,omitempty"`
	vulns.Machine
	Notes  []string      `json:"notes"`
	Result *vulns.Result `json:"result"`
	Counts vulns.Counts  `json:"counts"` // over all findings, each flaw once
	Urgent int           `json:"urgent"` // programs that should be updated now, and the system
	Life   *HardwareLife `json:"life,omitempty"`

	History []VulnDay `json:"history,omitempty"` // oldest first, one for each day
	Told    []string  `json:"told,omitempty"`    // urgent things that were reported already

	Ticket     int    `json:"ticket,omitempty"` // in GLPI, while it is open
	TicketURL  string `json:"ticketUrl,omitempty"`
	TicketText string `json:"ticketText,omitempty"` // what it says now
}

// VulnDay is how it was on a day.
type VulnDay struct {
	Day    string       `json:"day"`
	Counts vulns.Counts `json:"counts"`
	Urgent int          `json:"urgent"`
	Ended  int          `json:"ended"`
}

// HardwareLife is the end of support of the machine itself. Without a source nobody knows it.
type HardwareLife struct {
	vulns.Life
	Date   string `json:"date,omitempty"` // the last day with support or fixes
	Ended  bool   `json:"ended"`
	Source string `json:"source,omitempty"`
}

const keepVulnDays = 400

// assessments keeps the files. What the pages list is in memory.
type assessments struct {
	dir string
	mu  sync.Mutex
	sum map[string]*assessmentView
	rev int // changes with every change, so that open pages load again
}

// assessmentView is an assessment without the single findings.
type assessmentView struct {
	Key     string        `json:"key"`
	Kind    string        `json:"kind"`
	Client  int           `json:"client,omitempty"`
	Name    string        `json:"name"`
	System  string        `json:"system"`
	Model   string        `json:"model,omitempty"`
	Read    time.Time     `json:"read"`
	Missed  string        `json:"missed,omitempty"`
	Checked time.Time     `json:"checked,omitzero"`
	Counts  vulns.Counts  `json:"counts"`
	Urgent  int           `json:"urgent"`
	Ends    []vulns.End   `json:"ends"` // that are over, or soon
	Life    *HardwareLife `json:"life,omitempty"`
	Ticket  string        `json:"ticket,omitempty"`
	distros []string
}

var assessmentRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)

func (a *assessments) file(key string) string { return filepath.Join(a.dir, key+".json") }

// open reads the list once. The caller holds the lock.
func (a *assessments) open() {
	if a.sum != nil {
		return
	}
	a.sum = map[string]*assessmentView{}
	l, _ := os.ReadDir(a.dir)
	for _, e := range l {
		if k, ok := strings.CutSuffix(e.Name(), ".json"); ok && assessmentRE.MatchString(k) {
			if x, err := a.read(k); err == nil {
				a.sum[k] = x.view()
			}
		}
	}
}

func (a *assessments) read(key string) (*Assessment, error) {
	if !assessmentRE.MatchString(key) {
		return nil, errors.New("no such machine")
	}
	b, err := os.ReadFile(a.file(key))
	if err != nil {
		return nil, errors.New("this machine was not checked yet")
	}
	x := &Assessment{}
	if err := json.Unmarshal(b, x); err != nil {
		return nil, fmt.Errorf("the saved result can't be read: %w", err)
	}
	return x, nil
}

func (a *assessments) get(key string) (*Assessment, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.read(key)
}

func (a *assessments) put(x *Assessment) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.open()
	b, err := json.Marshal(x)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(a.dir, 0o700); err != nil {
		return err
	}
	if err := writeAtomic(a.file(x.Key), b, 0o600); err != nil {
		return fmt.Errorf("the result could not be saved: %w", err)
	}
	a.sum[x.Key] = x.view()
	a.rev++
	return nil
}

func (a *assessments) drop(key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.open()
	if _, ok := a.sum[key]; ok {
		os.Remove(a.file(key))
		delete(a.sum, key)
		a.rev++
	}
}

func (a *assessments) keys() (out []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.open()
	for k := range a.sum {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func (a *assessments) views() map[string]*assessmentView {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.open()
	out := map[string]*assessmentView{}
	for k, v := range a.sum {
		out[k] = v
	}
	return out
}

func (x *Assessment) system() string {
	var l []string
	for _, w := range x.Systems {
		l = append(l, vulns.SystemName(&w))
	}
	if d := x.Device; d != nil && len(l) == 0 {
		if x.Result != nil { // the check knows the name of its system
			for _, f := range x.Result.Findings {
				if f.Kind == vulns.KindSystem {
					return f.Name + " " + f.Version
				}
			}
		}
		return clip(d.Software, 60)
	}
	return strings.Join(l, ", ")
}

func (x *Assessment) view() *assessmentView {
	v := &assessmentView{Key: x.Key, Kind: x.Kind, Client: x.Client, Name: x.Name, System: x.system(), Read: x.Read, Missed: x.Missed, Checked: x.Checked,
		Counts: x.Counts, Urgent: x.Urgent, Ends: []vulns.End{}, Life: x.Life, Ticket: x.TicketURL}
	if x.Device != nil {
		v.Model = strings.TrimSpace(x.Device.Maker + " " + x.Device.Model)
	} else if h := x.Hardware; h != nil {
		v.Model = strings.TrimSpace(h.Manufacturer + " " + h.Model)
	}
	if x.Result != nil {
		for _, e := range x.Result.Ends {
			if e.Ended || soon(e.Date, time.Now(), 180) {
				v.Ends = append(v.Ends, e)
			}
		}
	}
	for _, w := range x.Systems {
		if w.Linux {
			v.distros = append(v.distros, w.Distro)
		}
	}
	return v
}

// soon tells whether a date is less than some days away, or over.
func soon(date string, now time.Time, days int) bool {
	return date != "" && date < now.AddDate(0, 0, days).Format("2006-01-02")
}

// distrosInUse are the Linux distributions whose lists are needed.
func (s *Server) distrosInUse() (out []*vulns.Distro) {
	use := map[string]bool{"debian": true} // this server and our clients
	for _, v := range s.vuln.cur.views() {
		for _, d := range v.distros {
			use[d] = true
		}
	}
	for _, d := range vulns.Distros {
		if use[d.ID] {
			out = append(out, d)
		}
	}
	return out
}

// ---- reading ----

// readTarget finds out what is on a machine now.
func (s *Server) readTarget(ctx context.Context, t vulnTarget) (*Assessment, error) {
	a := &Assessment{Key: t.Key, Kind: t.Kind, Client: t.Client, Name: t.Name, Read: time.Now(), Notes: []string{}}
	st := s.store.Get()
	take := func(r *proto.Record) error {
		a.Hardware, a.Systems, a.Notes = &r.Hardware, slices.Clone(r.Windows), append(a.Notes, r.Notes...)
		for i := range a.Systems { // who owns it and its keys are not needed here
			w := &a.Systems[i]
			w.Keys, w.ProductID, w.Owner, w.Company = []proto.ProductKey{}, "", "", ""
		}
		if len(a.Systems) == 0 {
			if len(r.Notes) > 0 {
				return errors.New(strings.TrimSuffix(strings.Join(r.Notes, " "), "."))
			}
			return errors.New("no Windows and no Linux was found")
		}
		return nil
	}
	switch t.Kind {
	case vulnServer:
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		hw := agent.LocalHardware(ctx)
		w, notes, err := linread.Read(os.DirFS("/"), func() ([]byte, error) {
			return linread.Output(ctx, exec.CommandContext(ctx, linread.RPMQuery[0], linread.RPMQuery[1:]...))
		})
		if err != nil {
			return a, err
		}
		w.Build, w.Arch = linread.Kernel()
		return a, take(&proto.Record{Hardware: hw, Windows: []proto.Windows{w}, Notes: notes})
	case vulnService:
		r, err := s.readService(ctx, t.ID)
		if err != nil {
			return a, err
		}
		return a, take(r)
	case vulnPC:
		c := st.client(t.Client)
		if c == nil {
			return a, errors.New("no such client")
		}
		defer s.readingOf(t.Client)()
		var r *proto.Record
		var err error
		if s.hub.get(t.Client) != nil {
			r, err = s.readRecord(t.Client, st.recoveryKeys(c))
		} else if w := s.win.get(pcOf(t.Client)); w != nil {
			if w.old {
				return a, fmt.Errorf("%w: our agent is being updated. Try again in a minute", errSkipItem)
			}
			r, err = askRecord(s.ctx, w.agentConn, proto.CmdSystemRecord, struct{}{})
		} else {
			return a, fmt.Errorf("%w: the PC is off, or our agent does not run on it", errSkipItem)
		}
		if err != nil {
			return a, err
		}
		if inv := c.Inventory; inv != nil {
			r.Hardware.Manufacturer, r.Hardware.Model = cmp.Or(r.Hardware.Manufacturer, inv.Vendor), cmp.Or(r.Hardware.Model, inv.Product)
		}
		return a, take(r)
	case vulnVM, vulnCT:
		if st.client(t.Client) == nil {
			return a, errors.New("no such client")
		}
		unlock := s.readingOf(t.Client)
		r, _, _, err := s.readGuest(machineKey{t.Client, t.Guest}, "")
		unlock()
		if err != nil {
			return a, err
		}
		return a, take(r)
	case vulnDevice:
		d := st.netDevice(t.ID)
		if d == nil {
			return a, errors.New("no such device")
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		x, err := netscan.Scan(ctx, &d.Access, func(string) {})
		if err != nil {
			return a, err
		}
		a.Device = &vulns.Device{Vendor: x.Vendor, Maker: x.Manufacturer, Model: cmp.Or(x.Model, d.As), Models: x.Models, Serial: x.Serial, Software: x.Software, Descr: x.Descr}
		for _, u := range x.Units {
			if u.Model != "" && !slices.Contains(a.Device.Models, u.Model) {
				a.Device.Models = append(a.Device.Models, u.Model)
			}
		}
		return a, nil
	}
	return a, errors.New("no such machine")
}

// readService reads the packages of a container of this server.
func (s *Server) readService(ctx context.Context, id string) (*proto.Record, error) {
	h, err := s.svc.containers()
	if err != nil {
		return nil, err
	}
	if !h.Running(id) {
		return nil, fmt.Errorf("%w: it does not run", errSkipItem)
	}
	dir, err := os.MkdirTemp("", "orch-vulns-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for _, n := range []string{"etc/os-release", "etc/hostname", "var/lib/dpkg/status"} {
		var b bytes.Buffer
		if err := h.Get(ctx, id, "/"+n, &b); err != nil {
			return nil, fmt.Errorf("the packages of the service could not be read: %w", err)
		}
		p := filepath.Join(dir, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(p, b.Bytes(), 0o600); err != nil {
			return nil, err
		}
	}
	w, notes, err := linread.Read(os.DirFS(dir), nil)
	if err != nil {
		return nil, err
	}
	w.Build, w.Arch = linread.Kernel()
	return &proto.Record{Hardware: proto.Hardware{Chassis: "Container", Virtual: true}, Windows: []proto.Windows{w}, Notes: notes}, nil
}

// readAssessment reads a machine and saves that, so that nothing is lost when the
// comparison fails. What was known before stays when it can't be read.
func (s *Server) readAssessment(ctx context.Context, t vulnTarget) (*Assessment, error) {
	a, err := s.readTarget(ctx, t)
	s.vuln.runs.Lock() // a comparison would save its older copy over this one
	defer s.vuln.runs.Unlock()
	old, _ := s.vuln.cur.get(t.Key)
	if old == nil {
		if err != nil && a.Hardware == nil {
			return nil, err // there is nothing to keep
		}
		a.Missed = vulnReason(err)
		return a, cmp.Or(s.vuln.cur.put(a), err)
	}
	old.Name = t.Name
	if old.Missed = vulnReason(err); err == nil {
		old.Read, old.Machine, old.Notes, old.Hardware = a.Read, a.Machine, a.Notes, cmp.Or(a.Hardware, old.Hardware)
	} else if a.Hardware != nil {
		old.Hardware = a.Hardware
	}
	return old, cmp.Or(s.vuln.cur.put(old), err)
}

func vulnReason(err error) string {
	return strings.TrimPrefix(errText(err), errSkipItem.Error()+": ")
}

// ---- comparing ----

// compareAgain compares everything with what was read last, after new lists came.
func (s *Server) compareAgain(ctx context.Context) {
	if keys := s.vuln.cur.keys(); len(keys) > 0 && s.haveVulns() {
		ctx, t := s.events.begin(ctx, 0, "Compare the machines with the new lists")
		_, err := s.compareVulns(ctx, keys)
		t.end(err)
	}
}

// compareVulns compares machines with the lists, saves the results and reports what is new.
func (s *Server) compareVulns(ctx context.Context, keys []string) (total vulns.Counts, err error) {
	s.vuln.runs.Lock()
	defer s.vuln.runs.Unlock()
	if !s.haveVulns() {
		return total, errNoVulnData
	}
	st := s.store.Get()
	there := map[string]vulnTarget{}
	for _, t := range st.vulnTargets() {
		there[t.Key] = t
	}
	var l []*Assessment
	var m []vulns.Machine
	var cisco []string
	for _, k := range keys {
		if _, ok := there[k]; !ok {
			s.vuln.cur.drop(k) // it was deleted here
			continue
		}
		a, err := s.vuln.cur.get(k)
		if err != nil {
			continue
		}
		l, m = append(l, a), append(m, a.Machine)
		if a.Device != nil && vulns.SameMaker(a.Device.Maker, "Cisco") {
			cisco = append(append(cisco, a.Device.Model), a.Device.Models...)
		}
	}
	now := time.Now()
	res, err := s.vuln.db.Check(m, now)
	if err != nil {
		return total, err
	}
	conf := st.vulns()
	fromCisco, err := s.ciscoLives(ctx, conf, cisco)
	if err != nil { // the rest is worth saving
		s.events.add(ctx, 0, "Ask Cisco for ends of support", err)
	}
	var news []string
	first := 0
	for i, a := range l {
		a.Name = there[a.Key].Name
		a.Result, a.Checked, a.Data = res[i], now, s.vulnDate()
		a.Life = hardwareLife(a, conf.Lives, fromCisco, now)
		text, client := a.judge(now), there[a.Key].Client
		if text != "" {
			who := a.Name
			if client != 0 {
				if who = fmt.Sprintf("Client %d (%s)", client, st.client(client).Name); a.Kind != vulnPC {
					who += ", " + a.Name
				}
			}
			news = append(news, who+"\n"+text)
			if first == 0 {
				first = client
			}
			if first != client {
				first = -1 // several
			}
		}
		if err := s.vuln.cur.put(a); err != nil {
			return total, err
		}
		total.Add(a.Counts)
		if conf.Ticket && st.GLPI != nil {
			s.vulnTicket(ctx, a)
		}
	}
	if len(news) > 0 {
		title := "Urgent vulnerabilities on " + plural(len(news), "machine")
		s.alert(AlertVuln, "", max(first, 0), title, strings.Join(news, "\n")+"\nThe page Vulnerabilities of this server has the details and the steps.\n")
	}
	return total, nil
}

func hardwareLife(a *Assessment, own, cisco []vulns.Life, now time.Time) *HardwareLife {
	var maker string
	var models []string
	switch {
	case a.Device != nil:
		maker, models = a.Device.Maker, append([]string{a.Device.Model}, a.Device.Models...)
	case a.Hardware == nil || a.Hardware.Virtual || a.Kind == vulnVM || a.Kind == vulnCT || a.Kind == vulnService:
		return nil
	default:
		maker, models = a.Hardware.Manufacturer, []string{a.Hardware.Model}
	}
	h := &HardwareLife{}
	l, from := vulns.FindLife(own, maker, models...), "Entered on this server"
	if l == nil {
		l, from = vulns.FindLife(cisco, maker, models...), "Cisco"
	}
	if l == nil {
		return h
	}
	h.Life, h.Source, h.Date = *l, from, l.Last()
	h.Ended = h.Date != "" && h.Date < now.Format("2006-01-02")
	return h
}

// urgent tells whether a flaw should be fixed now: it is being exploited, or it
// is critical and there is a fix. What only some models or settings have does not count.
func urgent(f *vulns.Finding, v *vulns.Vuln) bool {
	return f.Sure && !v.Maybe && (v.Exploited || v.Level() == vulns.Critical && v.Fixed != "")
}

// judge counts, adds to the history, and returns what is urgent and was not told yet.
func (a *Assessment) judge(now time.Time) string {
	day := now.Format("2006-01-02")
	var told, lines []string
	a.Counts, a.Urgent = vulns.Counts{}, 0
	for i := range a.Result.Findings {
		f := &a.Result.Findings[i]
		a.Counts.Add(f.Counts)
		n, exploited, all := 0, 0, 0
		for j := range f.Vulns {
			v := &f.Vulns[j]
			if !urgent(f, v) {
				continue
			}
			k := f.Name + "|" + v.ID
			told = append(told, k)
			if all++; !slices.Contains(a.Told, k) {
				if n++; v.Exploited {
					exploited++
				}
			}
		}
		if all > 0 {
			a.Urgent++
		}
		if n > 0 {
			line := fmt.Sprintf("  %s %s: %s", f.Name, f.Version, plural(n, "urgent flaw"))
			if exploited > 0 {
				line += fmt.Sprintf(", %d of them used in attacks", exploited)
			}
			if f.Fixed != "" {
				line += ". Update to " + f.Fixed + " or later"
			}
			lines = append(lines, line)
		}
	}
	ended := 0
	end := func(what, date string, over bool) {
		if over {
			ended++
		}
		if !over && !soon(date, now, 90) {
			return
		}
		k := "end|" + what + "|" + date
		if over {
			k += "|over"
		}
		told = append(told, k)
		if !slices.Contains(a.Told, k) {
			if date == "" {
				lines = append(lines, "  "+what+" gets no updates any more")
			} else if over {
				lines = append(lines, "  "+what+" gets no updates since "+date)
			} else {
				lines = append(lines, "  "+what+" gets updates only until "+date)
			}
		}
	}
	for _, e := range a.Result.Ends {
		end(e.What, e.Date, e.Ended)
	}
	if h := a.Life; h != nil && h.Source != "" {
		end("The hardware "+h.Model, h.Date, h.Ended)
	}
	a.Told = told
	x := VulnDay{Day: day, Counts: a.Counts, Urgent: a.Urgent, Ended: ended}
	if n := len(a.History); n > 0 && a.History[n-1].Day == day {
		a.History[n-1] = x
	} else {
		a.History = append(a.History, x)
	}
	if n := len(a.History) - keepVulnDays; n > 0 {
		a.History = slices.Delete(a.History, 0, n)
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

// vulnTicket keeps one ticket in GLPI for a machine: it is opened with the first
// urgent flaw, updated when something changes and solved when nothing is left.
func (s *Server) vulnTicket(ctx context.Context, a *Assessment) {
	var lines []string
	for i := range a.Result.Findings {
		f := &a.Result.Findings[i]
		var ids []string
		for j := range f.Vulns {
			if v := &f.Vulns[j]; urgent(f, v) {
				ids = append(ids, v.ID)
			}
		}
		if len(ids) == 0 {
			continue
		}
		t := fmt.Sprintf("%s %s: %s", f.Name, f.Version, strings.Join(ids[:min(len(ids), 10)], ", "))
		if len(ids) > 10 {
			t += fmt.Sprintf(" and %d more", len(ids)-10)
		}
		if f.Fixed != "" {
			t += ". Update to " + f.Fixed + " or later."
		}
		lines = append(lines, t)
	}
	text := strings.Join(lines, "\n")
	if text == a.TicketText {
		return
	}
	who := a.Name
	if a.Client != 0 && a.Kind != vulnPC {
		who += fmt.Sprintf(" on client %d", a.Client)
	}
	ctx, t := s.events.begin(ctx, a.Client, "Tell GLPI about the vulnerabilities of "+a.Name)
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	err := s.withGLPI(ctx, func(c *glpi.Client) (err error) {
		open := false
		if a.Ticket != 0 {
			if open, err = c.TicketOpen(ctx, a.Ticket); err != nil {
				return err
			}
		}
		switch {
		case text == "" && open:
			err = c.Solve(ctx, a.Ticket, paragraphs("The urgent vulnerabilities are gone."))
		case text == "":
		case open:
			err = c.Followup(ctx, a.Ticket, paragraphs("Urgent now:\n"+text))
		default:
			a.Ticket, a.TicketURL, err = c.OpenTicket(ctx, clip("Urgent vulnerabilities: "+who, 250), paragraphs(text), 4)
		}
		return err
	})
	t.end(err)
	if err != nil {
		return // the next check tries again
	}
	if a.TicketText = text; text == "" {
		a.Ticket, a.TicketURL = 0, ""
	}
	s.vuln.cur.put(a)
}

// ---- a run ----

const vulnCompare = "compare" // RunItem.Drive of the last step

// runVulns reads the machines, loads the lists that are missing, and compares.
func (s *Server) runVulns(ctx context.Context, run string, items []*RunItem) {
	st := s.store.Get()
	there := map[string]vulnTarget{}
	for _, t := range st.vulnTargets() {
		there[t.Key] = t
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for n, i := range items {
		if i.Drive == vulnCompare {
			continue
		}
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			s.doItem(run, n, func(i *RunItem) error {
				if ctx.Err() != nil {
					return errRunCanceled
				}
				t, ok := there[i.Drive]
				if !ok {
					return fmt.Errorf("%w: it was deleted", errSkipItem)
				}
				a, err := s.readAssessment(ctx, t)
				if err == nil {
					i.Detail = cmp.Or(a.system(), "Read")
				}
				return err
			})
		})
	}
	wg.Wait()
	for n, i := range items {
		if i.Drive != vulnCompare {
			continue
		}
		s.doItem(run, n, func(i *RunItem) error {
			if ctx.Err() != nil {
				return errRunCanceled
			}
			var keys []string
			for _, x := range items {
				if x.Drive != vulnCompare {
					keys = append(keys, x.Drive)
				}
			}
			warn := s.needVulns(ctx, func(t string) { s.updateRun(run, func(r *Run) { r.Items[n].Note = t }) })
			c, err := s.compareVulns(ctx, keys)
			if err != nil {
				return cmp.Or(warn, err)
			}
			if warn != nil {
				i.Notes = append(i.Notes, "Older lists were used, because the new ones could not be loaded: "+warn.Error())
			}
			i.Detail = fmt.Sprintf("%d critical, %d high, %d used in attacks", c.Critical, c.High, c.Exploited)
			return nil
		})
	}
}

// needVulns loads the lists when there are none, when they are older than a day,
// or when one for a distribution is missing.
func (s *Server) needVulns(ctx context.Context, note func(string)) error {
	need := s.distrosInUse()
	info := s.vuln.db.Info()
	fresh := time.Since(s.vulnDate()) < 20*time.Hour
	for _, d := range need {
		fresh = fresh && info[d.File()].Count > 0
	}
	if fresh || s.store.Get().vulns().Manual || s.cfg.Dev {
		return nil
	}
	note("Loading the newest lists")
	return s.updateVulns(ctx, need)
}

// ---- pages ----

type vulnSource struct {
	Name    string    `json:"name"`
	By      string    `json:"by"`
	Date    time.Time `json:"date,omitzero"`
	Checked time.Time `json:"checked,omitzero"`
	Count   int       `json:"count"`
}

func (s *Server) vulnSources() []vulnSource {
	info := s.vuln.db.Info()
	nvd := vulnSource{Name: "Known vulnerabilities", By: "NVD, the database of the US government"}
	for n, i := range info {
		if !strings.HasPrefix(n, "nvd-") {
			continue
		}
		if n != vulns.FileChanges {
			nvd.Count += i.Count
		}
		if i.Date.After(nvd.Date) {
			nvd.Date = i.Date
		}
		if i.Checked.After(nvd.Checked) {
			nvd.Checked = i.Checked
		}
	}
	add := func(name, by, file string) vulnSource {
		i := info[file]
		return vulnSource{name, by, i.Date, i.Checked, i.Count}
	}
	out := []vulnSource{nvd, add("Flaws that are used in attacks", "CISA, an authority of the US", vulns.FileKEV), add("Ends of support", "endoflife.date", vulns.FileLifetimes)}
	for _, d := range vulns.Distros {
		if info[d.File()].Count > 0 {
			out = append(out, add("Packages of "+d.Name, d.Name+", through OSV.dev", d.File()))
		}
	}
	return out
}

// vulnState is the short form for the state of all pages.
type vulnState struct {
	Rev     int       `json:"rev"`
	Busy    string    `json:"busy,omitempty"`
	Error   string    `json:"error,omitempty"`
	Date    time.Time `json:"date,omitzero"`
	Have    bool      `json:"have"`
	Exposed int       `json:"exposed"` // machines with something urgent
	Ended   int       `json:"ended"`   // machines without updates
}

func (s *Server) vulnState() vulnState {
	v := vulnState{Date: s.vulnDate(), Have: s.haveVulns()}
	s.vuln.stMu.Lock()
	v.Busy, v.Error = s.vuln.busy, s.vuln.err
	s.vuln.stMu.Unlock()
	for _, x := range s.vulnList() {
		if x.Urgent > 0 {
			v.Exposed++
		}
		if x.ended() {
			v.Ended++
		}
	}
	s.vuln.cur.mu.Lock()
	v.Rev = s.vuln.cur.rev
	s.vuln.cur.mu.Unlock()
	return v
}

func (v *assessmentView) ended() bool {
	return v.Life != nil && v.Life.Ended || slices.ContainsFunc(v.Ends, func(e vulns.End) bool { return e.Ended })
}

// vulnList has all machines in the order of the menu, also those that were never checked.
func (s *Server) vulnList() []*assessmentView {
	l := s.vuln.cur.views()
	out := []*assessmentView{}
	for _, t := range s.store.Get().vulnTargets() {
		v := &assessmentView{Key: t.Key, Kind: t.Kind, Client: t.Client, Ends: []vulns.End{}}
		if x := l[t.Key]; x != nil {
			y := *x
			v = &y
		}
		v.Name = t.Name
		out = append(out, v)
	}
	return out
}

func (s *Server) vulnNotices() (out []Notice) {
	v := s.vulnState()
	if v.Exposed > 0 {
		out = append(out, Notice{NoticeWarn, plural(v.Exposed, "machine") + " with urgent vulnerabilities.", "#server/vulns"})
	}
	if v.Ended > 0 {
		out = append(out, Notice{NoticeWarn, plural(v.Ended, "machine") + " with software or hardware that gets no updates any more.", "#server/vulns"})
	}
	return out
}

func (s *Server) vulnRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	fail := func(w http.ResponseWriter, err error) { httpError(w, http.StatusConflict, err) }
	mux.HandleFunc("GET /api/vulns", func(w http.ResponseWriter, r *http.Request) {
		c := s.store.Get().vulns()
		secret := c.CiscoSecret != ""
		if c.CiscoSecret = ""; c.Lives == nil {
			c.Lives = []vulns.Life{}
		}
		writeJSON(w, map[string]any{"machines": s.vulnList(), "sources": s.vulnSources(), "settings": c, "hasSecret": secret, "bytes": s.vuln.db.Size(), "glpi": s.store.Get().GLPI != nil})
	})
	mux.HandleFunc("GET /api/vulns/machines/{key}", func(w http.ResponseWriter, r *http.Request) {
		a, err := s.vuln.cur.get(r.PathValue("key"))
		if err != nil {
			httpError(w, http.StatusNotFound, err)
			return
		}
		a.Told, a.TicketText = nil, ""
		writeJSON(w, a)
	})
	mux.HandleFunc("POST /api/vulns/check", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Machines []string `json:"machines"` // empty: all
		}
		if !readJSON(w, r, &in) {
			return
		}
		id, err := s.runOnce(r.Context(), &Schedule{Name: "Check for vulnerabilities", Kind: SchedVulns, Machines: in.Machines}, nil)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]string{"id": id})
	})
	mux.HandleFunc("POST /api/vulns/update", func(w http.ResponseWriter, r *http.Request) {
		s.vuln.stMu.Lock()
		busy := s.vuln.busy != ""
		s.vuln.stMu.Unlock()
		if busy {
			fail(w, errors.New("the lists are being loaded already"))
			return
		}
		ctx := values(s.ctx, r.Context())
		go func() {
			if s.updateVulns(ctx, s.distrosInUse()) == nil {
				s.compareAgain(ctx)
			}
		}()
		writeJSON(w, ok)
	})
	mux.HandleFunc("PUT /api/vulns/files/{name}", s.uploadVulns)
	mux.HandleFunc("POST /api/vulns/load", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Storage, Path string }
		if !readJSON(w, r, &in) {
			return
		}
		ctx, t := s.events.begin(r.Context(), 0, "Load vulnerability data from a storage")
		done, err := s.loadVulnFolder(ctx, in.Storage, strings.Trim(in.Path, "/"))
		t.end(err)
		if len(done) > 0 {
			go s.compareAgain(s.ctx)
		}
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]any{"done": done})
	})
	mux.HandleFunc("GET /api/vulns/export", s.exportVulns)
	mux.HandleFunc("GET /api/vulns/script", s.sendVulnScript)
	mux.HandleFunc("PUT /api/vulns/settings", func(w http.ResponseWriter, r *http.Request) {
		var in VulnSettings
		if !readJSON(w, r, &in) {
			return
		}
		in.CiscoID, in.CiscoSecret = strings.TrimSpace(in.CiscoID), strings.TrimSpace(in.CiscoSecret)
		if len(in.CiscoID) > 200 || len(in.CiscoSecret) > 500 {
			httpError(w, http.StatusBadRequest, errors.New("the access for Cisco is not valid"))
			return
		}
		if !s.save(w, func(st *State) error {
			old := st.vulns()
			if in.CiscoID == "" {
				in.CiscoSecret = ""
			} else if in.CiscoSecret == "" && in.CiscoID == old.CiscoID {
				in.CiscoSecret = old.CiscoSecret
			}
			if in.CiscoID != "" && in.CiscoSecret == "" {
				return errors.New("enter the secret that Cisco gave you too")
			}
			in.Lives = old.Lives
			st.Vulns = &in
			return nil
		}) {
			return
		}
		s.events.add(r.Context(), 0, "Change the settings of the vulnerability check", nil)
		writeJSON(w, ok)
	})
	// A table that somebody pasted or a CSV file becomes entries of the own list.
	mux.HandleFunc("POST /api/vulns/lives/read", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Maker, Text string }
		if !readJSON(w, r, &in) {
			return
		}
		l, skipped, err := vulns.ReadLives(strings.TrimSpace(in.Maker), in.Text)
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		if skipped == nil {
			skipped = []string{}
		}
		writeJSON(w, map[string]any{"lives": l, "skipped": skipped})
	})
	mux.HandleFunc("PUT /api/vulns/lives", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Lives []vulns.Life `json:"lives"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		if err := checkLives(in.Lives); err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		if !s.save(w, func(st *State) error {
			v := st.vulns()
			v.Lives = in.Lives
			st.Vulns = &v
			return nil
		}) {
			return
		}
		s.events.add(r.Context(), 0, "Change the list with ends of support", nil)
		go s.compareAgain(s.ctx)
		writeJSON(w, ok)
	})
}

const maxLives = 5000

func checkLives(l []vulns.Life) error {
	if len(l) > maxLives {
		return fmt.Errorf("the list can have up to %d models", maxLives)
	}
	for i := range l {
		x := &l[i]
		x.Maker, x.Model, x.Note = clip(strings.TrimSpace(x.Maker), 100), clip(strings.TrimSpace(x.Model), 100), clip(strings.TrimSpace(x.Note), 300)
		if x.Maker == "" || strings.Trim(x.Model, "* ") == "" {
			return errors.New("each line needs a maker and a model")
		}
		for _, d := range []*string{&x.Sale, &x.Support, &x.Fixes} {
			if *d == "" {
				continue
			}
			t, ok := vulns.ReadDate(*d)
			if !ok {
				return fmt.Errorf("the date %q of %s is not valid. Write it as 2026-10-13", clip(*d, 40), x.Model)
			}
			*d = t
		}
		if x.Last() == "" {
			return fmt.Errorf("%s needs a date for the end of its support", x.Model)
		}
	}
	return nil
}
