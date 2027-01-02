package mqtt

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMatch(t *testing.T) {
	for _, c := range []struct {
		filter, topic string
		want          bool
	}{
		{"a/b", "a/b", true}, {"a/b", "a/b/c", false}, {"a/+", "a/b", true}, {"a/+", "a/b/c", false}, {"a/#", "a", true}, {"a/#", "a/b/c", true},
		{"#", "a/b", true}, {"#", "$SYS/x", false}, {"+/x", "$SYS/x", false}, {"$SYS/#", "$SYS/x", true}, {"a/+/c", "a//c", true}, {"a/b/c", "a/b", false},
	} {
		if Match(c.filter, c.topic) != c.want {
			t.Error(c)
		}
	}
	for f, ok := range map[string]bool{"a/#": true, "a/#/b": false, "a+/b": false, "": false, "a/b#": false, "+": true} {
		if (CheckTopic(f, true) == nil) != ok {
			t.Error(f)
		}
	}
	if CheckTopic("a/+", false) == nil {
		t.Error("a topic with +")
	}
}

// broker starts a real Mosquitto, if there is one.
func broker(t *testing.T, conf string) (stop func()) {
	t.Helper()
	p, err := exec.LookPath("mosquitto")
	if err != nil {
		if p = "/usr/sbin/mosquitto"; exec.Command(p, "-h").Run() != nil {
			if _, err := os.Stat(p); err != nil {
				t.Skip("mosquitto is not installed")
			}
		}
	}
	f := filepath.Join(t.TempDir(), "m.conf")
	os.WriteFile(f, []byte(conf), 0o644)
	c := exec.Command(p, "-c", f)
	if err := c.Start(); err != nil {
		t.Skip(err)
	}
	return func() { c.Process.Kill(); c.Wait() }
}

func TestBroker(t *testing.T) {
	const addr = "127.0.0.1:18831"
	conf := "listener 18831 127.0.0.1\nallow_anonymous true\n"
	stop := broker(t, conf)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	state := make(chan error, 50)
	c := New(func() (Options, error) {
		return Options{Addr: addr, ID: "a", Plain: true, WillTopic: "will", Will: []byte("gone")}, nil
	})
	c.Changed = func(err error) { state <- err }
	got := make(chan string, 50)
	c.Subscribe("x/#", func(topic string, b []byte, r bool) {
		s := topic + "=" + string(b)
		if r {
			s += " kept"
		}
		if len(s) > 100 {
			s = s[:3] + " long"
		}
		got <- s
	})
	go c.Run(ctx)
	wait := func(ok bool) {
		t.Helper()
		for {
			select {
			case err := <-state:
				if (err == nil) == ok {
					return
				}
			case <-time.After(20 * time.Second):
				t.Fatal("no change of the connection")
			}
		}
	}
	next := func(want string) {
		t.Helper()
		select {
		case s := <-got:
			if s != want {
				t.Fatalf("got %q, want %q", s, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no %q", want)
		}
	}
	wait(true)
	if err := c.Publish(ctx, "x/1", []byte("one"), true); err != nil {
		t.Fatal(err)
	}
	next("x/1=one")
	if err := c.Publish(ctx, "x/2", []byte(strings.Repeat("z", 300000)), false); err != nil {
		t.Fatal(err)
	}
	next("x/2 long")
	end, _ := c.Subscribe("x/+", func(_ string, b []byte, r bool) {
		if r {
			got <- "second " + string(b)
		}
	})
	for range 2 { // the broker sends what it has kept to both
		select {
		case <-got:
		case <-time.After(5 * time.Second):
			t.Fatal("nothing kept")
		}
	}
	end()
	for len(got) > 0 {
		<-got
	}
	stop()
	wait(false)
	if c.Publish(ctx, "x/3", nil, false) != ErrOffline {
		t.Error("published without a broker")
	}
	stop = broker(t, conf)
	defer stop()
	wait(true)
	time.Sleep(200 * time.Millisecond)
	c.Publish(ctx, "x/4", []byte("again"), false)
	next("x/4=again")
	if Try(ctx, Options{Addr: addr, ID: "b", Plain: true}) != nil {
		t.Error("the try failed")
	}
	if err := Try(ctx, Options{Addr: addr, ID: "b"}); err == nil {
		t.Error("encrypted without encryption")
	}
}
