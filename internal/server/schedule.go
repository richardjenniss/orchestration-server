package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/image"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Schedule does something regularly.
type Schedule struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	Kind    string  `json:"kind"`
	Off     bool    `json:"off"`
	When    When    `json:"when"`
	Targets Targets `json:"targets"` // of the kinds that visit clients

	Drives      string `json:"drives"`            // DrivesAll or DrivesSystem
	VMDisks     bool   `json:"vmDisks,omitempty"` // also the disks of VMs and containers that are files or block storage
	Wake        bool   `json:"wake"`              // turn clients on that are off
	SignedHours int    `json:"signedHours"`       // how long to wait for people to sign out
	Parallel    int    `json:"parallel"`          // clients at the same time

	// Backups.
	Storage  string `json:"storage,omitempty"`
	Method   string `json:"method,omitempty"` // empty: by what is on the drive
	Keep     int    `json:"keep,omitempty"`
	Password string `json:"password,omitempty"` // of a settings backup

	// Virus scans.
	Engine   string `json:"engine,omitempty"`
	Thorough bool   `json:"thorough,omitempty"`
	Act      string `json:"act,omitempty"` // schedAct: what to do
	// OnlyDrives limits a scan to these drives, by Disk.Path. VMs without them go on.
	OnlyDrives []string `json:"onlyDrives,omitempty"`

	// Tests of the backups on Storage (backuptest.go).
	Tester int    `json:"tester,omitempty"` // the client that restores and starts them
	Work   string `json:"work,omitempty"`   // BackupTarget.ID of its drive for that. Empty: on Storage
	Count  int    `json:"count,omitempty"`  // how many in each run, 0 for all

	// Machines are those of a single check for vulnerabilities, by vulnTarget.Key. Empty: all.
	Machines []string `json:"machines,omitempty"`

	Due time.Time `json:"due"` // the next time
}

// Kinds of schedules.
const (
	SchedDrives   = "drives"   // backs up the clients' drives
	SchedSettings = "settings" // backs up this server's settings
	SchedImages   = "images"   // backs up the root images and container templates (imagebackup.go)
	SchedServices = "services" // backs up the services of this server (services_backup.go)
	SchedServers  = "servers"  // compares Windows Servers with their templates (srvtemplates.go)
	SchedScan     = "scan"     // looks for viruses
	SchedVulns    = "vulns"    // looks for known vulnerabilities and ends of support (vulncheck.go)
	SchedTest     = "test"     // restores backups and starts them (backuptest.go)
	schedAct      = "act"      // does something with findings. Only once, never in a schedule
)

const (
	DrivesAll    = "all"
	DrivesSystem = "system"
	DrivesNone   = "none" // only disks of VMs
)

// When is a time that comes again, by the clock of State.zone.
type When struct {
	Every string `json:"every"` // day, week or month
	Days  []int  `json:"days"`  // week: 0 is Sunday
	Day   int    `json:"day"`   // month: 1 to 31, in short months the last day
	At    string `json:"at"`    // 02:00
}

func (w *When) validate() error {
	if _, err := time.Parse("15:04", w.At); err != nil || len(w.At) != 5 {
		return errors.New("enter the time as hours and minutes, for example 02:00")
	}
	switch w.Every {
	case "day":
		w.Days, w.Day = []int{}, 0
	case "week":
		w.Day = 0
		slices.Sort(w.Days)
		w.Days = slices.Compact(w.Days)
		if len(w.Days) == 0 || w.Days[0] < 0 || w.Days[len(w.Days)-1] > 6 {
			return errors.New("choose at least one day of the week")
		}
	case "month":
		w.Days = []int{}
		if w.Day < 1 || w.Day > 31 {
			return errors.New("the day of the month must be between 1 and 31")
		}
	default:
		return errors.New("choose how often it runs")
	}
	return nil
}

// next is the first time after now.
func (w When) next(now time.Time, z *time.Location) time.Time {
	now = now.In(z)
	at, _ := time.Parse("15:04", w.At)
	for i := 0; i < 70; i++ {
		t := time.Date(now.Year(), now.Month(), now.Day()+i, at.Hour(), at.Minute(), 0, 0, z)
		day := time.Date(now.Year(), now.Month(), now.Day()+i, 12, 0, 0, 0, z)
		if !t.After(now) || w.Every == "week" && !slices.Contains(w.Days, int(day.Weekday())) {
			continue
		}
		if w.Every == "month" {
			last := time.Date(day.Year(), day.Month()+1, 0, 12, 0, 0, 0, z).Day()
			if day.Day() != min(w.Day, last) {
				continue
			}
		}
		return t
	}
	return time.Time{}
}

// Run is one time that a schedule ran.
type Run struct {
	ID       string         `json:"id"`
	Schedule string         `json:"schedule"`
	Name     string         `json:"name"`
	Kind     string         `json:"kind"`
	Manual   bool           `json:"manual"`
	State    string         `json:"state"` // of the Job constants
	Error    string         `json:"error,omitempty"`
	Started  time.Time      `json:"started"`
	Ended    time.Time      `json:"ended"`
	Items    []*RunItem     `json:"items"`
	Visits   map[int]*Visit `json:"visits,omitempty"`
	Plan     *Schedule      `json:"plan,omitempty"` // without a schedule: what to do once
}

