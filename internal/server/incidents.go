package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"math"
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

// Incident reports explain later what happened in a stretch of time. What was recorded
// is copied into the report when it is made, so it stays the same for good. Only the
// title and the explanation can be changed afterwards.

// Incident is a report. The list has only the first part of it.
type Incident struct {
	ID    string    `json:"id"`
	Title string    `json:"title"`
	From  time.Time `json:"from"`
	To    time.Time `json:"to"`
	Text  string    `json:"text"`  // what a person wrote
	Names bool      `json:"names"` // it has the names of people
	By    string    `json:"by"`
	At    time.Time `json:"at"`

	Facts   [][2]string     `json:"facts,omitempty"`
	Moments []Moment        `json:"moments,omitempty"`
	Values  []incidentValue `json:"values,omitempty"`
	Bands   [][2]int64      `json:"bands,omitempty"`   // the power cuts, for the charts
	Clients []int           `json:"clients,omitempty"` // that were affected
	Left    int             `json:"left,omitempty"`    // moments that were too many
}

type incidentValue struct {
	Reading
	Points []Point `json:"points"`
}

const (
	maxIncidents    = 500
	incidentMoments = 2000
	incidentLength  = 31 * 24 * time.Hour
	incidentPrefix  = "incident-"
)

var incidentRE = regexp.MustCompile(`^[0-9a-f]{12}$`)

type incidentStore struct {
	mu  sync.Mutex
	dir string
	l   []*Incident // without what they hold, the newest first
}

func (n *incidentStore) file(id string) string { return filepath.Join(n.dir, id+".json") }

func (n *incidentStore) brief(x *Incident) *Incident {
	return &Incident{ID: x.ID, Title: x.Title, From: x.From, To: x.To, Text: x.Text, Names: x.Names, By: x.By, At: x.At}
}

func (n *incidentStore) load(dir string) {
	n.dir = dir
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, f := range files {
		x := &Incident{}
		if b, err := os.ReadFile(f); err != nil || json.Unmarshal(b, x) != nil || !incidentRE.MatchString(x.ID) {
			log.Print("incident reports: can't read ", filepath.Base(f))
			continue
		}
		n.l = append(n.l, n.brief(x))
	}
	slices.SortFunc(n.l, func(a, b *Incident) int { return b.At.Compare(a.At) })
}

func (n *incidentStore) list() []*Incident {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]*Incident{}, n.l...)
}

func (n *incidentStore) get(id string) (*Incident, error) {
	if incidentRE.MatchString(id) {
		x := &Incident{}
		if b, err := os.ReadFile(n.file(id)); err == nil && json.Unmarshal(b, x) == nil {
			return x, nil
		}
	}
	return nil, errors.New("there is no such incident report")
}

func (n *incidentStore) put(x *Incident) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	i := slices.IndexFunc(n.l, func(y *Incident) bool { return y.ID == x.ID })
	if i < 0 && len(n.l) >= maxIncidents {
		return fmt.Errorf("up to %d incident reports are kept. Delete one first", maxIncidents)
	}
	b, err := json.Marshal(x)
	if err == nil {
		err = os.MkdirAll(n.dir, 0o700)
	}
	if err == nil {
		err = writeAtomic(n.file(x.ID), b, 0o600)
	}
	if err != nil {
		return err
	}
	if i >= 0 {
		n.l[i] = n.brief(x)
	} else {
		n.l = append([]*Incident{n.brief(x)}, n.l...)
	}
	return nil
}

func (n *incidentStore) drop(id string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !slices.ContainsFunc(n.l, func(y *Incident) bool { return y.ID == id }) {
		return errors.New("there is no such incident report")
	}
	if err := os.Remove(n.file(id)); err != nil {
		return err
	}
	n.l = slices.DeleteFunc(n.l, func(y *Incident) bool { return y.ID == id })
	return nil
}

// ---- making one ----

func (x *Incident) check() error {
	x.Title, x.Text = strings.Join(strings.Fields(x.Title), " "), strings.TrimSpace(x.Text)
	switch {
	case x.Title == "" || len(x.Title) > 200:
		return errors.New("enter a title of up to 200 characters")
	case len(x.Text) > 20000:
		return errors.New("the explanation is too long")
	case x.From.IsZero() || !x.From.Before(x.To):
		return errors.New("the end must be after the beginning")
	case x.To.Sub(x.From) > incidentLength:
		return errors.New("an incident report can be about up to 31 days")
	}
	return nil
}

