package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/glpi"
)

// The jobs of the maintenance. A clock opens each one when it is due, with a ticket in
// GLPI that leads to the form. Saving the form ends the job and solves the ticket, unless
// a value is outside its limits. When GLPI doesn't answer, what it has to know waits in
// State.LogTodo.

const (
	maintainHour  = 6                // of the day, when jobs begin
	ticketRetry   = 10 * time.Minute //
	upsTestTime   = 3 * time.Minute  // after which a UPS surely has its result
	upsTestLimit  = 30 * time.Minute //
	maxLogTodo    = 500              //
	maxEntryAhead = 26 * time.Hour   // a phone can have another clock, or time zone
)

type maintainState struct {
	log  *logbook
	save sync.Mutex // one entry after the other, as each is compared with those before
	kick chan struct{}
}

// logTodo is something that GLPI has to hear.
type logTodo struct {
	ID      string    `json:"id"`
	Entry   string    `json:"entry,omitempty"`
	Routine string    `json:"routine,omitempty"`
	Ticket  int       `json:"ticket,omitempty"`
	Title   string    `json:"title,omitempty"` // of a new ticket, when there is none that is still open
	Text    string    `json:"text"`
	Solve   bool      `json:"solve,omitempty"`
	Keep    bool      `json:"keep,omitempty"` // the new ticket is the one that stays open
	Picture string    `json:"picture,omitempty"`
	Tried   time.Time `json:"tried,omitzero"`
	Error   string    `json:"error,omitempty"`
}

func (s *Server) initMaintenance() {
	s.maint.kick = make(chan struct{}, 1)
	s.maint.log = &logbook{dir: filepath.Join(s.cfg.DataDir, "maintenance")}
	os.MkdirAll(s.maint.log.dir, 0o700)
}

func (s *Server) kickMaintenance() {
	select {
	case s.maint.kick <- struct{}{}:
	default:
	}
}

func (s *Server) watchMaintenance() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		s.maintain(time.Now())
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		case <-s.maint.kick:
		}
	}
}

func (s *State) placeOf(e *Equipment) string {
	if n := s.roomName(e.Room); n != "" {
		return e.Name + " in " + n
	}
	return e.Name
}

// equipmentLink opens its page in this web interface, and is on its label.
func (s *State) equipmentLink(id string) string {
	return "https://server." + s.Settings.Domain + "/m/" + id
}

// hoursNow is the counter of everything that has a routine by running hours.
func (s *Server) hoursNow(st *State) map[string]*float64 {
	out := map[string]*float64{}
	for _, r := range st.Routines {
		if _, ok := out[r.Equipment]; r.Hours > 0 && !ok {
			out[r.Equipment] = runningHours(s.maint.log.of(r.Equipment), st, r.Equipment)
		}
	}
	return out
}

// starts is when the job for a planned day begins.
func (x *Routine) starts(z *time.Location) time.Time {
	d, err := time.ParseInLocation(dayForm, x.Due, z)
	if err != nil {
		return time.Time{}
	}
	return time.Date(d.Year(), d.Month(), d.Day()-x.Lead, maintainHour, 0, 0, 0, z)
}

