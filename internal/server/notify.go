package server

import (
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/richardjenniss/orchestration-server/internal/alerts"
)

// Alerts that reach people faster than email: text messages, Telegram, Teams
// and a webhook. s.alert starts them. Email is in mail.go and goes its own way.

// NotifySettings say how and when people are told.
type NotifySettings struct {
	Modem    ModemSettings    `json:"modem"`
	Twilio   TwilioSettings   `json:"twilio"`
	Telegram TelegramSettings `json:"telegram"`
	Teams    HookSettings     `json:"teams"`
	Webhook  HookSettings     `json:"webhook"`

	People []*Person            `json:"people"` // in the order in which they are told
	Rules  map[string]AlertRule `json:"rules"`  // by kind, see alertKinds
	// Names puts the names of machines and storages into the messages, which
	// pass through other companies.
	Names    bool       `json:"names"`
	Quiet    QuietHours `json:"quiet"`
	Escalate int        `json:"escalate"` // minutes until the next person is told, 0 to tell everybody at once
	MaxTexts int        `json:"maxTexts"` // in 24 hours
	Guard    GuardRule  `json:"guard"`
	// StorageLimit is how full a storage may get, in percent. 0 takes the one of the email settings.
	StorageLimit int `json:"storageLimit"`
}

type ModemSettings struct {
	On     bool   `json:"on"`
	SIMPIN string `json:"simPin,omitempty"`
}

type TwilioSettings struct {
	On    bool   `json:"on"`
	SID   string `json:"sid"`
	Token string `json:"token,omitempty"`
	From  string `json:"from"`
}

type TelegramSettings struct {
	On    bool   `json:"on"`
	Token string `json:"token,omitempty"`
}

// HookSettings is an address that messages are posted to. The address is a
// secret itself, because whoever knows it can post there.
type HookSettings struct {
	On     bool   `json:"on"`
	Hook   string `json:"hookSecret,omitempty"`
	Secret string `json:"secret,omitempty"` // signs the messages, for the webhook only
}

type Person struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Phone string `json:"phone"`
	Chat  string `json:"chat"` // of Telegram
}

type AlertRule struct {
	Urgent bool     `json:"urgent"`
	Ways   []string `json:"ways"`
}

// QuietHours hold back what is not urgent.
type QuietHours struct {
	On   bool   `json:"on"`
	From string `json:"from"` // 22:00
	To   string `json:"to"`
}

// GuardRule names a client that raises the alarm when this server is gone.
type GuardRule struct {
	Client  int `json:"client"`
	Minutes int `json:"minutes"`
}

// wayEmail is only used when another way fails.
const wayEmail = "email"

var alertWays = []string{alerts.Text, alerts.Telegram, alerts.Teams, alerts.Webhook}

const (
	gatherAlerts  = 30 * time.Second // what comes so soon after the first problem is in the same message
	alertPause    = 10 * time.Minute // between two messages about the same kind of problem
	keepAlarms    = 50
	maxAlarmItems = 100
	maxPeople     = 20
	answersAnHour = 10 // that one person gets
)

// tellRetries are the waits between the tries to reach somebody.
var tellRetries = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

var defaultNotify = NotifySettings{People: []*Person{}, Rules: map[string]AlertRule{}, Quiet: QuietHours{From: "22:00", To: "07:00"}, Escalate: 10, MaxTexts: 30, Guard: GuardRule{Minutes: 10}}

var (
	phoneRE  = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	chatRE   = regexp.MustCompile(`^-?[0-9]{1,20}$`)
	botRE    = regexp.MustCompile(`^[0-9]{3,20}:[A-Za-z0-9_-]{20,100}$`)
	sidRE    = regexp.MustCompile(`^AC[0-9a-fA-F]{32}$`)
	simPinRE = regexp.MustCompile(`^[0-9]{4,8}$`)
	hourRE   = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
	personRE = regexp.MustCompile(`^h[0-9a-f]{8}$`)
)

// phoneNumber makes +16045550123 of what people write. A number without a
// country is one of North America.
func phoneNumber(s string) string {
	plus := strings.HasPrefix(strings.TrimSpace(s), "+")
	d := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
	if !plus && len(d) == 10 {
		d = "1" + d
	}
	return "+" + d
}

func webAddress(s string, plain bool) error {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || len(s) > 2000 || strings.ContainsAny(s, " \r\n\t") || u.User != nil || u.Scheme != "https" && !(plain && u.Scheme == "http") {
		return errors.New("is not valid. It must start with https://")
	}
	return nil
}

