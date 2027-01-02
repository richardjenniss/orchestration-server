package server

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Who is in a room. Motion only says that somebody is there. A badge at a reader, or a
// Bluetooth tag near a receiver (ESPresense), says who. Names never leave this server:
// only administrators see them, they aren't in tasks, alerts and MQTT messages, and the
// timeline deletes them after some days.

// Member is a person with a badge or tag.
type Member struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Badges are numbers of cards. Whoever knows one could copy the card.
	Badges []string `json:"badgeSecrets"`
	Tags   []string `json:"tags"` // as ESPresense calls them
}

// PresenceRules are saved.
type PresenceRules struct {
	KeepDays int `json:"keepDays"` // until names are deleted
	Hours    int `json:"hours"`    // after which somebody who came with a badge has left without it
}

var defaultPresence = PresenceRules{KeepDays: 30, Hours: 12}

func (s *State) presence() PresenceRules {
	if s.Presence == nil {
		return defaultPresence
	}
	return *s.Presence
}

// Stay is somebody in a room now.
type Stay struct {
	Room  string    `json:"room"`
	Since time.Time `json:"since"`
	Seen  time.Time `json:"seen"`
	Tag   bool      `json:"tag"` // known by a tag, not by a badge
	Key   string    `json:"key"` // in the timeline
}

type roomLive struct {
	Occupied bool      `json:"occupied"`
	Since    time.Time `json:"since,omitzero"`
	motion   time.Time // the last one
}

type tagSeen struct {
	rooms map[string]tagAt
	name  string
	at    time.Time
}

type tagAt struct {
	distance float64
	at       time.Time
}

type unknownBadge struct {
	Number string    `json:"number"`
	Sensor string    `json:"sensor"`
	At     time.Time `json:"at"`
}

const (
	tagFresh    = 30 * time.Second // a distance that is older doesn't count
	tagGone     = 90 * time.Second
	tagNearer   = 0.8 // another room has to be clearly nearer, or people would jump
	tapAgain    = 4 * time.Second
	keepUnknown = 10
	maxTags     = 500
)

func (s *State) member(id string) *Member {
	for _, m := range s.Members {
		if m.ID == id {
			return m
		}
	}
	return nil
}

var badgeCut = regexp.MustCompile(`[\s:.-]+`)

// badgeNumber makes the same number of what different readers say about a card.
func badgeNumber(t string) string { return strings.ToUpper(badgeCut.ReplaceAllString(t, "")) }

func (s *State) badgeOf(number string) *Member {
	for _, m := range s.Members {
		if slices.Contains(m.Badges, number) {
			return m
		}
	}
	return nil
}

func (s *State) putMember(m *Member) (err error) {
	if m.Name, err = cleanName("person", m.Name); err != nil {
		return err
	}
	clean := func(l []string, f func(string) string) (out []string, err error) {
		out = []string{}
		for _, x := range l {
			if x = f(x); x == "" || slices.Contains(out, x) {
				continue
			}
			if utf8.RuneCountInString(x) > 200 {
				return nil, errors.New("the number of a badge or tag is too long")
			}
			out = append(out, x)
		}
		if len(out) > 10 {
			return nil, errors.New("a person can have up to 10 badges and 10 tags")
		}
		return out, nil
	}
	if m.Badges, err = clean(m.Badges, badgeNumber); err != nil {
		return err
	}
	if m.Tags, err = clean(m.Tags, strings.TrimSpace); err != nil {
		return err
	}
	for _, x := range s.Members {
		if x.ID == m.ID {
			continue
		}
		if strings.EqualFold(x.Name, m.Name) {
			return errors.New("another person already has that name")
		}
		for _, b := range m.Badges {
			if slices.Contains(x.Badges, b) {
				return fmt.Errorf("that badge belongs to %s", x.Name)
			}
		}
		for _, b := range m.Tags {
			if slices.Contains(x.Tags, b) {
				return fmt.Errorf("that tag belongs to %s", x.Name)
			}
		}
	}
	if m.ID != "" {
		old := s.member(m.ID)
		if old == nil {
			return errors.New("that person is not in the list any more")
		}
		*old = *m
		return nil
	}
	if len(s.Members) >= maxMembers {
		return errors.New("there are too many people")
	}
	m.ID = "w" + randomHex(4)
	s.Members = append(s.Members, m)
	return nil
}

// withoutBadges is for a backup that isn't encrypted.
func withoutBadges(l []*Member) []*Member {
	out := slices.Clone(l)
	for i, m := range out {
		x := *m
		x.Badges = []string{}
		out[i] = &x
	}
	return out
}

