package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// What is on the drives of a machine and how full they are. A machine is asked
// while somebody looks at its page, and once a day for the history. The last
// answers are kept, so there is something to see while a machine is off.

const (
	usageFresh = 5 * time.Minute // an answer is good for this long
	usageKeep  = 400             // days of history
	usageMonth = 28              // days
)

type usagePoint struct {
	Day  string `json:"day"` // 2027-01-02
	Used uint64 `json:"used"`
}

// machineUsage is what is kept about one machine.
type machineUsage struct {
	Drives map[string]*proto.DriveLayout `json:"drives"` // by Disk.Path, or vmDiskPath
	Days   map[string][]usagePoint       `json:"days"`   // by usageKey, oldest first
}

type usageManager struct {
	mu    sync.Mutex
	m     map[int]*machineUsage // by the ID of the client
	dirty bool
	busy  map[int]*sync.Mutex // one question to a machine at a time
}

func (u *usageManager) turn(id int) *sync.Mutex {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.busy == nil {
		u.busy = map[int]*sync.Mutex{}
	}
	if u.busy[id] == nil {
		u.busy[id] = &sync.Mutex{}
	}
	return u.busy[id]
}

func (s *Server) usageFile() string { return filepath.Join(s.cfg.DataDir, "usage.json") }

func (s *Server) loadUsage() {
	s.usage.m = map[int]*machineUsage{}
	b, err := os.ReadFile(s.usageFile())
	if err == nil {
		err = json.Unmarshal(b, &s.usage.m)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Print("read the history of the drives: ", err)
	}
	for id, x := range s.usage.m {
		if x == nil || x.Drives == nil || x.Days == nil {
			delete(s.usage.m, id)
		}
	}
}

// saveUsage writes at most once an hour, to spare a USB drive.
func (s *Server) saveUsage() {
	st := s.store.Get()
	u := &s.usage
	u.mu.Lock()
	defer u.mu.Unlock()
	for id := range u.m {
		if id != hostID && st.client(id) == nil {
			delete(u.m, id)
			u.dirty = true
		}
	}
	if !u.dirty {
		return
	}
	b, err := json.Marshal(u.m)
	if err == nil {
		err = writeAtomic(s.usageFile(), b, 0o600)
	}
	if err != nil {
		log.Print("save the history of the drives: ", err)
		return
	}
	u.dirty = false
}

// usageKey names a partition for its history.
func usageKey(drive string, p *proto.LayoutPart) string {
	return cmp.Or(p.ID, fmt.Sprintf("%s#%d", drive, p.Number))
}

// keepUsage remembers an answer. One with an error doesn't replace a better one.
func (s *Server) keepUsage(id int, l []proto.DriveLayout) {
	now := time.Now()
	day := now.Format(time.DateOnly)
	u := &s.usage
	u.mu.Lock()
	defer u.mu.Unlock()
	m := u.m[id]
	if m == nil {
		m = &machineUsage{map[string]*proto.DriveLayout{}, map[string][]usagePoint{}}
		u.m[id] = m
	}
	u.dirty = true
	for _, d := range l {
		d.At = now
		if old := m.Drives[d.Path]; d.Error != "" && old != nil && old.Error == "" {
			x := *old
			x.Error = d.Error
			m.Drives[d.Path] = &x
			continue
		}
		m.Drives[d.Path] = &d
		for i := range d.Parts {
			p := &d.Parts[i]
			if p.Total == 0 {
				continue
			}
			k := usageKey(d.Path, p)
			h := m.Days[k]
			if n := len(h); n > 0 && h[n-1].Day == day {
				h = h[:n-1]
			}
			h = append(slices.Clip(h), usagePoint{day, p.Used})
			m.Days[k] = h[max(0, len(h)-usageKeep):]
		}
	}
	for k, h := range m.Days { // partitions that are long gone
		if h[len(h)-1].Day < now.AddDate(0, 0, -usageKeep).Format(time.DateOnly) {
			delete(m.Days, k)
		}
	}
}