// RunItem is one drive of one client, or the server's settings.
type RunItem struct {
	Client     int       `json:"client"`
	VM         string    `json:"vm,omitempty"` // SchedServers: where the server is, as in a sysID
	ClientName string    `json:"clientName"`
	Drive      string    `json:"drive"` // its path, empty until the client's drives are known
	Name       string    `json:"name"`
	State      string    `json:"state"`
	Note       string    `json:"note,omitempty"` // what it waits for
	Error      string    `json:"error,omitempty"`
	Job        string    `json:"job,omitempty"` // ID of the JobRecord
	File       string    `json:"file,omitempty"`
	Bytes      uint64    `json:"bytes,omitempty"`
	Started    time.Time `json:"started"`
	Seconds    int64     `json:"seconds,omitempty"`
	Detail     string    `json:"detail,omitempty"`
	Notes      []string  `json:"notes,omitempty"`
	Finding    string    `json:"finding,omitempty"` // schedAct: its ID
	Found      []string  `json:"found,omitempty"`   // virus scan: IDs of findings
	Test       string    `json:"test,omitempty"`    // ID of the BackupTest
}

func (i *RunItem) open() bool { return i.State == proto.JobWaiting || i.State == proto.JobRunning }

const (
	keepRuns     = 60
	maxSchedules = 100
)

type scheduler struct {
	mu   sync.Mutex
	stop map[string]context.CancelFunc // by run
}

func (s *State) schedule(id string) *Schedule {
	for _, x := range s.Schedules {
		if x.ID == id {
			return x
		}
	}
	return nil
}

func (s *State) run(id string) *Run {
	for _, x := range s.Runs {
		if x.ID == id {
			return x
		}
	}
	return nil
}

var schedIDRE = regexp.MustCompile(`^t[0-9a-f]{8}$`)

func (x *Schedule) validate(st *State) error {
	x.Name = strings.Join(strings.Fields(x.Name), " ")
	if x.Name == "" || len(x.Name) > 60 {
		return errors.New("enter a name of up to 60 characters")
	}
	if slices.ContainsFunc(st.Schedules, func(o *Schedule) bool { return o.ID != x.ID && strings.EqualFold(o.Name, x.Name) }) {
		return errors.New("another schedule already has that name")
	}
	if err := x.When.validate(); err != nil {
		return err
	}
	switch x.Kind {
	case SchedDrives, SchedSettings, SchedImages, SchedServices:
		d := st.storage(x.Storage)
		if d == nil || !d.forBackups() {
			return errors.New("choose a storage for the backups")
		}
		if x.Keep < 1 || x.Keep > 1000 {
			return errors.New("keep between 1 and 1000 backups")
		}
	case SchedScan:
		return x.validateScan(st)
	case SchedTest:
		return x.validateTest(st)
	case SchedServers, SchedVulns:
		if x.Kind == SchedVulns {
			st.tellAbout(AlertVuln)
		}
		*x = Schedule{ID: x.ID, Name: x.Name, Kind: x.Kind, Off: x.Off, When: x.When}
		return nil
	default:
		return errors.New("choose what the schedule does")
	}
	x.Tester, x.Work, x.Count = 0, "", 0
	if x.Kind == SchedSettings || x.Kind == SchedImages || x.Kind == SchedServices {
		if x.Kind != SchedSettings {
			x.Password = ""
		}
		if x.Password != "" {
			if err := checkPassword(x.Password); err != nil {
				return err
			}
		}
		x.VMDisks = false
		x.Targets, x.Method, x.Drives, x.Wake, x.Engine, x.Thorough = Targets{}, "", "", false, "", false
		return nil
	}
	x.Password, x.Engine, x.Thorough = "", "", false
	if x.Drives != DrivesAll && x.Drives != DrivesSystem && (x.Drives != DrivesNone || !x.VMDisks) {
		return errors.New("choose the drives")
	}
	if x.Method != "" && !image.Known(x.Method) {
		return errors.New("choose how to copy the drives")
	}
	return x.validateVisit(st)
}

func (x *Schedule) validateScan(st *State) error {
	if x.Engine != EngineClam && x.Engine != EngineDefender {
		return errors.New("choose the virus scanner")
	}
	x.Storage, x.Method, x.Keep, x.Password, x.Drives, x.Act, x.VMDisks = "", "", 0, "", "", "", false
	return x.validateVisit(st)
}

func (x *Schedule) validateVisit(st *State) error {
	if x.Parallel < 1 || x.Parallel > 50 {
		return errors.New("the number of clients at the same time must be between 1 and 50")
	}
	if x.SignedHours < 0 || x.SignedHours > 72 {
		return errors.New("the time to wait for people to sign out must be between 0 and 72 hours")
	}
	return st.checkTargets(&x.Targets)
}

// ---- the clock ----

// runSchedules starts what is due, and goes on with runs that a restart of this
// server interrupted.
func (s *Server) runSchedules() {
	for _, r := range s.store.Get().Runs {
		if r.State == proto.JobRunning {
			s.startRun(r.ID)
		}
	}
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		s.startDue(time.Now())
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
	}
}

// holdClients must run before clients connect, so that a VM doesn't start in
// the middle of a visit.
func (s *Server) holdClients() {
	for _, r := range s.store.Get().Runs {
		if r.State == proto.JobRunning {
			for id, v := range r.Visits {
				if !v.Left {
					s.visits.take(id, r.ID)
				}
			}
		}
	}
}

func (s *Server) startDue(now time.Time) {
	st := s.store.Get()
	for _, x := range st.Schedules {
		if x.Off {
			continue
		}
		if x.Due.IsZero() {
			s.setDue(x.ID, now)
			continue
		}
		if now.Before(x.Due) {
			continue
		}
		ctx := by(s.ctx, "Schedule "+x.Name)
		due, late := x.Due, now.Sub(x.Due)
		if s.setDue(x.ID, now) != nil {
			continue
		}
		if late > 10*time.Minute {
			// Starting hours later would shut VMs down while people work.
			if late < 40*24*time.Hour { // otherwise the clock was wrong
				err := fmt.Errorf("the server was off at %s", due.In(st.zone()).Format("2006-01-02 15:04"))
				s.events.add(ctx, 0, "Schedule "+x.Name, err)
				s.failRun(x, err)
			}
			continue
		}
		if _, err := s.newRun(ctx, x.ID, false); err != nil {
			s.events.add(ctx, 0, "Schedule "+x.Name, err)
			s.failRun(x, err)
		}
	}
}

