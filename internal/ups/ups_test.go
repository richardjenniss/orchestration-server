package ups

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestKnown(t *testing.T) {
	if m, ok := Known("0764:0601"); !ok || m.Driver != "usbhid-ups" || m.Maker != "Cyber Power Systems" {
		t.Fatal(m, ok)
	}
}

func TestWords(t *testing.T) {
	got := words(`SETINFO ups.alarm "Say \"no\" \\ x"`)
	if !slices.Equal(got, []string{"SETINFO", "ups.alarm", `Say "no" \ x`}) || len(words(`SETINFO a ""`)) != 3 {
		t.Fatalf("%q", got)
	}
}

// TestDriver uses the simulated UPS of Network UPS Tools.
func TestDriver(t *testing.T) {
	if _, err := exec.LookPath("/lib/nut/dummy-ups"); err != nil {
		t.Skip("needs the package nut-server")
	}
	dir, err := os.MkdirTemp("/tmp", "ups") // the path of a socket is limited to 108 characters
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	os.Chmod(dir, 0o755)
	dev := filepath.Join(dir, "a.dev")
	write := func(s string) {
		if err := os.WriteFile(dev, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("ups.status: OL\nups.model: CP1500PFCLCD\ninput.voltage: 121.0\nbattery.charge: 100\n")
	r := New(filepath.Join(dir, "run"))
	os.Mkdir(r.Dir, 0o755)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := []proto.UPSConfig{{ID: "a1", Driver: "dummy-ups", Options: map[string]string{"port": dev, "mode": "dummy-loop", "pollinterval": "1"}}}
	r.Set(ctx, cfg)
	until := func(what string, f func(x proto.UPSReport) bool) proto.UPSReport {
		t.Helper()
		for range 150 {
			if x := r.Reports()[0]; f(x) {
				return x
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("%s: %+v", what, r.Reports())
		return proto.UPSReport{}
	}
	x := until("start", func(x proto.UPSReport) bool { return x.Up })
	if x.Vars["ups.model"] != "CP1500PFCLCD" || len(x.Changes) != 1 || x.Changes[0].Status != "OL" {
		t.Fatalf("%+v", x)
	}
	write("ups.status: OB DISCHRG\ninput.voltage: 0\nbattery.charge: 96\n")
	x = until("power cut", func(x proto.UPSReport) bool { return len(x.Changes) == 2 })
	if c := x.Changes[1]; c.Status != "OB DISCHRG" || c.AgoMs < 0 || c.AgoMs > 3000 {
		t.Fatalf("%+v", c)
	}
	if !slices.Contains(x.Commands, "load.off") {
		t.Fatal(x.Commands)
	}
	dctx, dc := context.WithTimeout(ctx, 10*time.Second)
	t.Log("command:", r.Do(dctx, proto.UPSDo{ID: "a1", Command: "load.off"}))
	if dctx.Err() != nil {
		t.Fatal("the driver did not answer a command")
	}
	dc()
	run := x.Run
	r.Set(ctx, cfg) // the same settings don't disturb it
	if r.Reports()[0].Run != run {
		t.Fatal("started again")
	}
	exec.Command("pkill", "-f", "dummy-ups -a a1").Run()
	until("the driver ended", func(x proto.UPSReport) bool { return !x.Up && x.Error != "" })
	until("another start", func(x proto.UPSReport) bool { return x.Up })
	r.Set(ctx, nil)
	if len(r.Reports()) != 0 {
		t.Fatal("it is still read")
	}
}

func TestOnBattery(t *testing.T) {
	for _, x := range []struct {
		status, volts string
		want          bool
	}{{"OL", "121", false}, {"OB DISCHRG", "0", true}, {"OL DISCHRG", "0.0", true}, {"OL DISCHRG", "120", false}, {"OL CAL DISCHRG", "0", false}} {
		if proto.OnBattery(x.status, x.volts) != x.want {
			t.Error(x)
		}
	}
}
