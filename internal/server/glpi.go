package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/glpi"
	"github.com/richardjenniss/orchestration-server/internal/netscan"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// GLPISettings is the GLPI server that assets are sent to.
type GLPISettings struct {
	glpi.Login
	EntityName string `json:"entityName"`        // for people
	Service    string `json:"service,omitempty"` // of this server, which filled this in
	URL        string `json:"url"`               // where GLPI answered the last test
	LinkDNS    bool   `json:"linkDns,omitempty"` // our DNS server answers for the name in Link
}

// NetDevice is a network device that is scanned over SNMP.
type NetDevice struct {
	ID string `json:"id"`
	netscan.Access
	Name   string    `json:"name"`  // as the last scan found it
	Model  string    `json:"model"` // as the last scan found it
	Serial string    `json:"serial,omitempty"`
	As     string    `json:"as,omitempty"`    // the model to look up instead of the reported one
	Kind   string    `json:"kind,omitempty"`  // GLPI's type of network equipment
	ScanAt time.Time `json:"scanAt,omitzero"` // the last scan that worked
	SentAt time.Time `json:"sentAt,omitzero"`

	// For the network map.
	OnMap  bool   `json:"onMap,omitempty"`
	Uplink string `json:"uplink,omitempty"` // name of the port that leads to the router or the internet
	Switch string `json:"switch,omitempty"` // for one that a SwitchLogin found: its ID there
}

const maxNetDevices = 500

// glpiState is what the server knows until its next restart.
type glpiState struct {
	mu      sync.Mutex
	tasks   []*glpiTask
	records map[machineKey]*clientRecord // the client is serverRecord for this server
	scans   map[string]*deviceScan
	// One transfer at a time, so that two can't add the same model twice, and in
	// the order of their start: a client comes before its VMs.
	last    chan struct{} // closed when the last transfer is over
	reading sync.Map      // *sync.Mutex by client. Its drives are read for one preview at a time
	library netscan.Library
}

type clientRecord struct {
	id     string
	record *proto.Record
	guest  *guestRecord // nil for a client and this server
}

type deviceScan struct {
	id  string
	raw *netscan.Device // as scanned
	dev *netscan.Device // with the socket types
}

// glpiTask is a transfer to GLPI. It goes on when the browser is closed.
type glpiTask struct {
	ID       string    `json:"id"`
	What     string    `json:"what"`
	Client   int       `json:"client"`
	Guest    string    `json:"guest,omitempty"` // "vm/" or "ct/" and its ID
	Device   string    `json:"device,omitempty"`
	State    string    `json:"state"` // waiting, running, passed or failed
	Step     string    `json:"step"`
	Percent  float64   `json:"percent"`
	Problems []string  `json:"problems"` // what GLPI refused, while the rest went through
	Error    string    `json:"error"`
	URL      string    `json:"url"` // of the entry in GLPI
	At       time.Time `json:"at"`
}

type glpiView struct {
	Settings *glpiSettingsView `json:"settings"` // null until it is set up
	Devices  []netDeviceView   `json:"devices"`
	Tasks    []glpiTask        `json:"tasks"`
}

type glpiSettingsView struct {
	GLPISettings
	HasPassword bool `json:"hasPassword"`
	HasAppToken bool `json:"hasAppToken"`
}

type netDeviceView struct {
	NetDevice
	HasCommunity bool `json:"hasCommunity"`
	HasAuthKey   bool `json:"hasAuthKey"`
	HasPrivKey   bool `json:"hasPrivKey"`
}

func (s *Server) glpiView(st *State) glpiView {
	v := glpiView{Devices: []netDeviceView{}, Tasks: []glpiTask{}}
	if g := st.GLPI; g != nil {
		x := &glpiSettingsView{GLPISettings: *g, HasPassword: g.Password != "", HasAppToken: g.AppToken != ""}
		x.Password, x.AppToken = "", ""
		v.Settings = x
	}
	for _, d := range st.NetDevices {
		x := netDeviceView{NetDevice: *d, HasCommunity: d.Community != "", HasAuthKey: d.AuthKey != "", HasPrivKey: d.PrivKey != ""}
		x.Community, x.AuthKey, x.PrivKey = "", "", ""
		v.Devices = append(v.Devices, x)
	}
	s.glpi.mu.Lock()
	defer s.glpi.mu.Unlock()
	for _, t := range s.glpi.tasks {
		x := *t
		x.Problems = append([]string{}, t.Problems...)
		v.Tasks = append(v.Tasks, x)
	}
	return v
}

