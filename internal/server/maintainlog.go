package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// The logbook: what was entered or measured, by whom, and what was wrong. There is a file
// for each year with a line for each version of an entry, and the last line with an ID
// counts. Nothing is ever deleted, and a correction keeps what was there before.

// Kinds of entries besides those of routines.
const (
	EntryNote     = "note"     // without a form
	EntryReplaced = "replaced" // batteries
	EntryTest     = "test"     // of a backup, see backuptest.go
)

// LogEntry is a form that was filled in.
type LogEntry struct {
	ID        string        `json:"id"` // the browser makes it, so that sending it twice does no harm
	Equipment string        `json:"equipment"`
	Routine   string        `json:"routine,omitempty"`
	Kind      string        `json:"kind"`
	Name      string        `json:"name"` // of the routine at that time
	At        time.Time     `json:"at"`   // when it was done
	Saved     time.Time     `json:"saved"`
	By        string        `json:"by"`                // the person
	Account   string        `json:"account,omitempty"` // that was signed in
	Values    []LogValue    `json:"values,omitempty"`
	Strings   []LogString   `json:"strings,omitempty"`
	Battery   *BatteryCheck `json:"battery,omitempty"` // what was measured, and the limits
	Replaced  []LogSwap     `json:"replaced,omitempty"`
	Note      string        `json:"note,omitempty"`
	Level     string        `json:"level,omitempty"` // levelBad, levelWarn or empty
	Found     []string      `json:"found,omitempty"` // what is wrong, as sentences without a period
	Ticket    int           `json:"ticket,omitempty"`
	Link      string        `json:"link,omitempty"`
	Pictures  []LogPicture  `json:"pictures,omitempty"`
	Was       []LogChange   `json:"was,omitempty"` // earlier versions, the first one first
}

// LogValue is the answer to a field. The name and the limits are those of that time.
type LogValue struct {
	Field  string   `json:"field"`
	Name   string   `json:"name"`
	Kind   string   `json:"kind"`
	Unit   string   `json:"unit,omitempty"`
	Number *float64 `json:"number,omitempty"`
	Text   string   `json:"text,omitempty"`
	Level  string   `json:"level,omitempty"`

	Low     *float64 `json:"low,omitempty"`
	High    *float64 `json:"high,omitempty"`
	Choices []string `json:"choices,omitempty"`
	Bad     []string `json:"bad,omitempty"`
}

// LogSwap is about batteries that were replaced.
type LogSwap struct {
	ID    string `json:"id"` // of the string
	Name  string `json:"name"`
	Cells []int  `json:"cells"`
}

// LogString has the measured values of one string of batteries.
type LogString struct {
	ID    string    `json:"id"`
	Name  string    `json:"name"`
	Volts *float64  `json:"volts,omitempty"` // of the whole string
	Amps  *float64  `json:"amps,omitempty"`  // float current
	Room  *float64  `json:"room,omitempty"`  // temperature, °C
	Cells []LogCell `json:"cells"`
}

// LogCell is one battery.
type LogCell struct {
	N       int      `json:"n"`
	Value   *float64 `json:"value,omitempty"` // conductance or resistance
	Volts   *float64 `json:"volts,omitempty"`
	Temp    *float64 `json:"temp,omitempty"`
	Percent *float64 `json:"percent,omitempty"` // of the same battery when it was new
	First   bool     `json:"first,omitempty"`   // later values are compared with this one
	Level   string   `json:"level,omitempty"`
}

// LogChange is a version that was corrected.
type LogChange struct {
	By      string      `json:"by"` // who corrected it
	At      time.Time   `json:"at"`
	Why     string      `json:"why"`
	Values  []LogValue  `json:"values,omitempty"`
	Strings []LogString `json:"strings,omitempty"`
	Note    string      `json:"note,omitempty"`
	Done    time.Time   `json:"done"` // what At was
	Level   string      `json:"level,omitempty"`
}

type logbook struct {
	dir string // empty: only in memory

	mu   sync.Mutex
	read bool
	m    map[string][]*LogEntry // by equipment, the oldest first. Entries are never changed in place
}

var (
	logIDRE   = regexp.MustCompile(`^[0-9a-f]{16}$`)
	logYearRE = regexp.MustCompile(`^\d{4}\.jsonl$`)
)

// load needs the lock.
func (l *logbook) load() {
	if l.read {
		return
	}
	l.read, l.m = true, map[string][]*LogEntry{}
	if l.dir == "" {
		return
	}
	files, _ := os.ReadDir(l.dir)
	last := map[string]*LogEntry{}
	for _, f := range files {
		if !logYearRE.MatchString(f.Name()) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(l.dir, f.Name()))
		if err != nil {
			log.Print("maintenance: ", err)
			continue
		}
		r := bufio.NewScanner(bytes.NewReader(b))
		r.Buffer(nil, 64<<20)
		for r.Scan() {
			x := &LogEntry{}
			if json.Unmarshal(r.Bytes(), x) == nil && logIDRE.MatchString(x.ID) { // otherwise half a line after a power cut
				last[x.ID] = x
			}
		}
		if err := r.Err(); err != nil {
			log.Print("maintenance: ", err)
		}
	}
	for _, x := range last {
		l.m[x.Equipment] = append(l.m[x.Equipment], x)
	}
	for _, x := range l.m {
		sortLog(x)
	}
}

