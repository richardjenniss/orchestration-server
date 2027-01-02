package server

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Limits of measured values. Temperature and the like need a limit that somebody
// entered. Smoke, gas and water are reported without one.

// Limit says between which values all is well.
type Limit struct {
	Low     *float64 `json:"low"`
	High    *float64 `json:"high"`
	Minutes int      `json:"minutes"` // that it has to last
}

// MeasureSettings are about all measured values.
type MeasureSettings struct {
	Days   int              `json:"days"` // that our own history is kept
	Limits map[string]Limit `json:"limits"`
}

const defaultMeasureDays = 90

func (s *State) measure() MeasureSettings {
	if s.Measure == nil {
		return MeasureSettings{Days: defaultMeasureDays, Limits: map[string]Limit{}}
	}
	return *s.Measure
}

func (l Limit) check() error {
	switch {
	case l.Low == nil && l.High == nil:
		return errors.New("enter at least one limit")
	case l.Low != nil && l.High != nil && *l.Low >= *l.High:
		return errors.New("the lower limit must be below the upper one")
	case l.Minutes < 0 || l.Minutes > 1440:
		return errors.New("a value can be outside its limits for 0 to 1440 minutes before it is reported")
	}
	return nil
}

func (s *State) checkMeasure() error {
	m := s.Measure
	if m == nil {
		return nil
	}
	if m.Days < 1 || m.Days > 1100 {
		return errors.New("measured values can be kept for 1 to 1100 days")
	}
	for k, l := range m.Limits {
		if len(k) > 200 {
			return errors.New("its list of limits is damaged")
		}
		if err := l.check(); err != nil {
			return err
		}
	}
	return nil
}

// whatNames are the kinds of values in words. The first is the value, the second what
// is reported when a yes or no is a yes. web/static/readings.js has the same names.
var whatNames = map[string][2]string{
	"temperature": {"Temperature", ""}, "humidity": {"Humidity", ""}, "voltage": {"Voltage", ""}, "current": {"Current", ""}, "power": {"Power", ""}, "energy": {"Energy", ""},
	"frequency": {"Frequency", ""}, "battery": {"Battery", ""}, "load": {"Load", ""}, "runtime": {"Time left on battery", ""}, "pressure": {"Pressure", ""}, "atmospheric_pressure": {"Air pressure", ""},
	"carbon_dioxide": {"Carbon dioxide", ""}, "illuminance": {"Light", ""}, "pm25": {"Fine dust", ""}, "sound_pressure": {"Noise", ""},
	"smoke": {"Smoke", "Smoke"}, "gas": {"Gas", "Gas"}, "carbon_monoxide": {"Carbon monoxide", "Carbon monoxide"}, "moisture": {"Water", "Water"}, "heat": {"Heat", "Heat"}, "tamper": {"Tampering", "Tampering"}, "problem": {"Problem", "A problem"},
}

// yesNo tells that a reading is 0 or 1. Gas and carbon monoxide can also be a number with a unit.
func yesNo(x Reading) bool { return whatNames[x.What][1] != "" && x.Unit == "" }

func whatName(what string) string {
	if n := whatNames[what][0]; n != "" {
		return n
	}
	return upperFirst(strings.ReplaceAll(what, "_", " "))
}

// shown writes a value with its unit.
func (x Reading) shown(v float64) string {
	if yesNo(x) {
		if v >= 0.5 {
			return "Yes"
		}
		return "No"
	}
	d := 1
	if a := math.Abs(v); a >= 1000 || v == math.Trunc(v) {
		d = 0
	} else if a < 1 {
		d = 2
	}
	if x.Unit == "%" {
		return strconv.FormatFloat(v, 'f', d, 64) + "%"
	}
	return strings.TrimSpace(strconv.FormatFloat(v, 'f', d, 64) + " " + x.Unit)
}

// title names a value, such as "Server room, temperature".
func (x Reading) title() string {
	return x.Name + ", " + strings.ToLower(whatName(x.What))
}

// slack is how far back inside a limit a value has to come before it counts as over.
func slack(x Reading, limit float64) float64 {
	switch x.What {
	case "temperature":
		return 0.5
	case "humidity":
		return 2
	}
	return math.Abs(limit) * 0.005
}