func (s *Server) setDue(id string, now time.Time) error {
	return s.store.Update(func(st *State) error {
		x := st.schedule(id)
		if x == nil {
			return errors.New("no such schedule")
		}
		x.Due = x.When.next(now, st.zone())
		return nil
	})
}

// resetDue is for a clock or time zone that was changed.
func (s *State) resetDue() {
	for _, x := range s.Schedules {
		x.Due = x.When.next(time.Now(), s.zone())
	}
}

func (s *State) addRun(r *Run) {
	s.Runs = append(s.Runs, r)
	for i := 0; len(s.Runs) > keepRuns && i < len(s.Runs); {
		if s.Runs[i].State == proto.JobRunning {
			i++
			continue
		}
		s.Runs = slices.Delete(s.Runs, i, i+1)
	}
}

// failRun records a run that could not even start.
func (s *Server) failRun(x *Schedule, why error) {
	now := time.Now()
	r := &Run{ID: randomHex(8), Schedule: x.ID, Name: x.Name, Kind: x.Kind, State: proto.JobFailed, Error: why.Error(), Started: now, Ended: now, Items: []*RunItem{}}
	s.store.Update(func(st *State) error { st.addRun(r); return nil })
	s.reportRun(r)
}

// runOnce does something without a schedule. For findings there is one item for each.
func (s *Server) runOnce(ctx context.Context, x *Schedule, findings []*FoundFile) (string, error) {
	r := &Run{ID: randomHex(8), Name: x.Name, Kind: x.Kind, Manual: true, State: proto.JobRunning, Started: time.Now(), Items: []*RunItem{}, Visits: map[int]*Visit{}, Plan: x}
	err := s.store.Update(func(st *State) error {
		if x.Kind == SchedVulns {
			if slices.ContainsFunc(st.Runs, func(o *Run) bool { return o.Kind == SchedVulns && o.State == proto.JobRunning }) {
				return errors.New("a check for vulnerabilities is still running")
			}
			if r.Items = st.vulnRun(x.Machines); len(r.Items) == 1 {
				return errors.New("choose at least one machine")
			}
			st.tellAbout(AlertVuln)
			st.addRun(r)
			return nil
		}
		for _, c := range st.targets(x.Targets) {
			r.Visits[c.ID] = &Visit{}
			if findings == nil {
				r.Items = append(r.Items, &RunItem{Client: c.ID, ClientName: c.Name, State: proto.JobWaiting})
			}
		}
		for _, f := range findings {
			r.Items = append(r.Items, &RunItem{Client: f.Client, ClientName: f.ClientName, Name: f.Path, Finding: f.ID, State: proto.JobWaiting})
		}
		if len(r.Items) == 0 {
			return errors.New("choose at least one client")
		}
		st.addRun(r)
		return nil
	})
	if err != nil {
		return "", err
	}
	s.beginRun(ctx, r.ID, r.Name)
	s.startRun(r.ID)
	return r.ID, nil
}

func (s *Server) newRun(ctx context.Context, id string, manual bool) (string, error) {
	r := &Run{ID: randomHex(8), Schedule: id, Manual: manual, State: proto.JobRunning, Started: time.Now(), Items: []*RunItem{}, Visits: map[int]*Visit{}}
	var tests []*RunItem
	if x := s.store.Get().schedule(id); x != nil && x.Kind == SchedTest {
		var err error
		if tests, err = s.testItems(x); err != nil {
			return "", err
		}
	}
	err := s.store.Update(func(st *State) error {
		x := st.schedule(id)
		if x == nil {
			return errors.New("no such schedule")
		}
		if slices.ContainsFunc(st.Runs, func(o *Run) bool { return o.Schedule == id && o.State == proto.JobRunning }) {
			return errors.New("this schedule is still running")
		}
		r.Name, r.Kind = x.Name, x.Kind
		if x.Kind == SchedSettings {
			r.Items = append(r.Items, &RunItem{Name: "Settings of this server", State: proto.JobWaiting})
		} else if x.Kind == SchedImages {
			if r.Items = append(st.imageItems(), st.templateItems()...); len(r.Items) == 0 {
				return errors.New("there is no finished root image and no container template yet")
			}
		} else if x.Kind == SchedServices {
			if r.Items = st.serviceItems(); len(r.Items) == 0 {
				return errors.New("this server has no services yet")
			}
		} else if x.Kind == SchedServers {
			if r.Items = st.compareItems(); len(r.Items) == 0 {
				return errors.New("no server was saved as a template or set up from one yet")
			}
		} else if x.Kind == SchedVulns {
			r.Items = st.vulnRun(nil)
		} else if x.Kind == SchedTest {
			if r.Items = tests; slices.ContainsFunc(tests, func(i *RunItem) bool { return i.Client != 0 }) {
				r.Visits[x.Tester] = &Visit{}
			}
		} else {
			for _, c := range st.targets(x.Targets) {
				r.Items = append(r.Items, &RunItem{Client: c.ID, ClientName: c.Name, State: proto.JobWaiting})
				r.Visits[c.ID] = &Visit{}
			}
			if len(r.Items) == 0 {
				return errors.New("it has no clients any more")
			}
		}
		st.addRun(r)
		return nil
	})
	if err != nil {
		return "", err
	}
	s.beginRun(ctx, r.ID, "Schedule "+r.Name)
	s.startRun(r.ID)
	return r.ID, nil
}