func sortLog(l []*LogEntry) {
	slices.SortStableFunc(l, func(a, b *LogEntry) int {
		if n := a.At.Compare(b.At); n != 0 {
			return n
		}
		return a.Saved.Compare(b.Saved)
	})
}

// of returns the entries of one piece of equipment, the oldest first.
func (l *logbook) of(equipment string) []*LogEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.load()
	return slices.Clone(l.m[equipment])
}

func (l *logbook) get(id string) *LogEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.load()
	for _, x := range l.m {
		if i := slices.IndexFunc(x, func(y *LogEntry) bool { return y.ID == id }); i >= 0 {
			return x[i]
		}
	}
	return nil
}

// put saves an entry, or another version of one. It is on the drive when this returns.
func (l *logbook) put(x *LogEntry) error {
	b, err := json.Marshal(x)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.load()
	if l.dir != "" {
		// Versions of an entry share a file, whatever year it is now.
		if err := appendSynced(filepath.Join(l.dir, x.Saved.UTC().Format("2006")+".jsonl"), append(b, '\n')); err != nil {
			return fmt.Errorf("the entry could not be saved: %w", err)
		}
	}
	list := slices.Clone(l.m[x.Equipment])
	if i := slices.IndexFunc(list, func(y *LogEntry) bool { return y.ID == x.ID }); i >= 0 {
		list[i] = x
	} else {
		list = append(list, x)
	}
	sortLog(list)
	l.m[x.Equipment] = list
	return nil
}

// runningHours is the last counter that was read, or nil.
func runningHours(l []*LogEntry, st *State, equipment string) *float64 {
	is := map[string]bool{}
	for _, r := range st.Routines {
		for _, f := range r.Fields {
			if r.Equipment == equipment && f.Hours {
				is[r.ID+"/"+f.ID] = true
			}
		}
	}
	for _, x := range slices.Backward(l) {
		for _, v := range x.Values {
			if v.Number != nil && is[x.Routine+"/"+v.Field] {
				return v.Number
			}
		}
	}
	return nil
}

// ---- what is right and what is not ----

// trim writes a number without zeros that say nothing.
func trim(v float64) string {
	s := fmt.Sprintf("%.3f", v)
	return strings.TrimSuffix(strings.TrimRight(s, "0"), ".")
}

func withUnit(v float64, unit string) string {
	if unit == "%" || unit == "" {
		return trim(v) + unit
	}
	return trim(v) + " " + unit
}

func outside(v float64, low, high *float64) (string, bool) {
	switch {
	case low != nil && v < *low:
		return "below " + trim(*low), true
	case high != nil && v > *high:
		return "above " + trim(*high), true
	}
	return "", false
}

// judgeValues checks the answers of a form and says what is wrong. in has them by field.
func judgeValues(fields []FormField, in map[string]LogValue) (out []LogValue, found []string, err error) {
	known := 0
	for _, f := range fields {
		x, ok := in[f.ID]
		if ok {
			known++
		}
		v := LogValue{Field: f.ID, Name: f.Name, Kind: f.Kind, Unit: f.Unit, Low: f.Low, High: f.High, Choices: f.Choices, Bad: f.Bad}
		x.Text = strings.TrimSpace(x.Text)
		if f.Kind == FieldNumber && x.Number == nil || f.Kind != FieldNumber && x.Text == "" {
			if !f.Optional {
				return nil, nil, fmt.Errorf("%s is missing", f.Name)
			}
			continue
		}
		bad := ""
		switch f.Kind {
		case FieldNumber:
			if !finite(x.Number) {
				return nil, nil, fmt.Errorf("%s is not a number", f.Name)
			}
			v.Number = x.Number
			if why, out := outside(*v.Number, f.Low, f.High); out {
				bad = fmt.Sprintf("%s is %s, %s", f.Name, withUnit(*v.Number, f.Unit), why)
			}
		case FieldDate:
			if err := checkDay(x.Text); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", f.Name, err)
			}
			v.Text = x.Text
		case FieldYes, FieldChoice:
			if f.Kind == FieldYes && x.Text != "yes" && x.Text != "no" || f.Kind == FieldChoice && !slices.Contains(f.Choices, x.Text) {
				return nil, nil, fmt.Errorf("%s has an answer that is not in the form any more. Open the form again", f.Name)
			}
			if v.Text = x.Text; slices.Contains(f.Bad, x.Text) {
				bad = fmt.Sprintf("%s: %s", f.Name, x.Text)
			}
		case FieldText:
			if v.Text, err = cleanText(x.Text, 2000); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", f.Name, err)
			}
		}
		if bad != "" {
			v.Level = levelBad
			found = append(found, bad)
		}
		out = append(out, v)
	}
	if known != len(in) {
		return nil, nil, errFormChanged
	}
	return out, found, nil
}