func (n *NotifySettings) validate() error {
	if n.Modem.SIMPIN != "" && !simPinRE.MatchString(n.Modem.SIMPIN) {
		return errors.New("the PIN of a SIM card has 4 to 8 digits")
	}
	if t := &n.Twilio; t.On {
		if t.From = phoneNumber(t.From); !phoneRE.MatchString(t.From) {
			return errors.New("the Twilio number must look like +1 604 555 0123")
		}
		if !sidRE.MatchString(t.SID) {
			return errors.New("the Twilio account SID starts with AC and has 34 characters")
		}
		if t.Token == "" || len(t.Token) > 200 || unsafeText.MatchString(t.Token) {
			return errors.New("enter the auth token of your Twilio account")
		}
	}
	if n.Telegram.On && !botRE.MatchString(n.Telegram.Token) {
		return errors.New("the Telegram token looks like 123456789:ABC... and comes from @BotFather")
	}
	if n.Teams.On {
		if err := webAddress(n.Teams.Hook, false); err != nil {
			return fmt.Errorf("the address of the Teams workflow %w", err)
		}
	}
	if n.Webhook.On {
		if err := webAddress(n.Webhook.Hook, true); err != nil {
			return fmt.Errorf("the address of the webhook %w, or with http:// inside your network", err)
		}
		if len(n.Webhook.Secret) > 200 {
			return errors.New("the webhook's secret is too long")
		}
	}
	if len(n.People) > maxPeople {
		return fmt.Errorf("at most %d people can be told", maxPeople)
	}
	ids := map[string]bool{}
	for _, p := range n.People {
		if p == nil {
			return errors.New("the list of people is damaged")
		}
		if p.ID == "" {
			p.ID = "h" + randomHex(4)
		}
		p.Name = strings.Join(strings.Fields(p.Name), " ")
		if p.Name == "" || len(p.Name) > 60 || strings.ContainsFunc(p.Name, unicode.IsControl) {
			return errors.New("give each person a name of up to 60 characters")
		}
		if strings.TrimSpace(p.Phone) == "" {
			p.Phone = ""
		} else if p.Phone = phoneNumber(p.Phone); !phoneRE.MatchString(p.Phone) {
			return fmt.Errorf("the phone number of %s must look like +1 604 555 0123", p.Name)
		}
		if p.Chat = strings.TrimSpace(p.Chat); p.Chat != "" && !chatRE.MatchString(p.Chat) {
			return fmt.Errorf("choose the Telegram chat of %s from the list", p.Name)
		}
		if p.Phone == "" && p.Chat == "" {
			return fmt.Errorf("%s needs a phone number or a Telegram chat", p.Name)
		}
		if !personRE.MatchString(p.ID) || ids[p.ID] {
			return errors.New("the list of people is damaged")
		}
		ids[p.ID] = true
	}
	rules := map[string]AlertRule{}
	for k, r := range n.Rules {
		if !slices.Contains(alertKinds, k) {
			continue
		}
		r.Ways = slices.DeleteFunc(slices.Clone(r.Ways), func(w string) bool { return !slices.Contains(alertWays, w) })
		slices.Sort(r.Ways)
		if r.Ways = slices.Compact(r.Ways); r.Urgent || len(r.Ways) > 0 {
			rules[k] = r
		}
	}
	n.Rules = rules
	if !hourRE.MatchString(n.Quiet.From) || !hourRE.MatchString(n.Quiet.To) || n.Quiet.On && n.Quiet.From == n.Quiet.To {
		return errors.New("enter when the quiet hours start and end")
	}
	if n.Escalate < 0 || n.Escalate > 1440 {
		return errors.New("the time until the next person is told must be between 0 and 1440 minutes")
	}
	if n.MaxTexts < 1 || n.MaxTexts > 1000 {
		return errors.New("the limit for text messages must be between 1 and 1000 a day")
	}
	if n.StorageLimit != 0 && (n.StorageLimit < 50 || n.StorageLimit > 99) {
		return errors.New("the limit for a storage must be between 50 and 99 percent")
	}
	if n.Guard.Minutes < 5 || n.Guard.Minutes > 1440 {
		return errors.New("a client can raise the alarm after 5 to 1440 minutes")
	}
	return nil
}

// forget drops the secrets of what is off, and keep fills in those that the
// web interface left out because they haven't changed.
func (n *NotifySettings) forget() {
	if !n.Modem.On {
		n.Modem = ModemSettings{}
	}
	if !n.Twilio.On {
		n.Twilio = TwilioSettings{}
	}
	if !n.Telegram.On {
		n.Telegram = TelegramSettings{}
	}
	if !n.Teams.On {
		n.Teams = HookSettings{}
	}
	if !n.Webhook.On {
		n.Webhook = HookSettings{}
	}
}

func (n *NotifySettings) keep(old *NotifySettings) {
	if old == nil {
		return
	}
	fill := func(to *string, from string) {
		if *to == "" {
			*to = from
		}
	}
	fill(&n.Modem.SIMPIN, old.Modem.SIMPIN)
	if n.Twilio.SID == old.Twilio.SID {
		fill(&n.Twilio.Token, old.Twilio.Token)
	}
	fill(&n.Telegram.Token, old.Telegram.Token)
	fill(&n.Teams.Hook, old.Teams.Hook)
	if n.Webhook.Hook == "" { // the secret isn't for another address
		n.Webhook.Hook = old.Webhook.Hook
		fill(&n.Webhook.Secret, old.Webhook.Secret)
	}
}

func (s *State) notify() NotifySettings {
	if s.Notify == nil {
		return defaultNotify
	}
	return *s.Notify
}

func (n *NotifySettings) on(way string) bool {
	switch way {
	case alerts.Text:
		return n.Modem.On || n.Twilio.On
	case alerts.Telegram:
		return n.Telegram.On
	case alerts.Teams:
		return n.Teams.On
	case alerts.Webhook:
		return n.Webhook.On
	}
	return false
}

// ways that a kind of problem goes now.
func (n *NotifySettings) ways(kind string) []string {
	return slices.DeleteFunc(slices.Clone(n.Rules[kind].Ways), func(w string) bool { return !n.on(w) })
}

func (n *NotifySettings) person(id string) *Person {
	for _, p := range n.People {
		if p.ID == id {
			return p
		}
	}
	return nil
}

func (p *Person) reach(way string) string {
	switch way {
	case alerts.Text:
		return p.Phone
	case alerts.Telegram:
		return p.Chat
	}
	return ""
}

// personal says whether a way leads to one person, not to a channel.
func personal(way string) bool { return way == alerts.Text || way == alerts.Telegram }

// wants says whether somebody is told about a kind of problem, by email or otherwise.
func (s *State) wants(kind string) bool {
	n := s.notify()
	return s.wantsMail(kind) || len(n.ways(kind)) > 0
}

// until says when a message that isn't urgent may go.
func (q QuietHours) until(now time.Time) time.Time {
	if !q.On {
		return now
	}
	c := now.Format("15:04")
	quiet := c >= q.From && c < q.To
	if q.From > q.To { // over midnight
		quiet = c >= q.From || c < q.To
	}
	if !quiet {
		return now
	}
	var hh, mm int
	fmt.Sscanf(q.To, "%d:%d", &hh, &mm)
	day := now.Day()
	if c >= q.To {
		day++
	}
	return time.Date(now.Year(), now.Month(), day, hh, mm, 0, 0, now.Location())
}

// ---- alarms ----

