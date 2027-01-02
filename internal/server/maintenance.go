package server

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Maintenance: what people look at and measure by hand, such as the fuel of a generator
// or the conductance of the batteries of a UPS. Here is what there is to maintain and
// what has to be done to it. maintainlog.go keeps what was found, maintainwork.go opens
// and closes the jobs, and maintainapi.go has the addresses. The automatic test of
// backups is a schedule, see backuptest.go.

// Equipment is something that is maintained.
type Equipment struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Kind  string `json:"kind"` // of equipmentKinds
	Room  string `json:"room,omitempty"`
	Model string `json:"model,omitempty"`
	Notes string `json:"notes,omitempty"`
	UPS   string `json:"ups,omitempty"` // in the list of UPSs, for its own battery test
	// Strings are batteries in series, which are measured one by one.
	Strings []*BatteryString `json:"strings,omitempty"`
	// Gone is set in place of deleting it when it has a logbook.
	Gone bool `json:"gone,omitempty"`
}

var equipmentKinds = []string{"generator", "ups", "battery", "cooling", "server", "safety", "other"}

// BatteryString is a row of batteries that are connected in series.
type BatteryString struct {
	ID    string   `json:"id"`
	Name  string   `json:"name"`
	Count int      `json:"count"`
	Model string   `json:"model,omitempty"`
	Since string   `json:"since,omitempty"` // the day it was installed
	Maker *float64 `json:"maker,omitempty"` // value of a new battery, as its maker says
	// Replaced has the batteries that are newer than the string, by number.
	Replaced map[int]time.Time `json:"replaced,omitempty"`
}

// Kinds of routines.
const (
	RoutineForm    = "form"
	RoutineBattery = "battery" // measures each battery of the equipment
	RoutineUPS     = "ups"     // this server starts the battery test of the UPS by itself
)

// Kinds of fields in a form.
const (
	FieldNumber = "number"
	FieldDate   = "date"
	FieldYes    = "yes" // yes or no
	FieldChoice = "choice"
	FieldText   = "text"
)