// checkLimit compares a new value with its limits.
func (s *Server) checkLimit(x Reading) {
	key := "limit:" + x.Key
	open := s.timeline.lasting(key)
	m := Moment{Key: key, Time: x.At, Kind: MomentClimate, Level: levelWarn, Room: x.Room, Source: sourceOf(x.Key)}
	kind, outside, wait := AlertClimate, "", time.Duration(0)
	if strings.HasPrefix(x.Key, "ups:") {
		m.Kind, kind = MomentPower, AlertPower
	}
	if yesNo(x) {
		m.Kind, m.Level, kind = MomentSmoke, levelBad, AlertSmoke
		if x.What == "problem" || x.What == "tamper" {
			m.Kind, m.Level, kind = MomentClimate, levelWarn, AlertClimate
		}
		if x.Value >= 0.5 {
			outside = whatNames[x.What][1] + " is reported by " + x.Name
		}
	} else if l, ok := s.store.Get().measure().Limits[x.Key]; ok {
		wait = time.Duration(l.Minutes) * time.Minute
		back := func(limit float64) float64 {
			if open == nil {
				return 0
			}
			return slack(x, limit)
		}
		switch {
		case l.High != nil && x.Value > *l.High-back(*l.High):
			outside = fmt.Sprintf("%s of %s is above %s", whatName(x.What), x.Name, x.shown(*l.High))
		case l.Low != nil && x.Value < *l.Low+back(*l.Low):
			outside = fmt.Sprintf("%s of %s is below %s", whatName(x.What), x.Name, x.shown(*l.Low))
		}
	}
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	if outside == "" {
		delete(s.beyond, x.Key)
		if open == nil {
			return
		}
		detail := ""
		if !yesNo(x) {
			detail = s.extreme(x, open.Time)
		}
		s.timeline.over(key, x.At, detail)
		s.alertOver(kind, key)
		return
	}
	if open == nil || x.At.Sub(open.Time) < 30*time.Minute { // not for days
		s.readings.closeLook(15 * time.Minute)
	}
	if open != nil {
		return
	}
	began, known := s.beyond[x.Key]
	if !known {
		if s.beyond == nil {
			s.beyond = map[string]time.Time{}
		}
		began = x.At
		s.beyond[x.Key] = began
	}
	if x.At.Sub(began) < wait {
		return
	}
	m.Time, m.Text = began, outside
	s.timeline.add(m)
	if open = s.timeline.lasting(key); open == nil {
		return
	}
	text := m.Text + "."
	if !yesNo(x) {
		text += " It is " + x.shown(x.Value) + " now."
	}
	if x.Room != "" {
		text += "\nRoom: " + x.Room
	}
	s.alert(kind, key, 0, m.Text, text)
}

// extreme says how far a value went since then.
func (s *Server) extreme(x Reading, since time.Time) string {
	l := s.readings.history([]string{x.Key}, since, x.At)[x.Key]
	if len(l) == 0 {
		return ""
	}
	lo, hi := math.Inf(1), math.Inf(-1)
	for _, p := range l {
		lo, hi = min(lo, p.Min), max(hi, p.Max)
	}
	return fmt.Sprintf("Lowest %s, highest %s.", x.shown(lo), x.shown(hi))
}

// sourceOf makes sensor:<ID> of sensor:<ID>/temperature.
func sourceOf(key string) string { s, _, _ := strings.Cut(key, "/"); return s }

// silentAfter is how long a sensor may say nothing. Many with a battery report only
// when something changes, and a smoke detector perhaps once a day.
func silentAfter(x Reading) time.Duration {
	if yesNo(x) {
		return 26 * time.Hour
	}
	return 4 * time.Hour
}

// watchReadings saves measured values and looks for those that stopped coming.
func (s *Server) watchReadings() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	s.pruneReadings()
	day := time.Now().YearDay()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		now := time.Now()
		s.readings.save(now, false)
		s.checkSilent(now)
		if now.YearDay() != day {
			day = now.YearDay()
			s.pruneReadings()
		}
	}
}

// pruneReadings keeps the histories from filling the drive with the settings.
func (s *Server) pruneReadings() {
	most := int64(0)
	if total, _ := diskSpace(s.cfg.DataDir); total > 0 {
		most = int64(total / 10)
	}
	s.readings.prune(time.Now(), s.store.Get().measure().Days, most)
	s.timeline.prune(time.Now(), 0, most)
}

func (s *Server) checkSilent(now time.Time) {
	limits := s.store.Get().measure().Limits
	for _, x := range s.readings.latest() {
		if _, limited := limits[x.Key]; !strings.HasPrefix(x.Key, "sensor:") || !limited && !yesNo(x) {
			continue // a UPS and SNMP have their own way to say so
		}
		key := "silent:" + x.Key
		if now.Sub(x.At) < silentAfter(x) {
			if s.timeline.lasting(key) != nil {
				s.timeline.over(key, x.At, "")
				s.alertOver(AlertClimate, key)
			}
			continue
		}
		text := x.Name + " does not report anything anymore"
		if s.timeline.lasting(key) == nil {
			s.timeline.add(Moment{Key: key, Time: x.At, Kind: MomentClimate, Level: levelWarn, Text: text, Detail: "Last value: " + whatName(x.What) + " " + x.shown(x.Value), Room: x.Room, Source: sourceOf(x.Key)})
			s.alert(AlertClimate, key, 0, text, text+". The last value came at "+x.At.In(s.store.Get().zone()).Format("2006-01-02 15:04")+". Check its battery and whether it is in range.")
		}
	}
}