// maintain opens the jobs that are due, and tells GLPI about them.
func (s *Server) maintain(now time.Time) {
	st := s.store.Get()
	if len(st.Routines) == 0 && len(st.LogTodo) == 0 {
		return
	}
	z := st.zone()
	hours := s.hoursNow(st)
	due := func(r *Routine) (day string, byHour, ok bool) {
		if r.Off || r.Job != nil {
			return "", false, false
		}
		if t := r.starts(z); !t.IsZero() && !now.Before(t) {
			return r.Due, false, true
		}
		if left, ok := r.hoursLeft(hours[r.Equipment]); ok && left <= 0 {
			return now.In(z).Format(dayForm), true, true
		}
		return "", false, false
	}
	if slices.ContainsFunc(st.Routines, func(r *Routine) bool { _, _, ok := due(r); return ok }) {
		err := s.store.Update(func(st *State) error {
			for _, r := range st.Routines {
				if day, byHour, ok := due(r); ok {
					r.Job = &RoutineJob{Due: day, ByHour: byHour, Opened: now.UTC()}
				}
			}
			return nil
		})
		if err != nil {
			return
		}
		st = s.store.Get()
	}
	today := now.In(z).Format(dayForm)
	for _, r := range st.Routines {
		e := st.equipment(r.Equipment)
		if r.Job == nil || r.Off || e == nil {
			continue
		}
		if r.Kind == RoutineUPS {
			s.runUPSTest(r, e, now)
		} else if r.Ticket && r.Job.Ticket == 0 && st.GLPI != nil && now.Sub(r.Job.Tried) >= ticketRetry {
			s.openJobTicket(r, e, now)
		}
		if late := daysBetween(r.Job.Due, today); late > r.Late {
			text := fmt.Sprintf("%s was due on %s and nobody has filled in its form yet.\n\n%s", r.Name, r.Job.Due, st.equipmentLink(e.ID))
			if r.Kind == RoutineUPS {
				text = fmt.Sprintf("The test was due on %s. %s", r.Job.Due, sentenceOf(r.Job.Error))
			}
			if _, told := st.Alerts[AlertMaintenance+":late:"+r.ID]; !told {
				s.timeline.add(Moment{Kind: MomentMaintenance, Level: levelWarn, Text: fmt.Sprintf("%s: %s is late, it was due on %s", e.Name, r.Name, r.Job.Due), Room: st.roomName(e.Room), Source: "equipment:" + e.ID})
			}
			s.alert(AlertMaintenance, "late:"+r.ID, 0, fmt.Sprintf("Maintenance is late: %s, %s", st.placeOf(e), r.Name), text)
		}
	}
	s.tellGLPI(now)
}

// editJob changes a job if it is still the same one.
func (s *Server) editJob(r *Routine, f func(*Routine)) (same bool) {
	s.store.Update(func(st *State) error {
		x := st.routine(r.ID)
		if x == nil || x.Job == nil || !x.Job.Opened.Equal(r.Job.Opened) {
			return errRoutine
		}
		f(x)
		same = true
		return nil
	})
	return same
}

func paragraphs(text string) string {
	return "<p>" + strings.ReplaceAll(html.EscapeString(text), "\n", "<br>") + "</p>"
}

func linkTo(url, text string) string {
	return fmt.Sprintf(`<p><a href="%s">%s</a></p>`, html.EscapeString(url), html.EscapeString(text))
}

func (s *Server) openJobTicket(r *Routine, e *Equipment, now time.Time) {
	st := s.store.Get()
	link := st.equipmentLink(e.ID)
	text := paragraphs(fmt.Sprintf("%s\nEquipment: %s\nDue: %s", r.Name, st.placeOf(e), r.Job.Due))
	if r.Steps != "" {
		text += paragraphs(r.Steps)
	}
	text += linkTo(link, "Open the form and enter the values") + paragraphs("This ticket is solved by itself when the form is saved and all values are right.")
	ctx, t := s.events.begin(s.ctx, 0, fmt.Sprintf("Create the ticket in GLPI: %s, %s", e.Name, r.Name))
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var id int
	var url string
	err := s.withGLPI(ctx, func(c *glpi.Client) (err error) {
		id, url, err = c.RequestTicket(ctx, clip(fmt.Sprintf("%s: %s", st.placeOf(e), r.Name), 250), text, 3)
		return err
	})
	t.end(err)
	same := s.editJob(r, func(x *Routine) {
		x.Job.Tried, x.Job.Error, x.Job.Ticket, x.Job.Link = now.UTC(), errText(err), id, url
	})
	if !same && id != 0 { // the form was saved in this very moment
		s.addLogTodo(&logTodo{Ticket: id, Text: paragraphs("This was done before the ticket was there."), Solve: true})
	}
}

func (st *State) addLogTodo(x *logTodo) {
	if len(st.LogTodo) < maxLogTodo {
		x.ID = randomHex(6)
		st.LogTodo = append(st.LogTodo, x)
	}
}

