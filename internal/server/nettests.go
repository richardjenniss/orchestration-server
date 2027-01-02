package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/agent"
	"github.com/richardjenniss/orchestration-server/internal/glpi"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Network tests between two of our machines, or of one of them, see docs/DESIGN.md
// "Network tests". The machines measure, this server says which two belong together
// and keeps the results, each as a file of its own.

// NetTest is one test and what it found.
type NetTest struct {
	ID       string              `json:"id"`
	At       time.Time           `json:"at"`
	By       string              `json:"by,omitempty"`
	Client   int                 `json:"client"` // hostID is this server
	Peer     int                 `json:"peer,omitempty"`
	Name     string              `json:"name"` // as they were called then
	PeerName string              `json:"peer_name,omitempty"`
	Note     string              `json:"note,omitempty"`
	Beside   string              `json:"beside,omitempty"` // what ran on the machines at the same time
	Spec     *proto.StartNetTest `json:"spec"`
	State    string              `json:"state"` // of the Job constants
	Seconds  int64               `json:"seconds"`
	Percent  float64             `json:"percent"`
	Step     string              `json:"step,omitempty"`
	Error    string              `json:"error,omitempty"`
	Result   *proto.NetResult    `json:"result,omitempty"`
}

const maxNetTests = 200

type netTestStore struct {
	mu  sync.Mutex
	dir string
	all map[string]*NetTest // what is in it doesn't change, a new one takes its place
}

func (n *netTestStore) load(dir string) {
	n.dir, n.all = dir, map[string]*NetTest{}
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, f := range files {
		var t NetTest
		if b, err := os.ReadFile(f); err == nil && json.Unmarshal(b, &t) == nil && t.ID+".json" == filepath.Base(f) && t.Spec != nil {
			n.all[t.ID] = &t
		}
	}
}

func (n *netTestStore) get(id string) *NetTest {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.all[id]
}

// list has the newest first. client 0 is everybody.
func (n *netTestStore) list(client int) []*NetTest {
	n.mu.Lock()
	defer n.mu.Unlock()
	l := []*NetTest{}
	for _, t := range n.all {
		if client == 0 || t.Client == client || t.Peer == client {
			l = append(l, t)
		}
	}
	slices.SortFunc(l, func(a, b *NetTest) int { return cmp.Or(b.At.Compare(a.At), strings.Compare(a.ID, b.ID)) })
	return l
}

// put keeps a test, and on the disk too when save is set.
func (n *netTestStore) put(t *NetTest, save bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.all[t.ID] = t
	if !save {
		return
	}
	b, err := json.Marshal(t)
	if err == nil {
		err = os.MkdirAll(n.dir, 0o700)
	}
	p := filepath.Join(n.dir, t.ID+".json")
	if err == nil {
		err = os.WriteFile(p+".new", b, 0o600)
	}
	if err == nil {
		err = os.Rename(p+".new", p)
	}
	if err != nil {
		log.Print("saving a network test: ", err)
	}
	for len(n.all) > maxNetTests {
		var old *NetTest
		for _, x := range n.all {
			if x.State != proto.JobRunning && (old == nil || x.At.Before(old.At)) {
				old = x
			}
		}
		if old == nil {
			break
		}
		n.drop(old.ID)
	}
}

func (n *netTestStore) drop(id string) {
	delete(n.all, id)
	os.Remove(filepath.Join(n.dir, id+".json"))
}

var netTestNames = map[string]string{proto.NetQuick: "Quick network test", proto.NetRFC: "RFC 2544 test", proto.NetY1564: "Y.1564 test (EtherSAM)", proto.NetBERT: "Bit error test (EtherBERT)",
	proto.NetLoop: "Smart loopback", proto.NetLink: "Cable check", proto.NetPath: "Path check"}

func (t *NetTest) title() string {
	s := netTestNames[t.Spec.Kind]
	switch {
	case t.PeerName != "":
		s += " with " + t.PeerName
	case t.Spec.Target != "":
		s += " to " + t.Spec.Target
	}
	return s
}

