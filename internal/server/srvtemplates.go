package server

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/winserver"
	"github.com/richardjenniss/orchestration-server/internal/wintemplate"
)

// A Windows Server can be saved as a template: the agent reads its settings,
// and another server gets them later. The package wintemplate knows what is in
// a template. This file keeps them, hands them to servers and compares.

// ServerTemplate is what was read from one server.
type ServerTemplate struct {
	ID      string             `json:"id"`
	Name    string             `json:"name"`
	Note    string             `json:"note"`
	Client  int                `json:"client"` // the server that it came from, 0 when it was added from a file
	VM      string             `json:"vm"`     // and its VM, as in a sysID
	Source  wintemplate.Source `json:"source"`
	Counts  map[string]int     `json:"counts"` // chosen items by part
	Off     []string           `json:"off"`    // keys of items that new servers don't get
	Created time.Time          `json:"created"`
	Updated time.Time          `json:"updated"` // when the settings were read
	Data    []byte             `json:"data"`    // see wintemplate.Pack
}

// TemplateUse says how a server was set up from a template.
type TemplateUse struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Drives      map[string]string `json:"drives,omitempty"`      // where folders of another drive go, such as D: C
	DHCPAddress string            `json:"dhcpAddress,omitempty"` // of this server on the network for DHCP, as CIDR
}

// WinReading is what a server told about its settings last.
type WinReading struct {
	At   time.Time `json:"at"`
	Job  string    `json:"job"`
	Data []byte    `json:"data"`
	// Told are the differences that were reported already, as a checksum.
	Told string `json:"told,omitempty"`
}

// ReadFor says what becomes of the settings once they are read.
type ReadFor struct {
	Name   string `json:"name,omitempty"` // save them as a new template
	Note   string `json:"note,omitempty"`
	Update string `json:"update,omitempty"` // or in this one
}

const (
	readBuiltin        = "template-read"
	maxServerTemplates = 30
	maxTemplateData    = 2 << 20 // packed
	maxResult          = 16 << 20
)

var errTemplateGone = errors.New("the template was deleted")

func (s *State) serverTemplate(id string) *ServerTemplate {
	for _, t := range s.ServerTemplates {
		if t.ID == id {
			return t
		}
	}
	return nil
}

// system is the server that it came from.
func (t *ServerTemplate) system() sysID { return sysID{t.Client, t.VM} }

func (t *ServerTemplate) keep(i *wintemplate.Item) bool { return !slices.Contains(t.Off, i.Key()) }

// fill takes over what was read.
func (t *ServerTemplate) fill(from sysID, r *WinReading) error {
	x, err := wintemplate.Unpack(r.Data)
	if err != nil {
		return err
	}
	var old *wintemplate.Template
	if len(t.Data) > 0 {
		old, _ = wintemplate.Unpack(t.Data)
	}
	for _, i := range x.Items { // those that are new since the last time
		if i.Careful() && (old == nil || !slices.ContainsFunc(old.Items, func(o *wintemplate.Item) bool { return o.Key() == i.Key() })) {
			t.Off = append(t.Off, i.Key())
		}
	}
	t.Client, t.VM, t.Source, t.Updated, t.Data = from.Client, from.VM, x.Source, r.At, r.Data
	t.count(x)
	return nil
}

// count also forgets items that are gone.
func (t *ServerTemplate) count(x *wintemplate.Template) {
	off := []string{}
	t.Counts = map[string]int{}
	for _, i := range x.Items {
		if t.keep(i) {
			t.Counts[i.Part()]++
		} else if !slices.Contains(off, i.Key()) {
			off = append(off, i.Key())
		}
	}
	t.Off = off
}

func (s *State) templateName(t *ServerTemplate, name, note string) error {
	name = strings.Join(strings.Fields(name), " ")
	if name == "" || len([]rune(name)) > 60 {
		return errors.New("enter a name of up to 60 characters")
	}
	if len([]rune(note)) > 2000 {
		return errors.New("the note can have up to 2000 characters")
	}
	if slices.ContainsFunc(s.ServerTemplates, func(o *ServerTemplate) bool { return o.ID != t.ID && strings.EqualFold(o.Name, name) }) {
		return errors.New("another template already has that name")
	}
	t.Name, t.Note = name, strings.TrimSpace(note)
	return nil
}

