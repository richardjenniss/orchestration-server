package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/agent"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// The firmware and hardware check. The server checks itself at every start. A
// client is checked when the server has no result for its firmware and
// mainboard yet. Drives, memory errors and heat are looked at every day.

// HealthRecord is the last result of a machine.
type HealthRecord struct {
	proto.Health
	Full    time.Time `json:"full"`              // the last check of the firmware
	Changed string    `json:"changed,omitempty"` // the firmware is not the one from the check before
	Again   bool      `json:"again,omitempty"`   // check at the next start
	Updated bool      `json:"updated,omitempty"` // firmware was installed from here, so a new version is expected
	Seen    []string  `json:"seen,omitempty"`    // problems that are in the event list already
	Mailed  []string  `json:"mailed,omitempty"`  // and that were mailed
}

// Levels of a problem.
const (
	levelInfo = "info"
	levelWarn = "warn" // needs attention
	levelBad  = "bad"  // act now
)

// HealthItem is one thing that the check found.
type HealthItem struct {
	ID    string `json:"id"`
	Level string `json:"level"`
	Title string `json:"title"`
	Text  string `json:"text"`
	URL   string `json:"url,omitempty"`
	Alert string `json:"-"` // AlertDrive or AlertFirmware
}

type healthView struct {
	Level   string       `json:"level"` // good, warn, bad, or empty if never checked
	Items   []HealthItem `json:"items"`
	Fixes   []Fix        `json:"fixes"`
	Checked time.Time    `json:"checked"` // firmware
	Time    time.Time    `json:"time"`    // drives, memory and heat
	BIOS    string       `json:"bios"`
	Date    string       `json:"biosDate"`
	Board   string       `json:"board"`
	Drives  int          `json:"drives"`
	Passed  []string     `json:"passed"`
	Busy    bool         `json:"busy"`
	Job     *JobRecord   `json:"job"` // the last installation of firmware
}

// Security facts that matter here. Secure Boot and the kernel's own settings
// don't, because the clients start our Linux over the network.
var securityTexts = map[string]struct{ level, text string }{
	"Uefi.Pk":                {levelBad, "The mainboard still has the manufacturer's test key, which is public. Anybody can make a start program that it trusts. Look for a BIOS update"},
	"Spi.Bioswe":             {levelWarn, "Programs with administrator rights can change the BIOS. Look for a BIOS update, or for \"BIOS lock\" in the BIOS setup"},
	"Spi.Ble":                {levelWarn, "The lock that keeps programs from changing the BIOS is off. Look for a BIOS update, or for \"BIOS lock\" in the BIOS setup"},
	"Spi.SmmBwp":             {levelWarn, "The BIOS is not fully protected from being changed by programs. Look for a BIOS update, or for \"BIOS lock\" in the BIOS setup"},
	"Spi.Descriptor":         {levelWarn, "The part of the BIOS chip that says who may change it is not locked. Look for a BIOS update"},
	"Amd.SpiWriteProtection": {levelWarn, "Programs with administrator rights can change the BIOS. Look for a BIOS update"},
	"Mei.ManufacturingMode":  {levelWarn, "The Intel Management Engine is still in the mode for the factory. Ask the manufacturer for a BIOS update"},
	"Mei.OverrideStrap":      {levelWarn, "A jumper on the mainboard turns the protection of the Intel Management Engine off"},
	"Mei.Version":            {levelWarn, "The firmware of the Intel Management Engine has known flaws. Look for a BIOS update"},
	"PlatformDebugEnabled":   {levelWarn, "The processor allows debugging from outside. Turn it off in the BIOS setup"},
	"IntelDci.Enabled":       {levelWarn, "The processor allows debugging over USB. Turn DCI off in the BIOS setup"},
	"PlatformDebugLocked":    {levelInfo, "The setting that forbids debugging the processor is not locked"},
	"IntelDci.Locked":        {levelInfo, "The setting that forbids debugging over USB is not locked"},
	"Tpm.ReconstructionPcr0": {levelWarn, "What the security chip measured at the start doesn't fit the firmware's own log"},
	"Tpm.EmptyPcr":           {levelWarn, "The firmware doesn't measure its start into the security chip"},
	"Tpm.Version20":          {levelInfo, "No security chip (TPM 2.0) was found, or it is off. Windows 11 needs one"},
	"Uefi.SecureBoot":        {levelInfo, "Secure Boot is off. The clients need that to start from this server"},
	"Uefi.BootserviceVars":   {levelInfo, "Firmware settings that should be hidden from programs are readable"},
	"Amd.SmmLocked":          {levelWarn, "The most powerful mode of the processor is not locked. Look for a BIOS update"},
	"IntelGds":               {levelWarn, "The processor has the flaw \"Downfall\". Look for a BIOS update"},
	"Amd.RollbackProtection": {levelInfo, "An older BIOS with known flaws could be installed again"},
	"IntelBootguard.Enabled": {levelInfo, "The processor doesn't check the BIOS before it starts (Intel Boot Guard)"},
	"PrebootDma":             {levelInfo, "Devices could read the memory during the start, for example over Thunderbolt"},
	"Iommu":                  {levelInfo, "The memory is not protected from devices (IOMMU). Turn VT-d or AMD-Vi on in the BIOS setup"},
	"EncryptedRam":           {levelInfo, "The memory is not encrypted"},
}