// Alarm is one or more problems of a kind that people are told of together.
type Alarm struct {
	ID      string      `json:"id"`
	Kind    string      `json:"kind"`
	Urgent  bool        `json:"urgent"`
	Items   []AlarmItem `json:"items"`
	Send    time.Time   `json:"send"`            // when the first message goes
	Sent    bool        `json:"sent"`            // it has gone, or was tried
	Next    int         `json:"next"`            // the person who is told next
	NextAt  time.Time   `json:"nextAt,omitzero"` // and when, if nobody has taken it
	Taken   time.Time   `json:"taken,omitzero"`  // somebody said "I've got it"
	TakenBy string      `json:"takenBy,omitempty"`
	Over    time.Time   `json:"over,omitzero"` // all problems are gone
	Told    []*Telling  `json:"told"`
}

type AlarmItem struct {
	Key     string    `json:"key"` // as in State.Alerts, empty when nobody reports its end
	Client  int       `json:"client,omitempty"`
	Subject string    `json:"subject"`
	At      time.Time `json:"at"`
	Over    time.Time `json:"over,omitzero"`
}

// Telling is one message on its way.
type Telling struct {
	ID     string    `json:"id"`
	Way    string    `json:"way"`
	Person string    `json:"person,omitempty"` // ID
	What   string    `json:"what"`
	State  string    `json:"state"`
	Tries  int       `json:"tries"`
	After  time.Time `json:"after"`
	At     time.Time `json:"at,omitzero"`
	Via    string    `json:"via,omitempty"` // modem or Twilio
	Error  string    `json:"error,omitempty"`
}

const (
	tellProblem = "problem"
	tellOver    = "over"
	tellTaken   = "taken" // somebody else takes care of it

	tellWaiting  = "waiting"
	tellSent     = "sent"
	tellFailed   = "failed"
	tellCanceled = "canceled"
)

func (a *Alarm) open() bool { return a.Taken.IsZero() && a.Over.IsZero() }

func (a *Alarm) tell(way, person, what string, now time.Time) {
	a.Told = append(a.Told, &Telling{ID: randomHex(6), Way: way, Person: person, What: what, State: tellWaiting, After: now})
}

// tellPerson uses every way of the rule that reaches this person. Without one,
// it takes what there is.
func (a *Alarm) tellPerson(n *NotifySettings, p *Person, now time.Time) bool {
	var l []string
	for _, w := range n.ways(a.Kind) {
		if personal(w) && p.reach(w) != "" {
			l = append(l, w)
		}
	}
	if len(l) == 0 {
		for _, w := range []string{alerts.Text, alerts.Telegram} {
			if n.on(w) && p.reach(w) != "" {
				l = []string{w}
				break
			}
		}
	}
	for _, w := range l {
		a.tell(w, p.ID, tellProblem, now)
	}
	return len(l) > 0
}

// tellNext tells the next person who can be reached.
func (a *Alarm) tellNext(n *NotifySettings, now time.Time) bool {
	for a.Next < len(n.People) {
		p := n.People[a.Next]
		a.Next++
		if a.tellPerson(n, p, now) {
			a.NextAt = now.Add(time.Duration(n.Escalate) * time.Minute)
			return true
		}
	}
	a.NextAt = time.Time{}
	return false
}

func (s *State) alarm(id string) *Alarm {
	for _, a := range s.Alarms {
		if a.ID == id {
			return a
		}
	}
	return nil
}

var errNothingDue = errors.New("nothing to do")

// raise adds a problem to an alarm that waits, or starts a new one.
func (s *State) raise(kind, key string, client int, subject string, since, now time.Time) error {
	n := s.notify()
	ways := n.ways(kind)
	if len(ways) == 0 {
		return errNothingDue
	}
	item := AlarmItem{Client: client, Subject: clip(strings.Join(strings.Fields(subject), " "), 200), At: since}
	if key != "" {
		item.Key = kind + ":" + key
	}
	send := now.Add(gatherAlerts)
	for _, a := range slices.Backward(s.Alarms) {
		if a.Kind != kind {
			continue
		}
		if !a.Sent && a.Over.IsZero() {
			if len(a.Items) < maxAlarmItems {
				a.Items = append(a.Items, item)
			}
			return nil
		}
		if t := a.Send.Add(alertPause); a.Sent && t.After(send) {
			send = t
		}
		break
	}
	r := n.Rules[kind]
	if !r.Urgent {
		send = n.Quiet.until(send.In(s.zone()))
	}
	s.Alarms = append(s.Alarms, &Alarm{ID: "a" + randomHex(6), Kind: kind, Urgent: r.Urgent, Items: []AlarmItem{item}, Send: send, Told: []*Telling{}})
	if old := len(s.Alarms) - keepAlarms; old > 0 {
		s.Alarms = slices.Delete(s.Alarms, 0, old)
	}
	return nil
}

// settled marks a problem as gone, and the alarm when that was its last one.
func (s *State) settled(key string, now time.Time) bool {
	hit := false
	for _, a := range s.Alarms {
		all := true
		for i := range a.Items {
			if x := &a.Items[i]; x.Key == key && x.Over.IsZero() {
				x.Over, hit = now, true
			}
			all = all && !a.Items[i].Over.IsZero()
		}
		if all && a.Over.IsZero() {
			a.Over = now
			a.end(now)
		}
	}
	return hit
}

// end tells everybody who was told, or should have been, that it is over.
// Nobody hears of a problem that came and went before its message was due.
func (a *Alarm) end(now time.Time) {
	type to struct{ way, person string }
	seen := map[to]bool{}
	for _, t := range slices.Clone(a.Told) {
		if t.State == tellWaiting {
			t.State = tellCanceled
		}
		if k := (to{t.Way, t.Person}); t.What == tellProblem && !seen[k] {
			seen[k] = true
			a.tell(t.Way, t.Person, tellOver, now)
		}
	}
}