// ---- a run ----

func (s *Server) beginRun(ctx context.Context, id, what string) {
	_, t := s.events.begin(ctx, 0, what)
	t.follow("run:" + id)
}

// runStep notes in the task of a run how one of its items ended.
func (s *Server) runStep(run string, i *RunItem) {
	ctx, t, ok := s.events.of(s.ctx, "run:"+run)
	if !ok {
		return
	}
	what := i.Name
	if i.Client != 0 {
		what = strings.TrimSuffix(fmt.Sprintf("%d (%s), %s", i.Client, i.ClientName, i.Name), ", ")
	}
	s.events.add(ctx, i.Client, what, jobError(i.State, i.Error))
	done, all := 0, 1
	if r := s.store.Get().run(run); r != nil {
		all = max(1, len(r.Items))
		for _, x := range r.Items {
			if !x.open() {
				done++
			}
		}
	}
	t.progress(100*float64(done)/float64(all), "")
}

func (s *Server) startRun(id string) {
	ctx, cancel := context.WithCancel(s.ctx)
	s.sched.mu.Lock()
	if s.sched.stop == nil {
		s.sched.stop = map[string]context.CancelFunc{}
	}
	s.sched.stop[id] = cancel
	s.sched.mu.Unlock()
	go func() {
		defer func() {
			cancel()
			s.sched.mu.Lock()
			delete(s.sched.stop, id)
			s.sched.mu.Unlock()
		}()
		s.doRun(ctx, id)
	}()
}

// updateRun changes a run that is saved.
func (s *Server) updateRun(id string, f func(*Run)) {
	s.store.Update(func(st *State) error {
		r := st.run(id)
		if r == nil {
			return errors.New("no such run")
		}
		f(r)
		return nil
	})
}

func (s *Server) doRun(ctx context.Context, id string) {
	task, _, _ := s.events.of(ctx, "run:"+id)
	ctx = apart(task) // what it starts are tasks of their own
	st := s.store.Get()
	r := st.run(id)
	if r == nil {
		return
	}
	x := r.Plan
	if x == nil {
		x = st.schedule(r.Schedule)
	}
	if x == nil {
		s.updateRun(id, func(r *Run) { r.State, r.Error, r.Ended = proto.JobFailed, "the schedule was deleted", time.Now() })
		return
	}
	if x.Kind == SchedSettings {
		s.doItem(r.ID, 0, func(i *RunItem) error { return s.backupSettings(ctx, x, i) })
	} else if x.Kind == SchedImages {
		for n := range r.Items {
			if ctx.Err() != nil {
				break
			}
			s.doItem(r.ID, n, func(i *RunItem) error {
				copyOne := s.backupImage
				if strings.HasPrefix(i.Drive, templatePrefix) {
					copyOne = s.backupTemplate
				}
				return copyOne(ctx, x, i, func(t string) { s.updateRun(id, func(r *Run) { r.Items[n].Note = t }) })
			})
		}
	} else if x.Kind == SchedServices {
		for n := range r.Items {
			if ctx.Err() != nil {
				break
			}
			s.doItem(r.ID, n, func(i *RunItem) error { return s.backupScheduled(ctx, x, i) })
		}
	} else if x.Kind == SchedServers {
		var wg sync.WaitGroup
		for n := range r.Items { // the servers do the work
			wg.Go(func() { s.doItem(r.ID, n, func(i *RunItem) error { return s.compareScheduled(ctx, i) }) })
		}
		wg.Wait()
	} else if x.Kind == SchedVulns {
		s.runVulns(ctx, id, r.Items)
	} else {
		var wg sync.WaitGroup
		slots := make(chan struct{}, x.Parallel)
		var order []int
		for n, i := range r.Items {
			if i.Client == 0 { // a settings backup needs no client
				s.doItem(r.ID, n, func(i *RunItem) error { return s.testSettings(x, i) })
				continue
			}
			if !slices.Contains(order, i.Client) {
				order = append(order, i.Client)
			}
		}
		for _, c := range order {
			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case slots <- struct{}{}:
					defer func() { <-slots }()
				case <-ctx.Done():
				}
				s.visitClient(ctx, id, c, x)
			}()
			time.Sleep(time.Millisecond) // keeps the order of the list
		}
		wg.Wait()
	}
	if s.ctx.Err() != nil {
		return // this server stops. The run goes on when it is back
	}
	var end *Run
	s.updateRun(id, func(r *Run) {
		r.State, r.Ended = proto.JobPassed, time.Now()
		bad := 0
		for _, i := range r.Items {
			if i.open() {
				i.State, i.Note = proto.JobCanceled, ""
			}
			switch i.State {
			case proto.JobFailed:
				bad++
			case proto.JobCanceled:
				r.State = proto.JobCanceled
			}
		}
		if bad > 0 {
			r.State, r.Error = proto.JobFailed, fmt.Sprintf("%d of %d failed", bad, len(r.Items))
		}
		end = r
	})
	if end == nil {
		return
	}
	var err error
	name := end.Name
	if end.Plan == nil {
		name = "Schedule " + name
	}
	if err = jobError(end.State, end.Error); !s.events.done("run:"+id, err) {
		s.events.add(ctx, 0, name, err)
	}
	s.reportRun(end)
}

func (r *Run) isBackup() bool {
	return r.Kind == SchedDrives || r.Kind == SchedSettings || r.Kind == SchedImages || r.Kind == SchedServices
}

