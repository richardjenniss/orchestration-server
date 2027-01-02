package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/glpi"
	"github.com/richardjenniss/orchestration-server/internal/glpi/glpitest"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/svc"
)

func TestNextDue(t *testing.T) {
	day := func(s string) time.Time { d, _ := time.Parse(dayForm, s); return d.Add(14 * time.Hour) }
	for _, x := range []struct {
		first, done string
		every       int
		unit        string
		hours       float64
		doneFor     string
		want        string
	}{
		{"2027-01-04", "", 1, "week", 0, "", "2027-01-04"},
		{"2027-01-04", "2027-01-04", 1, "week", 0, "", "2027-01-11"},
		{"2027-01-04", "2027-01-13", 1, "week", 0, "", "2027-01-18"}, // late for the 11th
		{"2027-01-04", "2027-01-16", 1, "week", 0, "", "2027-01-25"}, // early for the 18th
		{"2027-01-31", "2027-01-31", 1, "month", 0, "", "2027-02-28"},
		{"2027-01-31", "2027-02-28", 1, "month", 0, "", "2027-03-31"},
		{"2027-01-31", "2026-06-01", 1, "month", 0, "", "2027-01-31"},
		{"2024-02-29", "2027-02-27", 1, "year", 0, "", "2028-02-29"},
		{"2020-01-01", "2027-01-02", 1, "day", 0, "", "2027-01-03"},
		{"2027-01-04", "2027-01-04", 1, "year", 250, "", "2028-01-04"}, // from the day it was done
		{"2027-01-04", "2027-03-01", 1, "year", 250, "", "2028-03-01"},
		{"2027-01-31", "2027-01-10", 1, "month", 0, "2027-01-31", "2027-02-28"},
	} {
		r := &Routine{Every: x.every, Unit: x.unit, First: x.first, Hours: x.hours, DoneFor: x.doneFor}
		if x.done != "" {
			r.LastDone = day(x.done)
		}
		if got := r.nextDue(time.UTC); got != x.want {
			t.Errorf("%+v: %s", x, got)
		}
	}
	// A plan never stands still, whenever it is done.
	for _, u := range []string{"day", "week", "month", "year"} {
		r := &Routine{Every: 1, Unit: u, First: "2026-01-31"}
		for i := range 400 {
			r.LastDone = day("2026-01-01").AddDate(0, 0, i*3)
			if d := r.nextDue(time.UTC); d != "2026-01-31" && d <= r.LastDone.Format(dayForm) {
				t.Fatalf("%s done %s: %s", u, r.LastDone.Format(dayForm), d)
			}
		}
	}
}

func TestReadyRoutines(t *testing.T) {
	st := newState()
	st.Equipment = []*Equipment{{ID: "q00000001", Name: "Everything", Kind: "ups", UPS: "0000aaaa", Strings: []*BatteryString{{ID: "a", Name: "A", Count: 4}}}}
	st.UPS = []*UPS{{ID: "0000aaaa", Name: "UPS"}}
	for _, r := range readyRoutines {
		x := &Routine{Name: r.Name, Kind: r.Kind, Equipment: "q00000001", Steps: r.Steps, Every: r.Every, Unit: r.Unit, First: "2027-01-04", Hours: r.Hours, Fields: append([]FormField{}, r.Fields...), Battery: r.Battery}
		if err := st.putRoutine(x); err != nil {
			t.Errorf("%s: %v", r.Name, err)
		}
	}
	if err := st.checkMaintenance(); err != nil {
		t.Error(err)
	}
}