// trackNet hears from a machine how far its test is. st is nil when it knows of none.
func (s *Server) trackNet(id int, st *proto.NetTestStatus) {
	for _, t := range s.nettests.list(id) {
		if t.State != proto.JobRunning || t.Client != id {
			continue
		}
		x := *t
		if st == nil || st.ID != t.ID {
			if time.Since(t.At) < 15*time.Second {
				continue // it is about to start
			}
			x.State, x.Error, x.Step = proto.JobFailed, "the machine restarted before this was finished", ""
		} else {
			x.State, x.Error, x.Step, x.Seconds, x.Percent, x.Result = st.State, st.Error, st.Step, st.Seconds, st.Percent, st.Result
			if x.Result == nil {
				x.Result = t.Result
			}
		}
		if x.State == proto.JobRunning {
			s.nettests.put(&x, false)
			if _, w, ok := s.events.of(s.ctx, "net:"+x.ID); ok {
				w.stepTo(x.Step, x.Percent)
			}
			continue
		}
		s.nettests.put(&x, true)
		err := jobError(x.State, x.Error)
		if err == nil && x.Result != nil && x.Result.State == proto.JobFailed {
			err = errors.New(x.Result.Text)
		}
		if !s.events.done("net:"+x.ID, err) {
			s.events.add(s.ctx, id, x.title(), err)
		}
		if x.Peer != 0 {
			go s.send(s.ctx, x.Peer, proto.CmdNetStop, proto.NetTestID{ID: x.ID}, 15*time.Second)
		}
	}
	// It may forget what is saved here. The far end has nothing to tell.
	if st != nil && !st.Running() {
		if t := s.nettests.get(st.ID); t == nil || t.State != proto.JobRunning {
			go s.send(s.ctx, id, proto.CmdNetDone, proto.NetTestID{ID: st.ID}, 15*time.Second)
		}
	}
}

// netEnd is one end of a test.
type netEnd struct {
	id      int
	name    string
	nic     proto.NIC
	ip      string // of that adapter, when it is known
	gateway string
	beside  string // what runs there
}

// netEnd finds the adapter of a machine: the one with this address, or the one that
// it reaches us with.
func (s *Server) netEnd(st *State, id int, mac string) (e netEnd, err error) {
	e.id = id
	c := st.client(id)
	a := s.hub.get(id)
	if c == nil || a == nil {
		if c == nil {
			return e, errors.New("no such client")
		}
		return e, fmt.Errorf("%s is not connected", reportName(c))
	}
	var nics []proto.NIC
	main := ""
	if e.name = fmt.Sprintf("%d (%s)", c.ID, c.Name); id == hostID {
		e.name = "the server"
		s.host.mu.Lock()
		if s.host.inv != nil {
			nics = s.host.inv.NICs
		}
		s.host.mu.Unlock()
		main, e.ip, e.gateway = st.Settings.Interface, strings.Split(st.Settings.Address, "/")[0], st.Settings.Router
	} else {
		if a.mode != proto.ModeHypervisor && a.mode != proto.ModeStorage && a.mode != proto.ModeInventory {
			return e, fmt.Errorf("%s does not run our Linux", e.name)
		}
		if c.Inventory != nil {
			nics = c.Inventory.NICs
		}
		main, e.ip = c.BootMAC, a.ip
		if l := st.Settings.lanOf(a.ip); l != nil {
			e.gateway = l.router
		}
	}
	if mac == "" {
		mac = main
	}
	if !strings.EqualFold(mac, main) {
		e.ip = ""
	}
	i := slices.IndexFunc(nics, func(n proto.NIC) bool { return strings.EqualFold(n.MAC, mac) })
	if i < 0 {
		return e, fmt.Errorf("%s has no such network adapter", e.name)
	}
	e.nic = nics[i]
	a.mu.Lock()
	defer a.mu.Unlock()
	if x := a.status; x != nil {
		if n := x.Net; n != nil && n.Address != "" && strings.EqualFold(n.Adapter, mac) {
			e.ip, e.gateway = strings.Split(n.Address, "/")[0], n.Gateway
		}
		// What a machine said may be older than the end of its last test.
		if t := x.NetTest; t.Running() && !s.nettests.over(t.ID) {
			return e, fmt.Errorf("a network test is already running on %s", e.name)
		}
		var l []string
		if n := len(x.Running()); n == 1 {
			l = append(l, "a VM runs")
		} else if n > 1 {
			l = append(l, fmt.Sprintf("%d VMs run", n))
		}
		if x.Job.Running() {
			l = append(l, map[string]string{proto.JobBackup: "a backup", proto.JobRestore: "a restore", proto.JobScan: "a virus scan", proto.JobCopy: "a copy", proto.JobBackupTest: "the test of a backup"}[x.Job.Kind]+" runs")
			if strings.HasPrefix(l[len(l)-1], " ") {
				l[len(l)-1] = "a job runs"
			}
		}
		if x.SAN.Connected() > 0 {
			l = append(l, "other computers use its drives over iSCSI")
		}
		if len(l) > 0 {
			e.beside = strings.Join(l, " and ") + " on " + e.name
		}
	}
	return e, nil
}

