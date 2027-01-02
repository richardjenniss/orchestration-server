package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Virus scans: with ClamAV from our Linux, or with Microsoft Defender in a
// running Windows. Each is a run of a schedule, or of a plan that is used once.

const (
	EngineClam     = "clamav"
	EngineDefender = "defender"
)

// FoundFile is a finding that the server remembers.
type FoundFile struct {
	proto.Finding
	ID         string    `json:"id"`
	Client     int       `json:"client"`
	ClientName string    `json:"clientName"`
	Engine     string    `json:"engine"`
	Seen       time.Time `json:"seen"` // the last time
}

type virusView struct {
	Action      string          `json:"action"`
	Definitions definitionsView `json:"definitions"`
}

// foundDismissed is a file that the administrator trusts.
const foundDismissed = "dismissed"

const maxFound = 2000

func (s *State) finding(id string) *FoundFile {
	for _, f := range s.Findings {
		if f.ID == id {
			return f
		}
	}
	return nil
}

func (f *FoundFile) trusted() bool {
	return f.State == foundDismissed || f.State == proto.FoundRestored
}

// addFindings merges what a scan found, and returns what needs attention.
func (s *State) addFindings(c *Client, engine string, l []proto.Finding) (out []*FoundFile) {
	for _, n := range l {
		i := slices.IndexFunc(s.Findings, func(f *FoundFile) bool {
			return f.Client == c.ID && f.Engine == engine && f.Volume == n.Volume && f.Path == n.Path && f.SHA256 == n.SHA256 && (f.State == proto.FoundOpen || f.trusted())
		})
		if i >= 0 && s.Findings[i].trusted() {
			continue
		}
		f := &FoundFile{Finding: n, ID: "f" + randomHex(6), Client: c.ID, ClientName: c.Name, Engine: engine, Seen: time.Now()}
		if i >= 0 {
			f.ID, f.Time = s.Findings[i].ID, s.Findings[i].Time
			s.Findings[i] = f
		} else {
			s.Findings = append(s.Findings, f)
		}
		out = append(out, f)
	}
	// The oldest that are done go first.
	for i := 0; len(s.Findings) > maxFound && i < len(s.Findings); {
		if f := s.Findings[i]; f.State == proto.FoundDeleted || len(s.Findings) > 2*maxFound {
			s.Findings = slices.Delete(s.Findings, i, i+1)
		} else {
			i++
		}
	}
	return out
}

func (s *State) virusAction() string {
	if s.VirusAction == "" {
		return proto.ScanReport
	}
	return s.VirusAction
}

// ---- in a run ----

// scanClient scans the drives of a client that is in our Linux now.
func (s *Server) scanClient(ctx context.Context, x *Schedule, i *RunItem, save func()) error {
	if i.Job == "" {
		if err := s.needDefinitions(ctx); err != nil {
			return err
		}
		st := s.store.Get()
		c := st.client(i.Client)
		if c == nil {
			return errors.New("the client was deleted")
		}
		in := proto.StartScan{ID: randomHex(8), Thorough: x.Thorough, Action: st.virusAction(), Keys: st.recoveryKeys(c), Allow: []string{}, Drives: x.OnlyDrives}
		for _, f := range st.Findings {
			if f.trusted() && f.SHA256 != "" && !slices.Contains(in.Allow, f.SHA256) {
				in.Allow = append(in.Allow, f.SHA256)
			}
		}
		free := s.busy(i.Client)
		if len(x.OnlyDrives) > 0 {
			free = s.drivesBusy(i.Client, x.OnlyDrives)
		}
		if free != nil {
			return free
		}
		rec := &JobRecord{JobStatus: proto.JobStatus{ID: in.ID, Kind: proto.JobScan, Drives: x.OnlyDrives}, Thorough: x.Thorough}
		if err := s.startJob(ctx, i.Client, proto.CmdScan, "Virus scan", in, rec); err != nil {
			return err
		}
		i.Job = in.ID
		save()
	}
	rec, err := s.awaitJob(ctx, i.Client, proto.JobScan, i.Job)
	if rec != nil && rec.Scan != nil {
		i.Notes = rec.Scan.Notes
		i.Detail = fmt.Sprintf("%d files scanned", rec.Scan.Files)
		if rec.Scan.Definitions != "" {
			i.Detail += ", definitions of " + rec.Scan.Definitions
		}
		s.keepFindings(ctx, i, EngineClam, rec.Scan.Findings, rec.Scan.More)
	}
	return err
}