func TestBatteries(t *testing.T) {
	e := &Equipment{Strings: []*BatteryString{{ID: "a", Name: "String A", Count: 3}}}
	c := &BatteryCheck{Measure: MeasureConductance, Warn: 80, Bad: 60, Warmer: 10}
	t0 := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	entry := func(months int, amps float64, temp float64, v ...float64) *LogEntry {
		x := &LogEntry{At: t0.AddDate(0, months, 0), Battery: c, Strings: []LogString{{ID: "a", Amps: &amps, Room: num(20)}}}
		for i, y := range v {
			x.Strings[0].Cells = append(x.Strings[0].Cells, LogCell{N: i + 1, Value: num(y), Temp: num(temp)})
		}
		return x
	}
	var log []*LogEntry
	look := func(x *LogEntry) (string, string) {
		t.Helper()
		s, found, level, err := judgeBatteries(e, x.Battery, x.Strings, log)
		if err != nil {
			t.Fatal(err)
		}
		x.Strings = s
		log = append(log, x)
		return level, strings.Join(found, "\n")
	}
	if l, f := look(entry(0, 0.5, 22, 1000, 1000, 1000)); l != "" || f != "" || !log[0].Strings[0].Cells[0].First {
		t.Error(l, f)
	}
	if l, f := look(entry(3, 0.5, 22, 950, 790, 590)); l != levelBad || !strings.Contains(f, "3 (59%)") || !strings.Contains(f, "2 (79%)") {
		t.Error(l, f)
	}
	e.Strings[0].Replaced = map[int]time.Time{3: t0.AddDate(0, 4, 0)}
	if l, f := look(entry(6, 0.5, 31, 950, 810, 700)); l != levelWarn || !strings.Contains(f, "warmer") || !log[2].Strings[0].Cells[2].First {
		t.Error(l, f)
	}
	if l, f := look(entry(9, 0.9, 31, 950, 810, 700)); l != levelBad || !strings.Contains(f, "thermal runaway") {
		t.Error(l, f)
	}
	c = &BatteryCheck{Measure: MeasureResistance, Warn: 80, Bad: 60}
	e.Strings[0].Maker = num(3)
	if l, f := look(entry(12, 0.9, 20, 3, 4, 6)); l != levelBad || !strings.Contains(f, "3 (50%)") || !strings.Contains(f, "2 (75%)") {
		t.Error(l, f)
	}
	if _, _, _, err := judgeBatteries(e, c, []LogString{{ID: "a", Cells: []LogCell{{N: 4, Value: num(1)}}}}, nil); err == nil {
		t.Error("battery 4 of 3")
	}
}

// signedIn is a session of somebody from the LDAP server.
func signedIn(s *Server, a account) []string {
	return []string{"Cookie", sessionCookie + "=" + s.auth.create(a)}
}