func (s *Server) addLogTodo(x *logTodo) {
	s.store.Update(func(st *State) error { st.addLogTodo(x); return nil })
	s.kickMaintenance()
}

// tellGLPI works off what waits.
func (s *Server) tellGLPI(now time.Time) {
	st := s.store.Get()
	if st.GLPI == nil {
		return
	}
	for _, x := range st.LogTodo {
		if now.Sub(x.Tried) < ticketRetry {
			continue
		}
		what := fmt.Sprintf("Update ticket %d in GLPI", x.Ticket)
		if x.Ticket == 0 {
			what = "Create a ticket in GLPI: " + x.Title
		} else if x.Solve {
			what = fmt.Sprintf("Solve ticket %d in GLPI", x.Ticket)
		}
		ctx, t := s.events.begin(s.ctx, 0, what)
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		var id int
		var url string
		err := s.withGLPI(ctx, func(c *glpi.Client) (err error) {
			open := false
			if x.Ticket != 0 && x.Title != "" {
				if open, err = c.TicketOpen(ctx, x.Ticket); err != nil {
					return err
				}
			}
			switch {
			case x.Title != "" && !open:
				id, url, err = c.OpenTicket(ctx, x.Title, x.Text, 4)
			case x.Picture != "":
				err = s.ticketPicture(ctx, c, x)
			case x.Solve:
				err = c.Solve(ctx, x.Ticket, x.Text)
			default:
				err = c.Followup(ctx, x.Ticket, x.Text)
			}
			return err
		})
		cancel()
		t.end(err)
		s.store.Update(func(st *State) error {
			i := slices.IndexFunc(st.LogTodo, func(y *logTodo) bool { return y.ID == x.ID })
			if i < 0 {
				return errors.New("gone")
			}
			if err != nil && !glpi.Refused(err) {
				st.LogTodo[i].Tried, st.LogTodo[i].Error = now.UTC(), err.Error()
				return nil
			}
			st.LogTodo = slices.Delete(st.LogTodo, i, i+1)
			if r := st.routine(x.Routine); r != nil && id != 0 && x.Keep && r.LastLevel == levelBad {
				r.Left = &LeftTicket{id, url}
			}
			return nil
		})
		if id != 0 && x.Entry != "" {
			s.maint.save.Lock()
			if e := s.maint.log.get(x.Entry); e != nil {
				y := *e
				y.Ticket, y.Link = id, url
				s.maint.log.put(&y)
				for _, p := range y.Pictures { // those that came before the ticket
					s.addLogTodo(&logTodo{Ticket: id, Picture: p.File, Text: p.What})
				}
			}
			s.maint.save.Unlock()
		}
		if err != nil && !glpi.Refused(err) {
			for _, y := range st.LogTodo { // the others would wait for nothing now
				if y.ID != x.ID && now.Sub(y.Tried) >= ticketRetry {
					s.store.Update(func(st *State) error {
						if i := slices.IndexFunc(st.LogTodo, func(z *logTodo) bool { return z.ID == y.ID }); i >= 0 {
							st.LogTodo[i].Tried = now.UTC()
						}
						return nil
					})
				}
			}
			return
		}
	}
}

// ---- the battery test of a UPS ----