// netVia is the router between two ends, or empty when they are in one network.
// Adapters without a known address count as in one: if they aren't, the far end
// doesn't answer, and the test says so.
func (s *Server) netVia(st *State, a, b netEnd) (string, error) {
	x, y := st.Settings.lanOf(a.ip), st.Settings.lanOf(b.ip)
	if a.ip == "" || b.ip == "" || x == nil && y == nil || x != nil && y != nil && x.prefix == y.prefix {
		return "", nil
	}
	if a.gateway == "" || b.gateway == "" {
		return "", fmt.Errorf("%s and %s are in different networks, and one of them has no router to reach the other", a.name, b.name)
	}
	return a.gateway, nil
}

// over says that a test is known, and not running anymore.
func (x *netTestStore) over(id string) bool {
	t := x.get(id)
	return t != nil && t.State != proto.JobRunning
}

var noteRE = regexp.MustCompile(`^[^\x00-\x1f]{0,200}$`)

func (s *Server) startNetTest(w http.ResponseWriter, r *http.Request) {
	id, found := s.pathClient(w, r)
	if !found {
		return
	}
	var in struct {
		proto.StartNetTest
		PeerID int    `json:"peer_id"`
		Peer   string `json:"peer_nic"`
		Note   string `json:"note"`
		Force  bool   `json:"force"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	bad := func(err error) { httpError(w, http.StatusBadRequest, err) }
	t := in.StartNetTest
	if err := t.Check(); err != nil {
		bad(err)
		return
	}
	if !noteRE.MatchString(in.Note) {
		bad(errors.New("a note is one line with at most 200 characters"))
		return
	}
	st := s.store.Get()
	a, err := s.netEnd(st, id, t.NIC)
	if err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	x := &NetTest{ID: randomHex(8), At: time.Now(), By: originOf(r.Context()).user, Client: id, Name: a.name, Note: in.Note, State: proto.JobRunning, Step: "Starting", Spec: &t}
	t.ID, t.Name, t.NIC, t.IP, t.PeerIP, t.Via, t.PeerMAC, t.Peer, t.Key = x.ID, a.name, a.nic.MAC, "", "", "", "", "", nil
	var warn []string
	if a.beside != "" {
		warn = append(warn, a.beside)
	}
	var b netEnd
	if t.TwoEnds() {
		if in.PeerID == id {
			bad(errors.New("choose another machine as the far end"))
			return
		}
		if b, err = s.netEnd(st, in.PeerID, in.Peer); err == nil {
			t.Via, err = s.netVia(st, a, b)
		}
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		if b.beside != "" {
			warn = append(warn, b.beside)
		}
		t.PeerMAC, t.Peer, t.Key = b.nic.MAC, b.name, make([]byte, 32)
		rand.Read(t.Key)
		if t.Via != "" {
			t.IP, t.PeerIP = a.ip, b.ip
		}
		x.Peer, x.PeerName = b.id, b.name
	}
	x.Beside = strings.Join(warn, ", ")
	if x.Beside != "" && !in.Force && t.Kind != proto.NetPath && t.Kind != proto.NetLoop {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]any{"error": x.Beside, "force": true})
		return
	}
	// The key is for these two only, and only as long as the test runs.
	clean := t
	clean.Key = nil
	x.Spec = &clean
	s.nettests.put(x, true)
	ctx, task := s.events.begin(apart(r.Context()), id, upperFirst(x.title()))
	task.follow("net:" + x.ID)
	fail := func(err error) {
		y := *x
		y.State, y.Error = proto.JobFailed, err.Error()
		s.nettests.put(&y, true)
		task.end(err)
		httpError(w, http.StatusConflict, err)
	}
	if x.Peer != 0 {
		far := t
		far.NIC, far.PeerMAC = b.nic.MAC, a.nic.MAC
		if err := s.send(ctx, b.id, proto.CmdNetAnswer, far, 20*time.Second); err != nil {
			fail(fmt.Errorf("%s: %w", b.name, err))
			return
		}
	}
	if err := s.send(ctx, id, proto.CmdNetTest, t, 20*time.Second); err != nil {
		if x.Peer != 0 {
			go s.send(s.ctx, b.id, proto.CmdNetStop, proto.NetTestID{ID: x.ID}, 15*time.Second)
		}
		fail(err)
		return
	}
	writeJSON(w, map[string]string{"id": x.ID})
}

func upperFirst(s string) string { return strings.ToUpper(s[:1]) + s[1:] }

func (s *Server) netTestRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("POST /api/clients/{id}/nettest", s.startNetTest)
	mux.HandleFunc("GET /api/nettests", func(w http.ResponseWriter, r *http.Request) {
		client, _ := strconv.Atoi(r.URL.Query().Get("client"))
		type short struct {
			NetTest
			Outcome string `json:"outcome,omitempty"`
			Text    string `json:"text,omitempty"`
		}
		l := []short{}
		for _, t := range s.nettests.list(client) {
			x := short{NetTest: *t}
			if t.Result != nil {
				x.Outcome, x.Text, x.Result = t.Result.State, t.Result.Text, nil
			}
			l = append(l, x)
		}
		writeJSON(w, l)
	})
	one := func(f func(w http.ResponseWriter, r *http.Request, t *NetTest)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			t := s.nettests.get(r.PathValue("test"))
			if t == nil {
				httpError(w, http.StatusNotFound, errors.New("there is no such network test"))
				return
			}
			f(w, r, t)
		}
	}
	mux.HandleFunc("GET /api/nettests/{test}", one(func(w http.ResponseWriter, _ *http.Request, t *NetTest) { writeJSON(w, t) }))
	mux.HandleFunc("PATCH /api/nettests/{test}", one(func(w http.ResponseWriter, r *http.Request, t *NetTest) {
		var in struct {
			Note string `json:"note"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		if !noteRE.MatchString(in.Note) {
			httpError(w, http.StatusBadRequest, errors.New("a note is one line with at most 200 characters"))
			return
		}
		x := *t
		x.Note = in.Note
		s.nettests.put(&x, true)
		writeJSON(w, ok)
	}))
	mux.HandleFunc("DELETE /api/nettests/{test}", one(func(w http.ResponseWriter, r *http.Request, t *NetTest) {
		if t.State == proto.JobRunning {
			httpError(w, http.StatusConflict, errors.New("this test runs. Stop it first"))
			return
		}
		s.nettests.mu.Lock()
		s.nettests.drop(t.ID)
		s.nettests.mu.Unlock()
		s.events.add(r.Context(), t.Client, "Delete the result of a network test", nil)
		writeJSON(w, ok)
	}))
	mux.HandleFunc("POST /api/nettests/{test}/glpi", one(func(w http.ResponseWriter, r *http.Request, t *NetTest) {
		names, err := s.netTestToGLPI(r.Context(), t)
		s.events.add(r.Context(), t.Client, "Send a network test to GLPI", err)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]any{"names": names})
	}))
	mux.HandleFunc("POST /api/nettests/{test}/stop", one(func(w http.ResponseWriter, r *http.Request, t *NetTest) {
		var err error
		if t.State == proto.JobRunning {
			err = s.send(r.Context(), t.Client, proto.CmdNetStop, proto.NetTestID{ID: t.ID}, 15*time.Second)
			if t.Peer != 0 { // it stops by itself too, when the other end is silent
				s.send(r.Context(), t.Peer, proto.CmdNetStop, proto.NetTestID{ID: t.ID}, 15*time.Second)
			}
		}
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, ok)
	}))
}