func TestMaintenance(t *testing.T) {
	s, _ := testServer(t)
	s.ctx = t.Context()
	g := &glpitest.GLPI{}
	srv := httptest.NewServer(g)
	defer srv.Close()
	h := s.webHandler()
	admin, tech, eve := signedIn(s, account{}), signedIn(s, account{User: "tom", Name: "Tom Fox", Technician: true}), signedIn(s, account{User: "eve", ReadOnly: true})
	id := func(path, body string) string {
		t.Helper()
		w := do(t, h, "POST", path, body, admin...)
		var x struct{ ID string }
		if json.Unmarshal(w.Body.Bytes(), &x); w.Code != 200 || x.ID == "" {
			t.Fatal(path, w.Code, w.Body)
		}
		return x.ID
	}
	e := id("/api/maintenance/equipment", `{"name":"Generator","kind":"generator"}`)
	r := id("/api/maintenance/routines", `{"name":"Check","kind":"form","equipment":"`+e+`","every":1,"unit":"week","first":"2026-01-05","ticket":true,"fields":[
		{"name":"Fuel","kind":"number","unit":"%","low":50},{"name":"Hours","kind":"number","unit":"h","hours":true,"optional":true},{"name":"Leaks","kind":"yes","bad":["yes"]}]}`)
	oil := id("/api/maintenance/routines", `{"name":"Oil","kind":"form","equipment":"`+e+`","hours":250,"lastHours":100,"fields":[{"name":"Oil filter","kind":"date"}]}`)
	s.store.Update(func(st *State) error {
		st.GLPI = &GLPISettings{Login: glpi.Login{Address: srv.URL, User: "orch", Password: "secret", AllowHTTP: true}, URL: srv.URL}
		return nil
	})
	now := time.Now()
	s.maintain(now)
	x := s.store.Get().routine(r)
	if x.Job == nil || x.Job.Ticket != 1 {
		t.Fatalf("%+v", x.Job)
	}
	k := g.Rows("Ticket")[0]
	if fmt.Sprint(k["type"]) != "2" || !strings.Contains(fmt.Sprint(k["content"]), "https://server.orch.lan/m/"+e) {
		t.Error(k)
	}
	if _, told := s.store.Get().Alerts["maintenance:late:"+r]; !told {
		t.Error("nobody was told that it is late")
	}

	// Who can do what.
	f := x.Fields
	form := func(eid, by, fuel, hours string) string {
		return fmt.Sprintf(`{"id":"%s","equipment":"%s","routine":"%s","by":"%s","values":[{"field":"%s","number":%s},{"field":"%s","number":%s},{"field":"%s","text":"no"}]}`, eid, e, r, by, f[0].ID, fuel, f[1].ID, hours, f[2].ID)
	}
	for _, y := range []struct {
		who          []string
		method, path string
		body         string
		want         int
	}{
		{tech, "GET", "/api/state", "", 403}, {tech, "GET", "/api/maintenance", "", 200}, {tech, "POST", "/api/maintenance/equipment", "{}", 403}, {tech, "DELETE", "/api/maintenance/entries/x", "", 403},
		{tech, "GET", "/api/tasks", "", 403}, {tech, "POST", "/api/maintenance/labels", "{}", 403}, {tech, "GET", "/api/maintenance/equipment/" + e + "/csv", "", 200}, {tech, "PUT", "/api/settings", "{}", 403},
		{eve, "GET", "/api/maintenance", "", 200}, {eve, "POST", "/api/maintenance/entries", form("00000000000000ff", "", "80", "1"), 403}, {eve, "GET", "/api/state", "", 200},
		{admin, "POST", "/api/maintenance/entries", form("00000000000000ff", "", "80", "1"), 400}, // no name
		{tech, "POST", "/api/maintenance/entries", form("00000000000000ff", "", "null", "1"), 400},
		{[]string{}, "GET", "/api/maintenance", "", 401},
	} {
		if w := do(t, h, y.method, y.path, y.body, y.who...); w.Code != y.want {
			t.Errorf("%s %s: %d %s", y.method, y.path, w.Code, w.Body)
		}
	}

	// A bad value keeps the ticket open.
	for range 2 { // sent twice
		if w := do(t, h, "POST", "/api/maintenance/entries", form("0000000000000001", "Somebody else", "30", "200"), tech...); w.Code != 200 {
			t.Fatal(w.Body)
		}
	}
	l := s.maint.log.of(e)
	if len(l) != 1 || l[0].By != "Tom Fox" || l[0].Account != "tom" || l[0].Level != levelBad || l[0].Ticket != 1 {
		t.Fatalf("%+v", l)
	}
	s.maintain(now)
	x = s.store.Get().routine(r)
	if x.Job != nil || x.Left == nil || x.Left.Ticket != 1 || len(g.Rows("ITILFollowup")) != 1 || len(g.Rows("ITILSolution")) != 0 || s.store.Get().routine(oil).Job != nil {
		t.Errorf("%+v %v %v", x, g.Rows("ITILFollowup"), g.Rows("ITILSolution"))
	}
	if _, told := s.store.Get().Alerts["maintenance:late:"+r]; told {
		t.Error("still late")
	}
	if _, told := s.store.Get().Alerts["maintenance:found:"+r]; !told {
		t.Error("nobody was told what was found")
	}
	// The next good one solves it, and the running hours make the oil change due.
	if w := do(t, h, "POST", "/api/maintenance/entries", form("0000000000000002", "", "90", "351"), tech...); w.Code != 200 {
		t.Fatal(w.Body)
	}
	s.maintain(now)
	st := s.store.Get()
	if len(g.Rows("ITILSolution")) != 1 || st.routine(r).Left != nil || len(st.LogTodo) != 0 || st.routine(oil).Job == nil || !st.routine(oil).Job.ByHour {
		t.Errorf("%v %+v %+v", g.Rows("ITILSolution"), st.routine(r), st.routine(oil))
	}
	if _, told := st.Alerts["maintenance:found:"+r]; told {
		t.Error("still a problem")
	}
	if w := do(t, h, "POST", "/api/maintenance/entries", fmt.Sprintf(`{"id":"0000000000000003","equipment":"%s","routine":"%s","values":[{"field":"%s","text":"2027-01-02"}]}`, e, oil, st.routine(oil).Fields[0].ID), tech...); w.Code != 200 {
		t.Fatal(w.Body)
	}
	s.maintain(now)
	if y := s.store.Get().routine(oil); y.Job != nil || y.LastHours == nil || *y.LastHours != 351 {
		t.Errorf("%+v", y)
	}

	// A picture belongs to an entry, comes once, and the ticket gets a copy.
	var jpg bytes.Buffer
	jpeg.Encode(&jpg, image.NewGray(image.Rect(0, 0, 40, 30)), nil)
	up := "/api/maintenance/entries/0000000000000001/pictures?what=Gauge&key="
	for range 2 {
		if w := do(t, h, "POST", up+"00000001", jpg.String(), tech...); w.Code != 200 {
			t.Fatal(w.Body)
		}
	}
	if w := do(t, h, "POST", up+"00000002", jpg.String(), signedIn(s, account{User: "ann", Technician: true})...); w.Code == 200 {
		t.Error("a picture for somebody else's entry")
	}
	if w := do(t, h, "POST", up+"00000003", "<svg>", tech...); w.Code != 400 {
		t.Error("that is no picture", w.Code)
	}
	s.maintain(now)
	docs := g.Rows("Document")
	if pics := s.maint.log.get("0000000000000001").Pictures; len(pics) != 1 || pics[0].By != "Tom Fox" || len(docs) != 1 || len(s.store.Get().LogTodo) != 0 {
		t.Errorf("%+v %v %+v", pics, docs, s.store.Get().LogTodo)
	} else if w := do(t, h, "GET", "/api/maintenance/pictures/"+pics[0].File+"?small", "", eve...); w.Code != 200 || w.Body.Len() == 0 {
		t.Error(w.Code, w.Body)
	}
	if w := do(t, h, "GET", "/api/maintenance/pictures/..%2f2027.jsonl", "", eve...); w.Code == 200 {
		t.Error("another file was given out")
	}

	// Corrections keep what was there.
	fix := strings.Replace(form("", "", "95", "351"), `{"id"`, `{"why":"misread","id"`, 1)
	if w := do(t, h, "PUT", "/api/maintenance/entries/0000000000000002", strings.Replace(fix, `"misread"`, `""`, 1), tech...); w.Code != 400 {
		t.Error("corrected without a reason")
	}
	if w := do(t, h, "PUT", "/api/maintenance/entries/0000000000000002", fix, signedIn(s, account{User: "ann", Technician: true})...); w.Code != 400 {
		t.Error("corrected somebody else's entry")
	}
	if w := do(t, h, "PUT", "/api/maintenance/entries/0000000000000002", fix, tech...); w.Code != 200 {
		t.Fatal(w.Body)
	}
	y := s.maint.log.get("0000000000000002")
	if len(y.Was) != 1 || *y.Was[0].Values[0].Number != 90 || *y.Values[0].Number != 95 || y.Values[0].Name != "Fuel" || y.Was[0].Why != "misread" {
		t.Errorf("%+v", y)
	}
	// It is all there after a restart, and in a backup.
	again := &logbook{dir: s.maint.log.dir}
	if z := again.get("0000000000000002"); z == nil || *z.Values[0].Number != 95 || len(again.of(e)) != 3 {
		t.Errorf("%+v", z)
	}
	b, err := s.settingsBackup("")
	if err != nil {
		t.Fatal(err)
	}
	in, err := decodeState(b)
	if err == nil {
		err = checkBackup(in)
	}
	if err != nil {
		t.Fatal(err)
	}
	other := &logbook{}
	in.keepMaintenance(other)
	if len(other.of(e)) != 3 || in.Logbook != nil {
		t.Error("the backup has no logbook")
	}
	d, err := s.report(ReportMaintenance+e, 0)
	if err != nil {
		t.Fatal(err)
	}
	if p, err := d.html(s.store.Get(), "A4"); err != nil || !strings.Contains(string(p), "misread") {
		t.Error(err)
	}
	if w := do(t, h, "GET", "/api/maintenance/equipment/"+e+"/csv", "", tech...); !strings.Contains(w.Body.String(), "Generator,Check,Tom Fox,Fuel,,95,%,,") {
		t.Error(w.Body)
	}
	if w := do(t, h, "GET", "/m/"+e, ""); w.Code != 302 || w.Header().Get("Location") != "/#server/maintenance/equipment/"+e {
		t.Error(w.Code, w.Header())
	}
	// Deleting it keeps the logbook.
	if w := do(t, h, "DELETE", "/api/maintenance/equipment/"+e, "", admin...); w.Code != 200 || !s.store.Get().equipment(e).Gone || len(s.store.Get().Routines) != 0 {
		t.Error(w.Body)
	}
}