func (s *Server) runUPSTest(r *Routine, e *Equipment, now time.Time) {
	u := s.store.Get().ups(e.UPS)
	if u == nil {
		return
	}
	if r.Job.Began.IsZero() {
		if now.Sub(r.Job.Tried) < ticketRetry {
			return
		}
		ctx, t := s.events.begin(s.ctx, 0, "Start the battery test of "+u.Name)
		err := s.testUPS(ctx, u)
		t.end(err)
		s.editJob(r, func(x *Routine) {
			if x.Job.Tried, x.Job.Error = now.UTC(), errText(err); err == nil {
				x.Job.Began = now.UTC()
			}
		})
		return
	}
	since := now.Sub(r.Job.Began)
	x, ok := s.upsNow(u.ID)
	result := x.Vars["ups.test.result"]
	running := strings.Contains(strings.ToLower(result), "progress") || slices.Contains(strings.Fields(x.Vars["ups.status"]), "CAL")
	if since < upsTestTime || (!ok || running) && since < upsTestLimit {
		return
	}
	in := &LogEntry{ID: randomHex(8), Equipment: e.ID, Routine: r.ID, At: now, By: userSystem}
	text := func(name, v, level string) {
		in.Values = append(in.Values, LogValue{Field: strings.ToLower(strings.ReplaceAll(name, " ", "")), Name: name, Kind: FieldText, Text: v, Level: level})
	}
	switch {
	case !ok:
		text("Result", "The UPS did not answer any more", levelBad)
	case running:
		text("Result", "The test did not end", levelBad)
	case result == "":
		text("Result", "The UPS gives no result", levelWarn)
	case testLevel(result) == levelWarn:
		text("Result", result, levelBad)
	default:
		text("Result", result, "")
	}
	if ok {
		for _, v := range []struct {
			key, name, unit string
			by              float64
		}{{"battery.charge", "Battery charge", "%", 1}, {"battery.runtime", "Minutes on battery", "min", 1. / 60}, {"ups.load", "Load", "%", 1}, {"battery.voltage", "Battery voltage", "V", 1}} {
			if n, err := strconv.ParseFloat(x.Vars[v.key], 64); err == nil {
				n = math.Round(n*v.by*10) / 10
				in.Values = append(in.Values, LogValue{Field: strings.ReplaceAll(v.key, ".", ""), Name: v.name, Kind: FieldNumber, Unit: v.unit, Number: &n})
			}
		}
	}
	s.saveEntry(s.ctx, in)
}

// ---- entries ----

var errEntryOther = errors.New("this entry was saved with other equipment already")

// judgeEntry fills in what the values mean. r is nil for a routine that is gone.
func judgeEntry(st *State, x *LogEntry, r *Routine, before []*LogEntry) error {
	e := st.equipment(x.Equipment)
	if e == nil {
		return errEquipment
	}
	var found []string
	level := ""
	if x.Kind == RoutineUPS || x.Kind == EntryTest { // from this server itself
		for _, v := range x.Values {
			if v.Level != "" {
				found = append(found, v.Name+": "+v.Text)
				if level != levelBad {
					level = v.Level
				}
			}
		}
		x.Found, x.Level = found, level
		return nil
	}
	var fields []FormField
	for _, v := range x.Values { // how the form was at that time, for a correction
		if v.Name != "" {
			fields = append(fields, FormField{ID: v.Field, Name: v.Name, Kind: v.Kind, Unit: v.Unit, Low: v.Low, High: v.High, Choices: v.Choices, Bad: v.Bad})
		}
	}
	if r != nil {
		for _, f := range r.Fields {
			if !slices.ContainsFunc(fields, func(y FormField) bool { return y.ID == f.ID }) {
				if len(x.Was) > 0 {
					f.Optional = true // it may be newer than the entry
				}
				fields = append(fields, f)
			}
		}
	}
	in := map[string]LogValue{}
	for _, v := range x.Values {
		if _, twice := in[v.Field]; twice {
			return errFormChanged
		}
		in[v.Field] = v
	}
	var err error
	if x.Values, found, err = judgeValues(fields, in); err != nil {
		return err
	}
	if len(found) > 0 {
		level = levelBad
	}
	if x.Battery != nil {
		strings, weak, l, err := judgeBatteries(e, x.Battery, x.Strings, before)
		if err != nil {
			return err
		}
		x.Strings, found = strings, append(found, weak...)
		if level != levelBad {
			level = l
		}
	}
	x.Found, x.Level = found, level
	return nil
}

func entriesBefore(l []*LogEntry, x *LogEntry) []*LogEntry {
	var out []*LogEntry
	for _, y := range l {
		if y.ID != x.ID && y.At.Before(x.At) {
			out = append(out, y)
		}
	}
	return out
}

