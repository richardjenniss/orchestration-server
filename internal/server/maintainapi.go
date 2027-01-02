package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/label"
)

// The addresses of the maintenance. Technicians can use some of them, see technicianRE.

// equipmentView is a piece of equipment with the last values of its forms.
type equipmentView struct {
	*Equipment
	Place   string         `json:"place"`
	Level   string         `json:"level"` // the worst of its routines
	Found   []string       `json:"found"`
	Last    time.Time      `json:"last,omitzero"`
	Hours   *float64       `json:"hours,omitempty"`
	Values  []valueView    `json:"values"`
	Weakest []weakestView  `json:"weakest"`
	Entries int            `json:"entries"`
	Cells   map[string]any `json:"cells,omitempty"` // the last measured batteries, by string
}

type valueView struct {
	LogValue
	Routine string    `json:"routine"`
	At      time.Time `json:"at"`
	By      string    `json:"by"`
}

// weakestView is the battery of a string that lost the most.
type weakestView struct {
	String  string  `json:"string"`
	N       int     `json:"n"`
	Percent float64 `json:"percent"`
	Level   string  `json:"level"`
}

type routineView struct {
	*Routine
	State     string   `json:"state"` // off, manual, planned, open, late
	HoursLeft *float64 `json:"hoursLeft,omitempty"`
}

func (s *Server) maintenanceView() map[string]any {
	st := s.store.Get()
	today := time.Now().In(st.zone()).Format(dayForm)
	equipment, routines := []equipmentView{}, []routineView{}
	hours := map[string]*float64{}
	for _, e := range st.Equipment {
		v := equipmentView{Equipment: e, Place: st.roomName(e.Room), Values: []valueView{}, Weakest: []weakestView{}, Found: []string{}}
		log := s.maint.log.of(e.ID)
		v.Entries, v.Hours = len(log), runningHours(log, st, e.ID)
		hours[e.ID] = v.Hours
		seen := map[string]bool{}
		for _, x := range slices.Backward(log) {
			if v.Last.IsZero() {
				v.Last = x.At
			}
			for _, y := range x.Values {
				if k := x.Routine + "/" + y.Field; !seen[k] {
					seen[k] = true
					v.Values = append(v.Values, valueView{y, x.Routine, x.At, x.By})
				}
			}
			for _, y := range x.Strings {
				if seen["string/"+y.ID] || e.batteries(y.ID) == nil {
					continue
				}
				seen["string/"+y.ID] = true
				var w *weakestView
				for _, c := range y.Cells {
					// A battery that was replaced since then is not weak any more.
					if c.Percent != nil && (w == nil || *c.Percent < w.Percent) && !e.batteries(y.ID).Replaced[c.N].After(x.At) {
						w = &weakestView{e.batteries(y.ID).Name, c.N, *c.Percent, c.Level}
					}
				}
				if w != nil {
					v.Weakest = append(v.Weakest, *w)
				}
			}
		}
		for _, r := range st.Routines {
			if r.Equipment != e.ID || r.LastLevel == "" {
				continue
			}
			if v.Level != levelBad {
				v.Level = r.LastLevel
			}
			for _, x := range slices.Backward(log) {
				if x.Routine == r.ID {
					v.Found = append(v.Found, x.Found...)
					break
				}
			}
		}
		equipment = append(equipment, v)
	}
	for _, r := range st.Routines {
		v := routineView{Routine: r, State: "planned"}
		switch {
		case r.Off:
			v.State = "off"
		case r.Job != nil && daysBetween(r.Job.Due, today) > 0:
			v.State = "late"
		case r.Job != nil:
			v.State = "open"
		case r.Every == 0 && r.Hours == 0:
			v.State = "manual"
		}
		if left, ok := r.hoursLeft(hours[r.Equipment]); ok {
			v.HoursLeft = &left
		}
		routines = append(routines, v)
	}
	type named struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	rooms, upss := []named{}, []named{}
	for _, r := range st.Rooms {
		rooms = append(rooms, named{r.ID, r.Name})
	}
	for _, u := range st.UPS {
		upss = append(upss, named{u.ID, u.Name})
	}
	waiting := ""
	for _, x := range st.LogTodo {
		waiting = cmp.Or(waiting, x.Error)
	}
	return map[string]any{"equipment": equipment, "routines": routines, "rooms": rooms, "ups": upss, "glpi": st.GLPI != nil, "today": today, "waiting": waiting, "ready": readyRoutines}
}