// take records that somebody takes care of it.
func (a *Alarm) take(person, name string, now time.Time) {
	a.Taken, a.TakenBy, a.NextAt = now, name, time.Time{}
	seen := map[string]bool{person: true}
	for _, t := range slices.Clone(a.Told) {
		if t.What != tellProblem {
			continue
		}
		if t.State == tellWaiting {
			t.State = tellCanceled
			continue
		}
		if t.Person != "" && !seen[t.Person] && t.State == tellSent {
			seen[t.Person] = true
			a.tell(t.Way, t.Person, tellTaken, now)
		}
	}
}

// due starts what the clock says. It reports whether anything changed.
func (s *State) due(now time.Time) bool {
	n, hit := s.notify(), false
	for _, a := range s.Alarms {
		if !a.open() {
			continue
		}
		if !a.Sent && !now.Before(a.Send) {
			a.Sent, hit = true, true
			for _, w := range n.ways(a.Kind) {
				if !personal(w) {
					a.tell(w, "", tellProblem, now)
				}
			}
			if slices.ContainsFunc(n.ways(a.Kind), personal) {
				for a.tellNext(&n, now) && n.Escalate == 0 {
				}
			}
			if n.Escalate == 0 || !a.Urgent {
				a.NextAt = time.Time{}
			}
		} else if a.Sent && !a.NextAt.IsZero() && !now.Before(a.NextAt) {
			a.tellNext(&n, now)
			hit = true
		}
	}
	return hit
}

// told records how a message went. After a first failure another way is tried.
func (s *State) told(alarm, telling, via string, err error, now time.Time) {
	a := s.alarm(alarm)
	if a == nil {
		return
	}
	i := slices.IndexFunc(a.Told, func(t *Telling) bool { return t.ID == telling })
	if i < 0 {
		return
	}
	t := a.Told[i]
	if err == nil {
		t.State, t.At, t.Via, t.Error = tellSent, now, via, ""
		for _, x := range a.Told { // what had failed before would only come late
			if x != t && x.Person == t.Person && x.What == t.What && x.State == tellWaiting && x.Tries > 0 {
				x.State = tellCanceled
			}
		}
		return
	}
	t.Tries++
	t.Error = clip(err.Error(), 300)
	if t.State == tellCanceled {
		return
	}
	if t.Tries > len(tellRetries) {
		t.State = tellFailed
	} else {
		t.After = now.Add(tellRetries[t.Tries-1])
	}
	if t.Tries != 1 || t.What != tellProblem {
		return
	}
	n := s.notify()
	same := func(way string) bool {
		return slices.ContainsFunc(a.Told, func(x *Telling) bool {
			return x.Way == way && x.What == t.What && (x.Person == t.Person || way == wayEmail)
		})
	}
	if slices.ContainsFunc(a.Told, func(x *Telling) bool { // the other way works, or may still
		return x != t && x.Person == t.Person && x.What == t.What && (x.State == tellSent || x.State == tellWaiting && x.Tries == 0)
	}) {
		return
	}
	if p := n.person(t.Person); p != nil {
		for _, w := range []string{alerts.Text, alerts.Telegram} {
			if n.on(w) && p.reach(w) != "" && !same(w) {
				a.tell(w, p.ID, tellProblem, now)
				return
			}
		}
	}
	if s.Mail != nil && !s.wantsMail(a.Kind) && !same(wayEmail) {
		a.tell(wayEmail, t.Person, tellProblem, now)
	}
}

// ---- what the messages say ----

var alarmTexts = map[string][2]string{ // one and several
	AlertBackup:      {"A scheduled backup failed", "%d scheduled backups failed"},
	AlertStorage:     {"A storage is nearly full", "%d storages are nearly full"},
	AlertDrive:       {"A drive has a problem", "%d drives or machines with drives have a problem"},
	AlertNetwork:     {"A network link is full", "%d network links are full"},
	AlertVirus:       {"A virus scan found something or failed", "%d virus scans found something or failed"},
	AlertFirmware:    {"The firmware or hardware of a machine needs attention", "The firmware or hardware of %d machines needs attention"},
	AlertZabbix:      {"Zabbix reports a problem", "Zabbix reports %d problems"},
	AlertInternet:    {"The internet or DNS stopped working", "The internet and DNS stopped working"},
	AlertDoor:        {"A door or window was opened or closed", "%d doors or windows were opened or closed"},
	AlertMotion:      {"A sensor noticed somebody", "Sensors noticed somebody %d times"},
	AlertButton:      {"A button was pressed", "Buttons were pressed %d times"},
	AlertBadge:       {"A badge was read", "%d badges were read"},
	AlertServer:      {"The settings of a Windows Server were changed", "The settings of %d Windows Servers were changed"},
	AlertSensor:      {"A sensor needs attention", "%d sensors need attention"},
	AlertMaintenance: {"Maintenance is late or found a problem", "Maintenance is late or found a problem %d times"},
	AlertLogs:        {"A device sends no log messages any more", "%d devices send no log messages any more"},
	AlertVuln:        {"A machine has an urgent vulnerability, or its support ends", "%d messages about urgent vulnerabilities"},
	AlertPower:       {"A power cut, or a UPS that needs attention", "%d messages about the power or a UPS"},
	AlertClimate:     {"A temperature or another measured value is outside its limits", "%d measured values are outside their limits"},
	AlertSmoke:       {"Smoke, gas or water was detected", "%d sensors detect smoke, gas or water"},
}