// reportRun mails what failed, and what a virus scan found.
func (s *Server) reportRun(r *Run) {
	if r.Kind == SchedScan {
		text := s.store.Get().scanReport(r)
		if text == "" && r.State == proto.JobFailed {
			text = r.Error + "\n"
		}
		if text != "" {
			s.alert(AlertVirus, "", 0, "Virus scan: "+r.Name, text)
		}
		return
	}
	test := r.Kind == SchedTest
	if r.State != proto.JobFailed || !r.isBackup() && !test {
		return
	}
	var b strings.Builder
	if test {
		fmt.Fprintf(&b, "The test of backups %q has a problem: %s. A backup that fails its test may not help you when you need it.\n", r.Name, r.Error)
	} else {
		fmt.Fprintf(&b, "The scheduled backup %q has a problem: %s.\n", r.Name, r.Error)
	}
	for _, i := range r.Items {
		who := i.Name
		if i.Client != 0 && !test {
			who = strings.TrimSuffix(fmt.Sprintf("%d (%s), %s", i.Client, i.ClientName, i.Name), ", ")
		}
		switch i.State {
		case proto.JobPassed:
			fmt.Fprintf(&b, "\nOK      %s: %s", who, i.File)
		case proto.JobFailed:
			fmt.Fprintf(&b, "\nFAILED  %s: %s", who, i.Error)
		default:
			fmt.Fprintf(&b, "\n%-7s %s: %s", i.State, who, i.Error)
		}
	}
	title := "Backup " + r.Name + " failed"
	if test {
		title = "A backup failed its test: " + r.Name
	}
	s.alert(AlertBackup, "", 0, title, b.String()+"\n")
}

// doItem runs f for one item and saves the outcome.
func (s *Server) doItem(run string, n int, f func(*RunItem) error) {
	r := s.store.Get().run(run)
	if r == nil || n >= len(r.Items) || !r.Items[n].open() {
		return
	}
	i := *r.Items[n]
	if i.State == proto.JobWaiting {
		i.State, i.Started, i.Note = proto.JobRunning, time.Now(), ""
		s.updateRun(run, func(r *Run) { *r.Items[n] = i })
	}
	err := f(&i)
	if s.ctx.Err() != nil {
		return
	}
	i.Note, i.Seconds = "", int64(time.Since(i.Started).Seconds())
	switch {
	case errors.Is(err, errRunCanceled):
		i.State = proto.JobCanceled
	case errors.Is(err, errSkipItem):
		i.State, i.Error = proto.JobSkipped, strings.TrimPrefix(err.Error(), errSkipItem.Error()+": ")
	case err != nil:
		i.State, i.Error = proto.JobFailed, err.Error()
	default:
		i.State = proto.JobPassed
	}
	s.updateRun(run, func(r *Run) { *r.Items[n] = i })
	s.runStep(run, &i)
}

var errSkipItem = errors.New("skipped")

// visitClient does all items of one client.
func (s *Server) visitClient(ctx context.Context, run string, client int, x *Schedule) {
	r := s.store.Get().run(run)
	if r == nil || r.Visits[client] == nil {
		return
	}
	v := *r.Visits[client]
	saveVisit := func() { s.updateRun(run, func(r *Run) { y := v; r.Visits[client] = &y }) }
	note := func(t string) {
		if r := s.store.Get().run(run); r != nil && slices.ContainsFunc(r.Items, func(i *RunItem) bool { return i.Client == client && i.open() && i.Note != t }) {
			s.updateRun(run, func(r *Run) {
				for _, i := range r.Items {
					if i.Client == client && i.open() {
						i.Note = t
					}
				}
			})
		}
	}
	fail := func(err error) {
		if s.ctx.Err() != nil {
			return
		}
		var ended []RunItem
		s.updateRun(run, func(r *Run) {
			for _, i := range r.Items {
				if i.Client == client && i.open() {
					i.State, i.Error, i.Note = proto.JobFailed, err.Error(), ""
					if errors.Is(err, errRunCanceled) {
						i.State, i.Error = proto.JobCanceled, ""
					}
					ended = append(ended, *i)
				}
			}
		})
		for _, i := range ended {
			s.runStep(run, &i)
		}
	}
	err := s.wait(ctx, 24*time.Hour, errors.New("another scheduled job used the client all the time"), func() (bool, error) {
		ok := s.visits.take(client, run)
		if !ok {
			note("Waits for another scheduled job on this client")
		}
		return ok, nil
	})
	if err != nil {
		fail(err)
		return
	}
	var made []RunItem
	defer func() {
		if s.ctx.Err() != nil {
			return
		}
		s.giveBack(ctx, client, &v, saveVisit)
		for _, i := range made { // the client needn't wait for this
			if err := s.prune(ctx, x, &i); err != nil {
				s.events.add(ctx, client, "Delete old backups", err)
			}
		}
	}()
	if running := slices.ContainsFunc(r.Items, func(i *RunItem) bool { return i.Client == client && i.Job != "" && i.open() }); !running {
		o := visitOptions{wake: x.Wake, signed: time.Duration(x.SignedHours) * time.Hour, note: note}
		visit := s.arrive
		if x.VMDisks || len(x.OnlyDrives) > 0 || x.Kind == SchedTest {
			visit = s.reach // the VM can run while its own disks are copied, or beside other drives
		}
		if x.Engine == EngineDefender {
			visit = s.wakeWindows
		}
		if err := visit(ctx, client, &v, saveVisit, o); err != nil {
			fail(err)
			return
		}
		if x.VMDisks && v.Woke { // nobody uses the VM that started with the client
			if err := s.freeDrives(ctx, client, &v, saveVisit, o); err != nil {
				fail(err)
				return
			}
		}
		note("")
		if x.Kind == SchedDrives {
			if err := s.listDrives(run, client, x); err != nil {
				fail(err)
				return
			}
		}
	}
	for n, i := range s.store.Get().run(run).Items {
		if i.Client == client && i.open() {
			if ctx.Err() != nil {
				fail(errRunCanceled)
				return
			}
			s.doItem(run, n, func(i *RunItem) error {
				save := func() { s.updateRun(run, func(r *Run) { y := *i; r.Items[n] = &y }) }
				switch {
				case x.Kind == SchedScan && x.Engine == EngineDefender:
					return s.defenderClient(ctx, x, i, save)
				case x.Kind == SchedScan:
					return s.scanClient(ctx, x, i, save)
				case x.Kind == SchedTest:
					return s.testBackup(ctx, x, i, save)
				case x.Kind == schedAct:
					return s.actItem(ctx, x, i)
				}
				if x.VMDisks && i.Job == "" {
					var err error
					a := s.hub.get(client)
					o := visitOptions{note: note}
					if ct := ctOfDrive(i.Drive); ct != "" {
						if err = s.awaitIdle(ctx, client, o); err == nil {
							err = s.pauseContainer(ctx, client, ct, &v, saveVisit, o)
						}
						note("")
					} else if _, _, ok := splitVMDisk(i.Drive); ok && a != nil {
						err = s.awaitIdle(ctx, client, visitOptions{note: note})
					} else {
						err = s.freeDrives(ctx, client, &v, saveVisit, visitOptions{signed: time.Duration(x.SignedHours) * time.Hour, note: note})
					}
					if err != nil {
						return err
					}
				}
				err := s.backupDrive(ctx, x, i, save)
				if ct := ctOfDrive(i.Drive); ct != "" && s.ctx.Err() == nil && !v.Woke {
					s.resumeContainer(ctx, client, ct, &v, saveVisit)
				}
				return err
			})
			if x.Kind != SchedDrives {
				continue
			}
			if r := s.store.Get().run(run); r != nil && r.Items[n].State == proto.JobPassed {
				made = append(made, *r.Items[n])
			}
		}
	}
}