func factKnown(f proto.SecurityFact) bool {
	return f.Result != "" && !slices.Contains(f.Flags, "missing-data")
}

func biosAge(date string, now time.Time) int {
	t, err := time.Parse("01/02/2006", date)
	if err != nil {
		return 0
	}
	return int(now.Sub(t).Hours() / 24 / 365)
}

// judge turns what a machine reported into something to act on.
func judge(h *HealthRecord, fixes []Fix, now time.Time) []HealthItem {
	var out []HealthItem
	add := func(alert, level, id, title, text string) *HealthItem {
		out = append(out, HealthItem{ID: id, Level: level, Title: title, Text: text, Alert: alert})
		return &out[len(out)-1]
	}
	for _, d := range h.Drives {
		if d.Failed != "" {
			add(AlertDrive, levelBad, "drive:"+d.Path, "Drive "+d.Name, d.Failed+". Back it up now")
		} else if d.Temp >= 70 {
			add(AlertDrive, levelWarn, "heat:"+d.Path, "Drive "+d.Name, fmt.Sprintf("it has %d °C. Check its cooling", d.Temp))
		}
	}
	if h.Uncorrected > 0 {
		add(AlertFirmware, levelBad, "memory", "Memory", fmt.Sprintf("%d errors that could not be corrected. Test the memory and replace the faulty module", h.Uncorrected))
	} else if h.Corrected > 0 {
		add(AlertFirmware, levelWarn, "memory", "Memory", fmt.Sprintf("%d errors, all corrected. If there are more every day, replace the module", h.Corrected))
	}
	for _, x := range h.Hot {
		add(AlertFirmware, levelWarn, "hot:"+strings.SplitN(x, ":", 2)[0], "Heat", x+". Check the fans and clean them")
	}
	for _, f := range fixes {
		level := levelWarn
		if f.Urgency == "critical" {
			level = levelBad
		} else if f.Urgency == "low" && len(f.Issues) == 0 {
			level = levelInfo
		}
		text := fmt.Sprintf("version %s is available, and %s is installed", f.Version, f.Current)
		if len(f.Issues) > 0 {
			n := min(len(f.Issues), 6)
			text += ". It fixes " + strings.Join(f.Issues[:n], ", ")
			if n < len(f.Issues) {
				text += fmt.Sprintf(" and %d more", len(f.Issues)-n)
			}
		}
		add(AlertFirmware, level, "fix:"+f.Name+":"+f.Version, "Firmware update for "+f.Name, text)
	}
	if h.Changed != "" {
		add(AlertFirmware, levelWarn, "changed:"+h.Changed, "Firmware changed", h.Changed+". If nobody updated it, find out what happened. \"Check again\" removes this note")
	}
	for _, f := range h.Security {
		t, known := securityTexts[f.ID]
		if !known || !factKnown(f) || slices.Contains(f.Flags, "success") {
			continue
		}
		add(AlertFirmware, t.level, "fw:"+f.ID, f.Name, t.text).URL = f.URL
	}
	if len(h.CPU) > 0 {
		add(AlertFirmware, levelWarn, "cpu", "Processor", "nothing protects from these known flaws: "+strings.Join(h.CPU, "; ")+". A BIOS update usually brings the fix")
	}
	if n := biosAge(h.BIOSDate, now); n >= 5 && !slices.ContainsFunc(fixes, func(f Fix) bool { return strings.Contains(f.Name, "System") }) {
		add(AlertFirmware, levelInfo, "old", "BIOS", fmt.Sprintf("it is %d years old. Not every manufacturer lists updates at fwupd.org, so look at the manufacturer's website too", n))
	}
	if h.Problem != "" {
		add(AlertFirmware, levelInfo, "problem", "Firmware", h.Problem+", so this part of the check is missing")
	}
	rank := map[string]int{levelBad: 0, levelWarn: 1, levelInfo: 2}
	slices.SortStableFunc(out, func(a, b HealthItem) int { return rank[a.Level] - rank[b.Level] })
	return out
}