// keepBadges puts them back when such a backup is restored on the same server.
func (s *State) keepBadges(old *State) {
	for _, m := range s.Members {
		if o := old.member(m.ID); o != nil && len(m.Badges) == 0 {
			m.Badges = slices.DeleteFunc(slices.Clone(o.Badges), func(b string) bool { return s.badgeOf(b) != nil })
		}
	}
}

// ---- badges ----

// badgeRead is for a card at a reader.
func (s *Server) badgeRead(sensor, text string, at time.Time) {
	st := s.store.Get()
	x, n := st.sensor(sensor), badgeNumber(text)
	if x == nil || n == "" || x.Kind != KindBadge {
		return
	}
	h := &s.sense
	h.mu.Lock()
	l := h.of(sensor)
	l.seen(at)
	key := sensor + " " + n
	again := at.Sub(h.taps[key]) < tapAgain // readers repeat a card that stays there
	h.taps[key] = at
	maps.DeleteFunc(h.taps, func(_ string, t time.Time) bool { return at.Sub(t) > time.Minute })
	if again {
		h.mu.Unlock()
		return
	}
	m := st.badgeOf(n)
	l.LastAt, l.Last = at, "A known badge"
	if m == nil {
		l.Last = "An unknown badge"
		h.unknown = slices.DeleteFunc(h.unknown, func(u unknownBadge) bool { return u.Number == n })
		h.unknown = append([]unknownBadge{{n, sensor, at}}, h.unknown...)
		h.unknown = h.unknown[:min(len(h.unknown), keepUnknown)]
	} else if x.Room != "" {
		now := h.here[m.ID]
		in := x.Tap == TapIn || x.Tap == TapToggle && (now == nil || now.Room != x.Room)
		switch {
		case in && now != nil && now.Room == x.Room:
			now.Seen, now.Tag, h.dirty = at, false, true
		case in:
			s.enterRoom(st, m, x.Room, false, at)
		case now != nil:
			s.leaveRoom(m.ID, at)
		}
	}
	h.mu.Unlock()
	what := OnBadge
	if m == nil {
		what = OnUnknown
		s.timeline.add(Moment{Kind: MomentPresence, Level: levelWarn, Time: at, Text: "Unknown badge at " + x.Name, Room: st.roomName(x.Room), Source: "sensor:" + x.ID})
	} else if x.Room == "" {
		s.timeline.add(Moment{Kind: MomentPresence, Time: at, Text: "Badge read at " + x.Name, Source: "sensor:" + x.ID, Person: m.Name, Forget: at.AddDate(0, 0, st.presence().KeepDays)})
	}
	s.publishEvent(x, map[string]any{"event": "badge", "known": m != nil})
	s.runRules(st, x, what, at)
	s.roomsNow(st, time.Now())
	h.look()
}

// enterRoom and leaveRoom need the lock.
func (s *Server) enterRoom(st *State, m *Member, room string, tag bool, at time.Time) {
	s.leaveRoom(m.ID, at)
	y := &Stay{Room: room, Since: at, Seen: at, Tag: tag, Key: "here:" + m.ID}
	how := "With a badge."
	if tag {
		how = "Seen by a Bluetooth receiver."
	}
	s.sense.here[m.ID], s.sense.dirty = y, true
	s.timeline.add(Moment{Key: y.Key, Kind: MomentPresence, Time: at, Text: "A known person is in " + st.roomName(room), Detail: how, Room: st.roomName(room), Source: "member:" + m.ID, Person: m.Name, Forget: at.AddDate(0, 0, st.presence().KeepDays)})
}

func (s *Server) leaveRoom(id string, at time.Time) {
	if y := s.sense.here[id]; y != nil {
		delete(s.sense.here, id)
		s.sense.dirty = true
		s.timeline.over(y.Key, at, "")
	}
}

// leaveAll is for those who have gone without saying so. It needs the lock.
func (s *Server) leaveAll(st *State, now time.Time) {
	hours := time.Duration(st.presence().Hours) * time.Hour
	for id, y := range maps.Clone(s.sense.here) {
		switch {
		case st.member(id) == nil || st.room(y.Room) == nil:
			s.leaveRoom(id, now)
		case y.Tag && now.Sub(y.Seen) > tagGone:
			s.leaveRoom(id, y.Seen)
		case !y.Tag && now.Sub(y.Seen) > hours:
			s.leaveRoom(id, now)
		}
	}
	maps.DeleteFunc(s.sense.tags, func(_ string, t *tagSeen) bool { return now.Sub(t.at) > time.Hour })
}

// ---- Bluetooth ----