// listDrives replaces the client's placeholder by one item for each drive.
func (s *Server) listDrives(run string, client int, x *Schedule) error {
	return s.store.Update(func(st *State) error {
		r, c := st.run(run), st.client(client)
		if r == nil || c == nil {
			return errors.New("the client was deleted")
		}
		n := slices.IndexFunc(r.Items, func(i *RunItem) bool { return i.Client == client })
		if n < 0 || r.Items[n].Drive != "" {
			return nil
		}
		var l []*RunItem
		if x.VMDisks { // first, because the VM may be shut down for the drives
			for _, d := range s.vmDiskViews(st, c) {
				if !d.Made { // nothing to lose yet
					continue
				}
				l = append(l, &RunItem{Client: client, ClientName: c.Name, Drive: d.Path, Name: d.Label, State: proto.JobWaiting})
			}
		}
		for _, d := range c.drivesOf(x.Drives) {
			l = append(l, &RunItem{Client: client, ClientName: c.Name, Drive: d.Path, Name: diskName(d), State: proto.JobWaiting})
		}
		if len(l) == 0 {
			if x.Drives == DrivesNone {
				return errors.New("the VMs of this client have no disks of their own, or were never started")
			}
			return errors.New("no drive with data was found on the client")
		}
		r.Items[n] = l[0]
		// The others go to the end, so that the numbers of all items stay.
		r.Items = append(r.Items, l[1:]...)
		return nil
	})
}

// ---- backups ----

// autoMethod suits what is on a drive: a VHDX file for Windows, otherwise
// partclone.
func autoMethod(d proto.Disk) string {
	if slices.ContainsFunc(d.Partitions, func(p proto.Partition) bool { return p.FSType == "ntfs" || p.FSType == "BitLocker" }) {
		return image.QemuImg
	}
	return image.Partclone
}

// standardBackup is the command of a method without changes. The web interface has the same.
func standardBackup(method, source, target string) (command, ext string) {
	switch method {
	case image.QemuImg:
		return "qemu-img convert -f raw -O vhdx -o subformat=dynamic -p " + source + " " + target, ".vhdx"
	case image.Partclone:
		return "drive-image save -level 3 " + source + " " + target, ""
	}
	return "dd if=" + source + " bs=4M status=progress | zstd -q -T0 -o " + target, ".img.zst"
}

func (s *Server) backupDrive(ctx context.Context, x *Schedule, i *RunItem, save func()) error {
	if i.Job == "" {
		if err := s.startDriveBackup(ctx, x, i); err != nil {
			return err
		}
		save()
	}
	rec, err := s.awaitJob(ctx, i.Client, proto.JobBackup, i.Job)
	if err != nil {
		return err
	}
	i.Bytes = rec.Bytes
	return nil
}

