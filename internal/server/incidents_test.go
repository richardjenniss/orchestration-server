package server

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestStartMoment(t *testing.T) {
	now := time.Now()
	for _, x := range []struct {
		h    heartbeat
		want string
	}{
		{heartbeat{}, "began to record"},
		{heartbeat{At: now.Add(-time.Hour), Boot: "a", Stopped: true}, "was off"},
		{heartbeat{At: now.Add(-time.Hour), Boot: "a"}, "without a shutdown"},
		{heartbeat{At: now.Add(-time.Hour), Boot: "b"}, "ended unexpectedly"},
		{heartbeat{At: now.Add(time.Hour), Boot: "a"}, "clock is behind"},
	} {
		if m := startMoment(x.h, "b", now, time.UTC); !strings.Contains(m.Text, x.want) {
			t.Errorf("%q, not %q", m.Text, x.want)
		}
	}
}

func TestPresence(t *testing.T) {
	s := upsServer(t)
	s.started = time.Now().Add(-time.Hour)
	on, waiting := map[int]bool{}, map[int]bool{100: true, 101: true}
	before, now := time.Now().Add(-2*time.Hour), time.Now()
	s.play(t, 100)
	s.notePresence(on, waiting, before, now)
	s.unplug(100)
	s.notePresence(on, waiting, before, now.Add(-time.Minute))
	var got []string
	for _, m := range s.timeline.between(before.Add(-time.Second), now) {
		got = append(got, m.Node+" "+m.Key)
	}
	if strings.Join(got, ",") != "office off:101,reception off:100,reception " && len(got) != 3 {
		t.Error(got)
	}
	s.play(t, 100)
	s.notePresence(on, waiting, before, now)
	if s.timeline.lasting("off:100") != nil || s.timeline.lasting("off:101") == nil {
		t.Error("wrong")
	}
}