// FormField is one thing to enter. Its ID stays when it gets another name.
type FormField struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`
	Hint     string   `json:"hint,omitempty"`
	Unit     string   `json:"unit,omitempty"`
	Low      *float64 `json:"low,omitempty"`
	High     *float64 `json:"high,omitempty"`
	Choices  []string `json:"choices,omitempty"`
	Bad      []string `json:"bad,omitempty"`      // answers that need attention, of Choices or yes and no
	Hours    bool     `json:"hours,omitempty"`    // it is the counter of the equipment's running hours
	Optional bool     `json:"optional,omitempty"` // it can stay empty
}

// What the testers for batteries measure.
const (
	MeasureConductance = "conductance" // siemens, the same as mhos. Sinks with age
	MeasureResistance  = "resistance"  // milliohms. Rises with age
)

// BatteryCheck says what is measured at each battery, and what is too little.
type BatteryCheck struct {
	Measure string   `json:"measure"`
	Warn    float64  `json:"warn"`           // percent of the new battery
	Bad     float64  `json:"bad"`            //
	Warmer  float64  `json:"warmer"`         // degrees above the room, 0 for no look at it
	Low     *float64 `json:"low,omitempty"`  // volts of one battery
	High    *float64 `json:"high,omitempty"` //
}

// Routine is done again and again, or when somebody wants to.
type Routine struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	Kind      string        `json:"kind"`
	Equipment string        `json:"equipment"`
	Steps     string        `json:"steps,omitempty"` // what to do
	Fields    []FormField   `json:"fields"`
	Battery   *BatteryCheck `json:"battery,omitempty"`

	Every int     `json:"every"` // 0 for only by hand or by hours
	Unit  string  `json:"unit"`  // day, week, month or year
	First string  `json:"first"` // the day it is due for the first time
	Hours float64 `json:"hours"` // also due after so many running hours, 0 for never

	Lead   int  `json:"lead"` // days before it is due that the job begins
	Late   int  `json:"late"` // days after which it is reported
	Ticket bool `json:"ticket"`
	Off    bool `json:"off"`

	// What is known about it. Due is empty while no day is planned.
	Due       string      `json:"due,omitempty"`
	LastDone  time.Time   `json:"lastDone,omitzero"`
	LastHours *float64    `json:"lastHours,omitempty"`
	LastLevel string      `json:"lastLevel,omitempty"`
	DoneFor   string      `json:"doneFor,omitempty"` // the planned day that was done last, as somebody can be early
	Job       *RoutineJob `json:"job,omitempty"`
	Left      *LeftTicket `json:"left,omitempty"`
}

// LeftTicket stayed open because something was wrong.
type LeftTicket struct {
	Ticket int    `json:"ticket"`
	Link   string `json:"link"`
}

// RoutineJob is work that is waiting for somebody.
type RoutineJob struct {
	Due    string    `json:"due"` // a day
	ByHour bool      `json:"byHour,omitempty"`
	Opened time.Time `json:"opened"`
	Ticket int       `json:"ticket,omitempty"`
	Link   string    `json:"link,omitempty"`
	Error  string    `json:"error,omitempty"` // why there is no ticket, or no test of the UPS
	Tried  time.Time `json:"tried,omitzero"`
	Began  time.Time `json:"began,omitzero"` // the battery test of a UPS
}

const (
	maxEquipment = 2000
	maxRoutines  = 3000
	maxFields    = 60
	maxStrings   = 50
	maxBatteries = 500
	dayForm      = "2006-01-02"
)

var (
	equipmentIDRE = regexp.MustCompile(`^q[0-9a-f]{8}$`)
	routineIDRE   = regexp.MustCompile(`^h[0-9a-f]{8}$`)
	fieldIDRE     = regexp.MustCompile(`^[a-z0-9]{1,16}$`)
	errEquipment  = errors.New("that equipment does not exist any more")
	errRoutine    = errors.New("that routine does not exist any more")
)

func (s *State) equipment(id string) *Equipment {
	for _, x := range s.Equipment {
		if x.ID == id {
			return x
		}
	}
	return nil
}

func (s *State) routine(id string) *Routine {
	for _, x := range s.Routines {
		if x.ID == id {
			return x
		}
	}
	return nil
}

func (x *Equipment) batteries(id string) *BatteryString {
	for _, b := range x.Strings {
		if b.ID == id {
			return b
		}
	}
	return nil
}

// cleanText is for what people write in several lines.
func cleanText(s string, most int) (string, error) {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	if utf8.RuneCountInString(s) > most || strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) {
		return "", fmt.Errorf("a text can have up to %d characters", most)
	}
	return s, nil
}

func finite(l ...*float64) bool {
	return !slices.ContainsFunc(l, func(v *float64) bool { return v != nil && (math.IsNaN(*v) || math.Abs(*v) > 1e12) })
}

func checkRange(what string, low, high *float64) error {
	if !finite(low, high) || low != nil && high != nil && *low > *high {
		return fmt.Errorf("%s: the lowest value must be below the highest", what)
	}
	return nil
}

func checkDay(d string) error {
	t, err := time.Parse(dayForm, d)
	if err != nil || t.Year() < 1970 || t.Year() > 2200 {
		return errors.New("a day looks like 2027-01-31")
	}
	return nil
}

func (s *State) checkEquipment(x *Equipment) (err error) {
	if x.Name, err = cleanName("equipment", x.Name); err != nil {
		return err
	}
	if !slices.Contains(equipmentKinds, x.Kind) {
		return errors.New("choose what kind of equipment it is")
	}
	if x.Room != "" && s.room(x.Room) == nil {
		return errors.New("that room does not exist any more")
	}
	if x.UPS != "" && s.ups(x.UPS) == nil {
		return errors.New("that UPS is not in the list any more")
	}
	if x.Model, err = cleanText(x.Model, 200); err != nil {
		return err
	}
	if x.Notes, err = cleanText(x.Notes, 4000); err != nil {
		return err
	}
	if len(x.Strings) > maxStrings {
		return fmt.Errorf("one piece of equipment can have up to %d strings", maxStrings)
	}
	names, ids := map[string]bool{}, map[string]bool{}
	for _, b := range x.Strings {
		if b == nil {
			return errors.New("a string is missing")
		}
		if b.Name, err = cleanName("string of batteries", b.Name); err != nil {
			return err
		}
		if n := strings.ToLower(b.Name); names[n] {
			return errors.New("two strings have the same name")
		} else {
			names[n] = true
		}
		if b.Count < 1 || b.Count > maxBatteries {
			return fmt.Errorf("a string has between 1 and %d batteries", maxBatteries)
		}
		if b.Model, err = cleanText(b.Model, 200); err != nil {
			return err
		}
		if b.Since != "" {
			if err := checkDay(b.Since); err != nil {
				return err
			}
		}
		if b.Maker != nil && (*b.Maker <= 0 || !finite(b.Maker)) {
			return errors.New("the maker's value must be more than 0")
		}
		if b.ID != "" && (!fieldIDRE.MatchString(b.ID) || ids[b.ID]) {
			return errors.New("a string is not valid")
		}
		ids[b.ID] = b.ID != ""
	}
	for _, y := range s.Equipment {
		if y.ID != x.ID && !y.Gone && !x.Gone && y.Room == x.Room && strings.EqualFold(y.Name, x.Name) {
			return errors.New("other equipment in this room already has that name")
		}
	}
	return nil
}

func (s *State) putEquipment(x *Equipment) error {
	old := s.equipment(x.ID)
	if x.ID != "" && old == nil {
		return errEquipment
	}
	if err := s.checkEquipment(x); err != nil {
		return err
	}
	for _, b := range x.Strings {
		b.Replaced = nil
		if old != nil { // what was replaced is changed by replaceBatteries only
			if o := old.batteries(b.ID); b.ID != "" && o != nil {
				b.Replaced = o.Replaced
			}
		}
		if b.ID == "" {
			b.ID = randomHex(4)
		}
	}
	if old != nil {
		for _, r := range s.Routines {
			if r.Equipment == x.ID && (r.Kind == RoutineBattery && len(x.Strings) == 0 || r.Kind == RoutineUPS && x.UPS == "") {
				return fmt.Errorf("the routine %s needs what you removed. Delete it first", r.Name)
			}
		}
		x.Gone = old.Gone
		*old = *x
		return nil
	}
	if len(s.Equipment) >= maxEquipment {
		return errors.New("there is too much equipment")
	}
	x.ID, x.Gone = "q"+randomHex(4), false
	s.Equipment = append(s.Equipment, x)
	return nil
}

func (f *FormField) check() (err error) {
	if f.Name, err = cleanName("field", f.Name); err != nil {
		return err
	}
	if f.Hint, err = cleanText(f.Hint, 300); err != nil {
		return err
	}
	if f.Unit = strings.TrimSpace(f.Unit); utf8.RuneCountInString(f.Unit) > 12 {
		return errors.New("a unit can have up to 12 characters")
	}
	if f.Kind != FieldNumber {
		f.Unit, f.Low, f.High, f.Hours = "", nil, nil, false
	} else if err := checkRange(f.Name, f.Low, f.High); err != nil {
		return err
	}
	switch f.Kind {
	case FieldNumber, FieldDate, FieldText:
		f.Choices, f.Bad = nil, nil
	case FieldYes:
		f.Choices = nil
		if slices.ContainsFunc(f.Bad, func(b string) bool { return b != "yes" && b != "no" }) {
			return fmt.Errorf("%s: choose which answer needs attention", f.Name)
		}
	case FieldChoice:
		if len(f.Choices) < 2 || len(f.Choices) > 30 {
			return fmt.Errorf("%s: enter between 2 and 30 answers to choose from", f.Name)
		}
		for i := range f.Choices {
			if f.Choices[i], err = cleanName("answer", f.Choices[i]); err != nil || slices.Contains(f.Choices[:i], f.Choices[i]) {
				return fmt.Errorf("%s: the answers must be different and have up to 60 characters", f.Name)
			}
		}
		if slices.ContainsFunc(f.Bad, func(b string) bool { return !slices.Contains(f.Choices, b) }) {
			return fmt.Errorf("%s: an answer that needs attention is not among the answers", f.Name)
		}
	default:
		return fmt.Errorf("%s: choose what is entered", f.Name)
	}
	return nil
}

func (s *State) checkRoutine(x *Routine) (err error) {
	if x.Name, err = cleanName("routine", x.Name); err != nil {
		return err
	}
	e := s.equipment(x.Equipment)
	if e == nil || e.Gone {
		return errEquipment
	}
	if x.Steps, err = cleanText(x.Steps, 8000); err != nil {
		return err
	}
	if x.Fields == nil {
		x.Fields = []FormField{}
	}
	if len(x.Fields) > maxFields {
		return fmt.Errorf("a form can have up to %d fields", maxFields)
	}
	ids, hours := map[string]bool{}, 0
	for i := range x.Fields {
		f := &x.Fields[i]
		if err := f.check(); err != nil {
			return err
		}
		if f.ID != "" && (!fieldIDRE.MatchString(f.ID) || ids[f.ID]) {
			return errors.New("a field is not valid")
		}
		ids[f.ID] = f.ID != ""
		if f.Hours {
			hours++
		}
	}
	if hours > 1 {
		return errors.New("only one field can be the counter of running hours")
	}
	switch x.Kind {
	case RoutineForm:
		x.Battery = nil
		if len(x.Fields) == 0 && x.Steps == "" {
			return errors.New("add at least one field, or say what has to be done")
		}
	case RoutineBattery:
		if len(e.Strings) == 0 {
			return errors.New("enter the batteries of the equipment first")
		}
		b := x.Battery
		if b == nil || b.Measure != MeasureConductance && b.Measure != MeasureResistance {
			return errors.New("choose what the tester measures")
		}
		if !(b.Bad > 0 && b.Bad <= b.Warn && b.Warn <= 100) {
			return errors.New("the limits must be between 1 and 100 percent, and the one for replacing below the one for watching")
		}
		if !(b.Warmer >= 0 && b.Warmer <= 50) {
			return errors.New("the degrees above the room must be between 0 and 50")
		}
		if err := checkRange("voltage of a battery", b.Low, b.High); err != nil {
			return err
		}
	case RoutineUPS:
		x.Battery, x.Fields, x.Hours, x.Lead = nil, []FormField{}, 0, 0
		if e.UPS == "" {
			return errors.New("choose the UPS in the equipment first")
		}
		if x.Every == 0 {
			return errors.New("choose how often this server tests the batteries")
		}
	default:
		return errors.New("choose the kind of routine")
	}
	if x.Every < 0 || x.Every > 1000 || x.Every > 0 && !slices.Contains([]string{"day", "week", "month", "year"}, x.Unit) {
		return errors.New("choose how often it has to be done")
	}
	if x.Every == 0 {
		x.Unit, x.First = "", ""
	} else if err := checkDay(x.First); err != nil {
		return fmt.Errorf("the first time: %w", err)
	}
	if !(x.Hours >= 0 && x.Hours <= 1e6) {
		return errors.New("the running hours are not valid")
	}
	if x.Hours > 0 && hours == 0 && !s.countsHours(x.Equipment) {
		return errors.New("a form of this equipment needs a field for the running hours, otherwise nobody knows when it is due")
	}
	if !finite(x.LastHours) || x.LastHours != nil && *x.LastHours < 0 {
		return errors.New("the running hours of the last time are not valid")
	}
	if x.Lead < 0 || x.Lead > 90 || x.Late < 0 || x.Late > 365 {
		return errors.New("the job can begin up to 90 days before, and be reported up to 365 days after the day")
	}
	if f, err := time.Parse(dayForm, x.First); x.Every > 0 && err == nil && x.Lead > 0 && !f.AddDate(0, 0, x.Lead).Before(addUnits(f, x.Every, x.Unit)) {
		return errors.New("the job would begin before the one before it is due. Choose fewer days")
	}
	for _, y := range s.Routines {
		if y.ID != x.ID && y.Equipment == x.Equipment && strings.EqualFold(y.Name, x.Name) {
			return errors.New("another routine of this equipment already has that name")
		}
	}
	return nil
}

// countsHours says whether a form of this equipment asks for its running hours.
func (s *State) countsHours(equipment string) bool {
	return slices.ContainsFunc(s.Routines, func(r *Routine) bool {
		return r.Equipment == equipment && slices.ContainsFunc(r.Fields, func(f FormField) bool { return f.Hours })
	})
}

func (s *State) putRoutine(x *Routine) error {
	old := s.routine(x.ID)
	if x.ID != "" && old == nil {
		return errRoutine
	}
	if err := s.checkRoutine(x); err != nil {
		return err
	}
	for i := range x.Fields {
		if x.Fields[i].ID == "" {
			x.Fields[i].ID = randomHex(4)
		}
	}
	x.Job, x.LastLevel, x.DoneFor, x.Left = nil, "", "", nil
	if old != nil {
		if old.Equipment != x.Equipment || old.Kind != x.Kind {
			return errors.New("a routine stays with its equipment. Make a new one")
		}
		x.Job, x.LastLevel, x.Left, x.LastDone = old.Job, old.LastLevel, old.Left, old.LastDone
		if x.First == old.First && x.Every == old.Every && x.Unit == old.Unit {
			x.DoneFor = old.DoneFor
		}
	}
	x.Due = x.nextDue(s.zone())
	if x.Job != nil && (x.Off || !x.Job.ByHour && x.Job.Due != x.Due) && x.Job.Ticket == 0 {
		x.Job = nil // it is planned anew
	}
	s.tellAbout(AlertMaintenance)
	if old != nil {
		*old = *x
		return s.hoursCounted()
	}
	if len(s.Routines) >= maxRoutines {
		return errors.New("there are too many routines")
	}
	x.ID = "h" + randomHex(4)
	s.Routines = append(s.Routines, x)
	return nil
}

// checkMaintenance is for a backup that is restored.
func (s *State) checkMaintenance() error {
	bad := errors.New("its list of maintenance routines is damaged")
	ids := map[string]bool{}
	for _, x := range s.Equipment {
		if x == nil || !equipmentIDRE.MatchString(x.ID) || ids[x.ID] || s.checkEquipment(x) != nil {
			return bad
		}
		ids[x.ID] = true
	}
	for _, x := range s.Routines {
		if x == nil || !routineIDRE.MatchString(x.ID) || ids[x.ID] || s.checkRoutine(x) != nil {
			return bad
		}
		ids[x.ID] = true
	}
	return nil
}

// ---- when it is due ----

// addUnits counts from a day. In short months it is the last day.
func addUnits(d time.Time, n int, unit string) time.Time {
	switch unit {
	case "day":
		return d.AddDate(0, 0, n)
	case "week":
		return d.AddDate(0, 0, 7*n)
	case "year":
		n *= 12
	}
	first := time.Date(d.Year(), d.Month()+time.Month(n), 1, 0, 0, 0, 0, time.UTC)
	last := first.AddDate(0, 1, -1).Day()
	return first.AddDate(0, 0, min(d.Day(), last)-1)
}

// nextDue is the day it is due next, or empty. A routine by days keeps to its plan:
// what was done a bit early or late counts for the planned day that is nearest. One that
// also goes by running hours counts from the day it was done.
func (x *Routine) nextDue(z *time.Location) string {
	if x.Every == 0 || x.Off {
		return ""
	}
	first, err := time.Parse(dayForm, x.First)
	if err != nil {
		return ""
	}
	if x.LastDone.IsZero() {
		return x.First
	}
	last := x.LastDone.In(z)
	done := time.Date(last.Year(), last.Month(), last.Day(), 0, 0, 0, 0, time.UTC)
	if x.Hours > 0 {
		return addUnits(done, x.Every, x.Unit).Format(dayForm)
	}
	half := addUnits(first, x.Every, x.Unit).Sub(first) / 2
	n := 0
	if d := done.Sub(first); d > 0 { // near the right one, as months differ
		n = max(0, int(d/(2*half+24*time.Hour))-1)
	}
	for ; n < 200000; n++ {
		if d := addUnits(first, n*x.Every, x.Unit); d.After(done) && d.Sub(done) >= half {
			if day := d.Format(dayForm); day > x.DoneFor {
				return day
			}
		}
	}
	return ""
}

// hoursLeft is how long the equipment can still run until the routine is due.
func (x *Routine) hoursLeft(now *float64) (float64, bool) {
	if x.Hours <= 0 || now == nil || x.Off {
		return 0, false
	}
	from := 0.0
	if x.LastHours != nil {
		from = *x.LastHours
	}
	return from + x.Hours - *now, true
}

func daysBetween(a, b string) int {
	x, err1 := time.Parse(dayForm, a)
	y, err2 := time.Parse(dayForm, b)
	if err1 != nil || err2 != nil {
		return 0
	}
	return int(y.Sub(x).Hours() / 24)
}

func num(v float64) *float64 { return &v }

// ---- ready-made routines ----

// ReadyRoutine is a starting point. Its limits are common ones, and the maker's count first.
type ReadyRoutine struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	For   string `json:"for"` // of equipmentKinds
	Steps string `json:"steps"`
	Every int    `json:"every"`
	Unit  string `json:"unit"`

	Hours   float64       `json:"hours"`
	Fields  []FormField   `json:"fields"`
	Battery *BatteryCheck `json:"battery,omitempty"`
}

var readyRoutines = []ReadyRoutine{
	{Name: "Check the generator", Kind: RoutineForm, For: "generator", Every: 1, Unit: "week", Steps: "Look at the generator while it is off, then let it run for a few minutes and read its display.", Fields: []FormField{
		{Name: "Fuel level", Kind: FieldNumber, Unit: "%", Low: num(50), High: num(100)},
		{Name: "Oil level", Kind: FieldChoice, Choices: []string{"Full", "Between the marks", "Too low", "Too high"}, Bad: []string{"Too low", "Too high"}},
		{Name: "Coolant level", Kind: FieldChoice, Choices: []string{"Good", "Too low"}, Bad: []string{"Too low"}},
		{Name: "Running hours", Kind: FieldNumber, Unit: "h", Hours: true},
		{Name: "Frequency", Kind: FieldNumber, Unit: "Hz", Low: num(58), High: num(62), Hint: "For 60 Hz. Change the limits where the mains has 50 Hz."},
		{Name: "Voltage", Kind: FieldNumber, Unit: "V", Optional: true},
		{Name: "Oil pressure", Kind: FieldNumber, Unit: "psi", Optional: true, Hint: "Enter the limits from the maker."},
		{Name: "Coolant temperature", Kind: FieldNumber, Unit: "°C", Optional: true},
		{Name: "Voltage of the starter battery", Kind: FieldNumber, Unit: "V", Low: num(12.4), High: num(14.8), Optional: true, Hint: "For a 12 V battery."},
		{Name: "Leaks, damage or unusual noise", Kind: FieldYes, Bad: []string{"yes"}},
	}},
	{Name: "Run the generator under load", Kind: RoutineForm, For: "generator", Every: 1, Unit: "month", Steps: "Let the generator carry the load for at least 30 minutes, and read the values near the end.", Fields: []FormField{
		{Name: "Load", Kind: FieldNumber, Unit: "%", Low: num(30), High: num(100)},
		{Name: "Minutes under load", Kind: FieldNumber, Unit: "min", Low: num(30)},
		{Name: "Seconds until it took over", Kind: FieldNumber, Unit: "s", High: num(10), Optional: true},
		{Name: "Frequency", Kind: FieldNumber, Unit: "Hz", Low: num(58), High: num(62)},
		{Name: "Oil pressure", Kind: FieldNumber, Unit: "psi", Optional: true},
		{Name: "Coolant temperature", Kind: FieldNumber, Unit: "°C", Optional: true},
		{Name: "Running hours", Kind: FieldNumber, Unit: "h", Hours: true},
		{Name: "Back on the mains without a problem", Kind: FieldYes, Bad: []string{"no"}},
	}},
	{Name: "Change the oil and filters", Kind: RoutineForm, For: "generator", Every: 1, Unit: "year", Hours: 250, Fields: []FormField{
		{Name: "Oil changed on", Kind: FieldDate},
		{Name: "Oil filter changed on", Kind: FieldDate},
		{Name: "Fuel filter changed on", Kind: FieldDate, Optional: true},
		{Name: "Air filter changed on", Kind: FieldDate, Optional: true},
		{Name: "Kind of oil", Kind: FieldText, Optional: true},
		{Name: "Running hours", Kind: FieldNumber, Unit: "h", Hours: true},
	}},
	{Name: "Change the coolant", Kind: RoutineForm, For: "generator", Every: 2, Unit: "year", Fields: []FormField{
		{Name: "Coolant changed on", Kind: FieldDate},
		{Name: "Protects down to", Kind: FieldNumber, Unit: "°C", High: num(-30), Optional: true},
		{Name: "Running hours", Kind: FieldNumber, Unit: "h", Hours: true, Optional: true},
	}},
	{Name: "Measure the batteries", Kind: RoutineBattery, For: "battery", Every: 3, Unit: "month", Steps: "Use insulated tools, and take off rings and watches. Always measure at the same place on the posts, and in the same state of charge.",
		Battery: &BatteryCheck{Measure: MeasureConductance, Warn: 80, Bad: 60, Warmer: 10}, Fields: []FormField{
			{Name: "A battery is swollen or leaks", Kind: FieldYes, Bad: []string{"yes"}},
			{Name: "Connections are tight and clean", Kind: FieldYes, Bad: []string{"no"}},
		}},
	{Name: "Battery test of the UPS", Kind: RoutineUPS, For: "ups", Every: 1, Unit: "month"},
	{Name: "Look at the UPS", Kind: RoutineForm, For: "ups", Every: 3, Unit: "month", Fields: []FormField{
		{Name: "Load", Kind: FieldNumber, Unit: "%", High: num(80)},
		{Name: "Minutes left on battery", Kind: FieldNumber, Unit: "min", Optional: true},
		{Name: "A battery is swollen or leaks", Kind: FieldYes, Bad: []string{"yes"}},
		{Name: "Fans and air openings are free of dust", Kind: FieldYes, Bad: []string{"no"}},
		{Name: "Batteries replaced on", Kind: FieldDate, Optional: true},
	}},
	{Name: "Test a backup by hand", Kind: RoutineForm, For: "server", Every: 6, Unit: "month", Steps: "1. Choose a backup of an important PC or server, and restore it to a spare drive or a VM that is not connected to the network.\n2. Start it, and sign in.\n3. Open a few files and the most important program.\n4. Write down how long it took.", Fields: []FormField{
		{Name: "Which backup", Kind: FieldText},
		{Name: "Date of the backup", Kind: FieldDate},
		{Name: "Minutes until it was usable", Kind: FieldNumber, Unit: "min"},
		{Name: "It starts, and somebody can sign in", Kind: FieldYes, Bad: []string{"no"}},
		{Name: "The files open", Kind: FieldYes, Bad: []string{"no"}},
		{Name: "The important programs work", Kind: FieldYes, Bad: []string{"no"}},
	}},
	{Name: "Check the air conditioning", Kind: RoutineForm, For: "cooling", Every: 3, Unit: "month", Fields: []FormField{
		{Name: "Room temperature", Kind: FieldNumber, Unit: "°C", Low: num(18), High: num(27)},
		{Name: "Air that comes out", Kind: FieldNumber, Unit: "°C", Optional: true},
		{Name: "Filter", Kind: FieldChoice, Choices: []string{"Clean", "Cleaned", "Replaced", "Dirty"}, Bad: []string{"Dirty"}},
		{Name: "The water drains", Kind: FieldYes, Bad: []string{"no"}},
	}},
	{Name: "Clean the server and check its fans", Kind: RoutineForm, For: "server", Every: 6, Unit: "month", Fields: []FormField{
		{Name: "All fans turn", Kind: FieldYes, Bad: []string{"no"}},
		{Name: "No warning light is on", Kind: FieldYes, Bad: []string{"no"}},
		{Name: "Dust removed", Kind: FieldYes},
	}},
	{Name: "Look at the fire extinguisher", Kind: RoutineForm, For: "safety", Every: 1, Unit: "month", Fields: []FormField{
		{Name: "It is in its place and easy to reach", Kind: FieldYes, Bad: []string{"no"}},
		{Name: "The pressure is in the green range", Kind: FieldYes, Bad: []string{"no"}},
		{Name: "Last service by a professional", Kind: FieldDate, Optional: true},
	}},
	{Name: "Test the emergency lights", Kind: RoutineForm, For: "safety", Every: 1, Unit: "month", Fields: []FormField{
		{Name: "All lights came on", Kind: FieldYes, Bad: []string{"no"}},
		{Name: "Which ones did not", Kind: FieldText, Optional: true},
	}},
}