// summary describes the problems. Without names it has only the numbers of clients.
func (a *Alarm) summary(names bool) string {
	n := len(a.Items)
	if names {
		var l []string
		for _, x := range a.Items[:min(n, 3)] {
			l = append(l, x.Subject)
		}
		s := strings.Join(l, "; ")
		if n > 3 {
			s += fmt.Sprintf("; and %d more", n-3)
		}
		return s
	}
	t := alarmTexts[a.Kind]
	s := t[0]
	if n > 1 {
		if s = t[1]; strings.Contains(s, "%d") {
			s = fmt.Sprintf(s, n)
		}
	}
	var ids []string
	for _, x := range a.Items {
		if id := fmt.Sprint(x.Client); x.Client > 0 && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	switch {
	case len(ids) == 1:
		s += " (client " + ids[0] + ")"
	case len(ids) > 8:
		s += fmt.Sprintf(" (clients %s and %d more)", strings.Join(ids[:8], ", "), len(ids)-8)
	case len(ids) > 1:
		s += " (clients " + strings.Join(ids, ", ") + ")"
	}
	return s
}

func (a *Alarm) text(what string, names bool, zone *time.Location) string {
	s := a.summary(names)
	from := a.Items[0].At.In(zone)
	switch what {
	case tellOver:
		return fmt.Sprintf("Over: %s. It lasted from %s to %s.", s, from.Format("Jan 2 15:04"), a.Over.In(zone).Format("Jan 2 15:04"))
	case tellTaken:
		return "Somebody takes care of it: " + s + "."
	}
	if a.Urgent {
		s = "URGENT: " + s
	}
	return s + ", " + from.Format("Jan 2 15:04") + "."
}

const textFrom = "Orchestration Server: "

// smsText keeps a text message to the plain characters, of which 160 fit into
// one. A single other letter would cut that to 70.
func smsText(s string, room int) string {
	s = strings.NewReplacer("ä", "ae", "ö", "oe", "ü", "ue", "Ä", "Ae", "Ö", "Oe", "Ü", "Ue", "ß", "ss", "’", "'", "“", `"`, "”", `"`, "–", "-").Replace(s)
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r >= ' ' && r < 127 && !strings.ContainsRune("[]{}\\^~|`", r) {
			return r
		}
		if p := strings.IndexRune("àâáãéèêëíìîïóòôõúùûçñÀÂÁÉÈÊËÍÎÏÓÔÚÛÇÑ", r); p >= 0 {
			return []rune("aaaaeeeeiiiioooouuucnAAAEEEEIIIOOUUCN")[len([]rune("àâáãéèêëíìîïóòôõúùûçñÀÂÁÉÈÊËÍÎÏÓÔÚÛÇÑ"[:p]))]
		}
		return '?'
	}, s)
	if len(s) > room {
		s = s[:room-3] + "..."
	}
	return s
}

// ---- the work ----

type notifyState struct {
	kick   chan struct{}
	client *http.Client
	modem  *alerts.Modem

	mu       sync.Mutex
	flying   map[string]bool // tellings that are being sent
	bot      string          // the name of the Telegram bot
	errs     map[string]string
	chats    []foundChat // that wrote to the bot and belong to nobody yet
	answered map[string][]time.Time
	service  bool // ModemManager was started
}

type foundChat struct {
	ID   string    `json:"id"`
	Name string    `json:"name"`
	At   time.Time `json:"at"`
}

func (s *Server) initNotify() {
	s.ntf = &notifyState{kick: make(chan struct{}, 1), client: alerts.NewClient(nil), flying: map[string]bool{}, errs: map[string]string{}, answered: map[string][]time.Time{},
		modem: &alerts.Modem{Run: s.sys.run}}
}

func (s *Server) kickNotify() {
	select {
	case s.ntf.kick <- struct{}{}:
	default:
	}
}

// raise tells people of a problem, if they want to know of that kind.
func (s *Server) raise(kind, key string, client int, subject string, since time.Time) {
	if n := s.store.Get().notify(); len(n.ways(kind)) == 0 {
		return
	}
	err := s.store.Update(func(st *State) error { return st.raise(kind, key, client, subject, since, time.Now()) })
	if err != nil && !errors.Is(err, errNothingDue) {
		log.Print("alarm: ", err)
	}
}

func (s *Server) watchAlarms() {
	go s.watchModem()
	go s.watchTelegram()
	go s.watchTwilio()
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		case <-s.ntf.kick:
		}
		s.stepAlarms(time.Now())
		s.setGuards()
	}
}

// stepAlarms does what is due and sends what waits.
func (s *Server) stepAlarms(now time.Time) {
	st := s.store.Get()
	if slices.ContainsFunc(st.Alarms, func(a *Alarm) bool {
		return a.open() && (!a.Sent && !now.Before(a.Send) || a.Sent && !a.NextAt.IsZero() && !now.Before(a.NextAt))
	}) {
		err := s.store.Update(func(st *State) error {
			if !st.due(now) {
				return errNothingDue
			}
			return nil
		})
		if err != nil && !errors.Is(err, errNothingDue) {
			log.Print("alarm: ", err)
		}
		st = s.store.Get()
	}
	for _, a := range st.Alarms {
		for _, t := range a.Told {
			if t.State != tellWaiting || now.Before(t.After) {
				continue
			}
			s.ntf.mu.Lock()
			busy := s.ntf.flying[t.ID]
			s.ntf.flying[t.ID] = true
			s.ntf.mu.Unlock()
			if busy {
				continue
			}
			go func() {
				via, err := s.deliver(a, t)
				s.store.Update(func(st *State) error { st.told(a.ID, t.ID, via, err, time.Now()); return nil })
				if what := "Alert by " + wayNames[t.Way] + ": " + a.summary(true); err == nil || t.Tries == 0 || t.Tries == len(tellRetries) {
					if p := st.notify(); p.person(t.Person) != nil {
						what = "Alert by " + wayNames[t.Way] + " to " + p.person(t.Person).Name + ": " + a.summary(true)
					}
					s.events.add(s.ctx, 0, what, err)
				}
				s.ntf.mu.Lock()
				delete(s.ntf.flying, t.ID)
				s.ntf.mu.Unlock()
				s.kickNotify()
			}()
		}
	}
}

var wayNames = map[string]string{alerts.Text: "text message", alerts.Telegram: "Telegram", alerts.Teams: "Teams", alerts.Webhook: "webhook", wayEmail: "email"}