func checkAt(at, now time.Time) (time.Time, error) {
	switch {
	case at.IsZero():
		return now, nil
	case at.After(now.Add(maxEntryAhead)):
		return at, errors.New("the time is in the future")
	case at.After(now):
		return now, nil
	case at.Year() < 1990:
		return at, errors.New("the time is too long ago")
	}
	return at, nil
}

// saveEntry puts a new entry into the logbook and ends the job. Sending the same one
// again changes nothing.
func (s *Server) saveEntry(ctx context.Context, x *LogEntry) (*LogEntry, error) {
	if !logIDRE.MatchString(x.ID) {
		return nil, errors.New("the entry has no valid number")
	}
	s.maint.save.Lock()
	defer s.maint.save.Unlock()
	if old := s.maint.log.get(x.ID); old != nil {
		if old.Equipment != x.Equipment {
			return nil, errEntryOther
		}
		return old, nil
	}
	now := time.Now()
	st := s.store.Get()
	e := st.equipment(x.Equipment)
	if e == nil || e.Gone {
		return nil, errEquipment
	}
	var err error
	if x.At, err = checkAt(x.At, now); err != nil {
		return nil, err
	}
	if x.Note, err = cleanText(x.Note, 4000); err != nil {
		return nil, err
	}
	x.At, x.Saved, x.Was = x.At.UTC().Truncate(time.Second), now.UTC(), nil
	var r *Routine
	switch {
	case x.Routine != "":
		if r = st.routine(x.Routine); r == nil || r.Equipment != x.Equipment {
			return nil, errRoutine
		}
		x.Kind, x.Name, x.Battery = r.Kind, r.Name, r.Battery
	case x.Kind == EntryNote:
		if x.Name = "Note"; x.Note == "" {
			return nil, errors.New("write something")
		}
	case x.Kind == EntryReplaced:
		x.Name = "Batteries replaced"
	default:
		return nil, errRoutine
	}
	if err := judgeEntry(st, x, r, entriesBefore(s.maint.log.of(x.Equipment), x)); err != nil {
		return nil, err
	}
	if r != nil && r.Job != nil && !x.At.Before(r.Job.Opened.Add(-time.Hour)) {
		x.Ticket, x.Link = r.Job.Ticket, r.Job.Link
	}
	if err := s.maint.log.put(x); err != nil {
		return nil, err
	}
	s.entrySaved(st, e, r, x)
	return x, nil
}

// summary is an entry as text, for GLPI and alerts. It names nobody.
func (x *LogEntry) summary() string {
	var l []string
	for _, f := range x.Found {
		l = append(l, "Needs attention: "+f)
	}
	for _, v := range x.Values {
		t := v.Text
		if v.Number != nil {
			t = withUnit(*v.Number, v.Unit)
		}
		l = append(l, v.Name+": "+t)
	}
	for _, s := range x.Strings {
		n := 0
		for _, c := range s.Cells {
			if c.Value != nil {
				n++
			}
		}
		l = append(l, fmt.Sprintf("%s: %s measured", s.Name, countBatteries(n)))
	}
	if x.Note != "" {
		l = append(l, "Note: "+x.Note)
	}
	return strings.Join(l, "\n")
}

func countBatteries(n int) string {
	if n == 1 {
		return "1 battery"
	}
	return fmt.Sprintf("%d batteries", n)
}

