package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/zabbix"
)

// Values for Zabbix, and back from it. Once a minute everything that is measured
// here goes into a queue: what readings.go has, and the load of our machines.
// The queue keeps the values while Zabbix is off, each with its own time.

const (
	zabbixEvery = time.Minute
	zabbixBatch = 500
	zabbixKept  = 100000 // values that wait at most. The oldest go first
	zabbixTries = 15     // for a value that Zabbix doesn't want
	zabbixSave  = 15 * time.Minute
)

// zabbixValue waits for its way to Zabbix.
type zabbixValue struct {
	Key   string  `json:"k"`
	Value float64 `json:"v"`
	At    int64   `json:"t"` // Unix milliseconds
	tries int
}

type zabbixQueue struct {
	Values []zabbixValue      `json:"values"`
	About  map[string]Reading `json:"about"` // what the keys mean
}

// zabbixHub is what this server knows about its Zabbix right now.
type zabbixHub struct {
	round sync.Mutex // one at a time

	mu        sync.Mutex
	client    *zabbix.Client
	with      string // what client was made from
	queue     zabbixQueue
	last      map[string]time.Time // of the newest value in the queue or beyond, by key
	saved     time.Time            // the queue, on the disk
	hosts     map[string]zabbixLive
	items     map[string]string // IDs by key. nil: not read yet
	groups    map[string]string
	names     []string // of the templates for network devices
	asked     map[string]deviceAnswer
	err       string
	since     time.Time // of err
	ok        time.Time // the last round that worked
	problems  []zabbixProblem
	ticketErr string
	openWith  func(*State, *Service) (*zabbix.Client, error) // for the tests
}

// zabbixGroups are the host groups in Zabbix by the kind of source.
var zabbixGroups = map[string]string{"server": "Orchestration/Server", "client": "Orchestration/Clients", "net": "Orchestration/Network devices", "ups": "Orchestration/Power", "sensor": "Orchestration/Sensors", "probe": "Orchestration/SNMP values"}

func zabbixGroup(source string) string {
	kind, _, _ := strings.Cut(source, ":")
	if g := zabbixGroups[kind]; g != "" {
		return g
	}
	return "Orchestration/Other values"
}

// sourceOf is the machine or sensor in a key such as ups:<ID>/input.voltage.
func sourceOf(key string) string {
	x, _, _ := strings.Cut(key, "/")
	return x
}

// zabbixHostName is the technical name in Zabbix, which never changes.
func zabbixHostName(source string) string {
	return "orch-" + strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '-'
	}, source)
}

func zabbixKey(key string) string { return "orch[" + zabbix.Quote(key) + "]" }

// keyOf is the other way round, or empty.
func keyOf(item string) string {
	x, ok := strings.CutPrefix(item, `orch["`)
	if x, ok2 := strings.CutSuffix(x, `"]`); ok && ok2 {
		return strings.ReplaceAll(x, `\"`, `"`)
	}
	return ""
}

// ---- what goes in ----

// machineReadings are the average load of the last minute of the clients that
// run our Linux, and of this server.
func (s *Server) machineReadings(st *State, now time.Time) (out []Reading) {
	from := now.Add(-zabbixEvery).UnixMilli()
	add := func(source, name, what, title, unit string, v float64) {
		out = append(out, Reading{Key: source + "/" + what, Name: name, What: title, Unit: unit, Value: v, At: now})
	}
	average := func(n int, f func(i int) float64) float64 {
		sum := 0.0
		for i := range n {
			sum += f(i)
		}
		return sum / float64(max(n, 1))
	}
	s.host.mu.Lock()
	l, total := slices.Clone(s.host.history), s.host.last.MemTotal
	s.host.mu.Unlock()
	l = slices.DeleteFunc(l, func(x HostSample) bool { return x.T < from })
	if n := len(l); n > 0 && total > 0 {
		const name = "Orchestration Server"
		add("server:0", name, "cpu", "Processor", "%", average(n, func(i int) float64 { return l[i].CPU }))
		add("server:0", name, "memory", "Memory in use", "%", average(n, func(i int) float64 { return 100 * float64(l[i].Mem) / float64(total) }))
		add("server:0", name, "net.in", "Network, received", "Bps", average(n, func(i int) float64 { return l[i].Rx }))
		add("server:0", name, "net.out", "Network, sent", "Bps", average(n, func(i int) float64 { return l[i].Tx }))
		for _, x := range st.Storages {
			if v := s.storage.Live(x.ID); v.Online && v.Total > 0 {
				add("server:0", name, "storage."+x.ID, "Storage "+x.Name+", space in use", "%", 100*float64(v.Total-min(v.Free, v.Total))/float64(v.Total))
			}
		}
	}
	for _, c := range st.Clients {
		a := s.hub.get(c.ID)
		if a == nil {
			continue
		}
		a.mu.Lock()
		status := a.status
		a.mu.Unlock()
		l := slices.DeleteFunc(s.hub.historyOf(c.ID), func(x Sample) bool { return x.T < from })
		n := len(l)
		if n == 0 || status == nil || status.Host.MemTotal == 0 {
			continue
		}
		source, name := fmt.Sprintf("client:%d", c.ID), clientTitle(c)
		add(source, name, "cpu", "Processor", "%", average(n, func(i int) float64 { return l[i].HostCPU }))
		add(source, name, "memory", "Memory in use", "%", average(n, func(i int) float64 { return 100 * float64(l[i].HostMem) / float64(status.Host.MemTotal) }))
		if r := mainRate(status.Host.NICs, c); r != nil {
			add(source, name, "net.in", "Network, received", "Bps", r.RxPS)
			add(source, name, "net.out", "Network, sent", "Bps", r.TxPS)
		}
	}
	return out
}