func (s *State) netDevice(id string) *NetDevice {
	for _, d := range s.NetDevices {
		if d.ID == id {
			return d
		}
	}
	return nil
}

func (s *State) checkGLPI() error {
	if s.GLPI != nil {
		if err := s.GLPI.validate(); err != nil {
			return err
		}
	}
	for _, d := range s.NetDevices {
		if d == nil || !netDevIDRE.MatchString(d.ID) {
			return errors.New("its list of network devices is damaged")
		}
		if err := d.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func (g *GLPISettings) validate() error {
	g.Address, g.User = strings.TrimSpace(g.Address), strings.TrimSpace(g.User)
	g.AppToken, g.CACert = strings.TrimSpace(g.AppToken), strings.TrimSpace(g.CACert)
	switch {
	case g.Address == "":
		return errors.New("enter the address of the GLPI server")
	case g.User == "":
		return errors.New("enter the GLPI user name")
	case g.Password == "":
		return errors.New("enter the password of the GLPI user")
	case len(g.CACert) > 256<<10:
		return errors.New("the CA certificate is too long")
	}
	if g.CACert != "" {
		if err := glpi.CheckCA(g.CACert); err != nil {
			return err
		}
	}
	return g.checkLink()
}

// keep takes over the secrets that were left empty, but only for the same
// account on the same server.
func (g *GLPISettings) keep(old *GLPISettings) {
	if old == nil || strings.TrimSpace(g.Address) != old.Address {
		g.Service = ""
		return
	}
	if g.Service = old.Service; g.Service != "" {
		g.Link, g.LinkDNS = old.Link, false
	}
	if g.Password == "" && strings.TrimSpace(g.User) == old.User {
		g.Password = old.Password
	}
	if g.AppToken == keepSecret {
		g.AppToken = old.AppToken
	}
}

// keepSecret stands for a saved application token, which is optional, so an
// empty one means that there is none.
const keepSecret = "(unchanged)"

var errNoGLPI = errors.New("set up the GLPI server first, under Server > GLPI")

// withGLPI runs f while signed in to GLPI.
func (s *Server) withGLPI(ctx context.Context, f func(*glpi.Client) error) error {
	g := s.store.Get().GLPI
	if g == nil {
		return errNoGLPI
	}
	c, err := glpi.Open(ctx, g.Login)
	if err != nil {
		return err
	}
	defer c.Close()
	return f(c)
}

// ---- transfers ----

const keptTasks = 30

// transfer starts to send something to GLPI. f returns the address of the new entry.
func (s *Server) transfer(k machineKey, device, what string, f func(context.Context, *glpi.Client, *glpi.Report) (string, error)) string {
	t := &glpiTask{ID: randomHex(8), What: what, Client: k.client, Guest: k.guest, Device: device, State: proto.JobWaiting, At: time.Now()}
	set := func(f func()) {
		s.glpi.mu.Lock()
		defer s.glpi.mu.Unlock()
		f()
	}
	var before chan struct{}
	over := make(chan struct{})
	set(func() {
		before, s.glpi.last = s.glpi.last, over
		s.glpi.tasks = append(s.glpi.tasks, t)
		if n := len(s.glpi.tasks) - keptTasks; n > 0 { // the oldest ones that are over
			s.glpi.tasks = slices.DeleteFunc(s.glpi.tasks, func(x *glpiTask) bool {
				drop := n > 0 && x.State != proto.JobWaiting && x.State != proto.JobRunning
				if drop {
					n--
				}
				return drop
			})
		}
	})
	go func() {
		defer close(over)
		if before != nil {
			<-before
		}
		set(func() { t.State, t.Step = proto.JobRunning, "Signing in to GLPI" })
		ctx, cancel := context.WithTimeout(s.ctx, time.Hour)
		defer cancel()
		rep := &glpi.Report{Step: func(text string, percent float64) { set(func() { t.Step, t.Percent = text, percent }) }}
		var link string
		err := s.withGLPI(ctx, func(c *glpi.Client) (err error) {
			link, err = f(ctx, c, rep)
			return err
		})
		set(func() {
			t.State, t.Percent, t.URL, t.Problems, t.Error = proto.JobPassed, 100, link, rep.Problems, errText(err)
			if err != nil {
				t.State = proto.JobFailed
			}
		})
		s.events.add(ctx, k.client, what, err)
	}()
	return t.ID
}

var errChanged = errors.New("this entry changed in GLPI since the preview. Read it again")

// same checks that GLPI still has what the preview showed, so that nothing is
// added twice and no other entry is overwritten.
func same(m *glpi.Match, old int) error {
	id := 0
	if m != nil {
		id = m.ID
	}
	if id != old {
		return errChanged
	}
	return nil
}

// ---- clients ----

// recoveryKeys returns the saved BitLocker keys of a client's drives.
func (s *State) recoveryKeys(c *Client) (keys []string) {
	if c.Inventory == nil {
		return nil
	}
	for _, d := range c.Inventory.Disks {
		for _, p := range d.Partitions {
			if k := s.bitLockerKey(p); k != nil {
				keys = append(keys, k.Key)
			}
		}
	}
	return keys
}

// readRecord asks a client for its details. The keys unlock its drives for
// reading and go nowhere else.
func (s *Server) readRecord(id int, keys []string) (*proto.Record, error) {
	conn := s.hub.get(id)
	if conn == nil {
		return nil, errOffline
	}
	ctx, cancel := context.WithTimeout(s.ctx, proto.RecordTimeout+20*time.Second)
	defer cancel()
	b, err := conn.ask(ctx, proto.CmdRecord, proto.ReadRecord{Keys: keys})
	if err != nil {
		return nil, err
	}
	r := &proto.Record{}
	if err := json.Unmarshal(b, r); err != nil {
		return nil, fmt.Errorf("the client's answer is not valid: %w", err)
	}
	return r, nil
}

// readingOf waits until nothing else of a client is being read.
func (s *Server) readingOf(client int) (unlock func()) {
	v, _ := s.glpi.reading.LoadOrStore(client, &sync.Mutex{})
	m := v.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

func (s *Server) handleRecord(w http.ResponseWriter, r *http.Request) {
	k, found := s.pathMachine(w, r)
	if !found {
		return
	}
	id := k.client
	var in struct {
		Key string `json:"key"` // a BitLocker key to try besides the saved ones
	}
	if !readJSON(w, r, &in) {
		return
	}
	st := s.store.Get()
	if st.GLPI == nil {
		httpError(w, http.StatusConflict, errNoGLPI)
		return
	}
	if k.guest != "" {
		unlock := s.readingOf(id)
		rec, g, name, err := s.readGuest(k, in.Key)
		unlock()
		what := "Read a VM or container for GLPI"
		if g != nil {
			what = "Read " + g.Name + " for GLPI"
		}
		s.events.add(r.Context(), id, what, err)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		s.answerRecord(w, r, k, rec, g, name)
		return
	}
	keys := st.recoveryKeys(st.client(id))
	if in.Key != "" {
		keys = append([]string{in.Key}, keys...)
	}
	unlock := s.readingOf(id)
	rec, err := s.readRecord(id, keys)
	unlock()
	s.events.add(r.Context(), id, "Read hardware and Windows for GLPI", err)
	if err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	s.answerRecord(w, r, k, rec, nil, "")
}

// answerRecord looks for the machine in GLPI and shows what would be sent. g
// and name are for a VM or container, name is how to call it there.
func (s *Server) answerRecord(w http.ResponseWriter, r *http.Request, k machineKey, rec *proto.Record, g *guestRecord, name string) {
	var m, host *glpi.Match
	err := s.withGLPI(r.Context(), func(c *glpi.Client) (err error) {
		m, err = c.FindComputer(r.Context(), &rec.Hardware)
		if err == nil && g != nil {
			host, err = c.FindComputer(r.Context(), &g.host)
		}
		return err
	})
	if err != nil {
		httpError(w, http.StatusBadGateway, err)
		return
	}
	noNulls(rec) // a network port without an address has none
	cr := &clientRecord{id: randomHex(8), record: rec, guest: g}
	s.glpi.mu.Lock()
	if s.glpi.records == nil {
		s.glpi.records = map[machineKey]*clientRecord{}
	}
	s.glpi.records[k] = cr
	s.glpi.mu.Unlock()
	writeJSON(w, map[string]any{"id": cr.id, "record": rec, "match": m, "host": host, "name": name})
}

func (s *Server) handleSendClient(w http.ResponseWriter, r *http.Request) {
	if k, found := s.pathMachine(w, r); found {
		s.sendRecord(w, r, k)
	}
}

// sendRecord sends what answerRecord showed.
func (s *Server) sendRecord(w http.ResponseWriter, r *http.Request, k machineKey) {
	var in struct {
		Record  string `json:"record"` // the preview that was confirmed
		Name    string `json:"name"`
		Windows int    `json:"windows"` // which installation, -1 for none
		Key     string `json:"key"`     // the product key to record
		Old     int    `json:"old"`     // the entry to update, 0 to add one
		Prune   bool   `json:"prune"`
		Label   bool   `json:"label"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	s.glpi.mu.Lock()
	cr := s.glpi.records[k]
	s.glpi.mu.Unlock()
	if cr == nil || cr.id != in.Record {
		httpError(w, http.StatusConflict, errors.New("the preview is out of date. Read the machine again"))
		return
	}
	rec := cr.record
	m := &glpi.Computer{Name: strings.TrimSpace(in.Name), Hardware: rec.Hardware, Volumes: rec.Volumes, DrivesRead: rec.DrivesRead, Key: in.Key}
	if m.Name == "" || len(m.Name) > 200 {
		httpError(w, http.StatusBadRequest, errors.New("enter a name for the computer"))
		return
	}
	if in.Windows >= 0 && in.Windows < len(rec.Windows) {
		m.Windows = &rec.Windows[in.Windows]
		if in.Key != "" && !slices.ContainsFunc(m.Windows.Keys, func(k proto.ProductKey) bool { return k.Key == in.Key }) {
			httpError(w, http.StatusBadRequest, errors.New("that product key does not belong to this Windows"))
			return
		}
	}
	if cr.guest != nil {
		m.Guest, m.Host = &cr.guest.Guest, &cr.guest.host
	} else if c := s.store.Get().client(k.client); c != nil {
		m.Guests = s.guestsOf(c)
	}
	user := originOf(r.Context()).user
	task := s.transfer(k, "", "Send "+m.Name+" to GLPI", func(ctx context.Context, c *glpi.Client, rep *glpi.Report) (string, error) {
		now, err := c.FindComputer(ctx, &m.Hardware)
		if err == nil {
			err = same(now, in.Old)
		}
		if err != nil {
			return "", err
		}
		link, err := c.SendComputer(ctx, m, in.Old, in.Prune, rep)
		if err == nil && in.Label && cr.guest == nil {
			s.labelAfter(user, m.Name, link, rep)
		}
		return link, err
	})
	s.glpi.mu.Lock()
	if s.glpi.records[k] == cr {
		delete(s.glpi.records, k) // sent once
	}
	s.glpi.mu.Unlock()
	writeJSON(w, map[string]string{"task": task})
}

// ---- network devices ----

func (s *Server) pathDevice(w http.ResponseWriter, r *http.Request) *NetDevice {
	d := s.store.Get().netDevice(r.PathValue("id"))
	if d == nil {
		httpError(w, http.StatusNotFound, errors.New("no such network device"))
	}
	return d
}

// keep takes over the secrets that were left empty, but only for the same
// address and user.
func (d *NetDevice) keep(old *NetDevice) {
	if strings.TrimSpace(d.Address) != old.Address {
		return
	}
	d.Community = cmp.Or(d.Community, old.Community)
	if d.User == old.User {
		d.AuthKey, d.PrivKey = cmp.Or(d.AuthKey, old.AuthKey), cmp.Or(d.PrivKey, old.PrivKey)
	}
}

func (s *Server) putDevice(w http.ResponseWriter, r *http.Request) {
	var in netscan.Access
	if !readJSON(w, r, &in) {
		return
	}
	id := r.PathValue("id")
	if s.save(w, func(st *State) error {
		d := &NetDevice{Access: in}
		old := st.netDevice(id)
		if id != "" && old == nil {
			return errors.New("no such network device")
		}
		if old != nil {
			d.keep(old)
		}
		if err := d.Validate(); err != nil {
			return err
		}
		if slices.ContainsFunc(st.NetDevices, func(x *NetDevice) bool {
			return x.ID != id && strings.EqualFold(x.Address, d.Address) && x.Port == d.Port
		}) {
			return errors.New("a device with this address is in the list already")
		}
		if old != nil {
			old.Access = d.Access
			return nil
		}
		if len(st.NetDevices) >= maxNetDevices {
			return errors.New("the list of network devices is full")
		}
		id = "n" + randomHex(4)
		d.ID = id
		st.NetDevices = append(st.NetDevices, d)
		return nil
	}) {
		writeJSON(w, map[string]string{"id": id})
	}
}

// answerScan looks for the device in GLPI and shows what was found.
func (s *Server) answerScan(w http.ResponseWriter, r *http.Request, id string, raw, dev *netscan.Device) {
	var m *glpi.Match
	if s.store.Get().GLPI != nil {
		if err := s.withGLPI(r.Context(), func(c *glpi.Client) (err error) {
			m, err = c.FindDevice(r.Context(), dev)
			return err
		}); err != nil {
			httpError(w, http.StatusBadGateway, err)
			return
		}
	}
	noNulls(dev)
	x := &deviceScan{id: randomHex(8), raw: raw, dev: dev}
	s.glpi.mu.Lock()
	if s.glpi.scans == nil {
		s.glpi.scans = map[string]*deviceScan{}
	}
	s.glpi.scans[id] = x
	s.glpi.mu.Unlock()
	writeJSON(w, map[string]any{"id": x.id, "device": dev, "match": m})
}

func (s *Server) handleScan(w http.ResponseWriter, r *http.Request) {
	d := s.pathDevice(w, r)
	if d == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	raw, err := netscan.Scan(ctx, &d.Access, func(string) {})
	s.events.add(ctx, 0, "Scan "+d.Address+" over SNMP", err)
	if err != nil {
		httpError(w, http.StatusBadGateway, err)
		return
	}
	dev, err := s.glpi.library.Lookup(ctx, raw, d.As)
	if err != nil {
		httpError(w, http.StatusBadGateway, err)
		return
	}
	if !s.save(w, func(st *State) error {
		if x := st.netDevice(d.ID); x != nil {
			x.Name, x.Model, x.Serial, x.ScanAt = dev.Name, strings.TrimSpace(dev.Manufacturer+" "+dev.Model), dev.Serial, time.Now()
		}
		return nil
	}) {
		return
	}
	s.answerScan(w, r, d.ID, raw, dev)
}

func (s *Server) scanOf(w http.ResponseWriter, id, scan string) *deviceScan {
	s.glpi.mu.Lock()
	x := s.glpi.scans[id]
	s.glpi.mu.Unlock()
	if x == nil || x.id != scan {
		httpError(w, http.StatusConflict, errors.New("this scan is out of date. Scan the device again"))
		return nil
	}
	return x
}

// handleLookup takes the socket types from another model.
func (s *Server) handleLookup(w http.ResponseWriter, r *http.Request) {
	d := s.pathDevice(w, r)
	var in struct {
		Scan  string `json:"scan"`
		Model string `json:"model"`
	}
	if d == nil || !readJSON(w, r, &in) {
		return
	}
	x := s.scanOf(w, d.ID, in.Scan)
	if x == nil {
		return
	}
	in.Model = strings.TrimSpace(in.Model)
	if len(in.Model) > 100 {
		httpError(w, http.StatusBadRequest, errors.New("that model name is too long"))
		return
	}
	dev, err := s.glpi.library.Lookup(r.Context(), x.raw, in.Model)
	if err != nil {
		httpError(w, http.StatusBadGateway, err)
		return
	}
	if !s.save(w, func(st *State) error {
		if y := st.netDevice(d.ID); y != nil {
			y.As = in.Model
		}
		return nil
	}) {
		return
	}
	s.answerScan(w, r, d.ID, x.raw, dev)
}

func (s *Server) handleSendDevice(w http.ResponseWriter, r *http.Request) {
	d := s.pathDevice(w, r)
	var in struct {
		Scan  string `json:"scan"`
		Kind  string `json:"kind"`
		Old   int    `json:"old"`
		Label bool   `json:"label"`
	}
	if d == nil || !readJSON(w, r, &in) {
		return
	}
	x := s.scanOf(w, d.ID, in.Scan)
	if x == nil {
		return
	}
	in.Kind = strings.TrimSpace(in.Kind)
	if in.Kind == "" || len(in.Kind) > 100 {
		httpError(w, http.StatusBadRequest, errors.New("enter what kind of device it is, such as Switch"))
		return
	}
	if !s.save(w, func(st *State) error {
		if y := st.netDevice(d.ID); y != nil {
			y.Kind = in.Kind
		}
		return nil
	}) {
		return
	}
	user := originOf(r.Context()).user
	task := s.transfer(machineKey{}, d.ID, "Send "+cmp.Or(x.dev.Name, d.Address)+" to GLPI", func(ctx context.Context, c *glpi.Client, rep *glpi.Report) (string, error) {
		now, err := c.FindDevice(ctx, x.dev)
		if err == nil {
			err = same(now, in.Old)
		}
		if err != nil {
			return "", err
		}
		link, err := c.SendDevice(ctx, x.dev, in.Kind, in.Old, rep)
		if err == nil {
			err = s.store.Update(func(st *State) error {
				if y := st.netDevice(d.ID); y != nil {
					y.SentAt = time.Now()
				}
				return nil
			})
		}
		if err == nil && in.Label {
			s.labelAfter(user, cmp.Or(x.dev.Name, d.Address), link, rep)
		}
		return link, err
	})
	writeJSON(w, map[string]string{"task": task})
}

// ---- routes ----

func (s *Server) glpiRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	settings := func(w http.ResponseWriter, r *http.Request) *GLPISettings {
		in := &GLPISettings{Login: glpi.Login{Entity: -1}}
		if !readJSON(w, r, in) {
			return nil
		}
		in.keep(s.store.Get().GLPI)
		if in.AppToken == keepSecret {
			in.AppToken = ""
		}
		if err := in.validate(); err != nil {
			httpError(w, http.StatusBadRequest, err)
			return nil
		}
		return in
	}
	mux.HandleFunc("PUT /api/glpi", func(w http.ResponseWriter, r *http.Request) {
		if in := settings(w, r); in != nil && s.save(w, func(st *State) error { st.GLPI = in; return nil }) {
			s.events.add(r.Context(), 0, "GLPI settings saved", nil)
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("DELETE /api/glpi", func(w http.ResponseWriter, r *http.Request) {
		if s.save(w, func(st *State) error { st.GLPI = nil; return nil }) {
			s.events.add(r.Context(), 0, "GLPI settings removed", nil)
			writeJSON(w, ok)
		}
	})
	// The test uses what is in the form, saved or not. A certificate that is
	// not trusted and a server without encryption are questions, not errors.
	mux.HandleFunc("POST /api/glpi/test", func(w http.ResponseWriter, r *http.Request) {
		in := settings(w, r)
		if in == nil {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		defer cancel()
		l := in.Login
		l.Entity = -1 // the list of entities must also come when the chosen one is gone
		c, err := glpi.Open(ctx, l)
		var ce *glpi.CertError
		var pe *glpi.PlainError
		switch {
		case errors.As(err, &ce):
			writeJSON(w, map[string]string{"problem": "certificate", "text": ce.Error(), "fingerprint": ce.Fingerprint})
		case errors.As(err, &pe):
			writeJSON(w, map[string]string{"problem": "plain", "text": pe.Error()})
		case err != nil:
			httpError(w, http.StatusBadGateway, err)
		default:
			defer c.Close()
			unknown, other := in.checkName(ctx, c.URL(), c.AppURL(ctx))
			writeJSON(w, map[string]any{"url": c.URL(), "entities": c.Entities(), "shown": c.URL(), "unknown": unknown, "other": other, "lost": in.lostPort(ctx, c.URL())})
		}
	})
	mux.HandleFunc("POST /api/clients/{id}/record", s.handleRecord)
	mux.HandleFunc("POST /api/clients/{id}/glpi", s.handleSendClient)

	mux.HandleFunc("POST /api/net-devices", s.putDevice)
	mux.HandleFunc("PUT /api/net-devices/{id}", s.putDevice)
	mux.HandleFunc("DELETE /api/net-devices/{id}", func(w http.ResponseWriter, r *http.Request) {
		d := s.pathDevice(w, r)
		if d != nil && s.save(w, func(st *State) error {
			st.NetDevices = slices.DeleteFunc(st.NetDevices, func(x *NetDevice) bool { return x.ID == d.ID })
			st.dropSwitches(func(x *SwitchLogin) bool { return x.Device == d.ID })
			return nil
		}) {
			s.glpi.mu.Lock()
			delete(s.glpi.scans, d.ID)
			s.glpi.mu.Unlock()
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("POST /api/net-devices/{id}/scan", s.handleScan)
	mux.HandleFunc("POST /api/net-devices/{id}/lookup", s.handleLookup)
	mux.HandleFunc("POST /api/net-devices/{id}/send", s.handleSendDevice)

	mux.HandleFunc("POST /api/glpi/panel", func(w http.ResponseWriter, r *http.Request) {
		var in glpi.Panel
		if !readJSON(w, r, &in) {
			return
		}
		if err := in.Validate(); err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		if s.store.Get().GLPI == nil {
			httpError(w, http.StatusConflict, errNoGLPI)
			return
		}
		writeJSON(w, map[string]string{"task": s.transfer(machineKey{}, "", "Add template \""+in.Name+"\" to GLPI",
			func(ctx context.Context, c *glpi.Client, rep *glpi.Report) (string, error) {
				return c.SendPanel(ctx, &in, rep)
			})})
	})
}
