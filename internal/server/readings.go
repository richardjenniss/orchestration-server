package server

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"log"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Measured values: what a UPS, a sensor or an SNMP device reports. sensorReading
// takes them from everywhere, latest gives them to the pages and to Zabbix.
//
// Of each value there is a point for every 10 seconds in memory for an hour, and one for
// every 5 minutes on the drive. When something happens, closeLook also saves the fine
// ones, beginning 10 minutes before that.

// Reading is the last value of something that is measured.
type Reading struct {
	Key   string    `json:"key"`  // such as sensor:<ID>/temperature or ups:<ID>/input.voltage
	Name  string    `json:"name"` // of the sensor or UPS
	Room  string    `json:"room,omitempty"`
	What  string    `json:"what"` // Home Assistant's device class, such as temperature or smoke
	Unit  string    `json:"unit"`
	Value float64   `json:"value"` // 0 or 1 for smoke, gas and water
	At    time.Time `json:"at"`
}

// Point is a piece of the history of a value.
type Point struct {
	T   int64   `json:"t"` // its beginning, in Unix milliseconds
	Min float64 `json:"min"`
	Avg float64 `json:"avg"`
	Max float64 `json:"max"`
}

const (
	finePoint   = 10 * time.Second
	coarsePoint = 5 * time.Minute
	fineKept    = 360 // in memory, one hour
	lookBack    = 10 * time.Minute
	maxSeries   = 2000
)

type series struct {
	Reading
	fine  []Point // the last one is not complete yet
	n     int     // values in the last one
	saved int64   // T of the last fine one that is on the drive
	hist  int64   // and of the last coarse one
}

type readings struct {
	dir string // empty: only in memory

	mu    sync.Mutex
	m     map[string]*series
	close time.Time // fine points are saved until then
	known []byte    // what series.json says
}

// sensorReading takes a value of a sensor. id is its ID in the list of sensors.
func (s *Server) sensorReading(id, name, room, what string, value float64, unit string, at time.Time) {
	s.measured(Reading{Key: "sensor:" + id + "/" + what, Name: name, Room: room, What: what, Unit: unit, Value: value, At: at})
}

func (s *Server) measured(x Reading) {
	if s.readings.add(x) {
		s.checkLimit(x)
	}
}

func (r *readings) add(x Reading) bool {
	if math.IsNaN(x.Value) || math.IsInf(x.Value, 0) {
		return false
	}
	now := time.Now()
	if x.At.IsZero() || x.At.After(now) {
		x.At = now
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m == nil {
		r.m = map[string]*series{}
	}
	y := r.m[x.Key]
	if y == nil {
		if len(r.m) >= maxSeries {
			return false
		}
		y = &series{}
		r.m[x.Key] = y
	}
	if x.At.Before(y.At) {
		return false
	}
	y.Reading = x
	t := x.At.Truncate(finePoint).UnixMilli()
	if n := len(y.fine); n > 0 && y.fine[n-1].T == t {
		p := &y.fine[n-1]
		p.Min, p.Max = min(p.Min, x.Value), max(p.Max, x.Value)
		p.Avg = (p.Avg*float64(y.n) + x.Value) / float64(y.n+1)
		y.n++
		return true
	}
	y.fine, y.n = append(y.fine, Point{t, x.Value, x.Value, x.Value}), 1
	if len(y.fine) > fineKept+60 {
		y.fine = slices.Clone(y.fine[len(y.fine)-fineKept:])
	}
	return true
}

// latest lists the last value of everything that is measured.
func (r *readings) latest() []Reading {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Reading, 0, len(r.m))
	for _, x := range r.m {
		out = append(out, x.Reading)
	}
	slices.SortFunc(out, func(a, b Reading) int {
		return cmp.Or(strings.Compare(a.Room, b.Room), strings.Compare(a.Name, b.Name), strings.Compare(a.Key, b.Key))
	})
	return out
}

func (r *readings) get(key string) (Reading, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if x := r.m[key]; x != nil {
		return x.Reading, true
	}
	return Reading{}, false
}

// forget drops what was measured by a source that is gone. Its history stays.
func (r *readings) forget(prefix string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	maps.DeleteFunc(r.m, func(k string, _ *series) bool { return strings.HasPrefix(k, prefix) })
}

// closeLook saves fine points for a while.
func (r *readings) closeLook(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t := time.Now().Add(d); t.After(r.close) {
		r.close = t
	}
}

// ---- on the drive ----

// savedLine is one line of a day's file: points of many values that began at the same time.
type savedLine struct {
	T    int64                 `json:"t"`
	Fine bool                  `json:"f,omitempty"`
	V    map[string][3]float64 `json:"v"`
}

