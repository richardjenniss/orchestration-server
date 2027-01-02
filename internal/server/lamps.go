package server

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// The lamps in the top bar: does the internet work, DNS, saving the settings
// and the storage. Yellow is for what has just failed, or has failed not long
// ago, so that a short fault is seen and a lasting one stands out.

const (
	lampGrey   = "grey" // not set up, or not checked yet
	lampGreen  = "green"
	lampYellow = "yellow"
	lampRed    = "red"
)

// Lamp is one of them as the web interface shows it.
type Lamp struct {
	Color string    `json:"color"`
	Text  string    `json:"text"`
	Since time.Time `json:"since,omitzero"` // of the fault
	Link  string    `json:"link"`
}

// LampRules say when the colors change.
type LampRules struct {
	RedAfter   int `json:"redAfter"`   // minutes that a fault lasts
	GreenAfter int `json:"greenAfter"` // minutes without a fault
	Full       int `json:"full"`       // percent of a storage that make it yellow
	TooFull    int `json:"tooFull"`    // and red
}

var defaultLampRules = LampRules{RedAfter: 5, GreenAfter: 10, Full: 85, TooFull: 95}

func (r LampRules) validate() error {
	switch {
	case r.RedAfter < 1 || r.RedAfter > 1440 || r.GreenAfter < 1 || r.GreenAfter > 1440:
		return errors.New("the times must be between 1 and 1440 minutes")
	case r.Full < 50 || r.TooFull > 100 || r.Full >= r.TooFull:
		return errors.New("a storage must turn yellow at 50 percent or more, and red later than yellow")
	}
	return nil
}

func (s *State) lampRules() LampRules {
	if s.LampRules == nil {
		return defaultLampRules
	}
	return *s.LampRules
}

// What a check found.
type finding int

const (
	foundNothing finding = iota // no result yet
	foundOff
	foundGood
	foundWarning // yellow right away
	foundFault   // yellow, and red when it lasts
	foundFailure // red right away
)

// lampMemory is what has to be known of the past.
type lampMemory struct {
	lamp   Lamp
	worked bool      // since the start of the server
	began  time.Time // the fault that goes on
	last   time.Time // when there was a fault
	was    string    // what it was
}

func (m *lampMemory) set(f finding, text, link string, rules LampRules, now time.Time) Lamp {
	l := Lamp{Text: text, Link: link}
	switch f {
	case foundNothing:
		if m.lamp.Color != "" {
			return m.lamp
		}
		l.Color = lampGrey
		return l // a first result has nothing to remember
	case foundOff:
		*m = lampMemory{}
		l.Color = lampGrey
	case foundGood, foundWarning:
		m.worked, m.began = true, time.Time{}
		switch {
		case f == foundWarning:
			l.Color = lampYellow
			if l.Since = now; m.lamp.Color == lampYellow && m.lamp.Text == text {
				l.Since = m.lamp.Since
			}
		case !m.last.IsZero() && now.Sub(m.last) < time.Duration(rules.GreenAfter)*time.Minute:
			l.Color, l.Since, l.Text = lampYellow, m.last, "Works again, but not for long yet. The last fault: "+m.was
		default:
			l.Color = lampGreen
		}
	case foundFault, foundFailure:
		if m.began.IsZero() {
			m.began = now
		}
		m.last, m.was = now, text
		l.Color, l.Since = lampYellow, m.began
		if f == foundFailure || !m.worked || now.Sub(m.began) >= time.Duration(rules.RedAfter)*time.Minute {
			l.Color = lampRed
		}
	}
	m.lamp = l
	return l
}

type lampState struct {
	mu sync.Mutex
	m  map[string]*lampMemory
}

// lamps checks everything that needs no waiting, and returns all four.
func (s *Server) lamps() map[string]Lamp {
	st, now := s.store.Get(), time.Now()
	rules := st.lampRules()
	reach := s.reachView(st.Settings)
	s.lampState.mu.Lock()
	defer s.lampState.mu.Unlock()
	if s.lampState.m == nil {
		s.lampState.m = map[string]*lampMemory{}
	}
	out := map[string]Lamp{}
	set := func(name string, f finding, text, link string) {
		m := s.lampState.m[name]
		if m == nil {
			m = &lampMemory{}
			s.lampState.m[name] = m
		}
		out[name] = m.set(f, text, link, rules, now)
	}
	f, text := reachFinding(reach.Internet)
	set("internet", f, text, "#server/network")
	f, text = reachFinding(reach.DNS)
	if f == foundGood {
		for _, x := range reach.Servers {
			if x.State == reachBad {
				f, text = foundWarning, "Works, but not through "+x.Address
			}
		}
	}
	set("dns", f, text, "#server/network")
	f, text = s.savingFinding(rules)
	set("saving", f, text, "#server/summary")
	f, text, link := s.storageFinding(st, rules)
	set("storage", f, text, link)
	f, text = s.powerFinding(st)
	set("power", f, text, "#server/power")
	return out
}