func (s *Server) keepFindings(ctx context.Context, i *RunItem, engine string, l []proto.Finding, more int) {
	var got []*FoundFile
	s.store.Update(func(st *State) error {
		if c := st.client(i.Client); c != nil {
			got = st.addFindings(c, engine, l)
		}
		return nil
	})
	i.Found = nil
	for _, f := range got {
		i.Found = append(i.Found, f.ID)
	}
	if more > 0 {
		i.Notes = append(i.Notes, fmt.Sprintf("%d more infected files were found, but only the first ones are listed", more))
	}
	if len(got) > 0 {
		s.events.add(ctx, i.Client, "Virus scan", fmt.Errorf("%d infected files were found", len(got)+more))
	}
}

// defenderClient lets Microsoft Defender scan a running Windows.
func (s *Server) defenderClient(ctx context.Context, x *Schedule, i *RunItem, save func()) error {
	if i.Job == "" {
		kind := "defender-quick"
		if x.Thorough {
			kind = "defender-full"
		}
		at := s.scanned(i.Client)
		rec := &WinRecord{Name: "Microsoft Defender scan", Job: proto.WinJob{Kind: proto.WinCommand, Builtin: kind, Minutes: 24 * 60}}
		err := s.store.Update(func(st *State) error {
			if st.client(i.Client) == nil {
				return errors.New("the client was deleted")
			}
			w := st.win(at)
			if w == nil || w.Token == "" || w.Linux {
				return errors.New("this client has no Windows agent")
			}
			w.add(rec)
			return nil
		})
		if err != nil {
			return err
		}
		i.Job = rec.Job.ID
		save()
		s.beginWinJob(ctx, at, rec)
		go s.pumpWindows(at)
	}
	lost, asked := time.Now(), false
	var out *WinRecord
	err := s.wait(context.WithoutCancel(ctx), 26*time.Hour, errors.New("Microsoft Defender did not finish within a day"), func() (bool, error) {
		if s.ctx.Err() != nil {
			return false, errRunCanceled
		}
		c := s.store.Get().client(i.Client)
		if c == nil {
			return false, errors.New("the client was deleted")
		}
		var at sysID
		if at, out = c.winJob(i.Job); out == nil {
			return false, errors.New("the job is gone")
		}
		if !out.open() {
			return true, nil
		}
		if ctx.Err() != nil && !asked {
			asked = true
			s.cancelWinJob(s.ctx, i.Client, i.Job)
		}
		if s.win.get(at) != nil {
			lost = time.Now()
		} else if time.Since(lost) > lostLimit {
			s.cancelWinJob(s.ctx, i.Client, i.Job)
			return false, errors.New("the PC stopped answering")
		}
		return false, nil
	})
	if err != nil {
		return err
	}
	found, note := defenderFindings(out.Status.Output)
	if note != "" {
		i.Notes = []string{note}
	}
	s.keepFindings(ctx, i, EngineDefender, found, 0)
	switch out.Status.State {
	case proto.JobCanceled:
		return errRunCanceled
	case proto.JobFailed:
		if note != "" {
			return errors.New(note)
		}
		return errors.New(out.Status.Error)
	}
	return nil
}

// scanned is the system that Microsoft Defender scans on a client: the Windows
// that runs on it or in one of its VMs now, or else the first that it has.
func (s *Server) scanned(client int) sysID {
	c := s.store.Get().client(client)
	if c == nil {
		return pcOf(client)
	}
	var l []sysID
	for _, id := range c.systems() {
		if w := c.win(id.VM); w.Token != "" && !w.Linux {
			if s.win.get(id) != nil {
				return id
			}
			l = append(l, id)
		}
	}
	return append(l, pcOf(client))[0]
}

// wakeWindows turns a client on for a scan by Defender, if it is off.
func (s *Server) wakeWindows(ctx context.Context, id int, v *Visit, save func(), o visitOptions) error {
	if s.win.get(s.scanned(id)) != nil {
		return nil
	}
	if s.hub.get(id) == nil && o.wake {
		c := s.store.Get().client(id)
		if c == nil {
			return errors.New("the client was deleted")
		}
		if _, err := s.wake(ctx, c); err != nil {
			return fmt.Errorf("the client could not be turned on: %w", err)
		}
		v.Woke = true
		save()
		o.note("Turning the client on")
		if s.wait(ctx, wakeLimit, errOffline, func() (bool, error) { return s.windowsOnline(id) || s.hub.get(id) != nil, nil }) != nil && s.hub.get(id) == nil && !s.windowsOnline(id) {
			v.Woke = false
			save()
		}
	}
	if s.win.get(s.scanned(id)) == nil {
		return errors.New("Windows is not running on this client, or its agent is not connected. Microsoft Defender can only scan a running Windows")
	}
	return nil
}