func round4(v float64) float64 { return math.Round(v*1e4) / 1e4 }

// save writes what is complete. It is called every minute, and with all at the end of this program.
func (r *readings) save(now time.Time, all bool) {
	if r.dir == "" {
		return
	}
	lines := map[int64]*savedLine{}
	put := func(key string, p Point, fine bool) {
		k := p.T * 2
		if fine {
			k++
		}
		if lines[k] == nil {
			lines[k] = &savedLine{T: p.T, Fine: fine, V: map[string][3]float64{}}
		}
		lines[k].V[key] = [3]float64{round4(p.Min), round4(p.Avg), round4(p.Max)}
	}
	names := map[string]Reading{}
	r.mu.Lock()
	near := now.Before(r.close)
	for key, x := range r.m {
		y := x.Reading
		y.Value, y.At = 0, time.Time{}
		names[key] = y
		end := now.UnixMilli()
		if !all {
			end = now.Truncate(coarsePoint).UnixMilli()
		}
		// Coarse points of the time that is complete.
		for i := 0; i < len(x.fine); {
			t := x.fine[i].T - x.fine[i].T%coarsePoint.Milliseconds()
			p, n := Point{T: t, Min: math.Inf(1), Max: math.Inf(-1)}, 0
			for ; i < len(x.fine) && x.fine[i].T < t+coarsePoint.Milliseconds(); i++ {
				f := x.fine[i]
				p.Min, p.Max, p.Avg, n = min(p.Min, f.Min), max(p.Max, f.Max), p.Avg+f.Avg, n+1
			}
			if t > x.hist && t < end {
				p.Avg /= float64(n)
				put(key, p, false)
				x.hist = t
			}
		}
		if near {
			from := max(x.saved, now.Add(-lookBack).UnixMilli())
			for i, f := range x.fine {
				if f.T > from && (i < len(x.fine)-1 || all) {
					put(key, f, true)
					x.saved = f.T
				}
			}
		}
	}
	r.mu.Unlock()
	days := map[string]*bytes.Buffer{}
	for _, k := range slices.Sorted(maps.Keys(lines)) {
		day := time.UnixMilli(lines[k].T).UTC().Format("20060102")
		if days[day] == nil {
			days[day] = &bytes.Buffer{}
		}
		json.NewEncoder(days[day]).Encode(lines[k])
	}
	for day, b := range days {
		if err := appendLines(filepath.Join(r.dir, day+".jsonl"), b.Bytes()); err != nil {
			log.Print("readings: ", err)
		}
	}
	old := r.names()
	for k, x := range old {
		if _, ok := names[k]; !ok {
			names[k] = x
		}
	}
	if b, _ := json.Marshal(names); len(names) > 0 && !bytes.Equal(b, r.known) {
		if err := writeAtomic(filepath.Join(r.dir, "series.json"), b, 0o600); err != nil {
			log.Print("readings: ", err)
			return
		}
		r.known = b
	}
}

// names are those of everything that was ever measured.
func (r *readings) names() map[string]Reading {
	out := map[string]Reading{}
	if r.dir == "" {
		return out
	}
	if r.known == nil {
		r.known, _ = os.ReadFile(filepath.Join(r.dir, "series.json"))
	}
	json.Unmarshal(r.known, &out)
	return out
}

// dayFile opens a day, which is compressed once it is over.
func (r *readings) dayFile(day string) (io.Reader, func()) {
	if f, err := os.Open(filepath.Join(r.dir, day+".jsonl")); err == nil {
		return f, func() { f.Close() }
	}
	f, err := os.Open(filepath.Join(r.dir, day+".jsonl.gz"))
	if err != nil {
		return nil, nil
	}
	z, err := gzip.NewReader(f)
	if err != nil {
		f.Close()
		return nil, nil
	}
	return z, func() { f.Close() }
}