func reachFinding(x reachItem) (finding, string) {
	return map[string]finding{reachOff: foundOff, reachOK: foundGood, reachBad: foundFault}[x.State], x.Text
}

func (s *Server) savingFinding(rules LampRules) (finding, string) {
	dir := s.cfg.DataDir
	if sysfs("/run/orch-save") == "none" {
		return foundFailure, notSavedText(sysfs("/run/orch-save-why"))
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		return foundFailure, "The drive with the settings can't be reached"
	}
	if fs.Flags&unix.ST_RDONLY != 0 {
		return foundFailure, "The drive with the settings can only be read now, so changes are lost at the next restart"
	}
	if err := s.store.writable(); err != nil {
		if errors.Is(err, syscall.ENOSPC) {
			return foundFailure, "The drive with the settings is full, so nothing can be saved"
		}
		return foundFailure, "The settings can't be saved: " + err.Error()
	}
	if total, free := diskSpace(dir); total > 0 {
		if p := usedPercent(total, free); p > float64(rules.Full) {
			return foundWarning, fmt.Sprintf("The settings are saved, but their drive is %.0f%% full", p)
		}
	}
	return foundGood, "The settings are saved"
}

// notSavedText takes the reason that orch-setup found.
func notSavedText(why string) string {
	if why != "" {
		why = " (" + why + ")"
	}
	return "The settings are not saved, because this server started from a drive that can't be written to" + why + ". A restart forgets everything"
}

func usedPercent(total, free uint64) float64 {
	if total == 0 {
		return 0
	}
	return 100 * float64(total-min(free, total)) / float64(total)
}

// writable tells whether the last save worked. After a failure it tries again.
func (s *Store) writable() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed == nil {
		return nil
	}
	p := s.path + ".try"
	err := writeAtomic(p, []byte("{}"), 0o600)
	os.Remove(p)
	s.failed = err
	return err
}

// storageFinding looks at the drives of this server and at the storages,
// including network shares. The worst of them counts.
func (s *Server) storageFinding(st *State, rules LampRules) (finding, string, string) {
	const page = "#server/storage"
	worst, link := foundOff, page
	var texts []string
	add := func(f finding, text, to string) {
		switch {
		case f > worst:
			worst, link, texts = f, to, nil
		case f < worst:
			return
		}
		if text != "" {
			texts = append(texts, text)
		}
	}
	room := func(name string, percent float64) {
		switch {
		case percent > float64(rules.TooFull):
			add(foundFailure, fmt.Sprintf("%s is %.0f%% full", name, percent), page)
		case percent > float64(rules.Full):
			add(foundWarning, fmt.Sprintf("%s is %.0f%% full", name, percent), page)
		default:
			add(foundGood, "", page)
		}
	}
	waiting := false
	for _, x := range st.Storages {
		l := s.storage.Live(x.ID)
		switch {
		case l.Online:
			room(x.Name, usedPercent(l.Total, l.Free))
		case l.Error == "":
			waiting = true
		case x.Kind == "usb":
			add(foundFailure, x.Name+" is not there: "+l.Error, page)
		default:
			add(foundFault, x.Name+" can't be reached: "+l.Error, page)
		}
	}
	for _, p := range st.Pools {
		l := s.poolLive(p.ID)
		switch {
		case l.Online:
			room(p.Name, max(l.Percent, l.Meta))
		case l.Error == "":
			waiting = true
		default:
			add(foundFailure, p.Name+" is not there: "+l.Error, page)
		}
	}
	if h := st.HostHealth; h != nil {
		for _, d := range h.Drives {
			switch {
			case d.Failed != "":
				add(foundFailure, "Drive "+d.Name+": "+d.Failed, "#server/health")
			case d.Temp >= 70:
				add(foundWarning, fmt.Sprintf("Drive %s has %d °C", d.Name, d.Temp), "#server/health")
			case d.Known:
				add(foundGood, "", page)
			}
		}
	}
	switch {
	case waiting && worst <= foundGood:
		return foundNothing, "Checking...", page
	case worst == foundOff:
		return foundOff, "No storage is set up", page
	case worst == foundGood:
		return foundGood, "All drives and storages work", page
	}
	return worst, strings.Join(texts, ". "), link
}

// watchLamps keeps them up to date while nobody looks, because their color
// depends on the past.
func (s *Server) watchLamps() {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			s.lamps()
		}
	}
}

func (s *Server) lampRoutes(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/lamp-rules", func(w http.ResponseWriter, r *http.Request) {
		var in LampRules
		if !readJSON(w, r, &in) {
			return
		}
		if err := in.validate(); err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		if s.save(w, func(st *State) error { st.LampRules = &in; return nil }) {
			s.events.add(r.Context(), 0, "Rules for the status lamps saved", nil)
			writeJSON(w, map[string]bool{"ok": true})
		}
	})
}