// netTestReport is a result on paper. The order follows the reports of testers such
// as EXFO's: the outcome, the setup, then each test.
func (s *Server) netTestReport(id string) (*Document, error) {
	t := s.nettests.get(id)
	if t == nil {
		return nil, errors.New("there is no such network test")
	}
	if t.State == proto.JobRunning || t.Result == nil {
		return nil, errors.New("this test has no result yet")
	}
	st := s.store.Get()
	d := &Document{Title: netTestNames[t.Spec.Kind], At: time.Now(), About: upperFirst(t.Name)}
	if t.PeerName != "" {
		d.About += " and " + t.PeerName
	}
	word := map[string]string{proto.JobPassed: "PASS", proto.JobFailed: "FAIL"}[t.Result.State]
	if t.State == proto.JobCanceled {
		word = "Stopped before the end"
	} else if t.State == proto.JobFailed {
		word = "Not finished: " + t.Error
	}
	d.Sections = append(d.Sections, DocSection{Facts: [][2]string{{"Result", cmp.Or(word, "Measured")}, {"In words", t.Result.Text}, {"Started", t.At.In(st.zone()).Format("2006-01-02 15:04")},
		{"Took", took(t.Seconds)}, {"Started by", t.By}, {"Note", t.Note}, {"Ran at the same time", t.Beside}}})
	d.Sections = append(d.Sections, DocSection{Title: "Setup", Facts: append(slices.Clone(t.Result.Facts), setupFacts(t.Spec)...)})
	for _, x := range t.Result.Tables {
		y := DocSection{Title: x.Title, Text: x.Text, Head: slices.Clone(x.Head), Empty: "Not measured."}
		judged := slices.ContainsFunc(x.Rows, func(r proto.NetRow) bool { return r.State != "" })
		if judged {
			y.Head = append(y.Head, "Result")
		}
		for _, r := range x.Rows {
			c := slices.Clone(r.Cells)
			if judged {
				c = append(c, map[string]string{proto.JobPassed: "Pass", proto.JobFailed: "Fail"}[r.State])
			}
			y.Rows = append(y.Rows, c)
		}
		d.Sections = append(d.Sections, y)
	}
	notes := slices.Clone(t.Result.Notes)
	if t.Spec.TwoEnds() {
		notes = append(notes, netTestBasis[t.Spec.Kind], "Delays are there and back, measured by the system's clock. The PCs and their adapters are part of what was measured.")
	}
	d.Sections = append(d.Sections, DocSection{Title: "Notes", Text: strings.Join(notes, "\n")})
	return d, nil
}

