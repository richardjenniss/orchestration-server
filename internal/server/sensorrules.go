package server

import (
	"context"
	"errors"
	"fmt"
	"html"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/richardjenniss/orchestration-server/internal/glpi"
	"github.com/richardjenniss/orchestration-server/internal/mqtt"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// What follows when a sensor notices something: a notice through the alerts, a PC that
// is turned on, a sound, a ticket in GLPI, or an MQTT message.

// What a rule waits for.
const (
	OnOn      = "on"   // opened, motion begins, somebody is there
	OnOff     = "off"  // the opposite
	OnStay    = "stay" // on for SensorRule.After minutes
	OnPress   = "press"
	OnBadge   = "badge"   // a known one
	OnUnknown = "unknown" // an unknown badge
)

// SensorRule belongs to a sensor.
type SensorRule struct {
	ID    string `json:"id"`
	On    string `json:"when"`
	After int    `json:"after,omitempty"` // minutes, for OnStay
	// Only between these times, empty for always. Over midnight is possible.
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
	Days []int  `json:"days,omitempty"` // 0 is Sunday, empty for every day. After midnight, the day on which the time began counts
	// Alone: only when nobody is in the room whom a badge or tag has told.
	Alone bool `json:"alone,omitempty"`
	Pause int  `json:"pause"` // minutes until the same rule works again

	Notice bool     `json:"notice"`
	Ticket bool     `json:"ticket,omitempty"`
	Wake   *Targets `json:"wake,omitempty"`
	Sound  *Targets `json:"sound,omitempty"`
	Topic  string   `json:"topic,omitempty"`
	Text   string   `json:"text,omitempty"` // the message for Topic
}

type ruleLive struct {
	fired time.Time // the last time
	stay  time.Time // since when it was on, when OnStay has worked for that
}

// alertOfKind is the kind of alert for each kind of sensor.
var alertOfKind = map[string]string{KindDoor: AlertDoor, KindWindow: AlertDoor, KindMotion: AlertMotion, KindPresence: AlertMotion, KindButton: AlertButton, KindBadge: AlertBadge}

func (s *State) checkRule(x *Sensor, r *SensorRule) error {
	fit := map[string][]string{KindButton: {OnPress}, KindBadge: {OnBadge, OnUnknown}}[x.Kind]
	if lasting(x.Kind) {
		fit = []string{OnOn, OnOff, OnStay}
	}
	if !slices.Contains(fit, r.On) {
		return errors.New("a rule does not fit this kind of sensor")
	}
	if r.ID == "" {
		r.ID = randomHex(4)
	}
	if r.On != OnStay {
		r.After = 0
	} else if r.After < 1 || r.After > 24*60 {
		return errors.New("the minutes of a rule must be between 1 and 1440")
	}
	if (r.From == "") != (r.To == "") || r.From != "" && (!hourRE.MatchString(r.From) || !hourRE.MatchString(r.To) || r.From == r.To) {
		return errors.New("enter when the time of a rule starts and ends")
	}
	slices.Sort(r.Days)
	r.Days = slices.Compact(r.Days)
	if len(r.Days) == 7 {
		r.Days = nil
	}
	if slices.ContainsFunc(r.Days, func(d int) bool { return d < 0 || d > 6 }) {
		return errors.New("the days of a rule are not valid")
	}
	if r.Pause < 0 || r.Pause > 24*60 {
		return errors.New("the pause of a rule must be between 0 and 1440 minutes")
	}
	if r.Alone && x.Room == "" {
		return errors.New("choose the room of the sensor first. Without it, nobody knows who is there")
	}
	for _, t := range []**Targets{&r.Wake, &r.Sound} {
		if *t == nil {
			continue
		}
		// What was deleted since is no reason to refuse the rest.
		(*t).Groups = slices.DeleteFunc((*t).Groups, func(id string) bool { return s.group(id) == nil })
		(*t).Clients = slices.DeleteFunc((*t).Clients, func(id int) bool { return id == hostID || s.client(id) == nil })
		if len((*t).Groups)+len((*t).Clients) == 0 {
			*t = nil
			continue
		}
		if err := s.checkTargets(*t); err != nil {
			return err
		}
	}
	if r.Topic = strings.TrimSpace(r.Topic); r.Topic != "" {
		if err := mqtt.CheckTopic(r.Topic, false); err != nil {
			return err
		}
		if strings.HasPrefix(r.Topic, "$") || strings.HasPrefix(r.Topic, ownBase+"/") {
			return fmt.Errorf("choose another topic. This server itself publishes below %s", ownBase)
		}
	} else {
		r.Text = ""
	}
	if utf8.RuneCountInString(r.Text) > 1000 {
		return errors.New("the message of a rule is too long")
	}
	if !r.Notice && !r.Ticket && r.Wake == nil && r.Sound == nil && r.Topic == "" {
		return errors.New("choose what should happen")
	}
	return nil
}

// now says whether a rule counts at this time.
func (r *SensorRule) now(t time.Time) bool {
	day := t
	if r.From != "" {
		c := t.Format("15:04")
		if r.From < r.To && (c < r.From || c >= r.To) || r.From > r.To && c < r.From && c >= r.To {
			return false
		}
		if r.From > r.To && c < r.To { // the night began yesterday
			day = t.AddDate(0, 0, -1)
		}
	}
	return len(r.Days) == 0 || slices.Contains(r.Days, int(day.Weekday()))
}

// runRules does what the rules of a sensor say about something that has just happened.
func (s *Server) runRules(st *State, x *Sensor, what string, at time.Time) {
	if what == OnOff && (x.Kind == KindDoor || x.Kind == KindWindow) {
		for _, r := range x.Rules { // closed again
			if r.On != OnOff {
				s.alertOver(alertOfKind[x.Kind], x.ID+"/"+r.ID)
			}
		}
	}
	for i := range x.Rules {
		if x.Rules[i].On == what {
			s.fire(st, x, &x.Rules[i], at)
		}
	}
}

// waitingRules are those for a door that stays open, and the like.
func (s *Server) waitingRules(st *State, x *Sensor, now time.Time) {
	for i := range x.Rules {
		r := &x.Rules[i]
		if r.On != OnStay {
			continue
		}
		s.sense.mu.Lock()
		l := s.sense.of(x.ID)
		y := l.rule(r.ID)
		due := l.Known && l.On && l.Error == "" && !y.stay.Equal(l.Since) && now.Sub(l.Since) >= time.Duration(r.After)*time.Minute && r.now(now.In(st.zone()))
		if due {
			y.stay = l.Since
		}
		s.sense.mu.Unlock()
		if due {
			s.fire(st, x, r, now)
		}
	}
}

func (l *sensorLive) rule(id string) *ruleLive {
	if l.rules[id] == nil {
		l.rules[id] = &ruleLive{}
	}
	return l.rules[id]
}

// happened says in words what a rule was about. Names of people are not in it.
func happened(x *Sensor, r *SensorRule) string {
	two := map[string][2]string{KindDoor: {"was opened", "was closed"}, KindWindow: {"was opened", "was closed"}, KindMotion: {"noticed motion", "notices no more motion"}, KindPresence: {"noticed somebody", "notices nobody any more"}}[x.Kind]
	switch r.On {
	case OnOn:
		return two[0]
	case OnOff:
		return two[1]
	case OnStay:
		how := map[string]string{KindDoor: "has been open", KindWindow: "has been open", KindMotion: "has noticed motion", KindPresence: "has noticed somebody"}[x.Kind]
		if r.After == 1 {
			return how + " for a minute"
		}
		return fmt.Sprintf("%s for %d minutes", how, r.After)
	case OnPress:
		return "was pressed"
	case OnBadge:
		return "has read a known badge"
	}
	return "has read an unknown badge"
}

func (s *Server) fire(st *State, x *Sensor, r *SensorRule, at time.Time) {
	zone := at.In(st.zone())
	if !r.now(zone) {
		return
	}
	h := &s.sense
	h.mu.Lock()
	y := h.of(x.ID).rule(r.ID)
	alone := true
	for _, p := range h.here {
		alone = alone && p.Room != x.Room
	}
	skip := r.Alone && !alone || !y.fired.IsZero() && at.Sub(y.fired) < time.Duration(r.Pause)*time.Minute
	if !skip {
		y.fired = at
	}
	h.mu.Unlock()
	if skip {
		return
	}
	subject := st.place(x) + " " + happened(x, r)
	text := fmt.Sprintf("%s, %s.", subject, zone.Format("2006-01-02 15:04:05"))
	if r.Alone {
		text += "\n\nNobody with a known badge or tag was in the room."
	}
	if x.Kind == KindBadge {
		text += "\n\nWho it was is in the web interface, under Rooms. Only administrators can see that."
	}
	if r.Notice {
		key := ""
		if (x.Kind == KindDoor || x.Kind == KindWindow) && r.On != OnOff {
			key = x.ID + "/" + r.ID // until it is closed
		}
		s.alert(alertOfKind[x.Kind], key, 0, subject, text)
	}
	if r.Wake != nil || r.Sound != nil || r.Ticket || r.Topic != "" {
		go s.act(x, *r, subject, text)
	}
}

// act does what takes a moment, as a task.
func (s *Server) act(x *Sensor, r SensorRule, subject, text string) {
	ctx, t := s.events.begin(s.ctx, 0, "Sensor: "+subject)
	st := s.store.Get()
	var errs []error
	if r.Wake != nil {
		for _, c := range st.targets(*r.Wake) {
			if s.hub.get(c.ID) != nil || s.windowsOnline(c.ID) {
				continue
			}
			how, err := s.wake(ctx, c)
			s.events.add(ctx, c.ID, wakeWord(how), err)
			errs = append(errs, err)
		}
	}
	if r.Sound != nil {
		for _, c := range st.targets(*r.Sound) {
			if s.hub.get(c.ID) == nil {
				s.events.add(ctx, c.ID, "Play a sound: the client is off or runs its own system", nil)
				continue
			}
			errs = append(errs, s.command(ctx, c.ID, "Play a sound", proto.CmdChime, nil, 20*time.Second))
		}
	}
	if r.Topic != "" {
		msg := r.Text
		if msg == "" {
			msg = subject
		}
		err := s.mqttPublish(r.Topic, []byte(msg), false)
		s.events.add(ctx, 0, "Publish to the MQTT topic "+r.Topic, err)
		errs = append(errs, err)
	}
	if r.Ticket {
		tctx, step := s.events.begin(ctx, 0, "Create a ticket in GLPI")
		tctx, cancel := context.WithTimeout(tctx, time.Minute)
		err := s.withGLPI(tctx, func(c *glpi.Client) error {
			_, _, err := c.OpenTicket(tctx, subject, "<p>"+strings.ReplaceAll(html.EscapeString(text), "\n", "<br>")+"</p>", 3)
			return err
		})
		cancel()
		step.end(err)
		errs = append(errs, err)
	}
	t.end(errors.Join(errs...))
}