const defenderScript = `$ErrorActionPreference = 'Stop'
function Say($x) { Write-Output ('[orch-note] ' + $x) }
try { $s = Get-MpComputerStatus } catch { Say 'Microsoft Defender is not available on this PC'; exit 1 }
if (-not $s.AntivirusEnabled) { Say 'Microsoft Defender is turned off on this PC, perhaps because another virus scanner is installed'; exit 1 }
try { Update-MpSignature } catch { Say 'Microsoft Defender could not update its definitions, so it used older ones' }
$begin = Get-Date
try { Start-MpScan -ScanType @TYPE@ } catch { Say ('Microsoft Defender could not scan: ' + $_.Exception.Message); exit 1 }
Start-Sleep -Seconds 10
$names = @{}
foreach ($t in @(Get-MpThreat)) { $names[[string]$t.ThreatID] = $t.ThreatName }
foreach ($d in @(Get-MpThreatDetection | Where-Object { $_.InitialDetectionTime -ge $begin -or $_.LastThreatStatusChangeTime -ge $begin })) {
  foreach ($r in @($d.Resources)) {
    Write-Output ('[orch-threat] ' + (ConvertTo-Json -Compress @{ name = [string]$names[[string]$d.ThreatID]; id = [string]$d.ThreatID; status = [int]$d.ThreatStatusID; resource = [string]$r }))
  }
}
`

func defenderBuiltin(id string) string {
	switch id {
	case "defender-quick":
		return strings.Replace(defenderScript, "@TYPE@", "QuickScan", 1)
	case "defender-full":
		return strings.Replace(defenderScript, "@TYPE@", "FullScan", 1)
	}
	return ""
}

var defenderFileRE = regexp.MustCompile(`(?i)^(?:file|containerfile):_?([a-z]:)\\(.+)$`)

