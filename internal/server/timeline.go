package server

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// The timeline: what happened to the power, the sensors, the PCs and this server.
// It answers later why something went wrong. Tasks are not in here, the page and
// the incident reports add them, see history.go.
//
// What is over at once:
//
//	s.timeline.add(Moment{Kind: MomentDoor, Text: "Front door opened", Room: "Lobby", Source: "sensor:" + id})
//
// What lasts has a key. The same key is not added twice until it is over:
//
//	s.timeline.add(Moment{Key: "door:" + id, Kind: MomentDoor, Level: levelWarn, Text: "Front door is open"})
//	s.timeline.over("door:"+id, time.Now(), "")
//
// Text must not hold the name of a person. Person is for that, because it is
// deleted when Forget comes.

// Kinds of moments. The page has an icon and a filter for each, see kinds in timeline.js.
const (
	MomentPower       = "power"       // a UPS, or the supply that it watches
	MomentClimate     = "climate"     // temperature, humidity and other measured values
	MomentSmoke       = "smoke"       // smoke, gas and water
	MomentDoor        = "door"        // doors and windows
	MomentPresence    = "presence"    // motion, badges, who is in a room
	MomentMaintenance = "maintenance" // a form was filled in, or is late
	MomentPC          = "pc"          // a client came or went
	MomentServer      = "server"      // this server started or stopped
	MomentAlert       = "alert"       // a problem that s.alert reported
	MomentNote        = "note"        // written by a person
	MomentTask        = "task"        // from the task list, never saved here
)

var momentKinds = []string{MomentPower, MomentClimate, MomentSmoke, MomentDoor, MomentPresence, MomentMaintenance, MomentPC, MomentServer, MomentAlert, MomentNote, MomentTask}

// Moment is an entry of the timeline.
type Moment struct {
	ID     string    `json:"id"`
	Time   time.Time `json:"time"`            // now when left out
	End    time.Time `json:"end,omitzero"`    // of one that lasted
	Key    string    `json:"key,omitempty"`   // of one that lasts, until over
	Kind   string    `json:"kind"`            // of momentKinds
	Level  string    `json:"level,omitempty"` // levelBad, levelWarn, levelGood, or empty for what is only good to know
	Text   string    `json:"text"`            // one line
	Detail string    `json:"detail,omitempty"`
	Client int       `json:"client,omitempty"` // 0 when it is not about a client
	Node   string    `json:"node,omitempty"`   // the client's name at that time, filled in by add
	Source string    `json:"source,omitempty"` // what reported it, such as ups:<ID> or sensor:<ID>
	Room   string    `json:"room,omitempty"`
	By     string    `json:"by,omitempty"` // who wrote a note, or did it
	Person string    `json:"person,omitempty"`
	Forget time.Time `json:"forget,omitzero"`  // when Person is deleted
	Unsure bool      `json:"unsure,omitempty"` // the clock of this server was not set by a time server

	Task string `json:"task,omitempty"` // the ID of a task
}

func (m *Moment) lasts() bool { return m.Key != "" && m.End.IsZero() }

const levelGood = "good"

// timeline keeps a file for each month, with one line for each change of a moment.
// The last line with an ID counts.
type timeline struct {
	dir    string // empty: only in memory
	name   func(client int) string
	unsure func() bool

	mu    sync.Mutex
	open  map[string]*Moment   // those that last, by key
	cache map[string][]*Moment // months that were read, never changed in place
	used  []string             // the last one was asked for last
}

const timelineMonths = 14 // that stay in memory

var monthRE = regexp.MustCompile(`^\d{6}$`)

func newTimeline(dir string) *timeline {
	t := &timeline{dir: dir, name: func(int) string { return "" }, unsure: func() bool { return false }, open: map[string]*Moment{}, cache: map[string][]*Moment{}}
	for _, m := range t.months() {
		for _, x := range t.month(m) {
			if x.lasts() {
				t.open[x.Key] = x
			}
		}
	}
	return t
}

