package glpi

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/netscan"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// TestLive sends a record (GLPI_RECORD), a scan (GLPI_DEVICE) or a panel to a
// real GLPI server at GLPI_URL, twice: as a new entry and as an update.
func TestLive(t *testing.T) {
	addr := os.Getenv("GLPI_URL")
	if addr == "" {
		t.Skip("set GLPI_URL, GLPI_USER and GLPI_PASSWORD to use this")
	}
	ctx := context.Background()
	c, err := Open(ctx, Login{Address: addr, User: os.Getenv("GLPI_USER"), Password: os.Getenv("GLPI_PASSWORD"), AllowHTTP: true, Entity: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	rounds := 2
	if os.Getenv("GLPI_ONCE") != "" {
		rounds = 1
	}
	load := func(env string, v any) bool {
		b, err := os.ReadFile(os.Getenv(env))
		if os.Getenv(env) == "" {
			return false
		}
		if err == nil {
			err = json.Unmarshal(b, v)
		}
		if err != nil {
			t.Fatal(err)
		}
		return true
	}
	done := func(rep *Report, link string, err error) {
		t.Helper()
		t.Log(link, rep.Problems)
		if err != nil {
			t.Fatal(err)
		}
	}
	var r proto.Record
	if load("GLPI_RECORD", &r) {
		for range rounds {
			m, err := c.FindComputer(ctx, &r.Hardware)
			if err != nil {
				t.Fatal(err)
			}
			old := 0
			if m != nil {
				old = m.ID
			}
			x := &Computer{Name: "LIVE-PC", Hardware: r.Hardware, Volumes: r.Volumes, DrivesRead: r.DrivesRead, Key: "AAAAA-BBBBB-CCCCC-DDDDD-EEEEE"}
			if len(r.Windows) > 0 {
				x.Windows, x.Name = &r.Windows[0], r.Windows[0].Hostname
			}
			rep := &Report{}
			link, err := c.SendComputer(ctx, x, old, false, rep)
			done(rep, link, err)
		}
	}
	var d netscan.Device
	if load("GLPI_DEVICE", &d) {
		for range rounds {
			m, err := c.FindDevice(ctx, &d)
			if err != nil {
				t.Fatal(err)
			}
			old := 0
			if m != nil {
				old = m.ID
			}
			rep := &Report{}
			link, err := c.SendDevice(ctx, &d, "Switch", old, rep)
			done(rep, link, err)
		}
	}
	if os.Getenv("GLPI_PANEL") != "" {
		rep := &Report{}
		link, err := c.SendPanel(ctx, &Panel{Units: 1, Ports: 24, Kind: "RJ45 keystone"}, rep)
		done(rep, link, err)
	}
}
