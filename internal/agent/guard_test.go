package agent

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestWatchServer(t *testing.T) {
	got, fail := make(chan string, 20), true
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if string(b) == "lost" && fail { // the first try fails
			fail = false
			w.WriteHeader(500)
			return
		}
		got <- string(b)
	}))
	defer ts.Close()
	var g watch
	b, _ := json.Marshal(proto.Guard{After: 1, Lost: []proto.WebRequest{{URL: ts.URL, Body: []byte("lost")}}, Back: []proto.WebRequest{{URL: ts.URL, Body: []byte("back")}}})
	if err := g.set(b); err != nil {
		t.Fatal(err)
	}
	go g.run(t.Context(), 20*time.Millisecond)
	expect := func(want string, within time.Duration) {
		t.Helper()
		select {
		case x := <-got:
			if x != want {
				t.Errorf("got %q, want %q", x, want)
			}
		case <-time.After(within):
			if want != "" {
				t.Error("nothing came, want ", want)
			}
		}
	}
	g.seen(true)
	g.seen(false)
	g.seen(true) // a short break is no alarm
	expect("", 1200*time.Millisecond)
	g.seen(false)
	expect("lost", 3*time.Second)
	expect("", 200*time.Millisecond) // once
	g.seen(true)
	expect("back", time.Second)
	g.set([]byte("null"))
	g.seen(false)
	expect("", 1200*time.Millisecond)
}