// before is how much was used about a month ago, or as long ago as is known.
func before(h []usagePoint, now time.Time) *usagePoint {
	month := now.AddDate(0, 0, -usageMonth).Format(time.DateOnly)
	for _, p := range slices.Backward(h) {
		if p.Day <= month {
			return &p
		}
	}
	if len(h) > 0 && h[0].Day < now.Format(time.DateOnly) {
		return &h[0]
	}
	return nil
}

// ---- asking ----

func askLayout(ctx context.Context, a *agentConn, in proto.ReadLayout) ([]proto.DriveLayout, error) {
	ctx, cancel := context.WithTimeout(ctx, proto.LayoutTimeout+20*time.Second)
	defer cancel()
	b, err := a.ask(ctx, proto.CmdLayout, in)
	if err != nil {
		return nil, err
	}
	var l []proto.DriveLayout
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, fmt.Errorf("the client's answer is not valid: %w", err)
	}
	return l, nil
}

// lookable is the connection to a machine that can tell about its drives.
func (s *Server) lookable(c *Client) (*agentConn, error) {
	a := s.hub.get(c.ID)
	switch {
	case a == nil && s.windowsOnline(c.ID):
		return nil, errors.New("the PC runs its own system now")
	case a == nil:
		return nil, errOffline
	case a.version != Version:
		return nil, fmt.Errorf("the client still runs version %s. Restart it, so that it loads the one of this server", a.version)
	}
	return a, nil
}

// lookAtDrives asks a machine about all its drives, unless the last answer is fresh.
func (s *Server) lookAtDrives(ctx context.Context, id int, force bool) error {
	began := time.Now()
	turn := s.usage.turn(id)
	turn.Lock()
	defer turn.Unlock()
	st := s.store.Get()
	c := st.client(id)
	if c == nil || c.Inventory == nil {
		return errors.New("its hardware is not known yet")
	}
	a, err := s.lookable(c)
	if err != nil {
		return err
	}
	in := proto.ReadLayout{Keys: st.recoveryKeys(c)}
	s.usage.mu.Lock()
	for _, d := range c.Inventory.Disks {
		old := (*proto.DriveLayout)(nil)
		if m := s.usage.m[id]; m != nil {
			old = m.Drives[d.Path]
		}
		// Somebody else may have asked while this waited.
		if old == nil || old.At.Before(began) && (force || time.Since(old.At) > usageFresh || old.Error != "") {
			in.Paths = append(in.Paths, d.Path)
		}
	}
	s.usage.mu.Unlock()
	if len(in.Paths) == 0 {
		return nil
	}
	l, err := askLayout(ctx, a, in)
	if err != nil {
		return err
	}
	for i := range l {
		for j := range l[i].Parts {
			p := &l[i].Parts[j]
			for k := range p.Volumes {
				if v := &p.Volumes[k]; strings.HasPrefix(p.Group, "orch") {
					v.What = st.ownVolume(strings.TrimPrefix(p.Group, "orch"), v.Name)
				}
			}
		}
	}
	s.keepUsage(id, l)
	return nil
}