func (s *State) checkServerTemplates() error {
	bad := errors.New("its list of templates for Windows Server is damaged")
	good := func(b []byte) bool {
		_, err := wintemplate.Unpack(b)
		return err == nil && len(b) <= maxTemplateData
	}
	for _, t := range s.ServerTemplates {
		if t == nil || !schedIDRE.MatchString(t.ID) || !good(t.Data) {
			return bad
		}
	}
	for _, c := range s.machines() {
		if c == nil {
			continue
		}
		for _, id := range c.systems() {
			if r := c.win(id.VM).Reading; r != nil && !good(r.Data) {
				return bad
			}
		}
	}
	return nil
}

// ---- reading a server ----

func readJob(name string, f *ReadFor) *WinRecord {
	return &WinRecord{Name: name, Read: f, Job: proto.WinJob{Kind: proto.WinCommand, Builtin: readBuiltin, Settings: true, Output: true, Minutes: 120}}
}

// readServer asks a server for its settings.
func (s *Server) readServer(ctx context.Context, id sysID, name string, f *ReadFor) (string, error) {
	var r *WinRecord
	err := s.store.Update(func(st *State) error {
		sys := st.win(id)
		if !sys.isServer() {
			return errors.New("there is no Windows Server with our agent")
		}
		if f.Name != "" {
			if len(st.ServerTemplates) >= maxServerTemplates {
				return fmt.Errorf("there are %d templates already. Delete one first", maxServerTemplates)
			}
			if err := st.templateName(&ServerTemplate{}, f.Name, f.Note); err != nil {
				return err
			}
		}
		if slices.ContainsFunc(sys.Jobs, func(r *WinRecord) bool { return r.Job.Builtin == readBuiltin && r.open() }) {
			return errors.New("the settings of this server are being read already")
		}
		r = readJob(name, f)
		sys.add(r)
		return nil
	})
	if err != nil {
		return "", err
	}
	s.beginWinJob(ctx, id, r)
	go s.pumpWindows(id)
	return r.Job.ID, nil
}

// runningJob finds the system that asks, by its key, and the job that it runs.
func (s *Server) runningJob(r *http.Request) (*State, sysID, *WinRecord) {
	st := s.store.Get()
	id, w := st.systemBy(bearer(r))
	if j := w.running(); j != nil && j.Job.ID == r.PathValue("job") {
		return st, id, j
	}
	return st, sysID{}, nil
}