// entrySaved does what follows from a new entry. st is from before it.
func (s *Server) entrySaved(st *State, e *Equipment, r *Routine, x *LogEntry) {
	level := x.Level
	if level == "" && r != nil {
		level = levelGood
	}
	text := fmt.Sprintf("%s: %s", e.Name, x.Name)
	if x.Level != "" {
		text += ", " + strings.Join(x.Found, "; ")
	}
	s.timeline.add(Moment{Kind: MomentMaintenance, Level: level, Time: x.At, Text: text, Detail: x.summary(), Room: st.roomName(e.Room), Source: "equipment:" + e.ID, By: x.By})
	if r == nil {
		return
	}
	link := st.equipmentLink(e.ID)
	// GLPI keeps the name, as the ticket says who did the work.
	told := paragraphs(fmt.Sprintf("Filled in by %s on %s", cmp.Or(x.By, "somebody"), x.At.In(st.zone()).Format("2006-01-02 15:04"))) + paragraphs(x.summary()) + linkTo(link, "Open the logbook")
	latest, ended := false, false
	s.store.Update(func(st *State) error {
		r := st.routine(x.Routine)
		if r == nil || x.At.Before(r.LastDone) {
			return errRoutine // an older one that was added later changes nothing
		}
		latest = true
		job := r.Job
		r.LastDone, r.LastLevel = x.At, x.Level
		for _, f := range r.Fields {
			if f.Hours {
				for _, v := range x.Values {
					if v.Field == f.ID && v.Number != nil {
						r.LastHours = v.Number
					}
				}
			}
		}
		if h := runningHours(s.maint.log.of(r.Equipment), st, r.Equipment); r.Hours > 0 && h != nil && !slices.ContainsFunc(r.Fields, func(f FormField) bool { return f.Hours }) {
			r.LastHours = h
		}
		if job != nil && !job.ByHour && !x.At.Before(job.Opened.Add(-time.Hour)) {
			r.DoneFor = max(r.DoneFor, job.Due)
		}
		r.Due = r.nextDue(st.zone())
		if job != nil && (job.ByHour || r.Due != job.Due) {
			r.Job, ended = nil, true
		}
		if !r.Ticket && r.Left == nil && (job == nil || job.Ticket == 0) {
			return nil
		}
		ticket := 0
		if ended {
			ticket = job.Ticket
		}
		title := clip(fmt.Sprintf("%s: %s needs attention", st.placeOf(e), r.Name), 250)
		switch {
		case x.Level == levelBad && r.Left != nil:
			st.addLogTodo(&logTodo{Ticket: r.Left.Ticket, Title: title, Text: told, Entry: x.ID, Routine: r.ID, Keep: true})
			if ticket != 0 {
				st.addLogTodo(&logTodo{Ticket: ticket, Text: told + paragraphs(fmt.Sprintf("Something still needs attention, see ticket %d.", r.Left.Ticket)), Solve: true})
			}
		case x.Level == levelBad && ticket != 0:
			st.addLogTodo(&logTodo{Ticket: ticket, Text: told + paragraphs("This ticket stays open, because something needs attention.")})
			r.Left = &LeftTicket{ticket, job.Link}
		case x.Level == levelBad && r.Ticket:
			st.addLogTodo(&logTodo{Title: title, Text: told, Entry: x.ID, Routine: r.ID, Keep: true})
		default:
			if ticket != 0 {
				st.addLogTodo(&logTodo{Ticket: ticket, Text: told, Solve: true})
			}
			if r.Left != nil {
				st.addLogTodo(&logTodo{Ticket: r.Left.Ticket, Text: told + paragraphs("All values are right again."), Solve: true})
				r.Left = nil
			}
		}
		return nil
	})
	if ended {
		s.alertOver(AlertMaintenance, "late:"+r.ID)
	}
	if latest {
		s.foundAlert(st, e, r, x)
	}
	s.kickMaintenance()
}

func (s *Server) foundAlert(st *State, e *Equipment, r *Routine, x *LogEntry) {
	if x.Level != levelBad {
		s.alertOver(AlertMaintenance, "found:"+r.ID)
		return
	}
	s.alert(AlertMaintenance, "found:"+r.ID, 0, fmt.Sprintf("%s needs attention: %s", st.placeOf(e), r.Name), x.summary()+"\n\n"+st.equipmentLink(e.ID))
}