// firstOf is what a battery is compared with: what its maker says, or else the first
// value since it is there. It looks only at entries before the one that is judged.
func firstOf(b *BatteryString, n int, measure string, before []*LogEntry) *float64 {
	if b.Maker != nil {
		return b.Maker
	}
	since := b.Replaced[n]
	for _, x := range before {
		if x.At.Before(since) || x.Battery == nil || x.Battery.Measure != measure {
			continue
		}
		for _, s := range x.Strings {
			if s.ID != b.ID {
				continue
			}
			for _, c := range s.Cells {
				if c.N == n && c.Value != nil && *c.Value > 0 {
					return c.Value
				}
			}
		}
	}
	return nil
}

var errFormChanged = errors.New("the form was changed meanwhile. Open it again")

const risingCurrent = 1.25 // times the last one, in float charge

// judgeBatteries compares each battery with what it was when it was new.
func judgeBatteries(e *Equipment, c *BatteryCheck, in []LogString, before []*LogEntry) (out []LogString, found []string, level string, err error) {
	worse := func(l string) {
		if level != levelBad {
			level = l
		}
	}
	seen := map[string]bool{}
	any := false
	for _, s := range in {
		b := e.batteries(s.ID)
		if b == nil || seen[s.ID] {
			return nil, nil, "", errors.New("the list of batteries was changed meanwhile. Open the form again")
		}
		seen[s.ID], s.Name = true, b.Name
		if !finite(s.Volts, s.Amps, s.Room) || s.Volts != nil && *s.Volts < 0 {
			return nil, nil, "", fmt.Errorf("%s: a value is not valid", b.Name)
		}
		rising := false
		if s.Amps != nil {
			if last := lastAmps(before, s.ID); last != nil && math.Abs(*last) > 0.001 {
				rising = math.Abs(*s.Amps) > math.Abs(*last)*risingCurrent
			}
		}
		var cells []LogCell
		had := map[int]bool{}
		var weak, watch, hot, volts []string
		for _, x := range s.Cells {
			if x.N < 1 || x.N > b.Count || had[x.N] {
				return nil, nil, "", fmt.Errorf("%s has %d batteries, and each can be there once", b.Name, b.Count)
			}
			had[x.N] = true
			x.Percent, x.First, x.Level = nil, false, ""
			if x.Value == nil && x.Volts == nil && x.Temp == nil {
				continue
			}
			if !finite(x.Value, x.Volts, x.Temp) || x.Value != nil && *x.Value <= 0 || x.Volts != nil && *x.Volts < 0 {
				return nil, nil, "", fmt.Errorf("%s, battery %d: a value is not valid", b.Name, x.N)
			}
			any = true
			if x.Value != nil {
				ref := firstOf(b, x.N, c.Measure, before)
				if ref == nil {
					x.First, ref = true, x.Value
				}
				p := *x.Value / *ref * 100
				if c.Measure == MeasureResistance {
					p = *ref / *x.Value * 100
				}
				p = math.Round(p*10) / 10
				x.Percent = &p
				if t := fmt.Sprintf("%d (%s%%)", x.N, trim(p)); p < c.Bad {
					x.Level = levelBad
					weak = append(weak, t)
				} else if p < c.Warn {
					x.Level = levelWarn
					watch = append(watch, t)
				}
			}
			if x.Volts != nil {
				if why, out := outside(*x.Volts, c.Low, c.High); out {
					x.Level = levelBad
					volts = append(volts, fmt.Sprintf("%d (%s V, %s)", x.N, trim(*x.Volts), why))
				}
			}
			if x.Temp != nil && s.Room != nil && c.Warmer > 0 && *x.Temp-*s.Room >= c.Warmer {
				hot = append(hot, fmt.Sprintf("%d (%s °C)", x.N, trim(*x.Temp)))
				if x.Level = levelBad; !rising {
					x.Level = levelWarn
				}
			}
			cells = append(cells, x)
		}
		slices.SortFunc(cells, func(a, b LogCell) int { return a.N - b.N })
		s.Cells = cells
		say := func(l []string, text, lev string) {
			if len(l) > 0 {
				found = append(found, fmt.Sprintf("%s: %s: %s", b.Name, text, strings.Join(l, ", ")))
				worse(lev)
			}
		}
		if rising {
			say(hot, fmt.Sprintf("much warmer than the room while the float current rose to %s A, which can be the start of thermal runaway. Stop charging and call somebody who knows batteries. Battery", trim(*s.Amps)), levelBad)
		} else {
			say(hot, "much warmer than the room. Battery", levelWarn)
		}
		say(weak, "replace soon. Battery", levelBad)
		say(volts, "voltage outside its limits. Battery", levelBad)
		say(watch, "getting weaker. Battery", levelWarn)
		out = append(out, s)
	}
	if !any {
		return nil, nil, "", errors.New("enter a value for at least one battery")
	}
	return out, found, level, nil
}

func lastAmps(before []*LogEntry, id string) *float64 {
	for _, x := range slices.Backward(before) {
		for _, s := range x.Strings {
			if s.ID == id && s.Amps != nil {
				return s.Amps
			}
		}
	}
	return nil
}