// handleJobResult takes what a server told about its settings.
func (s *Server) handleJobResult(w http.ResponseWriter, r *http.Request) {
	_, id, j := s.runningJob(r)
	if j == nil || !j.Job.Output {
		http.Error(w, "this PC has no job with a result", http.StatusForbidden)
		return
	}
	data, err := func() ([]byte, error) {
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxResult))
		if err != nil {
			return nil, errors.New("the settings of this server are too much for a template")
		}
		t, err := wintemplate.Unpack(b)
		if err != nil {
			return nil, err
		}
		if b, err = t.Pack(); err == nil && len(b) > maxTemplateData {
			err = errors.New("the settings of this server are too much for a template")
		}
		return b, err
	}()
	if err == nil {
		err = s.store.Update(func(st *State) error {
			sys := st.win(id)
			if sys == nil {
				return errors.New("no such client")
			}
			told := ""
			if sys.Reading != nil {
				told = sys.Reading.Told
			}
			sys.Reading = &WinReading{At: time.Now(), Job: j.Job.ID, Data: data, Told: told}
			return nil
		})
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// serverRead goes on when a server has told its settings.
func (s *Server) serverRead(id sysID, r *WinRecord) {
	f := r.Read
	if f == nil || f.Name == "" && f.Update == "" {
		return
	}
	what := "Template " + f.Name + " saved"
	err := s.store.Update(func(st *State) error {
		sys := st.win(id)
		if sys == nil || sys.Reading == nil || sys.Reading.Job != r.Job.ID {
			return errors.New("the server did not send its settings")
		}
		if f.Update != "" {
			t := st.serverTemplate(f.Update)
			if t == nil {
				return errTemplateGone
			}
			what = "Template " + t.Name + " read again"
			return t.fill(id, sys.Reading)
		}
		t := &ServerTemplate{ID: "t" + randomHex(4), Created: time.Now()}
		if err := st.templateName(t, f.Name, f.Note); err != nil {
			return err
		}
		if err := t.fill(id, sys.Reading); err != nil {
			return err
		}
		st.ServerTemplates = append(st.ServerTemplates, t)
		return nil
	})
	ctx, _, _ := s.events.of(s.ctx, r.task())
	s.events.add(id.about(ctx), id.Client, what, err)
	s.changed()
}

// ---- setting up a server ----

// templateInput is what the administrator enters to use a template.
type templateInput struct {
	ID          string            `json:"id"`
	Drives      map[string]string `json:"drives"`
	DHCPAddress string            `json:"dhcpAddress"` // empty: its DHCP does not answer anywhere yet
	AD          *winserver.AD     `json:"ad"`          // unless the answer file has a domain
}

// plan adds what the template needs to the options of a server. sys is the
// Windows that runs there, or nil for a new one.
func (in *templateInput) plan(st *State, sys *WinPC, o *winserver.Options, domain string) (*TemplateUse, error) {
	if in == nil {
		return nil, nil
	}
	saved := st.serverTemplate(in.ID)
	if saved == nil {
		return nil, errTemplateGone
	}
	t, err := wintemplate.Unpack(saved.Data)
	if err != nil {
		return nil, err
	}
	if in.AD != nil {
		if o.AD != nil {
			return nil, errors.New("the answer file already says which domain this server gets")
		}
		o.AD = in.AD
	}
	use := &TemplateUse{ID: saved.ID, Name: saved.Name, Drives: map[string]string{}}
	for _, d := range t.Drives(saved.keep) {
		to := strings.ToUpper(in.Drives[d])
		if len(to) != 1 || to[0] < 'C' || to[0] > 'Z' {
			return nil, fmt.Errorf("choose where the folders of drive %s: go", d)
		}
		use.Drives[d] = to
	}
	// What the scripts for the roles can do is left to them.
	// The tools for managing roles are features of the template like others.
	// Only what makes a domain controller asks for them.
	o.Tools = o.Tools || o.Controller()
	for _, f := range winserver.Lowest(t.Needs(saved.keep)) {
		if winserver.Known(f) && !slices.Contains(o.Features, f) && (f != "AD-Domain-Services" || o.Controller()) {
			o.Features = append(o.Features, f)
		}
	}
	for _, r := range t.Radius(saved.keep) {
		if o.NPS == nil {
			o.NPS = &winserver.NPS{}
		}
		if !slices.ContainsFunc(o.NPS.Clients, func(x winserver.Radius) bool { return strings.EqualFold(x.Name, r[0]) }) {
			o.NPS.Clients = append(o.NPS.Clients, winserver.Radius{Name: r[0], Address: r[1]})
		}
	}
	for _, p := range t.Printers(saved.keep) {
		if o.Print == nil {
			o.Print = &winserver.Print{}
		}
		if !slices.ContainsFunc(o.Print.Printers, func(x winserver.Printer) bool { return strings.EqualFold(x.Name, p[0]) }) {
			o.Print.Printers = append(o.Print.Printers, winserver.Printer{Name: p[0], Address: p[1]})
		}
	}
	nets := t.Networks(saved.keep)
	if in.DHCPAddress = strings.TrimSpace(in.DHCPAddress); in.DHCPAddress == "" || len(nets) == 0 {
		return use, nil
	}
	if o.DHCP != nil {
		return nil, errors.New("the answer file already sets up the DHCP role")
	}
	p, err := netip.ParsePrefix(in.DHCPAddress)
	if err != nil || !p.Addr().Is4() {
		return nil, errors.New("the address of this server on the network for DHCP must look like 192.168.50.1/24")
	}
	for name, n := range nets {
		// A range for our own network would answer as soon as somebody connects the two.
		if x, err := netip.ParsePrefix(n); err == nil && slices.ContainsFunc(st.Settings.lans(), func(l lan) bool { return l.prefix.Overlaps(x) }) {
			return nil, fmt.Errorf("the DHCP range %s is for the client network, where this server hands out the addresses. Untick it in the template", name)
		}
	}
	member := domain != "" && (sys == nil || !slices.Contains(sys.Features, "AD-Domain-Services"))
	if member && (o.AD == nil || o.AD.User == "") {
		return nil, errors.New("the domain has to allow this DHCP server. Enter an account of the domain that may do that")
	}
	use.DHCPAddress = p.String()
	return use, nil
}

// mapping says what is different on a server that has this domain and this address.
func (u *TemplateUse) mapping(t *wintemplate.Template, domain, netbios, address string) *wintemplate.Mapping {
	m := &wintemplate.Mapping{Drives: u.Drives, Addresses: map[string]string{}}
	src := t.Source
	if src.Domain != "" && domain != "" && !strings.EqualFold(src.Domain, domain) {
		// Windows takes the long name where a short one belongs, too.
		m.Domain, m.NetBIOS = [2]string{src.Domain, domain}, [2]string{src.NetBIOS, cmp.Or(netbios, domain)}
	}
	if src.Address != "" && address != "" {
		m.Addresses[src.Address] = address
	}
	if p, err := netip.ParsePrefix(u.DHCPAddress); err == nil {
		for _, a := range src.Addresses {
			if x, err := netip.ParseAddr(a); err == nil && p.Contains(x) {
				m.Addresses[a] = p.Addr().String()
			}
		}
	}
	return m
}

// handleJobData gives a server the settings of its template.
func (s *Server) handleJobData(w http.ResponseWriter, r *http.Request) {
	st, id, j := s.runningJob(r)
	sys := st.win(id)
	if j == nil || !j.Job.Input || sys.Setup == nil || sys.Setup.Template == nil {
		http.Error(w, "this PC has no job that needs settings", http.StatusForbidden)
		return
	}
	x := sys.Setup
	err := errTemplateGone
	var b bytes.Buffer
	if saved := st.serverTemplate(x.Template.ID); saved != nil {
		var t *wintemplate.Template
		if t, err = wintemplate.Unpack(saved.Data); err == nil {
			domain, netbios := "", ""
			if a := x.Options.AD; a != nil {
				domain, netbios = a.Domain, a.NetBIOS
			} else if conn := s.win.get(id); conn != nil && conn.last() != nil {
				domain = conn.last().Domain
			}
			err = t.Map(x.Template.mapping(t, domain, netbios, cmp.Or(x.Options.Address, sys.IP))).Write(&b, func(i *wintemplate.Item) bool {
				return saved.keep(i) && i.Kind != "feature" && i.Kind != "printer" && i.Kind != "radius" && i.Kind != "program"
			})
		}
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Write(b.Bytes())
}

// ---- comparing ----

type comparison struct {
	At    time.Time          `json:"at"` // when the server told its settings
	Diffs []wintemplate.Diff `json:"diffs"`
	Notes []string           `json:"notes"` // what could not be read
}

// compareServer compares what a server told last with a template.
func (s *State) compareServer(sys *WinPC, id string) (*comparison, error) {
	saved := s.serverTemplate(id)
	if saved == nil {
		return nil, errTemplateGone
	}
	if sys == nil || sys.Reading == nil {
		return nil, errors.New("this server has not told its settings yet")
	}
	want, err := wintemplate.Unpack(saved.Data)
	if err != nil {
		return nil, err
	}
	have, err := wintemplate.Unpack(sys.Reading.Data)
	if err != nil {
		return nil, err
	}
	keep := saved.keep
	off := map[string]bool{} // before names change
	for _, i := range want.Items {
		off[i.Key()] = !keep(i)
	}
	use := &TemplateUse{}
	if f := sys.From; f != nil && f.ID == id {
		use = f
	}
	h := have.Source
	now := want.Map(use.mapping(want, h.Domain, h.NetBIOS, h.Address))
	skip := map[string]bool{}
	for n, i := range now.Items {
		if n < len(want.Items) && off[want.Items[n].Key()] {
			skip[i.Key()] = true
		}
	}
	out := &comparison{At: sys.Reading.At, Notes: have.Notes, Diffs: wintemplate.Compare(now, have, func(i *wintemplate.Item) bool { return !skip[i.Key()] })}
	if out.Notes == nil {
		out.Notes = []string{}
	}
	return out, nil
}

// compareItems are the servers that belong to a template: the one that it came
// from, and those that were set up from it.
func (s *State) compareItems() []*RunItem {
	out := []*RunItem{}
	for _, t := range s.ServerTemplates {
		for _, c := range s.machines() {
			for _, id := range c.systems() {
				if w := c.win(id.VM); w.isServer() && (id == t.system() || w.From != nil && w.From.ID == t.ID) {
					name := "Template " + t.Name
					if r := c.vm(id.VM); r != nil && id.inVM() {
						name += ", " + r.Name
					}
					out = append(out, &RunItem{Client: c.ID, VM: id.VM, ClientName: c.Name, Drive: t.ID, Name: name, State: proto.JobWaiting})
				}
			}
		}
	}
	return out
}

// compareScheduled reads a server and reports what is different since the last time.
func (s *Server) compareScheduled(ctx context.Context, i *RunItem) error {
	id := sysID{i.Client, i.VM}
	if s.win.get(id) == nil {
		return errors.New("Windows on this server is not connected")
	}
	job, err := s.readServer(ctx, id, "Read the settings to compare them", &ReadFor{})
	if err != nil {
		// A server can belong to several templates, and is read once.
		sys := s.store.Get().win(id)
		if sys == nil {
			return err
		}
		for _, r := range sys.Jobs {
			if r.Job.Builtin == readBuiltin && r.open() {
				job, err = r.Job.ID, nil
			}
		}
		if err != nil {
			return err
		}
	}
	err = s.wait(ctx, 3*time.Hour, errors.New("the server did not tell its settings in time"), func() (bool, error) {
		_, r := s.store.Get().client(i.Client).winJob(job)
		if r == nil {
			return false, errors.New("the job was removed")
		}
		if r.open() {
			return false, nil
		}
		return true, jobError(r.Status.State, r.Status.Error)
	})
	if err != nil {
		return err
	}
	st := s.store.Get()
	sys, t := st.win(id), st.serverTemplate(i.Drive)
	x, err := st.compareServer(sys, i.Drive)
	if err != nil {
		return err
	}
	l := x.Diffs
	if t.system() != id { // another server has things of its own
		l = slices.DeleteFunc(slices.Clone(l), func(d wintemplate.Diff) bool { return d.State == wintemplate.Extra })
	}
	i.Notes = diffLines(l)
	if i.Detail = "No differences"; len(l) > 0 {
		i.Detail = plural(len(l), "difference")
	}
	b, _ := json.Marshal(l)
	h := sha256.Sum256(append([]byte(i.Drive), b...))
	told, before := hex.EncodeToString(h[:8]), sys.Reading.Told
	if len(l) == 0 {
		told = ""
	}
	if told == before {
		return nil
	}
	if err := s.store.Update(func(st *State) error {
		if w := st.win(id); w != nil && w.Reading != nil {
			w.Reading.Told = told
		}
		return nil
	}); err != nil || told == "" {
		return err
	}
	s.alert(AlertServer, "", i.Client, fmt.Sprintf("%s differs from the template %s", st.client(i.Client).systemName(i.VM), t.Name), i.Detail+":\n\n"+strings.Join(i.Notes, "\n")+"\n")
	return nil
}

func diffLines(l []wintemplate.Diff) []string {
	const most = 40
	out := []string{}
	for n, d := range l {
		if n == most {
			return append(out, fmt.Sprintf("And %d more.", len(l)-most))
		}
		t := d.Title
		switch d.State {
		case wintemplate.Missing:
			t += ": missing"
		case wintemplate.Extra:
			t += ": not in the template"
		default:
			var c []string
			for _, x := range d.Changes {
				c = append(c, fmt.Sprintf("%s is %q instead of %q", x.Name, clip(x.Have, 120), clip(x.Want, 120)))
			}
			t += ": " + strings.Join(c, ", ")
		}
		out = append(out, t)
	}
	return out
}

// ---- web interface ----

type serverTemplateView struct {
	ServerTemplate
	Data   []byte `json:"data,omitempty"` // stays empty
	System *sysID `json:"system"`         // that it came from
	Bytes  int    `json:"bytes"`
}

func (s *State) serverTemplateViews() []serverTemplateView {
	out := []serverTemplateView{}
	for _, t := range s.ServerTemplates {
		v := serverTemplateView{ServerTemplate: *t, Bytes: len(t.Data)}
		if t.Client != 0 {
			v.System = new(t.system())
		}
		out = append(out, v)
	}
	return out
}

type templateItem struct {
	Key     string             `json:"key"`
	Part    string             `json:"part"`
	Title   string             `json:"title"`
	Facts   []wintemplate.Fact `json:"facts"`
	Warning string             `json:"warning"`
	On      bool               `json:"on"`
	Listed  bool               `json:"listed"` // only for information
}

type templateDetail struct {
	Parts    []wintemplate.Part `json:"parts"`
	Items    []templateItem     `json:"items"`
	Notes    []string           `json:"notes"`
	Drives   []string           `json:"drives"`   // besides C that it uses
	Networks map[string]string  `json:"networks"` // of its DHCP ranges
	Radius   [][2]string        `json:"radius"`   // whose secrets are needed
}

func (t *ServerTemplate) detail() (*templateDetail, error) {
	x, err := wintemplate.Unpack(t.Data)
	if err != nil {
		return nil, err
	}
	d := &templateDetail{Parts: wintemplate.Parts, Items: []templateItem{}, Notes: x.Notes, Drives: x.Drives(t.keep), Networks: x.Networks(t.keep), Radius: x.Radius(t.keep)}
	if d.Notes == nil {
		d.Notes = []string{}
	}
	if d.Radius == nil {
		d.Radius = [][2]string{}
	}
	for _, i := range x.Items {
		d.Items = append(d.Items, templateItem{Key: i.Key(), Part: i.Part(), Title: i.Title(), Facts: i.Facts(), Warning: i.Warning(), On: t.keep(i), Listed: !i.Replays()})
	}
	return d, nil
}

func (s *Server) serverTemplateRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("POST /api/clients/{id}/windows/template", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathSystem(w, r)
		if !found {
			return
		}
		var in ReadFor
		if !readJSON(w, r, &in) {
			return
		}
		name := "Read the settings to compare them"
		if in.Name != "" {
			in.Update, name = "", "Save as the template "+strings.Join(strings.Fields(in.Name), " ")
		} else if in.Update != "" {
			t := s.store.Get().serverTemplate(in.Update)
			if t == nil {
				httpError(w, http.StatusNotFound, errTemplateGone)
				return
			}
			name = "Read the template " + t.Name + " again"
		}
		job, err := s.readServer(r.Context(), id, name, &in)
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, map[string]string{"job": job})
	})
	mux.HandleFunc("GET /api/clients/{id}/windows/template/{template}", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathSystem(w, r)
		if !found {
			return
		}
		st := s.store.Get()
		x, err := st.compareServer(st.win(id), r.PathValue("template"))
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, x)
	})
	mux.HandleFunc("GET /api/windows/templates/{id}", func(w http.ResponseWriter, r *http.Request) {
		t := s.store.Get().serverTemplate(r.PathValue("id"))
		if t == nil {
			httpError(w, http.StatusNotFound, errTemplateGone)
			return
		}
		d, err := t.detail()
		if err != nil {
			httpError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, d)
	})
	mux.HandleFunc("PUT /api/windows/templates/{id}", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name string   `json:"name"`
			Note string   `json:"note"`
			Off  []string `json:"off"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		if s.save(w, func(st *State) error {
			t := st.serverTemplate(r.PathValue("id"))
			if t == nil {
				return errTemplateGone
			}
			if err := st.templateName(t, in.Name, in.Note); err != nil {
				return err
			}
			x, err := wintemplate.Unpack(t.Data)
			if err != nil {
				return err
			}
			t.Off = in.Off
			t.count(x)
			return nil
		}) {
			s.events.add(r.Context(), 0, "Template "+in.Name+" changed", nil)
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("DELETE /api/windows/templates/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, name := r.PathValue("id"), ""
		if s.save(w, func(st *State) error {
			t := st.serverTemplate(id)
			if t == nil {
				return errTemplateGone
			}
			for _, c := range st.machines() {
				uses := func(x *ServerSetup) bool { return x != nil && x.Template != nil && x.Template.ID == id }
				if c.Deploy != nil && uses(c.Deploy.Server) && (c.Deploy.active() || c.Deploy.Stage == DeployStarting) {
					return fmt.Errorf("%s is being set up from this template", c.who())
				}
				for _, sys := range c.systems() {
					w := c.win(sys.VM)
					if uses(w.Setup) {
						return fmt.Errorf("%s is being set up from this template", c.systemName(sys.VM))
					}
					if w.From != nil && w.From.ID == id {
						w.From = nil
					}
				}
			}
			name = t.Name
			st.ServerTemplates = slices.DeleteFunc(st.ServerTemplates, func(x *ServerTemplate) bool { return x == t })
			return nil
		}) {
			s.events.add(r.Context(), 0, "Template "+name+" deleted", nil)
			writeJSON(w, ok)
		}
	})
	// The same file can be added to another orchestration server.
	mux.HandleFunc("GET /api/windows/templates/{id}/file", func(w http.ResponseWriter, r *http.Request) {
		t := s.store.Get().serverTemplate(r.PathValue("id"))
		if t == nil {
			httpError(w, http.StatusNotFound, errTemplateGone)
			return
		}
		name := strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
				return r
			}
			return '-'
		}, t.Name)
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.servertemplate"`)
		z := gzip.NewWriter(w)
		if x, err := wintemplate.Unpack(t.Data); err == nil {
			x.Write(z, t.keep)
		}
		z.Close()
	})
	mux.HandleFunc("POST /api/windows/templates", func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxResult))
		var x *wintemplate.Template
		if err == nil {
			x, err = wintemplate.Unpack(b)
		}
		if err == nil {
			b, err = x.Pack()
		}
		if err != nil || len(b) > maxTemplateData {
			httpError(w, http.StatusBadRequest, errors.New("this is not a file with a template"))
			return
		}
		t := &ServerTemplate{ID: "t" + randomHex(4), Created: time.Now()}
		if s.save(w, func(st *State) error {
			if len(st.ServerTemplates) >= maxServerTemplates {
				return fmt.Errorf("there are %d templates already. Delete one first", maxServerTemplates)
			}
			if err := st.templateName(t, r.URL.Query().Get("name"), ""); err != nil {
				return err
			}
			if err := t.fill(sysID{}, &WinReading{At: cmp.Or(x.Source.Read, time.Now()), Data: b}); err != nil {
				return err
			}
			st.ServerTemplates = append(st.ServerTemplates, t)
			return nil
		}) {
			s.events.add(r.Context(), 0, "Template "+t.Name+" added from a file", nil)
			writeJSON(w, map[string]string{"id": t.ID})
		}
	})
}