func clientTitle(c *Client) string { return fmt.Sprintf("Client %d (%s)", c.ID, c.Name) }

// enqueue takes the values that are newer than the last ones.
func (z *zabbixHub) enqueue(l []Reading) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.last == nil {
		z.last = map[string]time.Time{}
	}
	if z.queue.About == nil {
		z.queue.About = map[string]Reading{}
	}
	for _, x := range l {
		if x.At.IsZero() || !x.At.After(z.last[x.Key]) || !strings.Contains(x.Key, "/") || len(x.Key) > 200 {
			continue
		}
		z.last[x.Key] = x.At
		z.queue.About[x.Key] = x
		z.queue.Values = append(z.queue.Values, zabbixValue{Key: x.Key, Value: x.Value, At: x.At.UnixMilli()})
	}
	if n := len(z.queue.Values) - zabbixKept; n > 0 {
		z.queue.Values = slices.Clone(z.queue.Values[n:])
	}
}

func (s *Server) zabbixFile() string { return filepath.Join(s.cfg.DataDir, "zabbix-queue.json") }

// loadQueue brings back what waited at the last stop of this server.
func (s *Server) loadQueue() {
	b, err := os.ReadFile(s.zabbixFile())
	var q zabbixQueue
	if err != nil || json.Unmarshal(b, &q) != nil {
		return
	}
	z := &s.zabbix
	z.mu.Lock()
	defer z.mu.Unlock()
	z.queue, z.last, z.saved = q, map[string]time.Time{}, time.Now()
	for _, v := range q.Values {
		z.last[v.Key] = time.UnixMilli(v.At)
	}
}

// saveQueue writes the queue to the disk while Zabbix doesn't take it. The disk
// may be a USB drive, so this is not done all the time.
func (s *Server) saveQueue(now bool) {
	z := &s.zabbix
	z.mu.Lock()
	defer z.mu.Unlock()
	waits := len(z.queue.Values) > 0 && (z.err != "" || now)
	if !waits {
		if !z.saved.IsZero() {
			os.Remove(s.zabbixFile())
			z.saved = time.Time{}
		}
		return
	}
	if !now && time.Since(z.saved) < zabbixSave {
		return
	}
	used := map[string]Reading{}
	for _, v := range z.queue.Values {
		used[v.Key] = z.queue.About[v.Key]
	}
	z.queue.About = used
	var b bytes.Buffer
	if json.NewEncoder(&b).Encode(z.queue) != nil {
		return
	}
	f := s.zabbixFile()
	if os.WriteFile(f+".new", b.Bytes(), 0o600) == nil && os.Rename(f+".new", f) == nil {
		z.saved = time.Now()
	}
}

// pushValues empties the queue into Zabbix.
func (s *Server) pushValues(ctx context.Context, c *zabbix.Client) error {
	z := &s.zabbix
	for {
		z.mu.Lock()
		l := slices.Clone(z.queue.Values[:min(len(z.queue.Values), zabbixBatch)])
		about := map[string]Reading{}
		for _, v := range l {
			about[v.Key] = z.queue.About[v.Key]
		}
		z.mu.Unlock()
		if len(l) == 0 {
			return nil
		}
		for _, k := range sortedKeys(about) {
			if err := s.zabbixItem(ctx, c, about[k]); err != nil {
				return err
			}
		}
		in := make([]zabbix.Value, len(l))
		for i, v := range l {
			in[i] = zabbix.Value{Host: zabbixHostName(sourceOf(v.Key)), Key: zabbixKey(v.Key), Value: v.Value, Clock: v.At / 1000, NS: int(v.At%1000) * 1e6}
		}
		refused, err := c.Push(ctx, in)
		if err != nil {
			return err
		}
		var back []zabbixValue
		for i, why := range refused {
			if why == "" {
				continue
			}
			// It takes Zabbix up to a minute to know a new item. Later on, the item is gone.
			if l[i].tries++; l[i].tries%5 == 0 {
				z.mu.Lock()
				delete(z.items, l[i].Key)
				z.mu.Unlock()
			}
			if l[i].tries < zabbixTries {
				back = append(back, l[i])
			}
		}
		z.mu.Lock()
		// enqueue may have dropped some at the front meanwhile, or added some behind.
		rest := z.queue.Values
		for len(rest) > 0 && len(l) > 0 && slices.ContainsFunc(l, func(v zabbixValue) bool { return v.Key == rest[0].Key && v.At == rest[0].At }) {
			rest = rest[1:]
		}
		z.queue.Values = append(slices.Clone(rest), back...)
		z.mu.Unlock()
		if len(back) > 0 {
			return nil // the next round tries them again, after the others
		}
	}
}