// history returns the points of some values, or of all with no keys. Where there are
// fine points, they take the place of the coarse ones.
func (r *readings) history(keys []string, from, to time.Time) map[string][]Point {
	fine, coarse := map[string][]Point{}, map[string][]Point{}
	want := func(k string) bool { return len(keys) == 0 || slices.Contains(keys, k) }
	a, b := from.UnixMilli(), to.UnixMilli()
	if r.dir != "" {
		for d := from.UTC().Truncate(24 * time.Hour); !d.After(to); d = d.AddDate(0, 0, 1) {
			f, done := r.dayFile(d.Format("20060102"))
			if f == nil {
				continue
			}
			sc := bufio.NewScanner(f)
			sc.Buffer(nil, 4<<20)
			for sc.Scan() {
				var l savedLine
				if json.Unmarshal(sc.Bytes(), &l) != nil || l.T > b || l.T < a-coarsePoint.Milliseconds() || l.Fine && l.T < a {
					continue
				}
				for k, v := range l.V {
					if !want(k) {
						continue
					}
					p := Point{l.T, v[0], v[1], v[2]}
					if l.Fine {
						fine[k] = append(fine[k], p)
					} else {
						coarse[k] = append(coarse[k], p)
					}
				}
			}
			done()
		}
	}
	r.mu.Lock()
	for k, x := range r.m {
		if !want(k) {
			continue
		}
		for _, p := range x.fine {
			if p.T >= a && p.T <= b {
				fine[k] = append(fine[k], p)
			}
		}
	}
	r.mu.Unlock()
	out := map[string][]Point{}
	for k := range maps.Keys(coarse) {
		out[k] = nil
	}
	for k := range maps.Keys(fine) {
		out[k] = nil
	}
	byTime := func(x, y Point) int { return cmp.Compare(x.T, y.T) }
	for k := range out {
		f := fine[k]
		slices.SortStableFunc(f, byTime)
		f = slices.CompactFunc(f, func(x, y Point) bool { return x.T == y.T })
		l := slices.Clone(f)
		for _, p := range coarse[k] {
			i, _ := slices.BinarySearchFunc(f, p, byTime)
			if i < len(f) && f[i].T < p.T+coarsePoint.Milliseconds() {
				continue
			}
			l = append(l, p)
		}
		slices.SortStableFunc(l, byTime)
		out[k] = slices.CompactFunc(l, func(x, y Point) bool { return x.T == y.T })
	}
	return out
}

// thin puts neighbors together until there are at most n points. Peaks stay.
func thin(l []Point, n int) []Point {
	if len(l) <= n || n < 1 {
		return l
	}
	first, last := l[0].T, l[len(l)-1].T
	step := (last-first)/int64(n) + 1
	var out []Point
	for i := 0; i < len(l); {
		t := first + (l[i].T-first)/step*step
		p, c := l[i], 1
		for i++; i < len(l) && l[i].T < t+step; i++ {
			p.Min, p.Max, p.Avg, c = min(p.Min, l[i].Min), max(p.Max, l[i].Max), p.Avg+l[i].Avg, c+1
		}
		p.Avg /= float64(c)
		out = append(out, p)
	}
	return out
}

// prune compresses the days that are over and deletes those that are too old or too many.
func (r *readings) prune(now time.Time, days int, most int64) {
	if r.dir == "" {
		return
	}
	files, _ := filepath.Glob(filepath.Join(r.dir, "*.jsonl*"))
	slices.Sort(files)
	today, oldest := now.UTC().Format("20060102"), now.UTC().AddDate(0, 0, -days).Format("20060102")
	yesterday := now.UTC().AddDate(0, 0, -1).Format("20060102")
	total := int64(0)
	var kept []string
	for _, f := range files {
		day, _, _ := strings.Cut(filepath.Base(f), ".")
		switch {
		case !taskDayRE.MatchString(day):
			continue
		case day < oldest:
			os.Remove(f)
			continue
		case day < yesterday && strings.HasSuffix(f, ".jsonl"):
			b, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			var z bytes.Buffer
			w := gzip.NewWriter(&z)
			w.Write(b)
			w.Close()
			if err := writeAtomic(f+".gz", z.Bytes(), 0o600); err != nil {
				log.Print("readings: ", err)
				continue
			}
			os.Remove(f)
			f += ".gz"
		}
		if fi, err := os.Stat(f); err == nil {
			total += fi.Size()
			kept = append(kept, f)
		}
	}
	for _, f := range kept {
		if most <= 0 || total <= most || strings.HasPrefix(filepath.Base(f), today) {
			break
		}
		if fi, err := os.Stat(f); err == nil && os.Remove(f) == nil {
			total -= fi.Size()
		}
	}
}

// historyOf adds what only Zabbix still has to our own history.
func (s *Server) historyOf(ctx context.Context, keys []string, from, to time.Time) map[string][]Point {
	own := time.Now().AddDate(0, 0, -s.store.Get().measure().Days)
	out := s.readings.history(keys, from, to)
	for _, k := range keys {
		end := to
		if l := out[k]; len(l) > 0 {
			end = time.UnixMilli(l[0].T)
		}
		if !from.Before(own) && len(out[k]) > 0 || end.Sub(from) < time.Hour {
			continue
		}
		old, err := s.zabbixHistory(ctx, k, from, end)
		if err != nil {
			log.Print("history from Zabbix: ", err)
			return out
		}
		out[k] = append(slices.DeleteFunc(old, func(p Point) bool { return p.T >= end.UnixMilli() }), out[k]...)
	}
	return out
}