// deliver sends one message of an alarm.
func (s *Server) deliver(a *Alarm, t *Telling) (via string, err error) {
	st := s.store.Get()
	n := st.notify()
	text := a.text(t.What, n.Names, st.zone())
	to := ""
	if personal(t.Way) {
		p := n.person(t.Person)
		if p == nil || p.reach(t.Way) == "" {
			return "", errors.New("this person is not on the list any more")
		}
		to = p.reach(t.Way)
	}
	button := ""
	if t.What == tellProblem {
		switch t.Way {
		case alerts.Text:
			text += ` Reply 1 for "I've got it".`
		case alerts.Telegram:
			button = "take:" + a.ID
		}
	}
	return s.sendAlert(st, t.Way, to, text, button, alerts.Event{Event: t.What, ID: a.ID, Kind: a.Kind, Urgent: a.Urgent, Time: a.Items[0].At})
}

// sendAlert brings a text to one person or channel.
func (s *Server) sendAlert(st *State, way, to, text, button string, e alerts.Event) (via string, err error) {
	n := st.notify()
	if way != wayEmail && !n.on(way) {
		return "", fmt.Errorf("%s was turned off", wayNames[way])
	}
	c := s.ntf.client
	switch way {
	case alerts.Text:
		return s.sendText(&n, to, text)
	case alerts.Telegram:
		return "", alerts.Send(s.ctx, c, alerts.ToTelegram(n.Telegram.Token, to, text, button))
	case alerts.Teams:
		return "", alerts.Send(s.ctx, c, alerts.ToTeams(n.Teams.Hook, "Orchestration Server", text))
	case alerts.Webhook:
		e.Text = text
		return "", alerts.Send(s.ctx, c, alerts.ToWebhook(n.Webhook.Hook, n.Webhook.Secret, e))
	case wayEmail:
		if st.Mail == nil {
			return "", errors.New("email was turned off")
		}
		return "", sendMail(s.ctx, st.Mail, mailMessage(st.Mail, clip(text, 120), text+"\n\nThis comes by email because the other way failed.\n", time.Now().In(st.zone())))
	}
	return "", errors.New("unknown way")
}

// sendText uses the modem, and Twilio when that fails.
func (s *Server) sendText(n *NotifySettings, to, text string) (via string, err error) {
	if err := s.countText(n.MaxTexts); err != nil {
		return "", err
	}
	text = smsText(textFrom+text, 160)
	if n.Modem.On {
		if err = s.ntf.modem.Send(to, text); err == nil {
			return "modem", nil
		}
		err = fmt.Errorf("modem: %w", err)
	}
	if n.Twilio.On {
		e := alerts.Send(s.ctx, s.ntf.client, n.Twilio.account().Text(to, text))
		if e == nil {
			return "Twilio", nil
		}
		err = errors.Join(err, fmt.Errorf("Twilio: %w", e))
	}
	if err != nil {
		err = errors.New(strings.ReplaceAll(err.Error(), "\n", ". "))
	}
	return "", err
}

func (t TwilioSettings) account() alerts.TwilioAccount {
	return alerts.TwilioAccount{SID: t.SID, Token: t.Token, From: t.From}
}

// countText keeps a fault from using up a prepaid card.
func (s *Server) countText(limit int) error {
	now, full := time.Now(), false
	err := s.store.Update(func(st *State) error {
		l := slices.DeleteFunc(st.TextsSent, func(t time.Time) bool { return now.Sub(t) > 24*time.Hour })
		if full = len(l) >= limit; full {
			return errNothingDue
		}
		st.TextsSent = append(l, now)
		return nil
	})
	if full {
		return fmt.Errorf("the limit of %d text messages in 24 hours is reached", limit)
	}
	return err
}

// ---- answers ----

// heard is called for every answer. Only people on the list get one back, and
// all they can do is take an alarm or ask how things are.
func (s *Server) heard(way string, a alerts.Answer) {
	st := s.store.Get()
	n := st.notify()
	from := a.From
	if way == alerts.Text {
		from = phoneNumber(from)
	}
	i := slices.IndexFunc(n.People, func(p *Person) bool { return p.reach(way) != "" && p.reach(way) == from })
	if i < 0 {
		if way == alerts.Telegram {
			s.foundChat(a)
		} else {
			s.events.add(s.ctx, 0, "Text message from "+clip(a.From, 30)+": "+clip(strings.Join(strings.Fields(a.Text), " "), 300), nil)
		}
		return
	}
	p := n.People[i]
	word := strings.ToLower(strings.Trim(strings.TrimSpace(a.Text), ".!\"'"))
	word, _, _ = strings.Cut(word, "@") // in a group, commands name the bot
	id, take := strings.CutPrefix(a.Button, "take:")
	old := time.Since(a.At) > 15*time.Minute // the server was off
	reply := ""
	switch {
	case take || word == "1" || word == "i've got it":
		if !take {
			id = ""
		}
		reply = s.take(id, p.ID, p.Name, a.At)
	case old:
		return
	case word == "status" || word == "/status":
		reply = s.statusText()
	case way == alerts.Telegram && strings.HasPrefix(p.Chat, "-"):
		return // people in a group talk about other things too
	default:
		reply = `Send 1 for "I've got it", or STATUS for a short summary. Nothing else can be done this way.`
	}
	s.ntf.mu.Lock()
	l := slices.DeleteFunc(s.ntf.answered[p.ID], func(t time.Time) bool { return time.Since(t) > time.Hour })
	full := len(l) >= answersAnHour
	if !full {
		l = append(l, time.Now())
	}
	s.ntf.answered[p.ID] = l
	s.ntf.mu.Unlock()
	if full { // two machines that answer each other
		return
	}
	if _, err := s.sendAlert(st, way, p.reach(way), reply, "", alerts.Event{}); err != nil {
		s.events.add(s.ctx, 0, "Answer "+p.Name+" by "+wayNames[way], err)
	}
}