// zabbixItem makes sure that Zabbix has a place for a value.
func (s *Server) zabbixItem(ctx context.Context, c *zabbix.Client, x Reading) error {
	z := &s.zabbix
	z.mu.Lock()
	_, known := z.items[x.Key]
	z.mu.Unlock()
	source := sourceOf(x.Key)
	name := x.Name
	if x.Room != "" {
		name += ", " + x.Room
	}
	host, err := s.zabbixMachine(ctx, c, source, name)
	if err != nil || known {
		return err
	}
	l, err := c.List(ctx, "item.get", zabbix.P{"output": []string{"itemid"}, "hostids": host, "filter": zabbix.P{"key_": zabbixKey(x.Key)}})
	if err != nil {
		return err
	}
	id := ""
	if len(l) > 0 {
		id = l[0].Str("itemid")
	} else {
		_, what, _ := strings.Cut(x.Key, "/")
		if x.What != "" {
			title := strings.ReplaceAll(x.What, "_", " ")
			if strings.NewReplacer(".", " ", "_", " ").Replace(what) != title && source != "server:0" && !strings.HasPrefix(source, "client:") {
				title += " (" + what + ")"
			}
			what = upperFirst(title)
		}
		if id, err = c.Create(ctx, "item.create", "itemids", zabbix.P{"hostid": host, "name": what, "key_": zabbixKey(x.Key), "type": 2, "value_type": 0, "units": x.Unit}); err != nil {
			return err
		}
	}
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.items == nil {
		z.items = map[string]string{}
	}
	z.items[x.Key] = id
	return nil
}

// ---- what comes out ----

// zabbixHistory are the values of a key such as sensor:<ID>/temperature between two
// times, the oldest first. What is older than the detailed values, and what
// is long, comes in hours with their lowest, average and highest value. Without
// Zabbix it returns nothing and no error.
func (s *Server) zabbixHistory(ctx context.Context, key string, from, to time.Time) ([]Point, error) {
	c, v, err := s.openZabbix()
	if c == nil {
		return nil, err
	}
	z := &s.zabbix
	z.mu.Lock()
	id := z.items[key]
	z.mu.Unlock()
	if id == "" {
		l, err := c.List(ctx, "item.get", zabbix.P{"output": []string{"itemid", "key_"}, "filter": zabbix.P{"key_": zabbixKey(key)}})
		if err != nil || len(l) == 0 {
			return nil, err
		}
		id = l[0].Str("itemid")
	}
	return zabbixPoints(ctx, c, id, 0, v.Zabbix.Days, from, to)
}

const zabbixFine = 4 * 24 * time.Hour // the longest time that is shown with every value

// zabbixPoints reads an item with numbers. kind is its value type: 0 or 3.
func zabbixPoints(ctx context.Context, c *zabbix.Client, item string, kind int64, days int, from, to time.Time) ([]Point, error) {
	out := []Point{}
	cut := time.Now().AddDate(0, 0, -days).Add(2 * time.Hour)
	if to.Sub(from) > zabbixFine { // the current hour is not finished, and not a trend yet
		cut = later(cut, time.Now().Truncate(time.Hour).Add(-time.Hour))
	}
	cut = cut.Truncate(time.Hour)
	if from.Before(cut) {
		end := cut
		if to.Before(end) {
			end = to
		}
		l, err := c.List(ctx, "trend.get", zabbix.P{"output": []string{"clock", "value_min", "value_avg", "value_max"}, "itemids": item, "time_from": from.Truncate(time.Hour).Unix(), "time_till": end.Unix() - 1})
		if err != nil {
			return nil, err
		}
		for _, r := range l {
			out = append(out, Point{r.Int("clock") * 1000, r.Float("value_min"), r.Float("value_avg"), r.Float("value_max")})
		}
		slices.SortFunc(out, func(a, b Point) int { return int(a.T - b.T) })
		from = cut
	}
	if !from.After(to) {
		l, err := c.List(ctx, "history.get", zabbix.P{"output": []string{"clock", "ns", "value"}, "history": kind, "itemids": item, "time_from": from.Unix(), "time_till": to.Unix(), "sortfield": "clock", "sortorder": "ASC"})
		if err != nil {
			return nil, err
		}
		for _, r := range l {
			v := r.Float("value")
			out = append(out, Point{r.Int("clock")*1000 + r.Int("ns")/1e6, v, v, v})
		}
	}
	return out, nil
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