func (t *timeline) file(month string) string { return filepath.Join(t.dir, month+".jsonl") }

// months lists those that have a file, the oldest first. It needs no lock.
func (t *timeline) months() (l []string) {
	if t.dir == "" {
		return slices.Sorted(maps.Keys(t.cache))
	}
	files, _ := filepath.Glob(filepath.Join(t.dir, "*.jsonl"))
	for _, f := range files {
		if m := strings.TrimSuffix(filepath.Base(f), ".jsonl"); monthRE.MatchString(m) {
			l = append(l, m)
		}
	}
	slices.Sort(l)
	return l
}

// month needs the lock. What it returns must not be changed.
func (t *timeline) month(m string) []*Moment {
	if t.dir != "" {
		t.used = append(slices.DeleteFunc(t.used, func(x string) bool { return x == m }), m)
		if len(t.used) > timelineMonths {
			delete(t.cache, t.used[0])
			t.used = t.used[1:]
		}
	}
	l, ok := t.cache[m]
	if ok || t.dir == "" {
		return l
	}
	b, err := os.ReadFile(t.file(m))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Print("timeline: ", err)
	}
	at := map[string]int{}
	r := bufio.NewScanner(bytes.NewReader(b))
	r.Buffer(nil, 1<<20)
	for r.Scan() {
		x := &Moment{}
		if json.Unmarshal(r.Bytes(), x) != nil || !taskIDRE.MatchString(x.ID) {
			continue // half a line after a power cut
		}
		if i, known := at[x.ID]; known {
			l[i] = x
			continue
		}
		at[x.ID] = len(l)
		l = append(l, x)
	}
	t.cache[m] = l
	return l
}

// put saves a new moment or another version of one. It needs the lock.
func (t *timeline) put(x *Moment) {
	m := x.ID[:6]
	l := slices.Clone(t.month(m))
	if i := slices.IndexFunc(l, func(y *Moment) bool { return y.ID == x.ID }); i >= 0 {
		l[i] = x
	} else {
		l = append(l, x)
	}
	t.cache[m] = l
	if t.dir == "" {
		return
	}
	b, _ := json.Marshal(x)
	if err := appendSynced(t.file(m), append(b, '\n')); err != nil {
		log.Print("timeline: ", err)
	}
}

// add records what happened and returns its ID. With a key that is still open it
// does nothing and returns the ID of that one.
func (t *timeline) add(x Moment) string {
	now := time.Now()
	if x.Time.IsZero() {
		x.Time = now
	}
	x.Time = x.Time.UTC().Truncate(time.Millisecond)
	x.Text, x.Detail = clip(strings.Join(strings.Fields(x.Text), " "), 400), clip(x.Detail, 4000)
	if x.Client == hostID {
		x.Client = 0
	}
	if x.Client != 0 && x.Node == "" {
		x.Node = t.name(x.Client)
	}
	x.ID, x.Unsure = newTaskID(x.Time), t.unsure()
	t.mu.Lock()
	defer t.mu.Unlock()
	if x.Key != "" {
		if o := t.open[x.Key]; o != nil {
			return o.ID
		}
		if x.End.IsZero() {
			t.open[x.Key] = &x
		}
	}
	t.put(&x)
	return x.ID
}

// change gives a moment that still lasts another level, text or detail. Nothing
// happens when it is not open.
func (t *timeline) change(key string, f func(*Moment)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	o := t.open[key]
	if o == nil {
		return
	}
	x := *o
	if f(&x); x != *o {
		t.open[key] = &x
		t.put(&x)
	}
}

// over ends one that lasts. detail replaces its details unless it is empty.
func (t *timeline) over(key string, at time.Time, detail string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	o := t.open[key]
	if o == nil {
		return false
	}
	x := *o
	if x.End = at.UTC().Truncate(time.Millisecond); x.End.Before(x.Time) {
		x.End = x.Time
	}
	x.Detail = cmp.Or(clip(detail, 4000), x.Detail)
	delete(t.open, key)
	t.put(&x)
	return true
}

