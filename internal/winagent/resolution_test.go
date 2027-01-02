package winagent

import (
	"context"
	"errors"
	"testing"
)

type screenFake struct {
	powerFake
	asked []string
	fails bool
	fast  int
}

func (f *screenFake) noFastStartup() error { f.fast++; return nil }
func (f *screenFake) resolution(_ context.Context, size string) error {
	f.asked = append(f.asked, size)
	if f.fails {
		return errors.New("nobody is signed in")
	}
	return nil
}

func TestFollowScreen(t *testing.T) {
	m := &screenFake{fails: true}
	a := &Agent{dir: t.TempDir(), m: m}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	a.followScreen(ctx, "1920x1080") // the connection is gone already
	m.fails = false
	a.followScreen(t.Context(), "1920x1080")
	a.followScreen(t.Context(), "1920x1080") // somebody may have picked another since
	a.followScreen(t.Context(), "3840x2160")
	if len(m.asked) != 2 || m.asked[0] != "1920x1080" || m.asked[1] != "3840x2160" || m.fast != 4 {
		t.Error(m.asked, m.fast)
	}
}

func TestNearest(t *testing.T) {
	l := []mode{{800, 600}, {1280, 1024}, {1360, 768}, {1920, 1080}, {2560, 1440}}
	for in, want := range map[string]mode{"1920x1080": {1920, 1080}, "1920x1200": {1920, 1080}, "1360x768": {1360, 768}, "3840x2160": {2560, 1440}} {
		w, err := parseMode(in)
		if got, ok := nearest(l, w); err != nil || !ok || got != want {
			t.Error(in, got, err)
		}
	}
	if _, ok := nearest(l, mode{640, 480}); ok {
		t.Error("found a size that doesn't fit")
	}
	for _, bad := range []string{"", "x", "1920", "0x0", "-1x5"} {
		if _, err := parseMode(bad); err == nil {
			t.Error(bad)
		}
	}
}