// correct saves another version of an entry and keeps the one before.
func (s *Server) correct(x *LogEntry, why, by string) (*LogEntry, error) {
	s.maint.save.Lock()
	defer s.maint.save.Unlock()
	old := s.maint.log.get(x.ID)
	if old == nil {
		return nil, errors.New("that entry does not exist")
	}
	if old.Kind == RoutineUPS || old.Kind == EntryTest || old.Kind == EntryReplaced {
		return nil, errors.New("this entry can't be changed. Add a note to the logbook")
	}
	why, err := cleanText(why, 500)
	if err != nil {
		return nil, err
	}
	if why == "" {
		return nil, errors.New("enter why it is corrected")
	}
	now := time.Now()
	y := *old
	if y.At, err = checkAt(x.At, now); err != nil {
		return nil, err
	}
	y.At = y.At.UTC().Truncate(time.Second)
	if y.Note, err = cleanText(x.Note, 4000); err != nil {
		return nil, err
	}
	y.Was = append(slices.Clone(old.Was), LogChange{By: by, At: now.UTC(), Why: why, Values: old.Values, Strings: old.Strings, Note: old.Note, Done: old.At, Level: old.Level})
	y.Values, y.Strings = nil, x.Strings
	for _, v := range x.Values { // names and limits as they were then
		if i := slices.IndexFunc(old.Values, func(o LogValue) bool { return o.Field == v.Field }); i >= 0 {
			o := old.Values[i]
			o.Number, o.Text, o.Level = v.Number, v.Text, ""
			v = o
		} else {
			v = LogValue{Field: v.Field, Number: v.Number, Text: v.Text}
		}
		y.Values = append(y.Values, v)
	}
	st := s.store.Get()
	r := st.routine(y.Routine)
	log := s.maint.log.of(y.Equipment)
	if err := judgeEntry(st, &y, r, entriesBefore(log, &y)); err != nil {
		return nil, err
	}
	if y.Kind == EntryNote && y.Note == "" {
		return nil, errors.New("write something")
	}
	if n := len(old.Was); n > 0 && old.Was[n-1].Why == why && y.sameAs(old) {
		return old, nil // a phone that got no answer sends it again
	}
	if err := s.maint.log.put(&y); err != nil {
		return nil, err
	}
	if y.Battery != nil { // later values are compared with this one
		for _, z := range s.maint.log.of(y.Equipment) {
			if z.Battery == nil || z.ID == y.ID || z.At.Before(y.At) && z.At.Before(old.At) {
				continue
			}
			n := *z
			n.Values, n.Strings = slices.Clone(z.Values), cloneStrings(z.Strings)
			if judgeEntry(st, &n, st.routine(n.Routine), entriesBefore(s.maint.log.of(y.Equipment), &n)) == nil {
				s.maint.log.put(&n)
			}
		}
	}
	e := st.equipment(y.Equipment)
	s.timeline.add(Moment{Kind: MomentMaintenance, Text: fmt.Sprintf("%s: an entry of %s was corrected", e.Name, y.At.In(st.zone()).Format(dayForm)), Detail: why, Room: st.roomName(e.Room), Source: "equipment:" + e.ID, By: by})
	if r == nil {
		return &y, nil
	}
	// The last entry of the routine says how it is now.
	var last *LogEntry
	for _, z := range s.maint.log.of(y.Equipment) {
		if z.Routine == r.ID {
			last = z
		}
	}
	s.store.Update(func(st *State) error {
		r := st.routine(y.Routine)
		if r == nil || last == nil {
			return errRoutine
		}
		r.LastDone, r.LastLevel = last.At, last.Level
		for _, f := range r.Fields {
			for _, v := range last.Values {
				if f.Hours && v.Field == f.ID && v.Number != nil {
					r.LastHours = v.Number
				}
			}
		}
		if r.Due = r.nextDue(st.zone()); r.Job == nil && y.Ticket == 0 && r.Left == nil {
			return nil
		}
		text := paragraphs(fmt.Sprintf("The entry was corrected by %s: %s", by, why)) + paragraphs(y.summary())
		switch {
		case r.Left != nil && last.Level != levelBad:
			st.addLogTodo(&logTodo{Ticket: r.Left.Ticket, Text: text, Solve: true})
			r.Left = nil
		case y.Ticket != 0:
			st.addLogTodo(&logTodo{Ticket: y.Ticket, Text: text})
		}
		return nil
	})
	if last != nil {
		s.foundAlert(st, e, r, last)
	}
	s.kickMaintenance()
	return &y, nil
}