func took(seconds int64) string {
	if seconds < 120 {
		return fmt.Sprintf("%d s", seconds)
	}
	return lasted(time.Duration(seconds) * time.Second)
}

// netTestToGLPI attaches the report to the machines of a test, as far as GLPI has
// them. It returns their names.
func (s *Server) netTestToGLPI(ctx context.Context, t *NetTest) (names []string, err error) {
	d, err := s.netTestReport(t.ID)
	if err != nil {
		return nil, err
	}
	st := s.store.Get()
	err = s.withGLPI(ctx, func(c *glpi.Client) error {
		var ids []int
		for _, id := range []int{t.Client, t.Peer} {
			var hw proto.Hardware
			name := "the server"
			if id == hostID {
				hw = agent.LocalHardware(ctx)
			} else if x := st.client(id); x != nil {
				hw, name = x.hostHardware(), x.Name
			} else {
				continue
			}
			m, err := c.FindComputer(ctx, &hw)
			if err != nil {
				return err
			}
			if m != nil {
				ids, names = append(ids, m.ID), append(names, name)
			}
		}
		if len(ids) == 0 {
			return errors.New("GLPI has none of these machines yet. Send them to GLPI first, on their Hardware page")
		}
		pdf, err := s.reportPDF(ctx, d)
		if err != nil {
			return err
		}
		_, err = c.SendDocument(ctx, d.Title+", "+d.About, t.Note, d.fileName(st), pdf, ids)
		return err
	})
	return names, err
}

// netTestBasis says what a test is, and what it isn't.
var netTestBasis = map[string]string{
	proto.NetQuick: "This is a quick look at the network, not a test by a standard.",
	proto.NetRFC:   "This test is based on RFC 2544. It was made with two PCs and not with a certified tester.",
	proto.NetY1564: "This test is based on ITU-T Y.1564. It was made with two PCs and not with a certified tester.",
	proto.NetBERT:  "This test uses the bit patterns of ITU-T O.150. It was made with two PCs and not with a certified tester.",
}

func setupFacts(t *proto.StartNetTest) (l [][2]string) {
	if t.NIC != "" {
		l = append(l, [2]string{"Adapter", t.NIC})
	}
	if t.PeerMAC != "" {
		l = append(l, [2]string{"Adapter of the far end", t.PeerMAC})
	}
	if t.Via != "" {
		l = append(l, [2]string{"Through the router", t.Via})
	}
	if t.TwoEnds() {
		l = append(l, [2]string{"Directions", map[string]string{proto.WayEach: "one after the other", proto.WayBoth: "both at the same time", proto.WayOut: "only " + t.Name + " to " + t.Peer, proto.WayBack: "only " + t.Peer + " to " + t.Name}[t.Way]})
	}
	return l
}