func TestTimelinePage(t *testing.T) {
	s := upsServer(t)
	h := s.localOnly(s.api())
	s.timeline.add(Moment{Kind: MomentPresence, Text: "A badge was read", Person: "Jo Doe", Room: "Lab", Forget: time.Now().Add(time.Hour)})
	s.alert(AlertStorage, "s1", 0, "Storage A is nearly full", "x")
	s.alert(AlertPower, "ups:1/battery", 0, "own", "x")
	if w := do(t, h, "POST", "/api/timeline", `{"text":"The electrician was here"}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	b := do(t, h, "GET", "/api/timeline", "").Body.String()
	for _, want := range []string{"Jo Doe", "Storage A", "electrician"} {
		if !strings.Contains(b, want) {
			t.Error("without ", want)
		}
	}
	if strings.Contains(b, `"own"`) {
		t.Error("an alert is in it twice")
	}
	if b := do(t, h, "GET", "/api/timeline?kinds=note", "").Body.String(); strings.Contains(b, "Storage A") || !strings.Contains(b, "electrician") {
		t.Error(b)
	}
	// Somebody who may only read sees no names.
	s.auth.m["ro"] = time.Now().Add(time.Hour)
	s.auth.who["ro"] = account{User: "eve", ReadOnly: true}
	web := s.webHandler()
	cookie := sessionCookie + "=ro"
	w := do(t, web, "GET", "/api/timeline?q=badge", "", "Cookie", cookie)
	if w.Code != 200 || strings.Contains(w.Body.String(), "Jo Doe") || !strings.Contains(w.Body.String(), "badge") {
		t.Error(w.Code, w.Body)
	}
	if w := do(t, web, "GET", "/api/timeline?q=doe", "", "Cookie", cookie); strings.Contains(w.Body.String(), "badge") {
		t.Error("a name can be found")
	}
	if w := do(t, web, "POST", "/api/timeline", `{"text":"x"}`, "Cookie", cookie); w.Code == 200 {
		t.Error("read only, and it could write")
	}
	// Only notes can be taken out.
	for _, m := range s.timeline.between(time.Now().Add(-time.Hour), time.Now()) {
		if w := do(t, h, "DELETE", "/api/timeline/"+m.ID, ""); (w.Code == 200) != (m.Kind == MomentNote) {
			t.Error(m.Kind, w.Code)
		}
	}

	mk := func(names string) string {
		var x struct{ ID string }
		w := do(t, h, "POST", "/api/incidents", `{"title":"Break-in","from":"`+time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)+`","to":"`+time.Now().Add(time.Minute).UTC().Format(time.RFC3339)+`","names":`+names+`}`)
		json.Unmarshal(w.Body.Bytes(), &x)
		if x.ID == "" {
			t.Fatal(w.Body)
		}
		return x.ID
	}
	with, without := mk("true"), mk("false")
	if b := do(t, h, "GET", "/api/incidents/"+with, "").Body.String(); !strings.Contains(b, "Jo Doe") {
		t.Error("without the name")
	}
	if b, _ := os.ReadFile(s.incidents.file(without)); strings.Contains(string(b), "Jo Doe") || !strings.Contains(string(b), "badge") {
		t.Error("the report without names has one")
	}
	for id, code := range map[string]int{with: 403, without: 200} {
		if w := do(t, web, "GET", "/api/incidents/"+id, "", "Cookie", cookie); w.Code != code {
			t.Error(id, w.Code)
		}
	}
	if w := do(t, web, "GET", "/api/reports/incident-"+with, "", "Cookie", cookie); w.Code != 403 {
		t.Error("the PDF with names is open: ", w.Code)
	}
}

// cutIncident records a power cut of two minutes that began five minutes ago.
func cutIncident(t *testing.T, s *Server, both bool) *Incident {
	a, b := s.store.Get().UPS[0], s.store.Get().UPS[1]
	pa := &playedUPS{s: s, r: proto.UPSReport{ID: a.ID, Run: "r"}}
	pb := &playedUPS{s: s, r: proto.UPSReport{ID: b.ID, Run: "r"}}
	now := time.Now()
	at := func(sec int) time.Time { return now.Add(-10*time.Minute + time.Duration(sec)*time.Second) }
	values := func(u *UPS, sec int, v string) {
		s.upsMeasured(u, map[string]string{"input.voltage": v, "battery.charge": "90", "ups.load": "23"}, at(sec))
	}
	pa.say(at(0), "OL", "120", "100", "1800")
	pb.say(at(0), "OL", "119", "100", "1800")
	s.readings.m = nil // those of this moment
	for i := 0; i < 600; i += 10 {
		v, w := "120.4", "119.1"
		if i >= 300 && i < 420 {
			if v = "0"; both {
				w = "0"
			}
		}
		values(a, i, v)
		values(b, i, w)
	}
	pa.say(at(300), "OB", "0", "99", "1700")
	if both {
		pb.say(at(301), "OB", "0", "99", "1700")
		pb.say(at(419), "OL", "119", "91", "1500")
	}
	s.timeline.add(Moment{Key: "off:102", Time: at(306), End: at(560), Kind: MomentPC, Text: "The PC is off or not connected", Client: 102})
	pa.say(at(420), "OL", "120", "90", "1500")
	x := &Incident{ID: "0123456789ab", Title: "Power cut", From: at(-60), To: now, By: "admin", At: now, Text: "The street had no power."}
	s.fill(t.Context(), x, true)
	return x
}

func TestIncident(t *testing.T) {
	facts := func(x *Incident) string {
		t := ""
		for _, f := range x.Facts {
			t += f[0] + ": " + f[1] + "\n"
		}
		return t
	}
	s := upsServer(t, snmpUPS("0000000a", "1"), snmpUPS("0000000b", "2"))
	x := cutIncident(t, s, true)
	f := facts(x)
	for _, want := range []string{"2 min 0 s", "2 UPSs on 2 different circuits", "PCs that went off: lab", "Lowest voltage at UPS 1: 0 V"} {
		if !strings.Contains(f, want) {
			t.Errorf("without %q:\n%s", want, f)
		}
	}
	h, err := x.document(s.store.Get()).html(s.store.Get(), "A4")
	if err != nil || strings.Count(string(h), "<svg") < 2 || strings.Contains(string(h), "NaN") || strings.Contains(string(h), "ZgotmplZ") {
		t.Errorf("%v\n%s", err, h)
	}
	if f := os.Getenv("INCIDENT_HTML"); f != "" {
		os.WriteFile(f, h, 0o600)
	}
	s = upsServer(t, snmpUPS("0000000a", "1"), snmpUPS("0000000b", "2"))
	if f := facts(cutIncident(t, s, false)); !strings.Contains(f, "UPS 2 (circuit 2) had power in the meantime") {
		t.Error(f)
	}
}