func healthLevel(l []HealthItem) string {
	level := "good"
	for _, x := range l {
		if x.Level == levelBad {
			return levelBad
		} else if x.Level == levelWarn {
			level = levelWarn
		}
	}
	return level
}

func (s *Server) healthView(h *HealthRecord, id int) *healthView {
	v := &healthView{Items: []HealthItem{}, Fixes: []Fix{}, Passed: []string{}, Busy: s.checking.by(id) != ""}
	if h == nil {
		return v
	}
	if f := s.lvfs.fixes(&h.Health); f != nil {
		v.Fixes = f
	}
	if l := judge(h, v.Fixes, time.Now()); l != nil {
		v.Items = l
	}
	v.Level, v.Checked, v.Time, v.BIOS, v.Date, v.Board, v.Drives = healthLevel(v.Items), h.Full, h.Time, h.BIOS, h.BIOSDate, h.Board, len(h.Drives)
	for _, f := range h.Security {
		if _, known := securityTexts[f.ID]; known && factKnown(f) && slices.Contains(f.Flags, "success") {
			v.Passed = append(v.Passed, f.Name)
		}
	}
	if h.CPUSafe > 0 && len(h.CPU) == 0 {
		v.Passed = append(v.Passed, "Known flaws of the processor")
	}
	if h.ECC && h.Corrected+h.Uncorrected == 0 {
		v.Passed = append(v.Passed, "Memory errors")
	}
	return v
}

// ---- checking ----

// machine finds the record of a client, or of the server with ID 0.
func (s *State) machineHealth(id int) **HealthRecord {
	if id == 0 {
		return &s.HostHealth
	}
	if c := s.client(id); c != nil {
		return &c.Health
	}
	return nil
}

var errChecking = errors.New("this check is running already")

func (s *Server) checkMachine(ctx context.Context, id int, quick bool) error {
	if !s.checking.take(id, randomHex(4)) {
		return errChecking
	}
	defer s.checking.drop(id)
	ctx, cancel := context.WithTimeout(ctx, proto.HealthTimeout+10*time.Second)
	defer cancel()
	var h *proto.Health
	if id == 0 {
		if s.cfg.Dev {
			return nil
		}
		h = agent.CheckHealth(ctx, quick)
	} else {
		conn := s.hub.get(id)
		if conn == nil {
			return errOffline
		}
		b, err := conn.ask(ctx, proto.CmdHealth, proto.HealthRequest{Quick: quick})
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &h); err != nil || h == nil {
			return errors.New("the client's answer can't be read")
		}
	}
	s.saveHealth(id, h, quick)
	return nil
}

func (s *Server) saveHealth(id int, h *proto.Health, quick bool) {
	err := s.store.Update(func(st *State) error {
		p := st.machineHealth(id)
		if p == nil {
			return errors.New("no such client")
		}
		old := *p
		n := &HealthRecord{Health: *h, Full: time.Now()}
		n.Time = time.Now() // by our clock
		switch {
		case old != nil && quick:
			x := *old
			x.Time, x.Drives, x.Corrected, x.Uncorrected, x.ECC, x.Hot = n.Time, h.Drives, h.Corrected, h.Uncorrected, h.ECC, h.Hot
			n = &x
		case old != nil:
			n.Seen, n.Mailed = old.Seen, old.Mailed
			if old.Board == h.Board && old.BIOS != h.BIOS && !old.Updated {
				n.Changed = fmt.Sprintf("the BIOS was %s on %s, and now it is %s", old.BIOS, old.Full.In(st.zone()).Format("2006-01-02"), h.BIOS)
			}
		}
		*p = n
		return nil
	})
	if err == nil {
		s.reportHealth(id)
	}
}

