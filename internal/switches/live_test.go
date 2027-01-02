package switches

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// TestLive changes a real switch and changes it back. SWITCH_LOGIN is a Login as
// JSON, and SWITCH_PORT the ID of a port, for UniFi with the switch's MAC
// address and a slash in front. VLAN 77 must be unused.
func TestLive(t *testing.T) {
	var l Login
	if os.Getenv("SWITCH_LOGIN") == "" {
		t.Skip("SWITCH_LOGIN is not set")
	}
	if err := json.Unmarshal([]byte(os.Getenv("SWITCH_LOGIN")), &l); err != nil {
		t.Fatal(err)
	}
	if err := l.Validate(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	ctx = trace.With(ctx, func(c proto.TaskCommand) {
		if c.Done {
			t.Log(c.Line, c.Error)
		}
	})
	s, err := Open(ctx, l)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	note, err := s.CanWrite(ctx)
	t.Log("may write:", note, err, s.Login())
	dev, port := "", os.Getenv("SWITCH_PORT")
	if a, b, ok := strings.Cut(port, "/"); ok {
		dev, port = a, b
	}
	look := func() (*Device, *Port) {
		t.Helper()
		l, err := s.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range l {
			if d.ID == dev && d.Port(port) != nil {
				return d, d.Port(port)
			}
		}
		t.Fatal("no such port", l)
		return nil, nil
	}
	d, before := look()
	b, _ := json.Marshal(d)
	t.Log(string(b))
	done, err := s.Change(ctx, Change{Device: dev, Ports: []string{port}, VLAN: 77, Name: "Live test", On: true})
	t.Log(done, err)
	d, p := look()
	if !d.Carries(p, 77) || p.Untagged != before.Untagged {
		t.Errorf("not carried: %+v", p)
	}
	back, err := s.Change(ctx, Change{Device: dev, Ports: []string{port}, VLAN: 77, Undo: &done})
	t.Log(back, err)
	d, p = look()
	if _, known := d.VLANs[77]; known || d.Carries(p, 77) {
		t.Errorf("still there: %+v", p)
	}
	a, _ := json.Marshal([]any{before.Tagged, before.All, before.Blocked, before.Untagged})
	z, _ := json.Marshal([]any{p.Tagged, p.All, p.Blocked, p.Untagged})
	if string(a) != string(z) {
		t.Errorf("before %s, after %s", a, z)
	}
}