// A ticket waits when GLPI is down, and the job's ticket is closed although the form was first.
func TestMaintenanceWithoutGLPI(t *testing.T) {
	s, _ := testServer(t)
	s.ctx = t.Context()
	g := &glpitest.GLPI{}
	srv := httptest.NewServer(g)
	s.store.Update(func(st *State) error {
		st.Equipment = []*Equipment{{ID: "q00000001", Name: "Lights", Kind: "safety"}}
		st.GLPI = &GLPISettings{Login: glpi.Login{Address: "http://127.0.0.1:1", User: "orch", Password: "secret", AllowHTTP: true}, URL: srv.URL}
		return st.putRoutine(&Routine{Name: "Look", Kind: RoutineForm, Equipment: "q00000001", Every: 1, Unit: "month", First: "2026-12-01", Ticket: true, Fields: []FormField{{ID: "a", Name: "Good", Kind: FieldYes, Bad: []string{"no"}}}})
	})
	now := time.Now()
	s.maintain(now)
	r := s.store.Get().Routines[0]
	if r.Job == nil || r.Job.Ticket != 0 || r.Job.Error == "" {
		t.Fatalf("%+v", r.Job)
	}
	if _, err := s.saveEntry(t.Context(), &LogEntry{ID: "0000000000000001", Equipment: "q00000001", Routine: r.ID, By: "Ann", Values: []LogValue{{Field: "a", Text: "no"}}}); err != nil {
		t.Fatal(err)
	}
	s.maintain(now)
	if l := s.store.Get().LogTodo; len(l) != 1 || l[0].Error == "" {
		t.Fatalf("%+v", l)
	}
	s.store.Update(func(st *State) error { st.GLPI.Address = srv.URL; return nil })
	s.maintain(now.Add(time.Minute))
	if len(g.Rows("Ticket")) != 0 {
		t.Error("asked again at once")
	}
	s.maintain(now.Add(ticketRetry))
	st := s.store.Get()
	if len(g.Rows("Ticket")) != 1 || st.Routines[0].Left == nil || s.maint.log.get("0000000000000001").Ticket != 1 || len(st.LogTodo) != 0 {
		t.Errorf("%v %+v", g.Rows("Ticket"), st.Routines[0])
	}
}