// lookAtVMDisk does the same for a disk that is a file or block storage.
func (s *Server) lookAtVMDisk(ctx context.Context, id int, drive string, force bool) error {
	turn := s.usage.turn(id)
	turn.Lock()
	defer turn.Unlock()
	st := s.store.Get()
	c := st.client(id)
	d, _, err := s.vmDisk(st, c, drive)
	if err != nil {
		return err
	}
	if d == nil || strings.HasPrefix(drive, choiceCT) || d.CDROM || d.Kind == "" || d.Kind == proto.DiskDrive {
		return errors.New("this is not a virtual drive of a VM")
	}
	s.usage.mu.Lock()
	if m := s.usage.m[id]; m != nil && !force && m.Drives[drive] != nil && m.Drives[drive].Error == "" && time.Since(m.Drives[drive].At) < usageFresh {
		s.usage.mu.Unlock()
		return nil
	}
	s.usage.mu.Unlock()
	a, err := s.lookable(c)
	if err != nil {
		return err
	}
	if c.copying() || c.usesVMDisk() {
		return errors.New("a disk is being copied, backed up or restored on this client")
	}
	vm, _, _ := splitVMDisk(drive)
	in := proto.ReadLayout{VM: vm, Disk: d, Keys: st.recoveryKeys(c)}
	var l []proto.DriveLayout
	if a.runs(vm) != nil {
		l, err = askLayout(ctx, a, in)
	} else if r := c.vm(vm); r == nil {
		err = errors.New("that VM does not exist any more")
	} else {
		err = s.withVMOff(c, r, d.ID, func(a *agentConn, cfg *proto.VMConfig, src map[string]*proto.DiskSource) (err error) {
			if len(cfg.Disks) == 0 {
				return errors.New("the drive is made at the first start of the VM")
			}
			in.Disk, in.Source = &cfg.Disks[0], src[d.ID]
			l, err = askLayout(ctx, a, in)
			return err
		})
	}
	if err != nil {
		return err
	}
	for i := range l {
		l[i].Path = drive
	}
	s.keepUsage(id, l)
	return nil
}

// watchUsage looks at all machines once a day, for the history.
func (s *Server) watchUsage() {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	wait := time.After(10 * time.Minute) // let everything start first
	for {
		select {
		case <-s.ctx.Done():
			s.saveUsage()
			return
		case <-wait:
		case <-t.C:
		}
		s.dailyUsage()
		s.saveUsage()
	}
}

func (s *Server) dailyUsage() {
	today := time.Now().Format(time.DateOnly)
	ids := []int{hostID}
	for _, c := range s.store.Get().Clients {
		ids = append(ids, c.ID)
	}
	for _, id := range ids {
		a := s.hub.get(id)
		if a == nil || a.occupied() != nil || s.ctx.Err() != nil {
			continue
		}
		s.usage.mu.Lock()
		done := false
		if m := s.usage.m[id]; m != nil {
			for _, d := range m.Drives {
				done = done || d.At.Format(time.DateOnly) == today && !strings.HasPrefix(d.Path, vmDiskPrefix)
			}
		}
		s.usage.mu.Unlock()
		if !done {
			s.lookAtDrives(s.ctx, id, false) // the next hour tries again
		}
	}
}

// ---- web interface ----

type partView struct {
	proto.LayoutPart
	Since  string `json:"since,omitempty"`  // day of Before
	Before uint64 `json:"before,omitempty"` // how much was used then
	Letter string `json:"letter,omitempty"` // what the PC's own system calls it, such as C:
}

type layoutView struct {
	proto.DriveLayout
	Parts []partView `json:"parts"`
	Plan  bool       `json:"plan,omitempty"` // only what the hardware list knows
}

func (s *Server) layoutViews(id int) map[string]layoutView {
	out, now := map[string]layoutView{}, time.Now()
	c := s.store.Get().client(id)
	s.usage.mu.Lock()
	if m := s.usage.m[id]; m != nil {
		for path, d := range m.Drives {
			v := layoutView{DriveLayout: *d, Parts: []partView{}}
			for _, p := range d.Parts {
				x := partView{LayoutPart: p}
				if b := before(m.Days[usageKey(path, &p)], now); b != nil && p.Total > 0 {
					x.Since, x.Before = b.Day, b.Used
				}
				v.Parts = append(v.Parts, x)
			}
			out[path] = v
		}
	}
	s.usage.mu.Unlock()
	if c == nil || c.Inventory == nil {
		return out
	}
	for _, d := range c.Inventory.Disks {
		if v, ok := out[d.Path]; !ok || len(v.Parts) == 0 && v.Error != "" {
			p := planOf(&d)
			p.Error = v.Error
			out[d.Path] = p
		}
	}
	if w := s.win.get(id); w != nil && s.hub.get(id) == nil {
		if st := w.last(); st != nil {
			fillLive(out, c.Inventory.Disks, st.Drives, now)
		}
	}
	return out
}

