package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTimeline(t *testing.T) {
	dir := t.TempDir()
	l := newTimeline(dir)
	l.name = func(id int) string { return "reception" }
	at := time.Date(2026, 1, 31, 23, 50, 0, 0, time.UTC)
	id := l.add(Moment{Time: at, Key: "ups:a", Kind: MomentPower, Level: levelBad, Text: "Power  failed"})
	if again := l.add(Moment{Time: at.Add(time.Minute), Key: "ups:a", Kind: MomentPower, Text: "Power failed"}); again != id {
		t.Fatal("added twice")
	}
	l.add(Moment{Time: at.Add(time.Minute), Kind: MomentPC, Client: 101, Text: "gone"})
	l.add(Moment{Time: at.Add(20 * time.Minute), Kind: MomentPresence, Text: "Badge", Person: "Dana", Forget: at.Add(24 * time.Hour)})

	// After a restart, and with half a line.
	f, _ := os.OpenFile(filepath.Join(dir, "202601.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"id":"20260131-2359`)
	f.Close()
	l = newTimeline(dir)
	if o := l.lasting("ups:a"); o == nil || o.Text != "Power failed" {
		t.Fatalf("open: %+v", o)
	}
	if !l.over("ups:a", at.Add(30*time.Minute), "30 minutes") || l.over("ups:a", at, "") {
		t.Fatal("over")
	}
	l = newTimeline(dir)
	got := l.between(at.Add(15*time.Minute), at.Add(time.Hour)) // in February
	if len(got) != 2 || got[0].ID != id || got[0].Detail != "30 minutes" || got[0].End.Sub(got[0].Time) != 30*time.Minute {
		t.Fatalf("between: %+v", got)
	}
	if got[1].Person != "" { // its time has come already
		t.Fatal("the name is still shown")
	}
	l.prune(at.Add(48*time.Hour), 0, 0)
	b, _ := os.ReadFile(filepath.Join(dir, "202602.jsonl"))
	if len(b) == 0 || strings.Contains(string(b), "Dana") {
		t.Fatalf("the name is still saved: %s", b)
	}
	if err := l.remove(id); err != nil || len(l.between(at, at.Add(time.Hour))) != 2 {
		t.Fatal("remove", err)
	}
	l.prune(at.AddDate(0, 3, 0), 30, 0)
	if m := l.months(); len(m) != 0 {
		t.Fatal(m)
	}
}