// fill copies what was recorded. tasks says whether the task list belongs to it too.
func (s *Server) fill(ctx context.Context, x *Incident, tasks bool) {
	st := s.store.Get()
	if now := time.Now(); x.To.After(now) {
		x.To = now
	}
	x.Moments = s.moments(x.From, x.To, tasks)
	if n := len(x.Moments) - incidentMoments; n > 0 {
		// Tasks and PCs go first.
		for _, k := range []string{MomentTask, MomentPresence, MomentPC} {
			x.Moments = slices.DeleteFunc(x.Moments, func(m Moment) bool {
				if n > 0 && m.Kind == k && m.Level == "" {
					n--
					x.Left++
					return true
				}
				return false
			})
		}
		if n > 0 {
			x.Left += n
			x.Moments = x.Moments[:incidentMoments]
		}
	}
	for i := range x.Moments {
		if m := &x.Moments[i]; !x.Names {
			m.Person, m.Forget = "", time.Time{}
			if m.By != userSystem {
				m.By = ""
			}
		}
	}

	names := s.readings.names()
	for _, r := range s.readings.latest() {
		names[r.Key] = r
	}
	keys := make([]string, 0, len(names))
	for k := range names {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if len(keys) > 0 {
		for k, l := range s.historyOf(ctx, keys, x.From, x.To) {
			if len(l) > 0 {
				x.Values = append(x.Values, incidentValue{names[k], thin(l, 300)})
			}
		}
	}
	slices.SortFunc(x.Values, func(a, b incidentValue) int {
		return cmp.Or(strings.Compare(sourceOf(a.Key), sourceOf(b.Key)), strings.Compare(a.Key, b.Key))
	})
	x.summarize(st)
}

// summarize says in words what the entries and values mean.
func (x *Incident) summarize(st *State) {
	zone := st.zone()
	clock := func(t time.Time) string {
		if x.From.In(zone).Format("20060102") == x.To.In(zone).Format("20060102") {
			return t.In(zone).Format("15:04:05")
		}
		return t.In(zone).Format("2006-01-02 15:04:05")
	}
	add := func(name, text string) { x.Facts = append(x.Facts, [2]string{name, text}) }

	// Power cuts, as the UPSs saw them. Those that overlap are the same one.
	type cut struct {
		from, to time.Time
		l        []Moment
	}
	var cuts []*cut
	for _, m := range x.Moments {
		if m.Kind != MomentPower || !strings.HasSuffix(m.Key, "/battery") {
			continue
		}
		end := m.End
		if m.lasts() {
			end = x.To
		}
		x.Bands = append(x.Bands, [2]int64{m.Time.UnixMilli(), end.UnixMilli()})
		if n := len(cuts); n > 0 && m.Time.Before(cuts[n-1].to.Add(5*time.Second)) {
			c := cuts[n-1]
			c.l, c.to = append(c.l, m), latestOf(c.to, end)
			continue
		}
		cuts = append(cuts, &cut{m.Time, end, []Moment{m}})
	}
	upsOf := func(m Moment) *UPS { return st.ups(strings.TrimPrefix(m.Source, "ups:")) }
	for i, c := range cuts {
		name := "Power cut"
		if len(cuts) > 1 {
			name = fmt.Sprintf("Power cut %d", i+1)
		}
		var said, circuits []string
		for _, m := range c.l {
			who := "A UPS that was removed"
			if u := upsOf(m); u != nil {
				if who = u.Name; u.Circuit != "" {
					who += " (circuit " + u.Circuit + ")"
					if !slices.Contains(circuits, u.Circuit) {
						circuits = append(circuits, u.Circuit)
					}
				}
			}
			if m.lasts() {
				said = append(said, fmt.Sprintf("%s: from %s, not over at the end of this report", who, clock(m.Time)))
			} else {
				said = append(said, fmt.Sprintf("%s: from %s to %s, %s", who, clock(m.Time), clock(m.End), spell(m.End.Sub(m.Time))))
			}
		}
		add(name, strings.Join(said, "\n"))

		// Was it the whole supply? A UPS that had power says no.
		var fine []string
		for _, v := range x.Values {
			if !strings.HasPrefix(v.Key, "ups:") || !strings.HasSuffix(v.Key, "/input.voltage") || slices.ContainsFunc(c.l, func(m Moment) bool { return m.Source == sourceOf(v.Key) }) {
				continue
			}
			lo, n := math.Inf(1), 0
			for _, p := range v.Points {
				if p.T >= c.from.Add(-time.Minute).UnixMilli() && p.T <= c.to.UnixMilli() {
					lo, n = min(lo, p.Min), n+1
				}
			}
			if n > 0 && lo > 50 {
				who := v.Name
				if u := st.ups(strings.TrimPrefix(sourceOf(v.Key), "ups:")); u != nil {
					if who = u.Name; u.Circuit != "" {
						who += " (circuit " + u.Circuit + ")"
					}
				}
				fine = append(fine, who)
			}
		}
		t := ""
		switch {
		case len(fine) > 0:
			t = strings.Join(fine, " and ") + " had power in the meantime. So only a part of the building was affected, and a fuse, a plug or a cable is the likely cause."
		case len(circuits) > 1:
			t = fmt.Sprintf("%d UPSs on %d different circuits saw it. That points to the supply of the whole building and not to a single fuse, plug or cable.", len(c.l), len(circuits))
		case len(c.l) > 1:
			t = fmt.Sprintf("%d UPSs saw it, but they are not known to be on different circuits. A common fuse is possible too.", len(c.l))
		default:
			t = "Only one UPS saw it. It proves that its own outlet had no usable power. It can't tell an interruption by the power provider from a fuse or a pulled plug."
		}
		add(name+", how sure", t)
		if low := x.lowest(c.from, c.to); low != "" {
			add(name+", supply", low)
		}
		// PCs that went off in it.
		var off []string
		for _, m := range x.Moments {
			if m.Kind == MomentPC && strings.HasPrefix(m.Key, "off:") && m.Time.After(c.from.Add(-10*time.Second)) && m.Time.Before(c.to.Add(time.Minute)) {
				if n := cmp.Or(m.Node, "Client "+strconv.Itoa(m.Client)); !slices.Contains(off, n) {
					off = append(off, n)
				}
				if !slices.Contains(x.Clients, m.Client) {
					x.Clients = append(x.Clients, m.Client)
				}
			}
		}
		if len(off) > 0 {
			add(name+", PCs that went off", strings.Join(off, ", "))
		} else {
			add(name+", PCs that went off", "None that was connected")
		}
	}
	if len(cuts) == 0 {
		if slices.ContainsFunc(x.Values, func(v incidentValue) bool { return strings.HasSuffix(v.Key, "/input.voltage") }) {
			add("Power", "No UPS ran on its battery.")
		} else {
			add("Power", "No UPS was read in this time, so nothing is known about the power.")
		}
	}
	// The rest in words.
	count := func(kind, name string) {
		var l []string
		for _, m := range x.Moments {
			if m.Kind == kind && (m.Level == levelBad || m.Level == levelWarn) && len(l) < 20 {
				t := clock(m.Time) + "  " + m.Text
				if m.Node != "" {
					t += " (" + m.Node + ")"
				}
				if !m.End.IsZero() && m.End.After(m.Time) {
					t += ", " + spell(m.End.Sub(m.Time))
				}
				l = append(l, t)
			}
		}
		if len(l) > 0 {
			add(name, strings.Join(l, "\n"))
		}
	}
	count(MomentServer, "This server")
	count(MomentSmoke, "Smoke, gas and water")
	count(MomentClimate, "Measured values")
	count(MomentDoor, "Doors and windows")
	count(MomentAlert, "Other problems")
	for _, m := range x.Moments {
		if m.Level != "" && m.Client > 0 && m.Kind != MomentTask && !slices.Contains(x.Clients, m.Client) {
			x.Clients = append(x.Clients, m.Client)
		}
	}
	unsure := slices.ContainsFunc(x.Moments, func(m Moment) bool { return m.Unsure && m.Task == "" })
	if unsure {
		add("Clock", "In a part of this time, no time server had set the clock of this server. Compare the times with another clock before you rely on them.")
	} else {
		add("Clock", "The clock of this server was set by a time server.")
	}
	add("Time zone", zone.String())
}

// lowest says how low the supply went at each UPS.
func (x *Incident) lowest(from, to time.Time) string {
	var l []string
	for _, v := range x.Values {
		if !strings.HasPrefix(v.Key, "ups:") || !strings.HasSuffix(v.Key, "/input.voltage") {
			continue
		}
		lo, n := math.Inf(1), 0
		for _, before := range []time.Duration{10 * time.Second, coarsePoint} { // one for 5 minutes can begin that much earlier
			for _, p := range v.Points {
				if p.T >= from.Add(-before).UnixMilli() && p.T <= to.Add(10*time.Second).UnixMilli() {
					lo, n = min(lo, p.Min), n+1
				}
			}
			if n > 0 {
				break
			}
		}
		if n > 0 {
			l = append(l, fmt.Sprintf("Lowest voltage at %s: %s", strings.TrimSuffix(v.Name, " (supply)"), v.shown(lo)))
		}
	}
	return strings.Join(l, "\n")
}

// ---- the document ----

var kindWords = map[string]string{MomentPower: "Power", MomentClimate: "Measured value", MomentSmoke: "Smoke, gas, water", MomentDoor: "Door", MomentPresence: "People", MomentPC: "PC", MomentServer: "Server", MomentAlert: "Problem", MomentNote: "Note", MomentTask: "Task"}

// document makes the report that is printed.
func (x *Incident) document(st *State) *Document {
	zone := st.zone()
	d := &Document{Title: "Incident report", About: x.Title, At: x.At}
	d.Sections = append(d.Sections, DocSection{Facts: [][2]string{{"Period", x.From.In(zone).Format("2006-01-02 15:04") + " to " + x.To.In(zone).Format("2006-01-02 15:04 MST")}, {"Written by", x.By}}})
	if x.Text != "" {
		d.Sections = append(d.Sections, DocSection{Title: "Explanation", Text: x.Text})
	}
	d.Sections = append(d.Sections, DocSection{Title: "What was recorded", Facts: x.Facts})
	for i, v := range x.Values {
		if c := x.chart(v, zone); c != "" {
			y := DocSection{Chart: c, ChartTitle: v.title()}
			if i == 0 {
				y.Title = "Measured values"
				if len(x.Bands) > 0 {
					y.Text = "The gray areas are the times on battery."
				}
			}
			d.Sections = append(d.Sections, y)
		}
	}
	t := DocSection{Title: "Lowest and highest values", Head: []string{"Value", "Lowest", "Average", "Highest"}, Empty: "Nothing was measured in this time."}
	for _, v := range x.Values {
		lo, hi, sum := math.Inf(1), math.Inf(-1), 0.0
		for _, p := range v.Points {
			lo, hi, sum = min(lo, p.Min), max(hi, p.Max), sum+p.Avg
		}
		avg := v.shown(sum / float64(len(v.Points)))
		if yesNo(v.Reading) {
			avg = ""
		}
		t.Rows = append(t.Rows, []string{v.title(), v.shown(lo), avg, v.shown(hi)})
	}
	d.Sections = append(d.Sections, t)
	l := DocSection{Title: "Timeline", Head: []string{"Time", "Kind", "What happened"}, Empty: "Nothing was recorded in this time."}
	if x.Left > 0 {
		l.Text = plural(x.Left, "less important entry") + " left out, because there were too many."
		if x.Left > 1 {
			l.Text = fmt.Sprintf("%d less important entries were left out, because there were too many.", x.Left)
		}
	}
	for _, m := range x.Moments {
		when := m.Time.In(zone).Format("2006-01-02\n15:04:05")
		if m.Unsure {
			when += "\nclock not set"
		}
		what := m.Text
		if where := cmp.Or(m.Node, m.Room); where != "" {
			what += " (" + where + ")"
		}
		switch {
		case m.lasts():
			what += "\nNot over when this report was made"
		case m.End.Sub(m.Time) >= time.Second:
			what += "\nLasted " + spell(m.End.Sub(m.Time))
		}
		if m.Detail != "" {
			what += "\n" + m.Detail
		}
		if m.Person != "" {
			what += "\nPerson: " + m.Person
		}
		if m.By != "" && m.By != userSystem {
			what += "\nBy: " + m.By
		}
		l.Rows = append(l.Rows, []string{when, kindWords[m.Kind], what})
	}
	d.Sections = append(d.Sections, l, DocSection{Title: "About these data", Text: "This server recorded the entries and values by itself, except for the explanation and the notes. They were copied into this report when it was made, and can't be changed on the pages of this server afterwards. Voltages come from the UPS, which is not a calibrated meter."})
	return d
}

// chart draws one value over the time of the report, for paper: one dark line, a light
// band from the lowest to the highest value, and gray areas for the times on battery.
func (x *Incident) chart(v incidentValue, zone *time.Location) template.HTML {
	if len(v.Points) < 3 || yesNo(v.Reading) {
		return ""
	}
	const W, H, L, R, T, B = 680.0, 120.0, 58.0, 8.0, 8.0, 20.0
	lo, hi := math.Inf(1), math.Inf(-1)
	for _, p := range v.Points {
		lo, hi = min(lo, p.Min), max(hi, p.Max)
	}
	if v.Unit == "%" {
		lo, hi = 0, 100
	} else if v.What == "voltage" && hi > 50 || v.What == "power" || v.What == "runtime" {
		lo = min(lo, 0)
	}
	step := niceStep((hi - lo) / 3)
	lo, hi = math.Floor(lo/step)*step, math.Ceil(hi/step)*step
	if hi == lo {
		lo, hi = lo-step, hi+step
	}
	a, b := float64(x.From.UnixMilli()), float64(x.To.UnixMilli())
	px := func(t int64) float64 { return L + (min(max(float64(t), a), b)-a)/(b-a)*(W-L-R) }
	py := func(y float64) float64 { return T + (hi-y)/(hi-lo)*(H-T-B) }
	var o strings.Builder
	fmt.Fprintf(&o, `<svg viewBox="0 0 %g %g" role="img" aria-label="%s">`, W, H, template.HTMLEscapeString(v.title()))
	for _, z := range x.Bands {
		if z[1] < int64(a) || z[0] > int64(b) {
			continue
		}
		fmt.Fprintf(&o, `<rect x="%.1f" y="%g" width="%.1f" height="%g" fill="#d9d9d6"/>`, px(z[0]), T, max(px(z[1])-px(z[0]), 1), H-T-B)
	}
	for y := lo; y <= hi+step/2; y += step {
		fmt.Fprintf(&o, `<line x1="%g" x2="%g" y1="%.1f" y2="%.1f" stroke="#c3c2b7" stroke-width=".6"/><text x="%g" y="%.1f" text-anchor="end">%s</text>`, L, W-R, py(y), py(y), L-5, py(y)+3, template.HTMLEscapeString(v.shown(math.Round(y*1e6)/1e6)))
	}
	format := "15:04"
	if x.To.Sub(x.From) < 10*time.Minute {
		format = "15:04:05"
	} else if x.To.Sub(x.From) > 36*time.Hour {
		format = "Jan 2, 15:04"
	}
	for i := range 5 {
		t := int64(a + (b-a)*float64(i)/4)
		anchor := "middle"
		if i == 0 {
			anchor = "start"
		} else if i == 4 {
			anchor = "end"
		}
		fmt.Fprintf(&o, `<text x="%.1f" y="%g" text-anchor="%s">%s</text>`, px(t), H-5, anchor, time.UnixMilli(t).In(zone).Format(format))
	}
	// Where nothing was measured for a while the line has a gap.
	var gaps []int64
	for i := 1; i < len(v.Points); i++ {
		gaps = append(gaps, v.Points[i].T-v.Points[i-1].T)
	}
	slices.Sort(gaps)
	gap := max(3*gaps[len(gaps)/2], 2*coarsePoint.Milliseconds()+1000)
	for i := 0; i < len(v.Points); {
		j := i + 1
		for j < len(v.Points) && v.Points[j].T-v.Points[j-1].T <= gap {
			j++
		}
		part := v.Points[i:j]
		i = j
		var line, up, down strings.Builder
		for k, p := range part {
			c := "L"
			if k == 0 {
				c = "M"
			}
			fmt.Fprintf(&line, "%s%.1f %.1f", c, px(p.T), py(p.Avg))
			fmt.Fprintf(&up, "%s%.1f %.1f", c, px(p.T), py(p.Max))
		}
		for _, p := range slices.Backward(part) {
			fmt.Fprintf(&down, "L%.1f %.1f", px(p.T), py(p.Min))
		}
		fmt.Fprintf(&o, `<path d="%s%sZ" fill="#2a78d6" fill-opacity=".25"/><path d="%s" fill="none" stroke="#2a78d6" stroke-width="1.6" stroke-linejoin="round" stroke-linecap="round"/>`, up.String(), down.String(), line.String())
	}
	o.WriteString("</svg>")
	return template.HTML(o.String())
}

// niceStep rounds up to 1, 2 or 5 with zeros.
func niceStep(v float64) float64 {
	if v <= 0 {
		return 1
	}
	unit := math.Pow(10, math.Floor(math.Log10(v)))
	for _, m := range []float64{1, 2, 5, 10} {
		if v <= m*unit*1.0001 {
			return m * unit
		}
	}
	return 10 * unit
}

// ---- routes ----

func (s *Server) incidentRoutes(mux *http.ServeMux) {
	// The names of people are for administrators.
	read := func(w http.ResponseWriter, r *http.Request) *Incident {
		x, err := s.incidents.get(r.PathValue("id"))
		if err != nil {
			httpError(w, http.StatusNotFound, err)
			return nil
		}
		if x.Names && s.auth.account(r).ReadOnly {
			httpError(w, http.StatusForbidden, errors.New("this report has the names of people, so only administrators can open it"))
			return nil
		}
		return x
	}
	mux.HandleFunc("GET /api/incidents", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, s.incidents.list()) })
	mux.HandleFunc("GET /api/incidents/{id}", func(w http.ResponseWriter, r *http.Request) {
		if x := read(w, r); x != nil {
			writeJSON(w, x)
		}
	})
	mux.HandleFunc("POST /api/incidents", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Title string    `json:"title"`
			From  time.Time `json:"from"`
			To    time.Time `json:"to"`
			Text  string    `json:"text"`
			Names bool      `json:"names"`
			Tasks bool      `json:"tasks"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		x := &Incident{ID: randomHex(6), Title: in.Title, From: in.From.UTC(), To: in.To.UTC(), Text: in.Text, Names: in.Names, By: s.userOf(r), At: time.Now()}
		err := x.check()
		if err == nil && x.From.After(time.Now()) {
			err = errors.New("that time has not come yet")
		}
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		s.fill(r.Context(), x, in.Tasks)
		err = s.incidents.put(x)
		s.events.add(r.Context(), 0, "Incident report "+x.Title+" made", err)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]string{"id": x.ID})
	})
	mux.HandleFunc("PUT /api/incidents/{id}", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Title string `json:"title"`
			Text  string `json:"text"`
		}
		x := read(w, r)
		if x == nil || !readJSON(w, r, &in) {
			return
		}
		x.Title, x.Text = in.Title, in.Text
		if err := x.check(); err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		err := s.incidents.put(x)
		s.events.add(r.Context(), 0, "Incident report "+x.Title+" changed", err)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("DELETE /api/incidents/{id}", func(w http.ResponseWriter, r *http.Request) {
		x := read(w, r)
		if x == nil {
			return
		}
		err := s.incidents.drop(x.ID)
		s.events.add(r.Context(), 0, "Incident report "+x.Title+" deleted", err)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /api/incidents/{id}/glpi", func(w http.ResponseWriter, r *http.Request) {
		x := read(w, r)
		if x == nil {
			return
		}
		names, err := s.incidentToGLPI(r.Context(), x)
		s.events.add(r.Context(), 0, "Send incident report "+x.Title+" to GLPI", err)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]any{"computers": names})
	})
}

// incidentToGLPI sends the report as a document, linked to the PCs that were affected
// as far as GLPI has them.
func (s *Server) incidentToGLPI(ctx context.Context, x *Incident) ([]string, error) {
	st, names := s.store.Get(), []string{}
	d := x.document(st)
	pdf, err := s.reportPDF(ctx, d)
	if err != nil {
		return nil, err
	}
	err = s.withGLPI(ctx, func(c *glpi.Client) error {
		var ids []int
		add := func(hw *proto.Hardware, name string) error {
			m, err := c.FindComputer(ctx, hw)
			if m != nil && err == nil && !slices.Contains(ids, m.ID) {
				ids, names = append(ids, m.ID), append(names, name)
			}
			return err
		}
		if slices.ContainsFunc(x.Moments, func(m Moment) bool { return m.Kind == MomentServer && m.Level != "" }) {
			hw := agent.LocalHardware(ctx)
			if err := add(&hw, "the server"); err != nil {
				return err
			}
		}
		for _, id := range x.Clients {
			if k := st.client(id); k != nil && k.Inventory != nil {
				hw := k.hostHardware()
				if err := add(&hw, k.Name); err != nil {
					return err
				}
			}
		}
		_, err := c.SendDocument(ctx, d.Title+", "+x.Title, clip(x.Text, 2000), d.fileName(st), pdf, ids)
		return err
	})
	return names, err
}