// planOf is a layout from the hardware list, which has no places and doesn't
// know what is used.
func planOf(d *proto.Disk) layoutView {
	v := layoutView{DriveLayout: proto.DriveLayout{Path: d.Path, Size: d.SizeBytes, Table: d.Table}, Parts: []partView{}, Plan: true}
	for i, p := range d.Partitions {
		x := proto.LayoutPart{Number: i + 1, Name: p.Name, Path: p.Path, ID: p.ID, Size: p.SizeBytes, FSType: p.FSType, Label: p.Label}
		if p.Name == d.Name {
			x.Number = 0
		}
		v.Parts = append(v.Parts, partView{LayoutPart: x})
	}
	return v
}

// fillLive takes the numbers of a PC that runs its own system. Its drives are
// recognized by their size, and only when nothing else fits.
func fillLive(out map[string]layoutView, disks []proto.Disk, drives []proto.WinDrive, now time.Time) {
	type place struct {
		drive string
		part  int
	}
	fits := func(w *proto.WinDrive) (l []place) {
		for _, d := range disks {
			for i, p := range out[d.Path].Parts {
				// The file system is a little smaller than the partition. In Linux, its lists don't count either.
				slack := max(p.Size/1000, 32<<20)
				if strings.HasPrefix(w.Name, "/") {
					slack = max(p.Size/20, 64<<20)
				}
				if !p.Free && p.FSType != "" && p.FSType != "swap" && w.Total <= p.Size && p.Size-w.Total <= slack && (w.Label == "" || p.Label == "" || w.Label == p.Label) {
					l = append(l, place{d.Path, i})
				}
			}
		}
		return l
	}
	taken := map[place]int{}
	for i := range drives {
		for _, x := range fits(&drives[i]) {
			taken[x]++
		}
	}
	for i := range drives {
		w := &drives[i]
		l := fits(w)
		if len(l) != 1 || taken[l[0]] != 1 || w.Total == 0 {
			continue
		}
		v := out[l[0].drive]
		p := &v.Parts[l[0].part]
		p.Total, p.Used, p.Note, p.Letter = w.Total, w.Total-min(w.Free, w.Total), "", w.Name
		v.At, v.Error = now, ""
		out[l[0].drive] = v
	}
}

type usageAnswer struct {
	Drives map[string]layoutView `json:"drives"`
	Error  string                `json:"error,omitempty"` // why there are no newer numbers
}

func (s *Server) usageRoutes(mux *http.ServeMux) {
	// ?saved=1 asks nobody, ?now=1 always asks. ?disk= is for one disk of a VM.
	mux.HandleFunc("GET /api/clients/{id}/usage", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		q := r.URL.Query()
		var err error
		switch disk := q.Get("disk"); {
		case q.Get("saved") != "":
		case disk != "":
			err = s.lookAtVMDisk(r.Context(), id, disk, q.Get("now") != "")
		default:
			err = s.lookAtDrives(r.Context(), id, q.Get("now") != "")
		}
		out := usageAnswer{Drives: s.layoutViews(id)}
		if err != nil {
			out.Error = err.Error()
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("POST /api/clients/{id}/folders", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		var in proto.ReadFolders
		if !readJSON(w, r, &in) {
			return
		}
		st := s.store.Get()
		c := st.client(id)
		d := c.disk(in.Drive)
		if d == nil || !slices.ContainsFunc(d.Partitions, func(p proto.Partition) bool { return p.Path == in.Partition }) {
			httpError(w, http.StatusConflict, errors.New("that partition is not in this machine any more. Refresh the hardware"))
			return
		}
		in.Keys = st.recoveryKeys(c)
		a, err := s.lookable(c)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		ctx, t := s.events.begin(r.Context(), id, "Find the biggest folders on "+d.Name)
		ctx, cancel := context.WithTimeout(ctx, proto.FoldersTimeout+20*time.Second)
		defer cancel()
		b, err := a.ask(ctx, proto.CmdFolders, in)
		t.end(err)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, json.RawMessage(b))
	})
}