func (x *LogEntry) sameAs(y *LogEntry) bool {
	a, err1 := json.Marshal([]any{x.At, x.Note, x.Values, x.Strings})
	b, err2 := json.Marshal([]any{y.At, y.Note, y.Values, y.Strings})
	return err1 == nil && err2 == nil && bytes.Equal(a, b)
}

func cloneStrings(l []LogString) []LogString {
	out := slices.Clone(l)
	for i := range out {
		out[i].Cells = slices.Clone(out[i].Cells)
	}
	return out
}

// replaceBatteries starts a new history for some batteries of a string.
func (s *Server) replaceBatteries(ctx context.Context, x *LogEntry, id string, cells []int, model string) (*LogEntry, error) {
	st := s.store.Get()
	e := st.equipment(x.Equipment)
	if e == nil {
		return nil, errEquipment
	}
	b := e.batteries(id)
	if b == nil {
		return nil, errors.New("that string of batteries does not exist any more")
	}
	slices.Sort(cells)
	cells = slices.Compact(cells)
	if len(cells) == 0 || cells[0] < 1 || cells[len(cells)-1] > b.Count {
		return nil, fmt.Errorf("choose batteries between 1 and %d", b.Count)
	}
	model, err := cleanText(model, 200)
	if err != nil {
		return nil, err
	}
	x.Kind, x.Routine, x.Values, x.Strings, x.Replaced = EntryReplaced, "", nil, nil, []LogSwap{{ID: b.ID, Name: b.Name, Cells: cells}}
	saved, err := s.saveEntry(ctx, x)
	if err != nil {
		return nil, err
	}
	return saved, s.store.Update(func(st *State) error {
		e := st.equipment(x.Equipment)
		if e == nil || e.batteries(id) == nil {
			return errEquipment
		}
		b := e.batteries(id)
		if len(cells) == b.Count {
			b.Since = saved.At.In(st.zone()).Format(dayForm)
			if model != "" && model != b.Model {
				b.Model, b.Maker = model, nil // its value was for the old ones
			}
		}
		if b.Replaced == nil {
			b.Replaced = map[int]time.Time{}
		}
		for _, n := range cells {
			if saved.At.After(b.Replaced[n]) {
				b.Replaced[n] = saved.At
			}
		}
		return nil
	})
}

// keepMaintenance is for a backup that is restored: what was entered since then counts.
func (s *State) keepMaintenance(l *logbook) {
	for _, x := range s.Logbook {
		if x != nil && logIDRE.MatchString(x.ID) && equipmentIDRE.MatchString(x.Equipment) && !x.Saved.IsZero() && l.get(x.ID) == nil {
			if err := l.put(x); err != nil {
				log.Print("maintenance: ", err)
				break
			}
		}
	}
	s.Logbook, s.LogTodo = nil, nil
	for _, r := range s.Routines {
		for _, x := range l.of(r.Equipment) {
			if x.Routine != r.ID || !x.At.After(r.LastDone) {
				continue
			}
			r.LastDone, r.LastLevel = x.At, x.Level
			for _, f := range r.Fields {
				for _, v := range x.Values {
					if f.Hours && v.Field == f.ID && v.Number != nil {
						r.LastHours = v.Number
					}
				}
			}
			if r.Job != nil && !x.At.Before(r.Job.Opened) {
				r.DoneFor, r.Job = max(r.DoneFor, r.Job.Due), nil
			}
		}
		r.Due = r.nextDue(s.zone())
	}
}

// all is the whole logbook.
func (l *logbook) all() (out []*LogEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.load()
	for _, k := range slices.Sorted(maps.Keys(l.m)) {
		out = append(out, l.m[k]...)
	}
	return out
}

// tidyMaintenance takes out what points to a room or a UPS that is gone.
func (s *State) tidyMaintenance() {
	for _, e := range s.Equipment {
		if s.room(e.Room) == nil {
			e.Room = ""
		}
		if e.UPS != "" && s.ups(e.UPS) == nil {
			e.UPS = ""
			s.Routines = slices.DeleteFunc(s.Routines, func(r *Routine) bool { return r.Equipment == e.ID && r.Kind == RoutineUPS })
		}
	}
}