func (s *Server) startDriveBackup(ctx context.Context, x *Schedule, i *RunItem) error {
	st := s.store.Get()
	c := st.client(i.Client)
	if c == nil {
		return errors.New("the client was deleted")
	}
	method, name, source := x.Method, "", i.Drive
	if id, ok := strings.CutPrefix(i.Drive, vmDiskPrefix); ok {
		name, source = "vm-"+strings.ReplaceAll(id, "/", "-"), proto.VMDiskDevice
		if method == "" {
			method = image.QemuImg
		}
	} else if x := c.container(ctOfDrive(i.Drive)); x != nil {
		name, source = x.fileName(), proto.VMDiskDevice
		if method == "" {
			method = image.QemuImg
		}
	} else {
		d := c.disk(i.Drive)
		if d == nil {
			return errors.New("the drive is not in this client any more")
		}
		name = d.Name
		if method == "" {
			method = autoMethod(*d)
		}
	}
	targets := s.backupTargets(st, c)
	k := slices.IndexFunc(targets, func(t BackupTarget) bool { return t.ID == "storage:"+x.Storage })
	if k < 0 {
		return errors.New("the storage for the backups was removed")
	}
	t := targets[k]
	if t.Problem != "" {
		return fmt.Errorf("storage %q is not available: %s", t.Name, t.Problem)
	}
	if need := lastSize(st, x.ID, i); t.Free > 0 && t.Free < max(need+need/10, 1<<30) {
		if need == 0 {
			return fmt.Errorf("storage %q is full: %s are free", t.Name, sizeText(t.Free))
		}
		return fmt.Errorf("storage %q has too little space: %s are free, and the last backup of this drive had %s", t.Name, sizeText(t.Free), sizeText(need))
	}
	file := fmt.Sprintf("%s-%s-%s", c.Name, name, time.Now().In(st.zone()).Format("20060102-1504"))
	_, ext := standardBackup(method, "", "")
	file += ext
	command, _ := standardBackup(method, source, t.Dir+"/"+file)
	in := &backupRequest{Drive: i.Drive, Target: t.ID, File: file, Method: method, Command: command, schedule: x.ID}
	j, err := s.planBackup(i.Client, in)
	if err != nil {
		return err
	}
	if err := s.runDriveJob(ctx, i.Client, j, driveRequest{}); err != nil {
		return err
	}
	i.Job, i.File = j.rec.ID, file
	return nil
}

// lastSize is the size of the schedule's last backup of a drive, 0 if there is none.
func lastSize(st *State, schedule string, i *RunItem) uint64 {
	for _, r := range slices.Backward(st.Runs) {
		if r.Schedule != schedule {
			continue
		}
		for _, o := range r.Items {
			if o.Client == i.Client && o.Drive == i.Drive && o.State == proto.JobPassed {
				return o.Bytes
			}
		}
	}
	return 0
}

// awaitJob waits for the end of a client's job. When ctx ends, it cancels the job.
func (s *Server) awaitJob(ctx context.Context, client int, kind, job string) (*JobRecord, error) {
	seen, canceled := time.Now(), time.Time{}
	for {
		c := s.store.Get().client(client)
		if c == nil {
			return nil, errors.New("the client was deleted")
		}
		r := *c.job(kind)
		if r == nil || r.ID != job {
			return nil, errors.New("another job took its place")
		}
		switch r.State {
		case proto.JobPassed:
			return r, nil
		case proto.JobCanceled:
			if canceled.IsZero() {
				return r, errors.New("it was canceled on the client's page")
			}
			return r, errRunCanceled
		case proto.JobFailed:
			return r, errors.New(r.Error)
		}
		if s.hub.get(client) != nil {
			seen = time.Now()
		} else if time.Since(seen) > lostLimit {
			return nil, errors.New("the client stopped answering")
		}
		if ctx.Err() != nil {
			if s.ctx.Err() != nil {
				return nil, errRunCanceled
			}
			if canceled.IsZero() {
				canceled = time.Now()
				s.command(ctx, client, "Cancel the scheduled job", proto.CmdJobCancel, nil, 30*time.Second)
			} else if time.Since(canceled) > 2*time.Minute {
				return nil, errRunCanceled
			}
			time.Sleep(visitPoll)
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(visitPoll):
		}
	}
}

// prune deletes the oldest backups of a drive that this schedule made. It runs
// only after a new one was made and checked.
func (s *Server) prune(ctx context.Context, x *Schedule, i *RunItem) error {
	return s.pruneFiles(ctx, x, i.File, func(root string) ([]string, error) {
		l, err := image.List(root)
		var out []string
		for _, f := range l { // the newest first
			if f.Schedule == x.ID && f.ClientID == i.Client && f.Source == i.Drive {
				out = append(out, f.Path)
			}
		}
		return out, err
	})
}

// pruneFiles deletes all but the first x.Keep files or folders that list
// returns, the newest first. It never deletes the one that was just made.
func (s *Server) pruneFiles(ctx context.Context, x *Schedule, made string, list func(root string) ([]string, error)) error {
	st := s.store.Get().storage(x.Storage)
	if st == nil {
		return errors.New("the storage was removed")
	}
	dir := filepath.Join(s.cfg.StorageDir, st.ID)
	var l []string
	n := -1
	// A share can show a file that a client wrote only after a minute.
	err := s.wait(s.ctx, 90*time.Second, errors.New("the new backup was not found on the storage, so the old ones stay"), func() (bool, error) {
		var err error
		if l, err = list(dir); err != nil {
			return false, err
		}
		n = slices.Index(l, made)
		return n >= 0, nil
	})
	if err != nil {
		return err
	}
	// Times can mislead after the clock was wrong, so the new one goes first.
	l = append([]string{made}, slices.Delete(l, n, n+1)...)
	if len(l) <= x.Keep {
		return nil
	}
	if err := s.storage.hold(st); err != nil {
		return err
	}
	defer s.storage.Kick()
	defer s.storage.release(st)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, p := range l[x.Keep:] {
		if e := root.RemoveAll(p); e != nil {
			err = errors.Join(err, e)
			continue
		}
		root.Remove(p + ".json")
		s.events.add(ctx, 0, "Old backup deleted: "+p, nil)
	}
	return err
}