// lasting returns the one with this key that is not over, or nil.
func (t *timeline) lasting(key string) *Moment {
	t.mu.Lock()
	defer t.mu.Unlock()
	if o := t.open[key]; o != nil {
		x := *o
		return &x
	}
	return nil
}

// between returns everything that happened or lasted in this time, the oldest first.
func (t *timeline) between(from, to time.Time) (out []Moment) {
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	add := func(x *Moment) {
		y := *x
		if !y.Forget.IsZero() && now.After(y.Forget) {
			y.Person = ""
		}
		out = append(out, y)
	}
	first := from.UTC().Format("200601")
	for _, m := range t.months() {
		if m > to.UTC().Format("200601") {
			continue
		}
		// What began earlier and lasted into this time is in the month before, or still open.
		if m < prevMonth(first) {
			continue
		}
		for _, x := range t.month(m) {
			if x.Time.After(to) || x.Time.Before(from) && (x.End.Before(from) && !x.lasts()) {
				continue
			}
			add(x)
		}
	}
	for _, x := range t.open {
		if x.ID[:6] < prevMonth(first) && !x.Time.After(to) {
			add(x)
		}
	}
	slices.SortStableFunc(out, func(a, b Moment) int { return a.Time.Compare(b.Time) })
	return out
}

func prevMonth(m string) string {
	d, err := time.Parse("200601", m)
	if err != nil {
		return m
	}
	return d.AddDate(0, -1, 0).Format("200601")
}

// remove deletes a moment, such as a note with a mistake.
func (t *timeline) remove(id string) error {
	if !taskIDRE.MatchString(id) {
		return errors.New("no such entry")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	l := t.month(id[:6])
	i := slices.IndexFunc(l, func(x *Moment) bool { return x.ID == id })
	if i < 0 {
		return errors.New("no such entry")
	}
	return t.rewrite(id[:6], slices.Delete(slices.Clone(l), i, i+1))
}

// rewrite replaces a month. It needs the lock.
func (t *timeline) rewrite(m string, l []*Moment) error {
	if t.dir != "" {
		var b bytes.Buffer
		for _, x := range l {
			json.NewEncoder(&b).Encode(x)
		}
		if err := writeAtomic(t.file(m), b.Bytes(), 0o600); err != nil {
			return err
		}
	}
	t.cache[m] = l
	return nil
}

// prune deletes the names of people whose time has come, and the months that are
// older than days, which is 0 for never. When the files take more than most bytes,
// the oldest months go. It says which month is the oldest that is left.
func (t *timeline) prune(now time.Time, days int, most int64) {
	if t.dir == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	months := t.months()
	size, total := map[string]int64{}, int64(0)
	for _, m := range months {
		if fi, err := os.Stat(t.file(m)); err == nil {
			size[m] = fi.Size()
			total += fi.Size()
		}
	}
	this := now.UTC().Format("200601")
	for _, m := range months {
		old := days > 0 && m < now.UTC().AddDate(0, 0, -days).Format("200601")
		if m >= this || !old && (most <= 0 || total <= most) {
			continue
		}
		if err := os.Remove(t.file(m)); err != nil {
			log.Print("timeline: ", err)
			continue
		}
		total -= size[m]
		delete(t.cache, m)
	}
	for _, m := range t.months() {
		l := slices.Clone(t.month(m))
		changed := false
		for i, x := range l {
			if x.Person != "" && !x.Forget.IsZero() && now.After(x.Forget) {
				y := *x
				y.Person, y.Forget = "", time.Time{}
				l[i], changed = &y, true
				if o := t.open[y.Key]; o != nil && o.ID == y.ID {
					t.open[y.Key] = &y
				}
			}
		}
		if changed {
			if err := t.rewrite(m, l); err != nil {
				log.Print("timeline: ", err)
			}
		}
	}
}

// appendSynced is appendLines that is on the drive when it returns, because the
// power may be gone a moment later.
func appendSynced(p string, b []byte) error {
	if err := appendLines(p, b); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}