// reportHealth puts new problems in the event list and mails them, one mail for
// each kind. What was there before is not reported again.
func (s *Server) reportHealth(id int) {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	st := s.store.Get()
	p := st.machineHealth(id)
	if p == nil || *p == nil {
		return
	}
	h := *p
	var seen, mailed []string
	if s.lvfs.view().Date.IsZero() { // after a start the list isn't there yet
		fix := func(l []string) (out []string) {
			for _, x := range l {
				if strings.HasPrefix(x, "fix:") {
					out = append(out, x)
				}
			}
			return
		}
		seen, mailed = fix(h.Seen), fix(h.Mailed)
	}
	text := map[string]string{}
	for _, x := range judge(h, s.lvfs.fixes(&h.Health), time.Now()) {
		if x.Level == levelInfo {
			continue
		}
		seen = append(seen, x.ID)
		if !slices.Contains(h.Seen, x.ID) {
			if x.Level == levelBad {
				s.events.add(s.ctx, id, x.Title, errors.New(x.Text))
			} else {
				s.events.add(s.ctx, id, "Needs attention: "+x.Title+": "+x.Text, nil)
			}
		}
		if st.Mail == nil || !slices.Contains(st.Mail.Events, x.Alert) {
			continue // it is mailed once somebody wants that
		}
		mailed = append(mailed, x.ID)
		if !slices.Contains(h.Mailed, x.ID) {
			text[x.Alert] += fmt.Sprintf("%s: %s: %s.\n\n", map[string]string{levelBad: "Act now", levelWarn: "Needs attention"}[x.Level], x.Title, x.Text)
		}
	}
	if slices.Equal(seen, h.Seen) && slices.Equal(mailed, h.Mailed) {
		return
	}
	err := s.store.Update(func(st *State) error {
		if p := st.machineHealth(id); p != nil && *p != nil {
			(*p).Seen, (*p).Mailed = seen, mailed
		}
		return nil
	})
	if err != nil {
		return
	}
	who := "This server"
	if c := st.client(id); c != nil {
		who = c.Name
	}
	for kind, t := range text {
		subject := who + ": the firmware or hardware needs attention"
		if kind == AlertDrive {
			subject = who + ": a drive has a problem"
		}
		if id == 0 {
			t = "The orchestration server itself\n\n" + t
		}
		s.alert(kind, "", id, subject, t+"See Health in the web interface.\n")
	}
}

// healthOnConnect is how a client asks at its start whether it was checked already.
func (s *Server) healthOnConnect(c *Client, h *proto.Hello) {
	if h.Mode == proto.ModeInventory {
		return // it only shows its hardware and starts something else soon
	}
	old, bios := c.Health, h.Inventory.BIOS
	full := old == nil || old.Full.IsZero() || old.Again && h.FirstBoot || old.BIOS != bios || old.Board != h.Inventory.Board
	if !full && !h.FirstBoot {
		return
	}
	select {
	case <-time.After(healthDelay): // the start comes first
	case <-s.ctx.Done():
		return
	}
	if err := s.checkMachine(s.ctx, c.ID, !full); err != nil && s.hub.get(c.ID) != nil {
		s.events.add(s.ctx, c.ID, "Firmware and hardware check", err)
	}
}

var healthDelay = 20 * time.Second

// watchHealth checks the server at its start, and everything that changes every day.
func (s *Server) watchHealth() {
	s.checkMachine(s.ctx, 0, false)
	s.refreshLVFS(s.ctx)
	s.reportAll()
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		l := s.lvfs.view()
		s.lvfs.mu.Lock()
		tried := s.lvfs.tried
		s.lvfs.mu.Unlock()
		if time.Since(l.Date) > 23*time.Hour && time.Since(tried) > 3*time.Hour {
			if s.refreshLVFS(s.ctx) == nil {
				s.reportAll()
			}
		}
		st := s.store.Get()
		if h := st.HostHealth; h == nil || time.Since(h.Time) > 23*time.Hour {
			s.checkMachine(s.ctx, 0, h != nil)
		}
		for _, c := range st.Clients {
			if c.Health != nil && time.Since(c.Health.Time) > 23*time.Hour && s.hub.get(c.ID) != nil {
				s.checkMachine(s.ctx, c.ID, true)
			}
		}
	}
}

// reportAll looks for new fixes for the firmware versions that are saved.
func (s *Server) reportAll() {
	s.reportHealth(0)
	for _, c := range s.store.Get().Clients {
		s.reportHealth(c.ID)
	}
}

// ---- installing firmware ----