// entryIn is a form as it comes from the browser.
type entryIn struct {
	ID        string      `json:"id"`
	Equipment string      `json:"equipment"`
	Routine   string      `json:"routine"`
	At        time.Time   `json:"at"`
	By        string      `json:"by"`
	Note      string      `json:"note"`
	Why       string      `json:"why"`
	Values    []valueIn   `json:"values"`
	Strings   []LogString `json:"strings"`
	Cells     []int       `json:"cells"`
	Model     string      `json:"model"`
}

type valueIn struct {
	Field  string   `json:"field"`
	Number *float64 `json:"number"`
	Text   string   `json:"text"`
}

// person is who did the work. Whoever has an account can't be somebody else.
func (s *Server) person(r *http.Request, name string) (who, account string, err error) {
	a := s.auth.account(r)
	if a.User != "" {
		return cmp.Or(a.Name, a.User), a.User, nil
	}
	if name, err = cleanName("person who did it", name); err != nil {
		return "", "", errors.New("enter your name, because every entry has one")
	}
	return name, "", nil
}

func (in *entryIn) entry() *LogEntry {
	x := &LogEntry{ID: in.ID, Equipment: in.Equipment, Routine: in.Routine, At: in.At, Note: in.Note, Strings: in.Strings}
	for _, v := range in.Values {
		x.Values = append(x.Values, LogValue{Field: v.Field, Number: v.Number, Text: v.Text})
	}
	return x
}