func defenderFindings(out string) (l []proto.Finding, note string) {
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		if x, ok := strings.CutPrefix(line, "[orch-note] "); ok {
			note = x
		}
		x, ok := strings.CutPrefix(line, "[orch-threat] ")
		if !ok {
			continue
		}
		var t struct {
			Name, ID, Resource string
			Status             int
		}
		if json.Unmarshal([]byte(x), &t) != nil {
			continue
		}
		f := proto.Finding{Path: t.Resource, Virus: t.Name, State: proto.FoundOpen, Time: time.Now()}
		if f.Virus == "" {
			f.Virus = "Threat " + t.ID
		}
		if m := defenderFileRE.FindStringSubmatch(t.Resource); m != nil {
			f.Volume, f.VolumeName, f.Path = m[1], m[1], strings.ReplaceAll(m[2], `\`, "/")
		}
		switch t.Status {
		case 2, 4:
			f.State = proto.FoundDeleted
		case 3:
			f.State = proto.FoundQuarantined
		case 5:
			continue // somebody allowed it on the PC
		case 6:
			f.Detail = "Microsoft Defender blocked it"
		default:
			f.Detail = "Microsoft Defender has not removed it. Open Windows Security on the PC"
		}
		l = append(l, f)
	}
	return l, note
}

// actItem does something with one finding, on a client that is in our Linux now.
func (s *Server) actItem(ctx context.Context, x *Schedule, i *RunItem) error {
	st := s.store.Get()
	f, c := st.finding(i.Finding), st.client(i.Client)
	conn := s.hub.get(i.Client)
	switch {
	case f == nil || c == nil:
		return errors.New("the finding is gone")
	case conn == nil:
		return errOffline
	}
	tctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	b, err := conn.ask(tctx, proto.CmdScanAct, proto.ScanAct{Finding: f.Finding, Action: x.Act, Keys: st.recoveryKeys(c)})
	var got proto.Finding
	if err == nil {
		err = json.Unmarshal(b, &got)
	}
	s.events.add(ctx, i.Client, actNames[x.Act]+": "+f.Path, err)
	if err != nil {
		return err
	}
	return s.store.Update(func(st *State) error {
		if f := st.finding(i.Finding); f != nil {
			f.State, f.Quarantine, f.Detail = got.State, got.Quarantine, got.Detail
		}
		return nil
	})
}

var actNames = map[string]string{proto.ScanQuarantine: "Put into quarantine", proto.ScanDelete: "Delete infected file", proto.ScanRestore: "Restore from quarantine", proto.ScanPurge: "Delete from quarantine"}

func (s *State) scanReport(r *Run) string {
	var b strings.Builder
	files := 0
	for _, i := range r.Items {
		for _, id := range i.Found {
			f := s.finding(id)
			if f == nil {
				continue
			}
			files++
			state := map[string]string{proto.FoundOpen: "still there", proto.FoundQuarantined: "in quarantine", proto.FoundDeleted: "deleted"}[f.State]
			fmt.Fprintf(&b, "\n%d (%s), %s: %s\n  %s, %s", f.Client, f.ClientName, f.VolumeName, f.Path, f.Virus, state)
			if f.Detail != "" {
				fmt.Fprintf(&b, " (%s)", f.Detail)
			}
		}
		if i.State == proto.JobFailed {
			fmt.Fprintf(&b, "\n%d (%s) could not be scanned: %s", i.Client, i.ClientName, i.Error)
		}
	}
	if b.Len() == 0 {
		return ""
	}
	head := "No infected file was found, but not every client could be scanned."
	if files > 0 {
		head = fmt.Sprintf("%d infected files were found. See Virus scan in the web interface.", files)
	}
	return head + "\n" + b.String() + "\n"
}

// ---- web interface ----

// startScan scans clients once. The result is in the run, in Client.Scan, and in State.Findings.
func (s *Server) startScan(ctx context.Context, x Schedule) (string, error) {
	x.ID, x.Name, x.Kind, x.When, x.Parallel = "", "Virus scan", SchedScan, When{}, max(1, x.Parallel)
	if err := x.validateScan(s.store.Get()); err != nil {
		return "", err
	}
	return s.runOnce(ctx, &x, nil)
}

func (s *Server) scanRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	done := func(w http.ResponseWriter, id string, err error) {
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]string{"id": id})
	}
	mux.HandleFunc("POST /api/scan", func(w http.ResponseWriter, r *http.Request) {
		var x Schedule
		if readJSON(w, r, &x) {
			id, err := s.startScan(r.Context(), x)
			done(w, id, err)
		}
	})
	mux.HandleFunc("PUT /api/virus", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Action string }
		if !readJSON(w, r, &in) {
			return
		}
		if s.save(w, func(st *State) error {
			if !slices.Contains([]string{proto.ScanReport, proto.ScanQuarantine, proto.ScanDelete}, in.Action) {
				return errors.New("choose what to do")
			}
			st.VirusAction = in.Action
			return nil
		}) {
			s.events.add(r.Context(), 0, "When a virus is found: "+in.Action, nil)
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("POST /api/findings", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			IDs    []string
			Action string
		}
		if !readJSON(w, r, &in) {
			return
		}
		id, err := s.actOnFindings(r.Context(), in.IDs, in.Action)
		done(w, id, err)
	})
	mux.HandleFunc("POST /api/clamav/update", func(w http.ResponseWriter, r *http.Request) {
		go s.updateDefinitions(s.ctx)
		writeJSON(w, ok)
	})
	mux.HandleFunc("PUT /api/clamav/{name}", s.uploadDefinitions)
}

func (s *Server) actOnFindings(ctx context.Context, ids []string, action string) (string, error) {
	if len(ids) == 0 || len(ids) > maxFound {
		return "", errors.New("choose at least one finding")
	}
	from := map[string][]string{proto.ScanQuarantine: {proto.FoundOpen, foundDismissed, proto.FoundRestored}, proto.ScanDelete: {proto.FoundOpen, foundDismissed, proto.FoundRestored},
		proto.ScanRestore: {proto.FoundQuarantined}, proto.ScanPurge: {proto.FoundQuarantined}, "dismiss": {proto.FoundOpen}, "reopen": {foundDismissed, proto.FoundRestored}}[action]
	if from == nil {
		return "", errors.New("unknown action")
	}
	check := func(st *State) ([]*FoundFile, error) {
		var l []*FoundFile
		for _, id := range ids {
			f := st.finding(id)
			if f == nil || !slices.Contains(from, f.State) {
				return nil, errors.New("this is not possible any more. Look at the list again")
			}
			l = append(l, f)
		}
		return l, nil
	}
	if action == "dismiss" || action == "reopen" {
		err := s.store.Update(func(st *State) error {
			l, err := check(st)
			for _, f := range l {
				f.State = map[string]string{"dismiss": foundDismissed, "reopen": proto.FoundOpen}[action]
			}
			return err
		})
		s.changed()
		return "", err
	}
	l, err := check(s.store.Get())
	if err != nil {
		return "", err
	}
	x := &Schedule{Name: actNames[action], Kind: schedAct, Act: action, Wake: true, SignedHours: 6, Parallel: 10}
	for _, f := range l {
		if f.Engine != EngineClam {
			return "", errors.New("Microsoft Defender takes care of its own findings. Use Windows Security on the PC")
		}
		if s.store.Get().client(f.Client) == nil {
			return "", fmt.Errorf("the client %s was deleted", f.ClientName)
		}
		x.Targets.Clients = append(x.Targets.Clients, f.Client)
	}
	slices.Sort(x.Targets.Clients)
	x.Targets.Clients = slices.Compact(x.Targets.Clients)
	return s.runOnce(ctx, x, l)
}
