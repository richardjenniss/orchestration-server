package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func usageOfClient(t *testing.T, s *Server, path string) usageAnswer {
	t.Helper()
	w := do(t, s.localOnly(s.api()), "GET", path, "")
	var a usageAnswer
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &a) != nil {
		t.Fatal(w.Code, w.Body)
	}
	return a
}

func TestUsage(t *testing.T) {
	s, ts := testServer(t)
	disk := proto.Disk{Name: "sda", Path: "/dev/disk/by-id/ata-X", SizeBytes: 100 << 30, Partitions: []proto.Partition{{Name: "sda1", Path: "/dev/p1", ID: "guid", SizeBytes: 90 << 30, FSType: "ntfs", Label: "Windows"}}}
	h := hello(uuidA, proto.ModeHypervisor, macA)
	h.Inventory.Disks = []proto.Disk{disk}
	s.store.Update(func(st *State) error {
		st.BitLocker = nil
		reg(t, st, h, "")
		return nil
	})

	// Off, and never asked: only what the hardware list knows.
	a := usageOfClient(t, s, "/api/clients/100/usage")
	if d := a.Drives[disk.Path]; !d.Plan || len(d.Parts) != 1 || d.Parts[0].Total != 0 || a.Error == "" {
		t.Errorf("%+v", a)
	}

	usbClient(t, s, ts.URL, "", macB)
	s.store.Update(func(st *State) error { st.client(101).Inventory.Disks = []proto.Disk{disk}; return nil })
	var asked atomic.Int32
	used := uint64(50 << 30)
	s.hub.get(101).local = layoutPC{func(in proto.ReadLayout) []proto.DriveLayout {
		asked.Add(1)
		return []proto.DriveLayout{{Path: in.Paths[0], Size: 100 << 30, Parts: []proto.LayoutPart{{Number: 1, ID: "guid", FSType: "ntfs", Size: 90 << 30, Total: 90 << 30, Used: used}, {Free: true, Size: 10 << 30}}}}
	}}
	a = usageOfClient(t, s, "/api/clients/101/usage")
	if d := a.Drives[disk.Path]; len(d.Parts) != 2 || d.Parts[0].Used != used || d.Parts[0].Since != "" || a.Error != "" {
		t.Errorf("%+v", a)
	}
	usageOfClient(t, s, "/api/clients/101/usage")
	if asked.Load() != 1 {
		t.Error("a fresh answer was not used again")
	}

	// A month later.
	s.usage.mu.Lock()
	day := func(n int) string { return time.Now().AddDate(0, 0, -n).Format(time.DateOnly) }
	s.usage.m[101].Days["guid"] = []usagePoint{{day(60), 10 << 30}, {day(30), 20 << 30}, {day(2), 40 << 30}}
	s.usage.mu.Unlock()
	used = 55 << 30
	a = usageOfClient(t, s, "/api/clients/101/usage?now=1")
	if x := a.Drives[disk.Path].Parts[0]; x.Used != used || x.Before != 20<<30 || x.Since != day(30) {
		t.Errorf("%+v", x)
	}

	// Kept over a restart, and dropped with the client.
	s.saveUsage()
	s.loadUsage()
	if a = usageOfClient(t, s, "/api/clients/101/usage?saved=1"); a.Drives[disk.Path].Parts[0].Used != used {
		t.Errorf("%+v", a)
	}
	s.store.Update(func(st *State) error {
		st.Clients = slices.DeleteFunc(st.Clients, func(c *Client) bool { return c.ID == 101 })
		return nil
	})
	s.saveUsage()
	if s.usage.m[101] != nil {
		t.Error("the history of a deleted client is still there")
	}
}

// layoutPC answers in the place of a client.
type layoutPC struct {
	f func(proto.ReadLayout) []proto.DriveLayout
}

func (p layoutPC) Status() proto.Status { return proto.Status{} }
func (p layoutPC) Do(_ context.Context, name string, data json.RawMessage) (json.RawMessage, error) {
	var in proto.ReadLayout
	if json.Unmarshal(data, &in); len(in.Paths) == 0 {
		return nil, errors.New("not asked for its drives") // the server also sets the VLANs when a client connects
	}
	return json.Marshal(p.f(in))
}

// A PC that runs its own Windows tells how full its drives are.
func TestFillLive(t *testing.T) {
	disks := []proto.Disk{{Name: "sda", Path: "a", Partitions: []proto.Partition{{Name: "sda1", SizeBytes: 100 << 20, FSType: "vfat"}, {Name: "sda2", SizeBytes: 200 << 30, FSType: "BitLocker"}}},
		{Name: "sdb", Path: "b", Partitions: []proto.Partition{{Name: "sdb1", SizeBytes: 500 << 30, FSType: "ntfs", Label: "Data"}}}, {Name: "sdc", Path: "c", Partitions: []proto.Partition{{Name: "sdc1", SizeBytes: 500 << 30, FSType: "ntfs", Label: "Old"}}}}
	out := map[string]layoutView{}
	for _, d := range disks {
		out[d.Path] = planOf(&d)
	}
	fillLive(out, disks, []proto.WinDrive{{Name: "C:", Label: "Windows", Total: 200<<30 - 4096, Free: 50 << 30}, {Name: "D:", Label: "Data", Total: 500<<30 - 4096, Free: 100 << 30}, {Name: "E:", Total: 123 << 30}}, time.Now())
	var got []string
	for _, d := range disks {
		for _, p := range out[d.Path].Parts {
			got = append(got, p.Name+p.Letter)
		}
	}
	if x := strings.Join(got, " "); x != "sda1 sda2C: sdb1D: sdc1" {
		t.Error(x)
	}
}
