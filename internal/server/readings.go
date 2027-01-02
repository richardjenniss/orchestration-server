package server

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
)

// Measured values: what a UPS, a sensor or an SNMP device reports. sensorReading
// takes them from everywhere, latest gives them to the pages and to Zabbix.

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

type readings struct {
	mu   sync.Mutex
	last map[string]Reading
}

// sensorReading takes a value of a sensor. id is its ID in the list of sensors.
func (s *Server) sensorReading(id, name, room, what string, value float64, unit string, at time.Time) {
	s.measured(Reading{Key: "sensor:" + id + "/" + what, Name: name, Room: room, What: what, Unit: unit, Value: value, At: at})
}

func (s *Server) measured(x Reading) {
	if math.IsNaN(x.Value) || math.IsInf(x.Value, 0) {
		return
	}
	if now := time.Now(); x.At.IsZero() || x.At.After(now) {
		x.At = now
	}
	s.readings.mu.Lock()
	defer s.readings.mu.Unlock()
	if s.readings.last == nil {
		s.readings.last = map[string]Reading{}
	}
	s.readings.last[x.Key] = x
}

// latest lists the last value of everything that is measured.
func (r *readings) latest() []Reading {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Reading, 0, len(r.last))
	for _, x := range r.last {
		out = append(out, x)
	}
	slices.SortFunc(out, func(a, b Reading) int {
		return cmp.Or(strings.Compare(a.Room, b.Room), strings.Compare(a.Name, b.Name), strings.Compare(a.Key, b.Key))
	})
	return out
}

// Point is a piece of the history of a value.
type Point struct {
	T   int64   `json:"t"` // its beginning, in Unix milliseconds
	Min float64 `json:"min"`
	Avg float64 `json:"avg"`
	Max float64 `json:"max"`
}

// thin puts neighbors together until there are at most n points. Peaks stay.
func thin(l []Point, n int) []Point {
	if len(l) <= n {
		return l
	}
	out := make([]Point, 0, n)
	for i := range n {
		part := l[i*len(l)/n : (i+1)*len(l)/n]
		p := Point{T: part[0].T, Min: part[0].Min, Max: part[0].Max}
		for _, x := range part {
			p.Min, p.Max, p.Avg = min(p.Min, x.Min), max(p.Max, x.Max), p.Avg+x.Avg/float64(len(part))
		}
		out = append(out, p)
	}
	return out
}
