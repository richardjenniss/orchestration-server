package winagent

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// The Windows Update Agent is only reachable through COM, which PowerShell
// speaks. The script reports every step as a line of JSON.
//
//go:embed updates.ps1
var updateScript string

type updateEvent struct {
	Event   string `json:"event"` // found, state, restart or error
	ID      string `json:"id"`
	Title   string `json:"title"`
	Bytes   uint64 `json:"bytes"`
	State   string `json:"state"`
	Step    string `json:"step"`
	Detail  string `json:"detail"`
	Code    int64  `json:"code"`
	Restart bool   `json:"restart"`
}

// updateCriteria are searches for the Windows Update Agent. "or" only works
// at the top level there.
func updateCriteria(o proto.WinUpdateOptions) string {
	const base = "IsInstalled=0 and IsHidden=0 and "
	if o.OnlyDrivers {
		return base + "Type='Driver'"
	}
	l := []string{base + "Type='Software' and BrowseOnly=0"}
	if o.Optional {
		l = append(l, base+"Type='Software' and BrowseOnly=1")
	}
	if o.Drivers {
		l = append(l, base+"Type='Driver'")
	}
	return "(" + strings.Join(l, ") or (") + ")"
}

var updateErrors = map[uint32]string{
	0x8024402C: "Windows Update can't be reached. Check that this PC reaches the internet",
	0x80072EE7: "Windows Update can't be reached. Check that this PC reaches the internet",
	0x80072EE2: "Windows Update did not answer in time. Check that this PC reaches the internet",
	0x80072EFD: "Windows Update can't be reached. Check that this PC reaches the internet",
	0x80072EFE: "The connection to Windows Update was lost",
	0x80072F8F: "The clock of this PC is wrong, so it can't connect to Windows Update securely",
	0x80240438: "Windows Update can't be reached. Check that this PC reaches the internet",
	0x8024001E: "The Windows Update service was stopped",
	0x80240016: "Another installation is running, or the PC must restart first",
	0x80070422: "The Windows Update service is turned off on this PC",
	0x80070643: "The installer of this update failed",
	0x80070070: "The drive of this PC is full",
	0x8024002E: "Windows Update is turned off by a policy on this PC",
}

func updateError(code int64, text string) string {
	c := uint32(code)
	if s := updateErrors[c]; s != "" {
		return s
	}
	if text = strings.TrimSpace(text); text != "" && c == 0 {
		return text
	}
	return fmt.Sprintf("Windows reported error 0x%08X", c)
}

func (r *jobRunner) updates(ctx context.Context, j proto.WinJob) error {
	o := proto.WinUpdateOptions{Restart: proto.RestartWait}
	if j.Updates != nil {
		o = *j.Updates
	}
	if m, ok := r.m.(packager); ok {
		return m.updates(ctx, r, o)
	}
	r.set(false, func(s *proto.WinJobStatus) { s.Step = "Looking for updates" })
	env := []string{"ORCH_CRITERIA=" + updateCriteria(o)}
	if o.CheckOnly {
		env = append(env, "ORCH_CHECK=1")
	}
	restart, problem, rest := false, "", &tail{max: itemOutput}
	code, err := r.powershell(ctx, env, updateScript, func(l string) {
		raw, ok := strings.CutPrefix(strings.TrimSpace(l), "@@")
		var e updateEvent
		if !ok || json.Unmarshal([]byte(raw), &e) != nil {
			if strings.TrimSpace(l) != "" {
				rest.add(l)
			}
			return
		}
		switch e.Event {
		case "found":
			r.set(false, func(s *proto.WinJobStatus) {
				st := proto.JobWaiting
				if o.CheckOnly {
					st = proto.JobSkipped
				}
				s.Items = append(s.Items, proto.WinItem{ID: e.ID, Name: e.Title, State: st, Bytes: e.Bytes})
			})
		case "state":
			r.set(true, func(s *proto.WinJobStatus) {
				for i := range s.Items {
					x := &s.Items[i]
					if x.ID != e.ID {
						continue
					}
					x.State, x.Detail = e.State, e.Detail
					if e.State == proto.JobFailed {
						x.Detail = updateError(e.Code, e.Detail)
					}
					if e.Step != "" {
						s.Step = fmt.Sprintf("%s update %d of %d", e.Step, i+1, len(s.Items))
					}
				}
			})
		case "restart":
			restart = e.Restart
		case "error":
			problem = updateError(e.Code, e.Detail)
		}
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	if restart && !o.CheckOnly {
		// This comes before the job ends, so that the outcome includes it.
		how, err := r.restartAfterUpdates(o)
		if err != nil {
			problem = "the restart could not be arranged: " + err.Error()
		}
		r.set(false, func(s *proto.WinJobStatus) { s.Restart = how })
	}
	if problem != "" {
		return errors.New(problem)
	}
	if code != 0 {
		return fmt.Errorf("the search for updates failed. %s", strings.TrimSpace(rest.String()))
	}
	st, failed := r.status(), 0
	for _, x := range st.Items {
		if x.State == proto.JobFailed {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d updates were not installed", failed, len(st.Items))
	}
	return nil
}

func (r *jobRunner) restartAfterUpdates(o proto.WinUpdateOptions) (string, error) {
	delay, how := time.Minute, proto.RestartStarted
	switch o.Restart {
	case proto.RestartAuto:
		if len(r.m.status().Users) > 0 {
			return proto.RestartNeeded, nil
		}
	case proto.RestartAlways:
	case proto.RestartAt:
		t, err := untilTime(time.Now(), o.At)
		if err != nil {
			return proto.RestartNeeded, err
		}
		delay, how = t, proto.RestartScheduled
	default:
		return proto.RestartNeeded, nil
	}
	if err := r.m.power(r.trace.With(context.Background(), "job:"+r.status().ID, nil), true, delay, "Updates or programs were installed, and this PC restarts to finish them."); err != nil {
		return proto.RestartNeeded, err
	}
	return how, nil
}

// untilTime is how long it takes until the clock shows a time such as 03:00.
func untilTime(now time.Time, at string) (time.Duration, error) {
	t, err := time.Parse("15:04", at)
	if err != nil {
		return 0, errors.New("the time of the restart is not valid")
	}
	next := time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, now.Location())
	if next.Before(now.Add(time.Minute)) {
		next = time.Date(now.Year(), now.Month(), now.Day()+1, t.Hour(), t.Minute(), 0, 0, now.Location())
	}
	return next.Sub(now), nil
}