// dropLimits ends everything about a source that was removed.
func (s *Server) dropLimits(source string) {
	s.readings.forget(source + "/")
	for _, key := range s.timeline.lastingKeys() {
		if strings.HasPrefix(key, "limit:"+source+"/") || strings.HasPrefix(key, "silent:"+source+"/") || strings.HasPrefix(key, source+"/") {
			s.timeline.over(key, time.Now(), "")
			for _, k := range []string{AlertClimate, AlertPower, AlertSmoke} {
				s.alertOver(k, key)
			}
		}
	}
}

// ---- the pages ----

type readingView struct {
	Reading
	Limit  *Limit `json:"limit"`
	State  string `json:"state"`           // empty, or the level of what is wrong
	YesNo  bool   `json:"yesNo,omitempty"` // 0 or 1
	Source string `json:"source"`
}

func (s *Server) readingViews(st *State) []readingView {
	limits := st.measure().Limits
	out := []readingView{}
	for _, x := range s.readings.latest() {
		v := readingView{Reading: x, YesNo: yesNo(x), Source: sourceOf(x.Key)}
		if l, ok := limits[x.Key]; ok {
			v.Limit = &l
		}
		for _, k := range []string{"limit:", "silent:"} {
			if m := s.timeline.lasting(k + x.Key); m != nil && v.State != levelBad {
				v.State = m.Level
			}
		}
		out = append(out, v)
	}
	return out
}

func (s *Server) measureRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("PUT /api/measure", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Days int `json:"days"`
		}
		if readJSON(w, r, &in) && s.save(w, func(st *State) error {
			m := st.measure()
			m.Days, st.Measure = in.Days, &m
			return st.checkMeasure()
		}) {
			s.events.add(r.Context(), 0, "Settings of measured values saved", nil)
			writeJSON(w, ok)
		}
	})
	// The key is in the body, because it contains a slash.
	mux.HandleFunc("PUT /api/measure/limit", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Key   string `json:"key"`
			Limit *Limit `json:"limit"` // null for none
		}
		if !readJSON(w, r, &in) {
			return
		}
		x, known := s.readings.get(in.Key)
		if !known {
			httpError(w, http.StatusNotFound, errors.New("this value is not measured anymore"))
			return
		}
		if !s.save(w, func(st *State) error {
			m := st.measure()
			if m.Limits = maps.Clone(m.Limits); m.Limits == nil {
				m.Limits = map[string]Limit{}
			}
			if in.Limit == nil {
				delete(m.Limits, in.Key)
			} else {
				m.Limits[in.Key] = *in.Limit
			}
			st.Measure = &m
			return st.checkMeasure()
		}) {
			return
		}
		s.events.add(r.Context(), 0, "Limits of "+x.title()+" saved", nil)
		s.checkLimit(x)
		writeJSON(w, ok)
	})
	mux.HandleFunc("GET /api/measure/history", func(w http.ResponseWriter, r *http.Request) {
		from, to, err := timeRange(r, 24*time.Hour)
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		keys := r.URL.Query()["key"]
		if len(keys) == 0 || len(keys) > 20 {
			httpError(w, http.StatusBadRequest, errors.New("choose between 1 and 20 values"))
			return
		}
		out := map[string][]Point{}
		for k, l := range s.historyOf(r.Context(), keys, from, to) {
			out[k] = thin(l, 600)
		}
		writeJSON(w, out)
	})
}

// timeRange reads from and to of an address, in Unix milliseconds.
func timeRange(r *http.Request, usual time.Duration) (from, to time.Time, err error) {
	get := func(name string, t time.Time) time.Time {
		v := r.URL.Query().Get(name)
		if v == "" {
			return t
		}
		n, e := strconv.ParseInt(v, 10, 64)
		if e != nil || n < 0 || n > 1e14 {
			err = errors.New("the time is not valid")
		}
		return time.UnixMilli(n)
	}
	to = get("to", time.Now())
	from = get("from", to.Add(-usual))
	if err == nil && !from.Before(to) {
		err = errors.New("the end must be after the beginning")
	}
	if err == nil && to.Sub(from) > 3*366*24*time.Hour {
		err = errors.New("choose a time of up to three years")
	}
	return from, to, err
}

// lastingKeys lists the keys of everything that is not over.
func (t *timeline) lastingKeys() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Collect(maps.Keys(t.open))
}
