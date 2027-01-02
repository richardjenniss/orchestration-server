package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// What this server itself puts into the timeline: PCs that come and go, its own starts
// and stops, and the problems that it reports. The page also shows the tasks.

// ownMoments are kinds of alerts whose reporters write into the timeline themselves.
var ownMoments = []string{AlertPower, AlertClimate, AlertSmoke, "door", "motion", "button", "badge", "sensor", AlertMaintenance}

// noteAlert is called for every new alert.
func (s *Server) noteAlert(kind, key string, client int, subject string, since time.Time) {
	if slices.Contains(ownMoments, kind) {
		return
	}
	m := Moment{Time: since, Kind: MomentAlert, Level: levelWarn, Text: subject, Client: client}
	if key != "" {
		m.Key = "alert:" + kind + ":" + key
	}
	s.timeline.add(m)
}

// ---- this server and the PCs ----

// heartbeat is saved every few minutes, so that the next start knows when this one ended.
type heartbeat struct {
	At      time.Time `json:"at"`
	Boot    string    `json:"boot"`              // tells one start of the machine from the next
	Stopped bool      `json:"stopped,omitempty"` // in an orderly way
	On      []int     `json:"on"`                // the clients that were there
}

const (
	heartbeatEvery = 5 * time.Minute
	heartbeatCut   = time.Minute // on battery
	startGrace     = 3 * time.Minute
)

func (s *Server) heartbeatFile() string {
	return filepath.Join(s.cfg.DataDir, "timeline", "alive.json")
}

func bootID() string {
	b, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(b))
}

// present tells that a client is connected, or the system that runs on it.
func (s *Server) present(id int) bool { return s.hub.get(id) != nil || s.win.get(id) != nil }

func (s *Server) beat(stopped bool) {
	h := heartbeat{At: time.Now(), Boot: bootID(), Stopped: stopped, On: []int{}}
	for _, c := range s.store.Get().Clients {
		if s.present(c.ID) {
			h.On = append(h.On, c.ID)
		}
	}
	b, _ := json.Marshal(h)
	err := os.MkdirAll(filepath.Dir(s.heartbeatFile()), 0o700)
	if err == nil {
		err = writeAtomic(s.heartbeatFile(), b, 0o600)
	}
	if err != nil {
		log.Print("timeline: ", err)
	}
}

// clockUnsure tells that no time server has set this clock, as far as the kernel knows.
func clockUnsure() bool {
	var t syscall.Timex
	state, err := syscall.Adjtimex(&t)
	return err == nil && state == 5 // TIME_ERROR
}

// timelineStart writes down how this server was away, and begins to watch.
func (s *Server) timelineStart() {
	if !s.cfg.Dev {
		s.timeline.unsure = clockUnsure
	}
	var last heartbeat
	if b, err := os.ReadFile(s.heartbeatFile()); err == nil {
		json.Unmarshal(b, &last)
	}
	s.timeline.add(startMoment(last, bootID(), s.started, s.store.Get().zone()))
	s.beat(false)
	go s.watchPresence(last)
}

func startMoment(last heartbeat, boot string, now time.Time, zone *time.Location) Moment {
	m := Moment{Kind: MomentServer, Time: last.At, End: now}
	again := last.Boot == boot
	switch {
	case last.At.IsZero():
		return Moment{Kind: MomentServer, Time: now, Text: "This server began to record the timeline"}
	case last.At.After(now):
		return Moment{Kind: MomentServer, Level: levelWarn, Time: now, Text: "This server started, and its clock is behind", Detail: "It was seen last at " + last.At.In(zone).Format("2006-01-02 15:04:05") + " by its own clock. Times from now on can be wrong until the clock is set."}
	case last.Stopped && again:
		m.Text = "The program of this server started again"
	case last.Stopped:
		m.Text = "This server was off"
		m.Detail = "It was shut down or restarted in an orderly way."
	case again:
		m.Level, m.Text = levelWarn, "The program of this server ended unexpectedly and started again"
		m.Detail = "The machine itself was on all the time. It ended up to 5 minutes after the time that is shown."
	default:
		m.Level, m.Text = levelBad, "This server was off without a shutdown"
		m.Detail = "It lost its power, crashed or was turned off hard. That happened up to 5 minutes after the time that is shown, or up to one minute during a power cut."
	}
	return m
}

func (s *Server) timelineStop() {
	s.readings.save(time.Now(), true)
	s.beat(true)
}

func offKey(id int) string { return "off:" + strconv.Itoa(id) }

// watchPresence notes when a PC comes or goes.
func (s *Server) watchPresence(last heartbeat) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	on, beaten := map[int]bool{}, time.Now()
	waiting := map[int]bool{} // they were there before this server went away
	for _, id := range last.On {
		waiting[id] = true
	}
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		now := time.Now()
		s.notePresence(on, waiting, last.At, now)
		every := heartbeatEvery
		for _, u := range s.store.Get().UPS {
			if s.timeline.lasting(u.source()+"/battery") != nil {
				every = heartbeatCut
			}
		}
		if now.Sub(beaten) >= every {
			s.beat(false)
			beaten = now
		}
	}
}