// take is for one alarm, or for all that this person was told of.
func (s *Server) take(id, person, name string, at time.Time) string {
	hit, known := 0, false
	what := ""
	s.store.Update(func(st *State) error {
		for _, a := range st.Alarms {
			mine := a.ID == id || id == "" && a.Sent && slices.ContainsFunc(a.Told, func(t *Telling) bool {
				return t.Person == person && t.What == tellProblem && t.State == tellSent && !t.At.After(at.Add(time.Minute))
			})
			if !mine {
				continue
			}
			if known = true; !a.open() {
				continue
			}
			a.take(person, name, time.Now())
			hit++
			what = a.summary(true)
		}
		if hit == 0 {
			return errNothingDue
		}
		return nil
	})
	if hit == 0 {
		if known {
			return "Thank you. That was taken or over already."
		}
		return "Nothing is open right now."
	}
	if hit > 1 {
		what = fmt.Sprintf("%d problems", hit)
	}
	s.events.add(s.ctx, 0, name+" takes care of it: "+what, nil)
	s.kickNotify()
	return "Thank you, noted. Nobody else will be told."
}

func (s *Server) statusText() string {
	st := s.store.Get()
	on, all := 0, 0
	for _, c := range st.Clients {
		if all++; s.hub.get(c.ID) != nil || s.windowsOnline(c.ID) {
			on++
		}
	}
	t := fmt.Sprintf("%d of %d clients are connected.", on, all)
	kinds := map[string]bool{}
	for k := range st.Alerts {
		k, _, _ = strings.Cut(k, ":")
		kinds[k] = true
	}
	for _, a := range st.Alarms {
		if a.open() && time.Since(a.Items[0].At) < 24*time.Hour {
			kinds[a.Kind] = true
		}
	}
	if len(kinds) == 0 {
		return t + " No open problems."
	}
	var l []string
	for _, k := range slices.Sorted(maps.Keys(kinds)) {
		l = append(l, k)
	}
	return t + " Open problems: " + strings.Join(l, ", ") + "."
}

// foundChat remembers who wrote to the bot, so that the administrator can
// choose the chat of a person.
func (s *Server) foundChat(a alerts.Answer) {
	s.ntf.mu.Lock()
	defer s.ntf.mu.Unlock()
	l := slices.DeleteFunc(s.ntf.chats, func(c foundChat) bool { return c.ID == a.From })
	l = append(l, foundChat{ID: a.From, Name: clip(a.Name, 60), At: time.Now()})
	s.ntf.chats = l[max(0, len(l)-10):]
}

func (s *Server) notifyError(way string, err error) {
	s.ntf.mu.Lock()
	defer s.ntf.mu.Unlock()
	if delete(s.ntf.errs, way); err != nil {
		s.ntf.errs[way] = clip(err.Error(), 300)
	}
}