func (s *Server) installFirmware(ctx context.Context, id int, device, sha string) error {
	st := s.store.Get()
	p := st.machineHealth(id)
	if p == nil || *p == nil {
		return errors.New("check this machine first")
	}
	l := s.lvfs.fixes(&(*p).Health)
	i := slices.IndexFunc(l, func(f Fix) bool { return f.Device == device && f.SHA256 == sha })
	if i < 0 {
		return errors.New("this update is not offered any more. Check again")
	}
	f := l[i]
	rec := &JobRecord{JobStatus: proto.JobStatus{ID: randomHex(8), Kind: proto.JobFirmware}, Drive: f.Name, File: f.Version}
	if id != 0 {
		if s.held(id) {
			return errHeld
		}
		if s.hub.get(id) == nil {
			if s.windowsOnline(id) {
				return errors.New("the PC runs its own system now. Start it as the hypervisor first, under Boot")
			}
			return errOffline
		}
		if err := s.busy(id); err != nil {
			return err
		}
	} else if r := st.HostFirmware; r != nil && r.State == proto.JobRunning {
		return errors.New("firmware is being installed already")
	}
	file, err := s.fetchFirmware(s.ctx, &f)
	if err != nil {
		return err
	}
	what := "Install firmware " + f.Version + " for " + f.Name
	if id != 0 {
		return s.startJob(ctx, id, proto.CmdFirmware, what, proto.InstallFirmware{ID: rec.ID, Device: device, SHA256: sha}, rec)
	}
	rec.State, rec.At = proto.JobRunning, time.Now()
	set := func(f func(*JobRecord)) {
		s.store.Update(func(st *State) error {
			x := *rec
			if r := st.HostFirmware; r != nil && r.ID == rec.ID {
				x = *r
			}
			f(&x)
			st.HostFirmware = &x
			return nil
		})
	}
	set(func(*JobRecord) {})
	ctx, t := s.events.begin(ctx, 0, what)
	go func() {
		err := agent.InstallFirmware(values(context.Background(), ctx), file, device, func(step string, percent float64) { t.progress(percent, step) })
		set(func(r *JobRecord) {
			r.State, r.Seconds = proto.JobPassed, int64(time.Since(r.At).Seconds())
			if err != nil {
				r.State, r.Error = proto.JobFailed, err.Error()
			}
		})
		if err == nil {
			s.checkAgain(0, true)
		}
		t.end(err)
	}()
	return nil
}

// checkAgain makes the next start check everything. updated says that a new
// firmware version is expected then.
func (s *Server) checkAgain(id int, updated bool) {
	s.store.Update(func(st *State) error {
		if p := st.machineHealth(id); p != nil && *p != nil {
			(*p).Again, (*p).Updated = true, (*p).Updated || updated
		}
		return nil
	})
}

// ---- web interface ----

func (s *Server) healthRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	machine := func(w http.ResponseWriter, r *http.Request) (int, bool) {
		id, err := strconv.Atoi(r.PathValue("id"))
		if err != nil || s.store.Get().machineHealth(id) == nil {
			httpError(w, http.StatusNotFound, errors.New("no such client"))
			return 0, false
		}
		return id, true
	}
	mux.HandleFunc("POST /api/health/{id}/check", func(w http.ResponseWriter, r *http.Request) {
		id, found := machine(w, r)
		if !found {
			return
		}
		if id != 0 && s.hub.get(id) == nil {
			s.checkAgain(id, false)
			writeJSON(w, map[string]bool{"later": true})
			return
		}
		if s.checking.by(id) != "" {
			httpError(w, http.StatusConflict, errChecking)
			return
		}
		go func() {
			if l := s.lvfs.view(); time.Since(l.Date) > time.Hour && !l.Busy {
				go s.refreshLVFS(s.ctx)
			}
			s.events.add(r.Context(), id, "Firmware and hardware check", s.checkMachine(s.ctx, id, false))
		}()
		writeJSON(w, ok)
	})
	mux.HandleFunc("POST /api/health/{id}/install", func(w http.ResponseWriter, r *http.Request) {
		id, found := machine(w, r)
		var in struct{ Device, SHA256 string }
		if !found || !readJSON(w, r, &in) {
			return
		}
		if err := s.installFirmware(r.Context(), id, in.Device, in.SHA256); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, ok)
	})
}

// healthNotices are for the Summary: the problems of the server, and how many clients have some.
func (s *Server) healthNotices(st *State) (out []Notice) {
	if h := st.HostHealth; h != nil {
		for _, x := range judge(h, s.lvfs.fixes(&h.Health), time.Now()) {
			if x.Level != levelInfo {
				out = append(out, Notice{x.Level, "This server: " + x.Title + ": " + x.Text + ".", "#server/health"})
			}
		}
	}
	n, level := 0, NoticeWarn
	for _, c := range st.Clients {
		if c.Health == nil {
			continue
		}
		switch healthLevel(judge(c.Health, s.lvfs.fixes(&c.Health.Health), time.Now())) {
		case levelBad:
			level = NoticeBad
			n++
		case levelWarn:
			n++
		}
	}
	if n == 1 {
		out = append(out, Notice{level, "The firmware or hardware of a client needs attention.", "#server/health"})
	} else if n > 1 {
		out = append(out, Notice{level, fmt.Sprintf("The firmware or hardware of %d clients needs attention.", n), "#server/health"})
	}
	return
}