// tagHeard takes what a receiver says: espresense/devices/<device>/<room>.
func (s *Server) tagHeard(topic string, b []byte, now time.Time) {
	l := strings.Split(topic, "/")
	var in struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Distance *float64 `json:"distance"`
	}
	if len(l) != 4 || json.Unmarshal(b, &in) != nil || in.Distance == nil || *in.Distance < 0 {
		return
	}
	st := s.store.Get()
	id := cmp.Or(in.ID, l[2])
	room := ""
	for _, r := range st.Rooms {
		if strings.EqualFold(r.Station, l[3]) || r.Station == "" && slug(r.Name) == slug(l[3]) {
			room = r.ID
		}
	}
	h := &s.sense
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.tags[id]
	if t == nil {
		if len(h.tags) >= maxTags || len(id) > 200 {
			return
		}
		t = &tagSeen{rooms: map[string]tagAt{}}
		h.tags[id] = t
	}
	t.at, t.name = now, clip(in.Name, 60)
	if room == "" {
		return
	}
	t.rooms[room] = tagAt{*in.Distance, now}
	maps.DeleteFunc(t.rooms, func(_ string, a tagAt) bool { return now.Sub(a.at) > tagFresh })
	i := slices.IndexFunc(st.Members, func(m *Member) bool { return slices.Contains(m.Tags, id) })
	if i < 0 {
		return
	}
	m := st.Members[i]
	near := ""
	for _, r := range slices.Sorted(maps.Keys(t.rooms)) {
		if near == "" || t.rooms[r].distance < t.rooms[near].distance {
			near = r
		}
	}
	y := h.here[m.ID]
	if y != nil && y.Room != near {
		if a, ok := t.rooms[y.Room]; ok && t.rooms[near].distance > a.distance*tagNearer {
			near = y.Room
		}
	}
	if y == nil || y.Room != near {
		s.enterRoom(st, m, near, true, now)
	} else {
		y.Seen, y.Tag = now, true // not saved each time
	}
}

// ---- rooms ----

// roomsNow works out which rooms have somebody in them.
func (s *Server) roomsNow(st *State, now time.Time) {
	h := &s.sense
	h.mu.Lock()
	defer h.mu.Unlock()
	for id := range h.rooms {
		if st.room(id) == nil {
			delete(h.rooms, id)
			s.timeline.over("room:"+id, now, "")
		}
	}
	for _, r := range st.Rooms {
		x := h.rooms[r.ID]
		if x == nil {
			x = &roomLive{Since: now}
			h.rooms[r.ID] = x
			if m := s.timeline.lasting("room:" + r.ID); m != nil { // from before the restart
				x.Occupied, x.Since, x.motion = true, m.Time, now
			}
		}
		var on bool
		for _, y := range st.Sensors {
			if y.Room != r.ID || y.Kind != KindMotion && y.Kind != KindPresence {
				continue
			}
			if l := h.live[y.ID]; l != nil && l.Known && !l.silent {
				if l.On && l.Error == "" {
					x.motion = now
				} else if l.moved.After(x.motion) {
					x.motion = l.moved
				}
			}
		}
		on = !x.motion.IsZero() && now.Sub(x.motion) < time.Duration(r.Hold)*time.Minute
		for _, p := range h.here {
			on = on || p.Room == r.ID
		}
		if on == x.Occupied {
			continue
		}
		x.Occupied, x.Since = on, now
		if on {
			s.timeline.add(Moment{Key: "room:" + r.ID, Kind: MomentPresence, Time: now, Text: "Somebody is in " + r.Name, Room: r.Name, Source: "room:" + r.ID})
		} else {
			s.timeline.over("room:"+r.ID, now, "")
		}
	}
}

// ---- over a restart ----

func (s *Server) presenceFile() string { return filepath.Join(s.cfg.DataDir, "presence.json") }

func (s *Server) loadPresence() {
	b, err := os.ReadFile(s.presenceFile())
	if err == nil {
		var l map[string]*Stay
		if err = json.Unmarshal(b, &l); err == nil {
			for k, y := range l {
				if y != nil {
					if y.Tag { // give the receivers time to say so again
						y.Seen = time.Now()
					}
					s.sense.here[k] = y
				}
			}
		}
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Print("presence: ", err)
	}
}

func (s *Server) savePresence() {
	s.sense.mu.Lock()
	if !s.sense.dirty {
		s.sense.mu.Unlock()
		return
	}
	b, _ := json.Marshal(s.sense.here)
	s.sense.dirty = false
	s.sense.mu.Unlock()
	if err := writeAtomic(s.presenceFile(), b, 0o600); err != nil {
		log.Print("presence: ", err)
	}
}