func TestSignInRoles(t *testing.T) {
	for _, x := range []struct {
		groups []string
		want   account
	}{
		{[]string{svc.Administrators, svc.ReadOnly}, account{User: "a", Name: "A B"}},
		{[]string{svc.ReadOnly}, account{User: "a", Name: "A B", ReadOnly: true}},
		{[]string{svc.Technicians, svc.Users}, account{User: "a", Name: "A B", Technician: true}},
		{[]string{svc.Technicians, svc.ReadOnly}, account{User: "a", Name: "A B", Technician: true, ReadOnly: true}},
		{[]string{svc.Users}, account{}},
	} {
		got, err := roleOf(&svc.Person{User: "a", First: "A", Last: "B", Groups: x.groups}, nil)
		if got != x.want || (err != nil) != (x.want == account{}) {
			t.Errorf("%v: %+v %v", x.groups, got, err)
		}
	}
}

// The battery test of a UPS writes its own entry.
func TestUPSRoutine(t *testing.T) {
	s, _ := testServer(t)
	s.ctx = t.Context()
	s.store.Update(func(st *State) error {
		st.UPS = []*UPS{{ID: "0000aaaa", Name: "Rack UPS"}}
		st.Equipment = []*Equipment{{ID: "q00000001", Name: "Rack UPS", Kind: "ups", UPS: "0000aaaa"}}
		return st.putRoutine(&Routine{Name: "Battery test", Kind: RoutineUPS, Equipment: "q00000001", Every: 1, Unit: "month", First: "2026-12-01"})
	})
	now := time.Now()
	s.maintain(now)
	r := s.store.Get().Routines[0]
	if r.Job == nil || r.Job.Error == "" || !r.Job.Began.IsZero() { // no UPS answers
		t.Fatalf("%+v", r.Job)
	}
	s.editJob(r, func(x *Routine) { x.Job.Began = now })
	s.power.mu.Lock()
	x := s.power.live("0000aaaa")
	x.UPSReport, x.at = proto.UPSReport{Vars: map[string]string{"ups.test.result": "Done and passed", "battery.charge": "98", "battery.runtime": "930"}}, now.Add(time.Hour)
	x.Up = true
	s.power.mu.Unlock()
	s.maintain(now.Add(time.Minute))
	if len(s.maint.log.of("q00000001")) != 0 {
		t.Error("too early")
	}
	s.maintain(now.Add(upsTestTime))
	l := s.maint.log.of("q00000001")
	if len(l) != 1 || l[0].Level != "" || len(l[0].Values) != 3 || *l[0].Values[2].Number != 15.5 || s.store.Get().Routines[0].Job != nil {
		t.Errorf("%+v", l)
	}
}