// pause returns false when the server ends.
func (s *Server) pause(d time.Duration) bool {
	select {
	case <-s.ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

const modemService = "ModemManager.service"

// watchModem runs ModemManager only while the modem is used, because it looks
// at other serial devices too.
func (s *Server) watchModem() {
	for s.pause(10 * time.Second) {
		n, m := s.store.Get().notify(), s.ntf.modem
		if n.Modem.On != s.ntf.service {
			what := map[bool]string{true: "start", false: "stop"}[n.Modem.On]
			if _, err := s.sys.run("systemctl", what, modemService); err != nil {
				s.notifyError(alerts.Text, fmt.Errorf("the modem service can't be used: %w", err))
				continue
			}
			s.ntf.service = n.Modem.On
		}
		if !n.Modem.On || s.cfg.Dev {
			continue
		}
		if !m.Check(n.Modem.SIMPIN).Ready {
			continue
		}
		l, err := m.Answers()
		if err != nil {
			log.Print("modem: ", err)
		}
		for _, a := range l {
			s.heard(alerts.Text, a)
		}
	}
}

func (s *Server) watchTelegram() {
	token, offset := "", int64(0)
	for s.pause(time.Second) {
		n := s.store.Get().notify()
		if !n.Telegram.On {
			token = ""
			continue
		}
		if n.Telegram.Token != token {
			name, err := alerts.TelegramName(s.ctx, s.ntf.client, n.Telegram.Token)
			s.notifyError(alerts.Telegram, err)
			if err != nil {
				s.pause(20 * time.Second)
				continue
			}
			token, offset = n.Telegram.Token, 0
			s.ntf.mu.Lock()
			s.ntf.bot = name
			s.ntf.mu.Unlock()
		}
		l, next, err := alerts.TelegramAnswers(s.ctx, s.ntf.client, token, offset)
		offset = next
		s.notifyError(alerts.Telegram, err)
		if err != nil {
			s.pause(20 * time.Second)
			continue
		}
		if s.store.Get().notify().Telegram.Token != token {
			continue // changed in the meantime
		}
		for _, a := range l {
			s.heard(alerts.Telegram, a)
		}
	}
}

// watchTwilio asks for answers, because Twilio can't reach a server in an
// isolated network. It asks more often while somebody is expected to answer.
func (s *Server) watchTwilio() {
	since, seen := time.Now().Add(-time.Minute), map[string]bool{}
	for next := 15 * time.Second; s.pause(next); {
		st := s.store.Get()
		n := st.notify()
		if next = time.Minute; !n.Twilio.On {
			continue
		}
		if slices.ContainsFunc(st.Alarms, func(a *Alarm) bool { return a.Sent && a.open() && time.Since(a.Send) < time.Hour }) {
			next = 15 * time.Second
		}
		l, err := n.Twilio.account().Answers(s.ctx, s.ntf.client, since, seen)
		s.notifyError("twilio", err)
		for _, a := range l {
			s.heard(alerts.Text, a)
		}
	}
}

// ---- the web interface ----

type notifyView struct {
	NotifySettings
	HasPIN     bool `json:"hasPin"`
	HasTwilio  bool `json:"hasTwilio"`
	HasBot     bool `json:"hasBot"`
	HasTeams   bool `json:"hasTeams"`
	HasWebhook bool `json:"hasWebhook"`
	HasSecret  bool `json:"hasSecret"`

	Alarms      []*Alarm           `json:"alarms"` // newest first
	ModemStatus alerts.ModemStatus `json:"modemStatus"`
	Bot         string             `json:"bot"`
	Chats       []foundChat        `json:"chats"`
	Errors      map[string]string  `json:"errors"`
	TextsToday  int                `json:"textsToday"`
	Guarding    bool               `json:"guarding"` // the client knows what to do
}

func (s *Server) notifyView(st *State) notifyView {
	n := st.notify()
	v := notifyView{NotifySettings: n, HasPIN: n.Modem.SIMPIN != "", HasTwilio: n.Twilio.Token != "", HasBot: n.Telegram.Token != "", HasTeams: n.Teams.Hook != "", HasWebhook: n.Webhook.Hook != "", HasSecret: n.Webhook.Secret != "",
		Alarms: []*Alarm{}, ModemStatus: s.ntf.modem.Status(), Errors: map[string]string{}}
	v.StorageLimit = st.storageLimit()
	v.Modem.SIMPIN, v.Twilio.Token, v.Telegram.Token, v.Teams.Hook, v.Webhook.Hook, v.Webhook.Secret = "", "", "", "", "", ""
	for _, a := range slices.Backward(st.Alarms) {
		if v.Alarms = append(v.Alarms, a); len(v.Alarms) == 20 {
			break
		}
	}
	for _, t := range st.TextsSent {
		if time.Since(t) < 24*time.Hour {
			v.TextsToday++
		}
	}
	s.ntf.mu.Lock()
	defer s.ntf.mu.Unlock()
	v.Bot, v.Chats = s.ntf.bot, append([]foundChat{}, s.ntf.chats...)
	maps.Copy(v.Errors, s.ntf.errs)
	if c := s.hub.get(n.Guard.Client); n.Guard.Client != 0 && c != nil {
		c.homeMu.Lock()
		v.Guarding = len(c.guard) > 0 && string(c.guard) != "null"
		c.homeMu.Unlock()
	}
	return v
}

func (s *Server) notifyRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("PUT /api/notify", func(w http.ResponseWriter, r *http.Request) {
		var in NotifySettings
		if !readJSON(w, r, &in) {
			return
		}
		in.keep(s.store.Get().Notify)
		in.forget()
		if err := in.validate(); err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		if in.Guard.Client != 0 && s.store.Get().client(in.Guard.Client) == nil {
			httpError(w, http.StatusNotFound, errors.New("that client does not exist any more"))
			return
		}
		if s.save(w, func(st *State) error { st.Notify = &in; return nil }) {
			s.ntf.mu.Lock()
			s.ntf.chats = slices.DeleteFunc(s.ntf.chats, func(c foundChat) bool {
				return slices.ContainsFunc(in.People, func(p *Person) bool { return p.Chat == c.ID })
			})
			if !in.Telegram.On {
				s.ntf.bot, s.ntf.chats = "", nil
				delete(s.ntf.errs, alerts.Telegram)
			}
			if !in.Twilio.On {
				delete(s.ntf.errs, "twilio")
			}
			s.ntf.mu.Unlock()
			s.events.add(r.Context(), 0, "Alert settings saved", nil)
			s.kickNotify()
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("POST /api/notify/test", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Way    string `json:"way"`
			Person string `json:"person"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		st := s.store.Get()
		n := st.notify()
		if !slices.Contains(alertWays, in.Way) || !n.on(in.Way) {
			httpError(w, http.StatusBadRequest, errors.New("turn this way on and save first"))
			return
		}
		to, whom := "", ""
		if personal(in.Way) {
			p := n.person(in.Person)
			if p == nil || p.reach(in.Way) == "" {
				httpError(w, http.StatusBadRequest, errors.New("choose a person who can be reached this way"))
				return
			}
			to, whom = p.reach(in.Way), " to "+p.Name
		}
		text := "This is a test. Alerts will look like this."
		if personal(in.Way) {
			text = "This is a test. Reply STATUS for a short summary."
		}
		via, err := s.sendAlert(st, in.Way, to, text, "", alerts.Event{Event: "test", ID: "test", Kind: "test", Time: time.Now()})
		s.events.add(r.Context(), 0, "Send a test by "+wayNames[in.Way]+whom, err)
		if err != nil {
			httpError(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, map[string]string{"via": via})
	})
	mux.HandleFunc("POST /api/notify/alarms/{id}/take", func(w http.ResponseWriter, r *http.Request) {
		a := s.store.Get().alarm(r.PathValue("id"))
		if a == nil {
			httpError(w, http.StatusNotFound, errors.New("that alert does not exist any more"))
			return
		}
		name := originOf(r.Context()).user
		s.take(a.ID, "", name, time.Now())
		writeJSON(w, ok)
	})
}

func (s *State) checkNotify() error {
	if s.Notify != nil {
		if err := s.Notify.validate(); err != nil {
			return err
		}
	}
	for _, a := range s.Alarms {
		if a == nil || len(a.Items) == 0 || slices.Contains(a.Told, nil) {
			return errors.New("its list of alerts is damaged")
		}
	}
	return nil
}

// forgetAlarms keeps a restored backup from sending old messages.
func (s *State) forgetAlarms(now *State) { s.Alarms, s.TextsSent = now.Alarms, now.TextsSent }

// withoutSecrets is for a backup without a password. Ways that can't work
// without their secret are missing in it.
func (n *NotifySettings) withoutSecrets() *NotifySettings {
	if n == nil {
		return nil
	}
	x := *n
	x.Modem.SIMPIN, x.Twilio, x.Telegram, x.Teams, x.Webhook = "", TwilioSettings{}, TelegramSettings{}, HookSettings{}, HookSettings{}
	return &x
}

// restore keeps the ways of this server that a backup doesn't have.
func (n *NotifySettings) restore(old *NotifySettings) {
	if n == nil || old == nil {
		return
	}
	if n.Modem.SIMPIN == "" {
		n.Modem.SIMPIN = old.Modem.SIMPIN
	}
	if !n.Twilio.On {
		n.Twilio = old.Twilio
	}
	if !n.Telegram.On {
		n.Telegram = old.Telegram
	}
	if !n.Teams.On {
		n.Teams = old.Teams
	}
	if !n.Webhook.On {
		n.Webhook = old.Webhook
	}
}