func (s *Server) maintenanceRoutes(mux *http.ServeMux) {
	s.logPictureRoutes(mux)
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("GET /api/maintenance", func(w http.ResponseWriter, r *http.Request) {
		v, a := s.maintenanceView(), s.auth.account(r)
		v["may"] = map[string]bool{"edit": !a.ReadOnly && !a.Technician, "fill": !a.ReadOnly || a.Technician}
		v["name"], v["account"] = cmp.Or(a.Name, a.User), a.User
		writeJSON(w, v)
	})
	mux.HandleFunc("GET /api/maintenance/equipment/{id}/entries", func(w http.ResponseWriter, r *http.Request) {
		l := s.maint.log.of(r.PathValue("id"))
		slices.Reverse(l)
		if l == nil {
			l = []*LogEntry{}
		}
		writeJSON(w, l)
	})
	mux.HandleFunc("GET /api/maintenance/equipment/{id}/csv", func(w http.ResponseWriter, r *http.Request) {
		st := s.store.Get()
		e := st.equipment(r.PathValue("id"))
		if e == nil {
			httpError(w, http.StatusNotFound, errEquipment)
			return
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="logbook-%s.csv"`, e.ID))
		w.Write(logCSV(e, s.maint.log.of(e.ID), st.zone()))
	})
	mux.HandleFunc("POST /api/maintenance/entries", func(w http.ResponseWriter, r *http.Request) {
		var in entryIn
		if !readJSON(w, r, &in) {
			return
		}
		x := in.entry()
		if x.Routine == "" {
			x.Kind = EntryNote
		}
		var err error
		if x.By, x.Account, err = s.person(r, in.By); err == nil {
			x, err = s.saveEntry(r.Context(), x)
		}
		s.answerEntry(w, r, "Fill in the maintenance form", x, err)
	})
	mux.HandleFunc("PUT /api/maintenance/entries/{id}", func(w http.ResponseWriter, r *http.Request) {
		var in entryIn
		if !readJSON(w, r, &in) {
			return
		}
		old := s.maint.log.get(r.PathValue("id"))
		if old == nil {
			httpError(w, http.StatusNotFound, errors.New("that entry does not exist"))
			return
		}
		x := in.entry()
		x.ID = old.ID
		who, user, err := s.person(r, in.By)
		if a := s.auth.account(r); err == nil && a.Technician && old.Account != user {
			err = errors.New("you can only correct what you entered yourself. An administrator can correct the others")
		}
		if err == nil {
			x, err = s.correct(x, in.Why, who)
		}
		s.answerEntry(w, r, "Correct the maintenance form", x, err)
	})
	mux.HandleFunc("POST /api/maintenance/equipment/{id}/strings/{string}/replace", func(w http.ResponseWriter, r *http.Request) {
		var in entryIn
		if !readJSON(w, r, &in) {
			return
		}
		in.Equipment = r.PathValue("id")
		x := in.entry()
		var err error
		if x.By, x.Account, err = s.person(r, in.By); err == nil {
			x, err = s.replaceBatteries(r.Context(), x, r.PathValue("string"), in.Cells, in.Model)
		}
		s.answerEntry(w, r, "Batteries replaced", x, err)
	})

	putEquipment := func(w http.ResponseWriter, r *http.Request) {
		in := &Equipment{}
		if !readJSON(w, r, in) {
			return
		}
		in.ID = r.PathValue("id")
		if s.save(w, func(st *State) error { return st.putEquipment(in) }) {
			s.events.add(r.Context(), 0, "Equipment "+in.Name+" saved", nil)
			writeJSON(w, map[string]string{"id": in.ID})
		}
	}
	mux.HandleFunc("POST /api/maintenance/equipment", putEquipment)
	mux.HandleFunc("PUT /api/maintenance/equipment/{id}", putEquipment)
	mux.HandleFunc("DELETE /api/maintenance/equipment/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, name := r.PathValue("id"), ""
		var gone []*Routine
		kept := len(s.maint.log.of(id)) > 0
		if !s.save(w, func(st *State) error {
			e := st.equipment(id)
			if e == nil || e.Gone {
				return errEquipment
			}
			name, gone = e.Name, nil
			for _, x := range st.Routines {
				if x.Equipment == id {
					gone = append(gone, x)
				}
			}
			for _, x := range gone {
				st.dropRoutine(x)
			}
			if kept {
				e.Gone = true
			} else {
				st.Equipment = slices.DeleteFunc(st.Equipment, func(x *Equipment) bool { return x.ID == id })
			}
			return nil
		}) {
			return
		}
		s.routinesGone(gone)
		s.events.add(r.Context(), 0, "Equipment "+name+" removed", nil)
		writeJSON(w, ok)
	})
	mux.HandleFunc("POST /api/maintenance/equipment/{id}/back", func(w http.ResponseWriter, r *http.Request) {
		name := ""
		if s.save(w, func(st *State) error {
			e := st.equipment(r.PathValue("id"))
			if e == nil {
				return errEquipment
			}
			e.Gone, name = false, e.Name
			return st.checkEquipment(e)
		}) {
			s.events.add(r.Context(), 0, "Equipment "+name+" is back", nil)
			writeJSON(w, ok)
		}
	})
	putRoutine := func(w http.ResponseWriter, r *http.Request) {
		in := &Routine{}
		if !readJSON(w, r, in) {
			return
		}
		in.ID = r.PathValue("id")
		if s.save(w, func(st *State) error { return st.putRoutine(in) }) {
			s.events.add(r.Context(), 0, "Maintenance routine "+in.Name+" saved", nil)
			s.kickMaintenance()
			writeJSON(w, map[string]string{"id": in.ID})
		}
	}
	mux.HandleFunc("POST /api/maintenance/routines", putRoutine)
	mux.HandleFunc("PUT /api/maintenance/routines/{id}", putRoutine)
	mux.HandleFunc("DELETE /api/maintenance/routines/{id}", func(w http.ResponseWriter, r *http.Request) {
		var gone *Routine
		if s.save(w, func(st *State) error {
			if gone = st.routine(r.PathValue("id")); gone == nil {
				return errRoutine
			}
			st.dropRoutine(gone)
			return st.hoursCounted()
		}) {
			s.routinesGone([]*Routine{gone})
			s.events.add(r.Context(), 0, "Maintenance routine "+gone.Name+" removed", nil)
			writeJSON(w, ok)
		}
	})
	// The job begins now, whatever the plan says.
	mux.HandleFunc("POST /api/maintenance/routines/{id}/begin", func(w http.ResponseWriter, r *http.Request) {
		name := ""
		if s.save(w, func(st *State) error {
			x := st.routine(r.PathValue("id"))
			if x == nil {
				return errRoutine
			}
			if x.Job != nil {
				return errors.New("this job is open already")
			}
			if x.Off {
				return errors.New("turn the routine on first")
			}
			now := time.Now()
			name, x.Job = x.Name, &RoutineJob{Due: now.In(st.zone()).Format(dayForm), Opened: now.UTC()}
			return nil
		}) {
			s.events.add(r.Context(), 0, "Begin the maintenance job "+name, nil)
			s.kickMaintenance()
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("POST /api/maintenance/labels", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Equipment []string `json:"equipment"`
			Copies    int      `json:"copies"`
			Print     bool     `json:"print"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		st := s.store.Get()
		in.Copies = max(in.Copies, 1)
		if n := len(in.Equipment); n == 0 || in.Copies > maxLabels || n*in.Copies > maxLabels {
			httpError(w, http.StatusBadRequest, fmt.Errorf("1 to %d labels can be printed at once", maxLabels))
			return
		}
		var l []label.Label
		for _, id := range in.Equipment {
			e := st.equipment(id)
			if e == nil {
				httpError(w, http.StatusNotFound, errEquipment)
				return
			}
			for range in.Copies {
				l = append(l, label.Label{Name: e.Name, URL: st.equipmentLink(e.ID)})
			}
		}
		if in.Print {
			s.answerLabels(w, r, l)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		defer cancel()
		tape, problem := s.lookAtTape(ctx)
		out := []map[string]string{}
		for i := 0; i < len(l); i += in.Copies {
			b, err := label.Preview(l[i], tape)
			if err != nil {
				problem = errText(err)
			}
			out = append(out, map[string]string{"name": l[i].Name, "url": l[i].URL, "image": "data:image/png;base64," + base64.StdEncoding.EncodeToString(b)})
		}
		writeJSON(w, map[string]any{"labels": out, "tape": tape, "problem": problem})
	})
}

func (s *Server) answerEntry(w http.ResponseWriter, r *http.Request, what string, x *LogEntry, err error) {
	if err == nil {
		if e := s.store.Get().equipment(x.Equipment); e != nil {
			what += ": " + e.Name
			if x.Routine != "" {
				what += ", " + x.Name
			}
		}
	}
	s.events.add(r.Context(), 0, what, err)
	if err != nil {
		httpError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, x)
}

// hoursCounted makes sure that a routine by running hours can learn them.
func (s *State) hoursCounted() error {
	for _, r := range s.Routines {
		if r.Hours > 0 && !s.countsHours(r.Equipment) {
			return fmt.Errorf("the routine %s is due by running hours, and this is the only form that asks for them", r.Name)
		}
	}
	return nil
}

func (s *State) dropRoutine(x *Routine) {
	text := paragraphs("This routine was deleted on the orchestration server.")
	if x.Job != nil && x.Job.Ticket != 0 {
		s.addLogTodo(&logTodo{Ticket: x.Job.Ticket, Text: text, Solve: true})
	}
	s.Routines = slices.DeleteFunc(s.Routines, func(y *Routine) bool { return y.ID == x.ID })
}

func (s *Server) routinesGone(l []*Routine) {
	for _, x := range l {
		s.alertOver(AlertMaintenance, "late:"+x.ID)
		s.alertOver(AlertMaintenance, "found:"+x.ID)
	}
	s.kickMaintenance()
}

// openEquipment is where the label and the ticket lead to.
func (s *Server) openEquipment(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !equipmentIDRE.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "/#server/maintenance/equipment/"+id, http.StatusFound)
}

// ---- files and reports ----

// forSheet keeps a spreadsheet from taking a text for a formula.
func forSheet(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

func logCSV(e *Equipment, l []*LogEntry, z *time.Location) []byte {
	var b bytes.Buffer
	b.WriteString("\ufeff") // otherwise Excel shows °C wrong
	w := csv.NewWriter(&b)
	w.Write([]string{"Time", "Equipment", "Form", "Person", "What", "Battery", "Value", "Unit", "Percent of new", "Result"})
	result := map[string]string{levelBad: "needs attention", levelWarn: "watch", "": ""}
	number := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	for _, x := range l {
		row := func(what, battery, value, unit, percent, level string) {
			w.Write([]string{x.At.In(z).Format("2006-01-02 15:04:05"), forSheet(e.Name), forSheet(x.Name), forSheet(x.By), forSheet(what), battery, value, forSheet(unit), percent, result[level]})
		}
		for _, v := range x.Values {
			if v.Number != nil {
				row(v.Name, "", number(*v.Number), v.Unit, "", v.Level)
			} else {
				row(v.Name, "", forSheet(v.Text), "", "", v.Level)
			}
		}
		what, unit := "Conductance", "S"
		if x.Battery != nil && x.Battery.Measure == MeasureResistance {
			what, unit = "Resistance", "mΩ"
		}
		for _, s := range x.Strings {
			for _, v := range []struct {
				name, unit string
				v          *float64
			}{{"voltage", "V", s.Volts}, {"float current", "A", s.Amps}, {"room temperature", "°C", s.Room}} {
				if v.v != nil {
					row(s.Name+": "+v.name, "", number(*v.v), v.unit, "", "")
				}
			}
			for _, c := range s.Cells {
				n, p := strconv.Itoa(c.N), ""
				if c.Percent != nil {
					p = number(*c.Percent)
				}
				if c.Value != nil {
					row(s.Name+": "+what, n, number(*c.Value), unit, p, c.Level)
				}
				if c.Volts != nil {
					row(s.Name+": Voltage", n, number(*c.Volts), "V", "", "")
				}
				if c.Temp != nil {
					row(s.Name+": Temperature", n, number(*c.Temp), "°C", "", "")
				}
			}
		}
		for _, y := range x.Replaced {
			for _, n := range y.Cells {
				row(y.Name+": Replaced", strconv.Itoa(n), "", "", "", "")
			}
		}
		if x.Note != "" {
			row("Note", "", forSheet(x.Note), "", "", "")
		}
	}
	w.Flush()
	return b.Bytes()
}

// ReportMaintenance is the logbook of one piece of equipment, by its ID.
const ReportMaintenance = "maintenance-"

func (s *Server) maintenanceReport(st *State, id string) (*Document, error) {
	e := st.equipment(id)
	if e == nil {
		return nil, errEquipment
	}
	z := st.zone()
	day := func(t time.Time) string { return t.In(z).Format("2006-01-02 15:04") }
	log := s.maint.log.of(id)
	d := &Document{Title: "Maintenance logbook", About: st.placeOf(e), At: time.Now()}
	f := [][2]string{{"Model", e.Model}, {"Notes", e.Notes}}
	if h := runningHours(log, st, id); h != nil {
		f = append(f, [2]string{"Running hours", trim(*h)})
	}
	for _, b := range e.Strings {
		f = append(f, [2]string{b.Name, strings.TrimSpace(countBatteries(b.Count) + " " + b.Model + " " + b.Since)})
	}
	d.Sections = append(d.Sections, DocSection{Facts: f})
	x := DocSection{Title: "Routines", Head: []string{"What", "Last done", "Due", "Result"}, Empty: "No routines."}
	for _, r := range st.Routines {
		if r.Equipment != id {
			continue
		}
		last, result := "Never", ""
		if !r.LastDone.IsZero() {
			last, result = day(r.LastDone), healthWord(cmp.Or(r.LastLevel, levelGood))
		}
		due := r.Due
		if r.Job != nil {
			due = r.Job.Due
		}
		x.Rows = append(x.Rows, []string{r.Name, last, due, result})
	}
	d.Sections = append(d.Sections, x)

	// A graph for each number of the forms, and for the weakest battery of each string.
	type line struct {
		name, unit string
		p          []Point
	}
	var lines []*line
	at := map[string]*line{}
	point := func(key, name, unit string, t time.Time, v float64) {
		l := at[key]
		if l == nil {
			l = &line{name: name, unit: unit}
			at[key] = l
			lines = append(lines, l)
		}
		l.name, l.unit = name, unit
		l.p = append(l.p, Point{T: t.UnixMilli(), Min: v, Avg: v, Max: v})
	}
	for _, x := range log {
		for _, v := range x.Values {
			if v.Number != nil {
				point(x.Routine+"/"+v.Field, v.Name, v.Unit, x.At, *v.Number)
			}
		}
		for _, b := range x.Strings {
			low := 1e9
			for _, c := range b.Cells {
				if c.Percent != nil {
					low = min(low, *c.Percent)
				}
			}
			if low < 1e9 {
				point("string/"+b.ID, b.Name+", weakest battery", "% of new", x.At, low)
			}
			if b.Amps != nil {
				point("amps/"+b.ID, b.Name+", float current", "A", x.At, *b.Amps)
			}
		}
	}
	for _, l := range lines {
		if len(l.p) < 3 || len(d.Sections) > 30 {
			continue
		}
		v := incidentValue{Reading: Reading{Name: l.name, What: "value", Unit: l.unit}, Points: l.p}
		w := &Incident{From: time.UnixMilli(l.p[0].T), To: time.UnixMilli(l.p[len(l.p)-1].T)}
		if c := w.chart(v, z); c != "" {
			d.Sections = append(d.Sections, DocSection{Chart: c, ChartTitle: strings.TrimSuffix(l.name+", "+l.unit, ", ")})
		}
	}
	// The batteries as they were measured last.
	for _, b := range e.Strings {
		for _, x := range slices.Backward(log) {
			i := slices.IndexFunc(x.Strings, func(y LogString) bool { return y.ID == b.ID })
			if i < 0 {
				continue
			}
			unit := "Siemens"
			if x.Battery != nil && x.Battery.Measure == MeasureResistance {
				unit = "mΩ"
			}
			t := DocSection{Title: b.Name + ", measured " + day(x.At), Head: []string{"Battery", unit, "Of new", "Volts", "°C", ""}}
			show := func(v *float64, unit string) string {
				if v == nil {
					return ""
				}
				return trim(*v) + unit
			}
			for _, c := range x.Strings[i].Cells {
				word := ""
				if c.Level != "" {
					word = healthWord(c.Level)
				}
				if b.Replaced[c.N].After(x.At) {
					word = "Replaced since then"
				}
				t.Rows = append(t.Rows, []string{strconv.Itoa(c.N), show(c.Value, ""), show(c.Percent, "%"), show(c.Volts, ""), show(c.Temp, ""), word})
			}
			d.Sections = append(d.Sections, t)
			break
		}
	}
	y := DocSection{Title: "Entries", Head: []string{"When", "What", "Person"}, Empty: "Nothing was entered yet."}
	for _, x := range slices.Backward(log) {
		if len(y.Rows) == 200 {
			y.Text = fmt.Sprintf("Only the newest 200 of %d are listed.", len(log))
			break
		}
		t := x.Name + "\n" + x.summary()
		for _, c := range x.Was {
			t += "\nCorrected " + day(c.At) + " by " + c.By + ": " + c.Why
		}
		y.Rows = append(y.Rows, []string{day(x.At), strings.TrimSpace(t), x.By})
	}
	d.Sections = append(d.Sections, y)
	return d, nil
}
