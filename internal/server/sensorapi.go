package server

import (
	"cmp"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

type sensorView struct {
	*Sensor
	Live   sensorLive `json:"live"`
	Silent bool       `json:"isSilent"`
	Source string     `json:"source,omitempty"` // how a found device calls itself
}

type roomView struct {
	*Room
	roomLive
	People int `json:"people"` // how many are known to be there
}

type sensorsView struct {
	Broker  bool           `json:"broker"`  // there is one on this server
	Problem string         `json:"problem"` // why the connection to it is missing
	Sensors []sensorView   `json:"sensors"`
	Rooms   []roomView     `json:"rooms"`
	Found   []*foundDevice `json:"found"` // that are not sensors yet
}

// sensorsView has no names of people.
func (s *Server) sensorsView(st *State) sensorsView {
	h := &s.sense
	out := sensorsView{Sensors: []sensorView{}, Rooms: []roomView{}, Found: []*foundDevice{}}
	_, _, _, _, out.Broker = h.broker()
	h.mu.Lock()
	defer h.mu.Unlock()
	out.Problem = h.mqErr
	used := map[string]bool{}
	for _, x := range st.Sensors {
		l := *h.of(x.ID)
		l.Values = slices.Clone(l.Values)
		used[x.Found] = true
		v := sensorView{x, l, l.silent, ""}
		if d := h.found[x.Found]; d != nil {
			v.Source = d.Via + ", " + d.Name
		}
		out.Sensors = append(out.Sensors, v)
	}
	for _, r := range st.Rooms {
		v := roomView{Room: r}
		if x := h.rooms[r.ID]; x != nil {
			v.roomLive = *x
		}
		for _, p := range h.here {
			if p.Room == r.ID {
				v.People++
			}
		}
		out.Rooms = append(out.Rooms, v)
	}
	for _, k := range slices.Sorted(maps.Keys(h.found)) {
		if d := h.found[k]; !used[k] && len(d.What) > 0 {
			out.Found = append(out.Found, d)
		}
	}
	slices.SortStableFunc(out.Found, func(a, b *foundDevice) int { return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) })
	return out
}

type hereView struct {
	Member string    `json:"member"`
	Room   string    `json:"room"`
	Since  time.Time `json:"since"`
	Tag    bool      `json:"tag"`
}

type visitView struct {
	Person string    `json:"person"` // empty once it is deleted
	Room   string    `json:"room"`
	From   time.Time `json:"from"`
	To     time.Time `json:"to,omitzero"`
	How    string    `json:"how"`
}

type tagView struct {
	ID   string    `json:"id"`
	Name string    `json:"name"`
	At   time.Time `json:"at"`
}