func (s *Server) notePresence(on, waiting map[int]bool, before, now time.Time) {
	seen := map[int]bool{}
	for _, c := range s.store.Get().Clients {
		seen[c.ID] = true
		here := s.present(c.ID)
		switch {
		case here && !on[c.ID]:
			if delete(waiting, c.ID); !s.timeline.over(offKey(c.ID), now, "") && !before.IsZero() && now.Sub(s.started) > startGrace {
				s.timeline.add(Moment{Time: now, Kind: MomentPC, Text: "The PC connected", Client: c.ID})
			}
		case !here && on[c.ID]:
			s.timeline.add(Moment{Key: offKey(c.ID), Time: now, Kind: MomentPC, Text: "The PC is off or not connected", Client: c.ID})
		case !here && waiting[c.ID] && now.Sub(s.started) > startGrace:
			delete(waiting, c.ID)
			s.timeline.add(Moment{Key: offKey(c.ID), Time: before, Kind: MomentPC, Text: "The PC is off or not connected", Client: c.ID, Detail: "It went off at this time or later, while this server was away."})
		}
		on[c.ID] = here
	}
	for _, key := range s.timeline.lastingKeys() {
		if id, err := strconv.Atoi(strings.TrimPrefix(key, "off:")); strings.HasPrefix(key, "off:") && err == nil && !seen[id] {
			s.timeline.over(key, now, "It was deleted from the list.")
		}
	}
}

// ---- the page ----

// presenceTasks say in the task list what the timeline knows already.
func presenceTask(what string) bool {
	return what == "Client disconnected" || strings.HasPrefix(what, "Client connected") || what == "Note added to the timeline"
}

// events lists everything between two times, the oldest first.
func (s *Server) moments(from, to time.Time, tasks bool) []Moment {
	l := slices.DeleteFunc(s.timeline.between(from, to), func(m Moment) bool {
		return m.Kind == MomentPC && m.Time.Before(from) && m.lasts() // off all the time
	})
	if tasks {
		for _, t := range s.events.between(from, to) {
			if t.Parent != "" || presenceTask(t.What) {
				continue
			}
			m := Moment{ID: t.ID, Task: t.ID, Time: t.Start, End: t.End, Kind: MomentTask, Text: t.What, Detail: t.Error, Client: max(t.Client, 0), Node: t.Node, By: t.User}
			if t.State == proto.JobFailed {
				m.Level = levelWarn
			}
			if m.End.Sub(m.Time) < time.Second {
				m.End = m.Time
			}
			l = append(l, m)
		}
	}
	slices.SortStableFunc(l, func(a, b Moment) int { return a.Time.Compare(b.Time) })
	return l
}

// between lists the tasks that started in this time, the oldest first.
func (l *eventLog) between(from, to time.Time) (out []Task) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.l {
		if !e.Start.Before(from) && !e.Start.After(to) {
			out = append(out, e.Task)
		}
	}
	return out
}

const mostMoments = 1000

func (s *Server) timelineRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/timeline", func(w http.ResponseWriter, r *http.Request) {
		from, to, err := timeRange(r, 24*time.Hour)
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		q := r.URL.Query()
		kinds := slices.DeleteFunc(strings.Split(q.Get("kinds"), ","), func(k string) bool { return k == "" })
		has := func(k string) bool { return len(kinds) == 0 || slices.Contains(kinds, k) }
		client, _ := strconv.Atoi(q.Get("client"))
		words := strings.Fields(strings.ToLower(q.Get("q")))
		names := !s.auth.account(r).ReadOnly
		l := s.moments(from, to, has(MomentTask))
		l = slices.DeleteFunc(l, func(m Moment) bool {
			if !has(m.Kind) || client != 0 && m.Client != client {
				return true
			}
			t := m.Text + " " + m.Detail + " " + m.Node + " " + m.Room + " " + m.By
			if names {
				t += " " + m.Person
			}
			t = strings.ToLower(t)
			return slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(t, w) })
		})
		more := 0
		if n := len(l) - mostMoments; n > 0 {
			l, more = l[n:], n // the newest stay
		}
		out := make([]Moment, 0, len(l))
		for _, m := range slices.Backward(l) {
			if !names {
				m.Person = ""
			}
			out = append(out, m)
		}
		writeJSON(w, map[string]any{"moments": out, "more": more, "unsure": s.timeline.unsure()})
	})
	mux.HandleFunc("POST /api/timeline", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Time   time.Time `json:"time"`
			Text   string    `json:"text"`
			Detail string    `json:"detail"`
			Room   string    `json:"room"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		if in.Text = strings.TrimSpace(in.Text); in.Text == "" || len(in.Text) > 400 || len(in.Detail) > 4000 || len(in.Room) > 100 {
			httpError(w, http.StatusBadRequest, errors.New("write a note of up to 400 characters, with up to 4000 characters of details"))
			return
		}
		if in.Time.Year() < 2000 && !in.Time.IsZero() || in.Time.After(time.Now().Add(time.Minute)) {
			httpError(w, http.StatusBadRequest, errors.New("the time of a note can't be in the future"))
			return
		}
		id := s.timeline.add(Moment{Kind: MomentNote, Time: in.Time, Text: in.Text, Detail: in.Detail, Room: in.Room, By: s.userOf(r)})
		s.events.add(r.Context(), 0, "Note added to the timeline", nil)
		writeJSON(w, map[string]string{"id": id})
	})
	mux.HandleFunc("DELETE /api/timeline/{id}", func(w http.ResponseWriter, r *http.Request) {
		err := s.timeline.removeNote(r.PathValue("id"))
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		s.events.add(r.Context(), 0, "Note removed from the timeline", nil)
		writeJSON(w, map[string]bool{"ok": true})
	})
}

// removeNote deletes what a person wrote. What was measured can't be deleted by hand,
// or a report would prove nothing.
func (t *timeline) removeNote(id string) error {
	if !taskIDRE.MatchString(id) {
		return errors.New("no such entry")
	}
	t.mu.Lock()
	i := slices.IndexFunc(t.month(id[:6]), func(x *Moment) bool { return x.ID == id && x.Kind == MomentNote })
	t.mu.Unlock()
	if i < 0 {
		return fmt.Errorf("only notes can be removed from the timeline")
	}
	return t.remove(id)
}