func (s *Server) backupSettings(ctx context.Context, x *Schedule, i *RunItem) error {
	b, err := s.settingsBackup(x.Password)
	if err != nil {
		return err
	}
	head := "orchestration-settings-" + x.ID[1:] + "-"
	file := head + time.Now().In(s.store.Get().zone()).Format("20060102-150405") + ".json"
	w, err := s.createBackupFile(x.Storage, file, int64(len(b)))
	if err != nil {
		return err
	}
	defer w.Abort()
	if _, err := w.Write(b); err != nil {
		return err
	}
	if err := w.Commit(); err != nil {
		return err
	}
	got, err := os.ReadFile(filepath.Join(s.cfg.StorageDir, x.Storage, file))
	if err != nil || string(got) != string(b) {
		return errors.New("the backup could not be read again")
	}
	i.File, i.Bytes = file, uint64(len(b))
	return s.pruneFiles(ctx, x, file, func(root string) ([]string, error) {
		l, err := os.ReadDir(root)
		var out []string
		for _, e := range slices.Backward(l) {
			if strings.HasPrefix(e.Name(), head) && strings.HasSuffix(e.Name(), ".json") {
				out = append(out, e.Name())
			}
		}
		return out, err
	})
}

// ---- web interface ----

type scheduleView struct {
	Schedule
	HasPassword bool `json:"hasPassword"`
}

func (s *State) schedulesView() []scheduleView {
	out := []scheduleView{}
	for _, x := range s.Schedules {
		v := scheduleView{*x, x.Password != ""}
		v.Password = ""
		out = append(out, v)
	}
	return out
}

func (s *Server) cancelRun(id string) error {
	s.sched.mu.Lock()
	stop := s.sched.stop[id]
	s.sched.mu.Unlock()
	if stop == nil {
		return errors.New("this is not running any more")
	}
	stop()
	return nil
}

func (s *Server) scheduleRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	put := func(w http.ResponseWriter, r *http.Request) {
		var x Schedule
		if !readJSON(w, r, &x) {
			return
		}
		x.ID = r.PathValue("id")
		if s.save(w, func(st *State) error {
			old := st.schedule(x.ID)
			if x.ID != "" && old == nil {
				return errors.New("no such schedule")
			}
			if old != nil && old.Kind != x.Kind {
				return errors.New("the kind of a schedule can't be changed")
			}
			if old != nil && x.Password == KeepPassword {
				x.Password = old.Password
			}
			if err := x.validate(st); err != nil {
				return err
			}
			x.Due = x.When.next(time.Now(), st.zone())
			if old != nil {
				*old = x
				return nil
			}
			if len(st.Schedules) >= maxSchedules {
				return errors.New("there are too many schedules")
			}
			x.ID = "t" + randomHex(4)
			st.Schedules = append(st.Schedules, &x)
			return nil
		}) {
			s.events.add(r.Context(), 0, "Schedule "+x.Name+" saved", nil)
			writeJSON(w, map[string]string{"id": x.ID})
		}
	}
	mux.HandleFunc("POST /api/schedules", put)
	mux.HandleFunc("PUT /api/schedules/{id}", put)
	mux.HandleFunc("DELETE /api/schedules/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, name := r.PathValue("id"), ""
		if s.save(w, func(st *State) error {
			x := st.schedule(id)
			if x == nil {
				return errors.New("no such schedule")
			}
			if slices.ContainsFunc(st.Runs, func(r *Run) bool { return r.Schedule == id && r.State == proto.JobRunning }) {
				return errors.New("this schedule is running. Cancel that first")
			}
			name = x.Name
			st.Schedules = slices.DeleteFunc(st.Schedules, func(o *Schedule) bool { return o == x })
			return nil
		}) {
			s.events.add(r.Context(), 0, "Schedule "+name+" deleted", nil)
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("POST /api/schedules/{id}/run", func(w http.ResponseWriter, r *http.Request) {
		id, err := s.newRun(r.Context(), r.PathValue("id"), true)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]string{"id": id})
	})
	mux.HandleFunc("POST /api/runs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		if err := s.cancelRun(r.PathValue("id")); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, ok)
	})
}

// KeepPassword stands for a saved password that the web interface doesn't know.
const KeepPassword = "(unchanged)"

// failedBackups are the schedules whose last run failed.
func (s *State) failedBackups() []*Run {
	var out []*Run
	for _, x := range s.Schedules {
		for _, r := range slices.Backward(s.Runs) {
			if r.Schedule != x.ID || r.State == proto.JobRunning || r.State == proto.JobCanceled {
				continue
			}
			if r.State == proto.JobFailed && r.isBackup() {
				out = append(out, r)
			}
			break
		}
	}
	return out
}

func (s *State) checkSchedules() error {
	for _, x := range s.Schedules {
		if x == nil || !schedIDRE.MatchString(x.ID) || x.When.validate() != nil || x.Parallel < 0 || x.Keep < 1 && x.Storage != "" {
			return errors.New("its list of schedules is damaged")
		}
	}
	for _, t := range s.BackupTests {
		if t == nil || !backupTestRE.MatchString(t.ID) {
			return errors.New("its list of tested backups is damaged")
		}
	}
	for _, r := range s.Runs {
		if r == nil || slices.Contains(r.Items, nil) {
			return errors.New("its list of schedules is damaged")
		}
	}
	return nil
}

// forgetRuns ends the runs in a settings backup that is restored.
func (s *State) forgetRuns() {
	for _, r := range s.Runs {
		if r.State == proto.JobRunning {
			r.State, r.Error, r.Visits = proto.JobFailed, "the server's settings were restored from a backup in the meantime", nil
		}
	}
	s.resetDue()
}