func (s *Server) sensorRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("GET /api/sensors", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, s.sensorsView(s.store.Get())) })

	putSensor := func(w http.ResponseWriter, r *http.Request) {
		var x Sensor
		if !readJSON(w, r, &x) {
			return
		}
		x.ID = r.PathValue("id")
		st := s.store.Get()
		old := st.sensor(x.ID)
		if x.USB != nil && (old == nil || old.USB == nil || !old.USB.Same(*x.USB)) {
			if l, _, err := s.usbDevices(st, x.USB.From); err == nil {
				if d, err := x.USB.Find(l); err == nil {
					if err := s.usbTakenBy(st, usbPort{x.USB.From, d.ID}, true); err != nil {
						httpError(w, http.StatusConflict, err)
						return
					}
				}
			}
		}
		if !s.save(w, func(st *State) error { return st.putSensor(&x) }) {
			return
		}
		if old != nil && (old.Kind != x.Kind || old.Found != x.Found || old.Topic != x.Topic || old.Invert != x.Invert || (old.USB == nil) != (x.USB == nil)) {
			s.forgetSensor(old) // what was known about it says nothing now
		} else if old != nil {
			for _, y := range old.Rules {
				if !slices.ContainsFunc(x.Rules, func(z SensorRule) bool { return z.ID == y.ID && z.Notice }) {
					s.alertOver(alertOfKind[old.Kind], old.ID+"/"+y.ID)
				}
			}
		}
		s.sense.look()
		s.events.add(r.Context(), 0, "Sensor "+x.Name+" saved", nil)
		writeJSON(w, map[string]string{"id": x.ID})
	}
	mux.HandleFunc("POST /api/sensors", putSensor)
	mux.HandleFunc("PUT /api/sensors/{id}", putSensor)
	mux.HandleFunc("DELETE /api/sensors/{id}", func(w http.ResponseWriter, r *http.Request) {
		var x *Sensor
		if s.save(w, func(st *State) error {
			if x = st.sensor(r.PathValue("id")); x == nil {
				return errSensor
			}
			st.Sensors = slices.DeleteFunc(st.Sensors, func(y *Sensor) bool { return y == x })
			return nil
		}) {
			s.forgetSensor(x)
			s.events.add(r.Context(), 0, "Sensor "+x.Name+" removed", nil)
			writeJSON(w, ok)
		}
	})

	putRoom := func(w http.ResponseWriter, r *http.Request) {
		var x Room
		if !readJSON(w, r, &x) {
			return
		}
		x.ID = r.PathValue("id")
		if s.save(w, func(st *State) error { return st.putRoom(&x) }) {
			s.sense.look()
			s.events.add(r.Context(), 0, "Room "+x.Name+" saved", nil)
			writeJSON(w, map[string]string{"id": x.ID})
		}
	}
	mux.HandleFunc("POST /api/rooms", putRoom)
	mux.HandleFunc("PUT /api/rooms/{id}", putRoom)
	mux.HandleFunc("DELETE /api/rooms/{id}", func(w http.ResponseWriter, r *http.Request) {
		name := ""
		if s.save(w, func(st *State) error {
			x := st.room(r.PathValue("id"))
			if x == nil {
				return errors.New("that room does not exist any more")
			}
			name = x.Name
			st.Rooms = slices.DeleteFunc(st.Rooms, func(y *Room) bool { return y == x })
			st.tidyMaintenance()
			for _, y := range st.Sensors {
				if y.Room == x.ID {
					y.Room = ""
					for i := range y.Rules {
						y.Rules[i].Alone = false
					}
				}
			}
			return nil
		}) {
			s.sense.look()
			s.events.add(r.Context(), 0, "Room "+name+" removed", nil)
			writeJSON(w, ok)
		}
	})

	// Names of people are for administrators only, see readOnlyRE.
	mux.HandleFunc("GET /api/presence", func(w http.ResponseWriter, r *http.Request) {
		st := s.store.Get()
		out := struct {
			Rules   PresenceRules  `json:"rules"`
			People  []*Member      `json:"people"`
			Here    []hereView     `json:"here"`
			Visits  []visitView    `json:"visits"` // the newest first
			Unknown []unknownBadge `json:"unknown"`
			Tags    []tagView      `json:"tags"` // that belong to nobody
		}{st.presence(), append([]*Member{}, st.Members...), []hereView{}, []visitView{}, []unknownBadge{}, []tagView{}}
		now := time.Now()
		for _, m := range slices.Backward(s.timeline.between(now.AddDate(0, 0, -min(31, st.presence().KeepDays)), now)) {
			if strings.HasPrefix(m.Source, "member:") && len(out.Visits) < 200 {
				out.Visits = append(out.Visits, visitView{m.Person, m.Room, m.Time, m.End, m.Detail})
			}
		}
		h := &s.sense
		h.mu.Lock()
		for _, id := range slices.Sorted(maps.Keys(h.here)) {
			out.Here = append(out.Here, hereView{id, h.here[id].Room, h.here[id].Since, h.here[id].Tag})
		}
		for _, u := range h.unknown {
			if st.badgeOf(u.Number) == nil {
				out.Unknown = append(out.Unknown, u)
			}
		}
		for id, t := range h.tags {
			if !slices.ContainsFunc(st.Members, func(m *Member) bool { return slices.Contains(m.Tags, id) }) {
				out.Tags = append(out.Tags, tagView{id, t.name, t.at})
			}
		}
		h.mu.Unlock()
		slices.SortFunc(out.Tags, func(a, b tagView) int { return cmp.Or(b.At.Compare(a.At), strings.Compare(a.ID, b.ID)) })
		out.Tags = out.Tags[:min(50, len(out.Tags))]
		writeJSON(w, out)
	})
	mux.HandleFunc("PUT /api/presence", func(w http.ResponseWriter, r *http.Request) {
		var in PresenceRules
		if !readJSON(w, r, &in) {
			return
		}
		if in.KeepDays < 1 || in.KeepDays > 365 || in.Hours < 1 || in.Hours > 72 {
			httpError(w, http.StatusBadRequest, errors.New("names are kept for 1 to 365 days, and a badge counts for 1 to 72 hours"))
			return
		}
		if s.save(w, func(st *State) error { st.Presence = &in; return nil }) {
			s.events.add(r.Context(), 0, "Settings of who is in a room saved", nil)
			writeJSON(w, ok)
		}
	})
	putMember := func(w http.ResponseWriter, r *http.Request) {
		var m Member
		if !readJSON(w, r, &m) {
			return
		}
		m.ID = r.PathValue("id")
		if s.save(w, func(st *State) error { return st.putMember(&m) }) {
			s.events.add(r.Context(), 0, "Person with a badge or tag saved", nil)
			writeJSON(w, map[string]string{"id": m.ID})
		}
	}
	mux.HandleFunc("POST /api/presence/people", putMember)
	mux.HandleFunc("PUT /api/presence/people/{id}", putMember)
	mux.HandleFunc("DELETE /api/presence/people/{id}", func(w http.ResponseWriter, r *http.Request) {
		if s.save(w, func(st *State) error {
			if st.member(r.PathValue("id")) == nil {
				return errors.New("that person is not in the list any more")
			}
			st.Members = slices.DeleteFunc(st.Members, func(m *Member) bool { return m.ID == r.PathValue("id") })
			return nil
		}) {
			s.sense.look()
			s.events.add(r.Context(), 0, "Person with a badge or tag removed", nil)
			writeJSON(w, ok)
		}
	})
	// Somebody forgot the badge, or to hold it to the reader.
	mux.HandleFunc("PUT /api/presence/people/{id}/room", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Room string `json:"room"` // empty: has left
		}
		if !readJSON(w, r, &in) {
			return
		}
		st := s.store.Get()
		m := st.member(r.PathValue("id"))
		if m == nil || in.Room != "" && st.room(in.Room) == nil {
			httpError(w, http.StatusNotFound, errors.New("that person or room is not there any more"))
			return
		}
		now := time.Now()
		s.sense.mu.Lock()
		if in.Room == "" {
			s.leaveRoom(m.ID, now)
		} else if y := s.sense.here[m.ID]; y == nil || y.Room != in.Room {
			s.enterRoom(st, m, in.Room, false, now)
		}
		s.sense.mu.Unlock()
		s.roomsNow(st, now)
		s.sense.look()
		s.events.add(r.Context(), 0, "Who is in a room corrected", nil)
		writeJSON(w, ok)
	})
	mux.HandleFunc("POST /api/clients/{id}/chime", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		if err := s.command(r.Context(), id, "Play a sound", proto.CmdChime, nil, 20*time.Second); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, ok)
	})
}
