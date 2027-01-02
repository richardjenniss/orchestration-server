package server

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/netscan"
)

// Values that are read over SNMP every minute: sensors on a network card of a UPS, the
// inside of a switch, or any other number that a device has.

// Probe is a device and what is read from it.
type Probe struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Room   string `json:"room"`
	Device string `json:"device,omitempty"` // a NetDevice, whose sign-in is used
	// SNMP is for one that is not in that list.
	SNMP   *netscan.Access `json:"snmp,omitempty"`
	Values []ProbeValue    `json:"values"`
}

// ProbeValue is a number times Scale plus Offset.
type ProbeValue struct {
	OID    string  `json:"oid"`
	Name   string  `json:"name"` // empty when the device has only one
	What   string  `json:"what"`
	Unit   string  `json:"unit"`
	Scale  float64 `json:"scale"`
	Offset float64 `json:"offset"`
}

const (
	maxProbes    = 100
	probeEvery   = time.Minute
	probeMissing = 5 * time.Minute
)

var (
	oidRE  = regexp.MustCompile(`^\.?[0-2](\.[0-9]{1,10}){2,60}$`)
	whatRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,40}$`)
)

func (p *Probe) source() string { return "probe:" + p.ID }

func (s *State) checkProbe(p *Probe) error {
	p.Name, p.Room = strings.TrimSpace(p.Name), strings.TrimSpace(p.Room)
	switch {
	case p.Name == "" || len(p.Name) > 100:
		return errors.New("enter a name for the device")
	case len(p.Room) > 100:
		return errors.New("the name of the room is too long")
	case len(p.Values) == 0:
		return errors.New("choose at least one value")
	case len(p.Values) > 50:
		return errors.New("up to 50 values of a device are possible")
	}
	if p.Device != "" {
		if p.SNMP = nil; s.netDevice(p.Device) == nil {
			return errors.New("the device is not in the list of network devices anymore")
		}
	} else if p.SNMP == nil {
		return errors.New("enter how to reach the device")
	} else if err := p.SNMP.Validate(); err != nil {
		return err
	}
	seen := map[string]bool{}
	for i := range p.Values {
		v := &p.Values[i]
		v.Name, v.Unit, v.OID = strings.TrimSpace(v.Name), strings.TrimSpace(v.Unit), strings.TrimPrefix(strings.TrimSpace(v.OID), ".")
		if !oidRE.MatchString(v.OID) {
			return fmt.Errorf("%q is not an SNMP number (OID), such as 1.3.6.1.2.1.1.3.0", v.OID)
		}
		if seen[v.OID] {
			return fmt.Errorf("the value %s is in the list twice", v.OID)
		}
		seen[v.OID] = true
		if !whatRE.MatchString(v.What) || len(v.Name) > 100 || len(v.Unit) > 20 {
			return errors.New("the description of a value is not valid")
		}
		if v.Scale == 0 {
			v.Scale = 1
		}
		if math.IsNaN(v.Scale+v.Offset) || math.IsInf(v.Scale+v.Offset, 0) {
			return errors.New("the factor of a value is not valid")
		}
	}
	return nil
}

// checkProbes is for a backup. A device that is gone is no reason to refuse it.
func (s *State) checkProbes() error {
	s.Probes = slices.DeleteFunc(s.Probes, func(p *Probe) bool { return p != nil && p.Device != "" && s.netDevice(p.Device) == nil })
	if len(s.Probes) > maxProbes {
		return fmt.Errorf("up to %d devices with measured values are possible", maxProbes)
	}
	for _, p := range s.Probes {
		if p == nil || !upsRE.MatchString(p.ID) {
			return errors.New("its list of SNMP sensors is damaged")
		}
		if err := s.checkProbe(p); err != nil {
			return err
		}
	}
	return nil
}

func (s *State) probe(id string) *Probe {
	for _, p := range s.Probes {
		if p.ID == id {
			return p
		}
	}
	return nil
}

func (s *State) probeAccess(p *Probe) *netscan.Access {
	if d := s.netDevice(p.Device); p.Device != "" && d != nil {
		return &d.Access
	}
	return p.SNMP
}

func withoutProbeSecrets(l []*Probe) []*Probe {
	out := make([]*Probe, 0, len(l))
	for _, x := range l {
		y := *x
		y.SNMP = withoutKeys(x.SNMP)
		out = append(out, &y)
	}
	return out
}

type probeLive struct {
	err   string
	good  time.Time
	added time.Time
}

type probeState struct {
	mu sync.Mutex
	m  map[string]*probeLive
}

func (s *Server) watchProbes() {
	t := time.NewTicker(probeEvery)
	defer t.Stop()
	for {
		for _, p := range s.store.Get().Probes {
			go s.readProbe(p.ID)
		}
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
	}
}

// readProbe asks a device once.
func (s *Server) readProbe(id string) {
	st := s.store.Get()
	p := st.probe(id)
	if p == nil {
		return
	}
	a := st.probeAccess(p)
	if a == nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	var oids []string
	for _, v := range p.Values {
		oids = append(oids, v.OID)
	}
	got, err := netscan.Values(ctx, a, oids)
	if s.ctx.Err() != nil || s.store.Get().probe(id) == nil {
		return
	}
	if err == nil && len(got) == 0 {
		err = errors.New("the device has none of these values")
	}
	now := time.Now()
	s.probes.mu.Lock()
	if s.probes.m == nil {
		s.probes.m = map[string]*probeLive{}
	}
	x := s.probes.m[id]
	if x == nil {
		x = &probeLive{added: now}
		s.probes.m[id] = x
	}
	if x.err = errText(err); err == nil {
		x.good = now
	}
	since := latestOf(x.good, x.added)
	s.probes.mu.Unlock()

	key := p.source() + "/silent"
	if err != nil {
		if now.Sub(since) >= probeMissing && s.timeline.lasting(key) == nil {
			text := p.Name + " can't be read over SNMP"
			s.timeline.add(Moment{Key: key, Time: since, Kind: MomentClimate, Level: levelWarn, Text: text, Detail: upperFirst(err.Error()), Room: p.Room, Source: p.source()})
			s.alert(AlertClimate, key, 0, text, upperFirst(err.Error())+".")
		}
		return
	}
	if s.timeline.lasting(key) != nil {
		s.timeline.over(key, now, "")
		s.alertOver(AlertClimate, key)
	}
	for _, v := range p.Values {
		n, ok := got[v.OID]
		if !ok {
			continue
		}
		name := p.Name
		if v.Name != "" {
			name += " (" + v.Name + ")"
		}
		s.measured(Reading{Key: p.source() + "/" + v.OID, Name: name, Room: p.Room, What: v.What, Unit: v.Unit, Value: n*v.Scale + v.Offset, At: now})
	}
}

type probeView struct {
	Probe
	HasCommunity bool   `json:"hasCommunity"`
	HasAuthKey   bool   `json:"hasAuthKey"`
	HasPrivKey   bool   `json:"hasPrivKey"`
	Error        string `json:"error"`
}

func (s *Server) probeViews(st *State) []probeView {
	out := []probeView{}
	s.probes.mu.Lock()
	defer s.probes.mu.Unlock()
	for _, p := range st.Probes {
		v := probeView{Probe: *p}
		if a := p.SNMP; a != nil {
			v.HasCommunity, v.HasAuthKey, v.HasPrivKey = a.Community != "", a.AuthKey != "", a.PrivKey != ""
			v.SNMP = withoutKeys(a)
		}
		if x := s.probes.m[p.ID]; x != nil {
			v.Error = x.err
		}
		out = append(out, v)
	}
	return out
}

func (s *Server) probeRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	put := func(w http.ResponseWriter, r *http.Request) {
		var in Probe
		if !readJSON(w, r, &in) {
			return
		}
		in.ID = r.PathValue("id")
		if !s.save(w, func(st *State) error {
			old := st.probe(in.ID)
			if in.ID != "" && old == nil {
				return errors.New("this device is not in the list anymore")
			}
			if old != nil {
				keepKeys(in.SNMP, old.SNMP)
			}
			if err := st.checkProbe(&in); err != nil {
				return err
			}
			if old != nil {
				*old = in
				return nil
			}
			if len(st.Probes) >= maxProbes {
				return fmt.Errorf("up to %d devices with measured values are possible", maxProbes)
			}
			in.ID = randomHex(4)
			st.Probes = append(st.Probes, &in)
			return nil
		}) {
			return
		}
		// Values that were taken out, or have another name or unit now.
		s.readings.forget("probe:" + in.ID + "/")
		s.events.add(r.Context(), 0, "Measured values of "+in.Name+" saved", nil)
		go s.readProbe(in.ID)
		writeJSON(w, map[string]string{"id": in.ID})
	}
	mux.HandleFunc("POST /api/probes", put)
	mux.HandleFunc("PUT /api/probes/{id}", put)
	mux.HandleFunc("DELETE /api/probes/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, name := r.PathValue("id"), ""
		if !s.save(w, func(st *State) error {
			p := st.probe(id)
			if p == nil {
				return errors.New("this device is not in the list anymore")
			}
			name = p.Name
			st.Probes = slices.DeleteFunc(st.Probes, func(x *Probe) bool { return x.ID == id })
			st.dropLimits("probe:" + id)
			return nil
		}) {
			return
		}
		s.probes.mu.Lock()
		delete(s.probes.m, id)
		s.probes.mu.Unlock()
		s.dropLimits("probe:" + id)
		s.events.add(r.Context(), 0, "Measured values of "+name+" removed", nil)
		writeJSON(w, ok)
	})
	// Look for sensors, or read a single number to try it.
	mux.HandleFunc("POST /api/probes/find", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Probe
			OID string `json:"oid"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		st := s.store.Get()
		if old := st.probe(in.ID); old != nil {
			keepKeys(in.SNMP, old.SNMP)
		}
		a := st.probeAccess(&in.Probe)
		if a == nil {
			httpError(w, http.StatusBadRequest, errors.New("enter how to reach the device"))
			return
		}
		b := *a
		if err := b.Validate(); err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		if in.OID == "" {
			l, err := netscan.Sensors(ctx, &b)
			if err != nil {
				httpError(w, http.StatusBadGateway, err)
				return
			}
			writeJSON(w, map[string]any{"sensors": l})
			return
		}
		oid := strings.TrimPrefix(strings.TrimSpace(in.OID), ".")
		if !oidRE.MatchString(oid) {
			httpError(w, http.StatusBadRequest, errors.New("that is not an SNMP number (OID), such as 1.3.6.1.2.1.1.3.0"))
			return
		}
		got, err := netscan.Values(ctx, &b, []string{oid})
		v, found := got[oid]
		if err == nil && !found {
			err = errors.New("the device has no number there")
		}
		if err != nil {
			httpError(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, map[string]any{"sensors": []netscan.Sensor{{OID: oid, What: "value", Scale: 1, Value: v}}})
	})
}
