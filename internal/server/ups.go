package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/netscan"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/ups"
)

// UPSs: what they report becomes moments of the timeline, alerts and measured values.
// internal/ups reads them, here or on the client that they are plugged into. What
// happens in a long power cut is in powercut.go.

// UPS is an uninterruptible power supply.
type UPS struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Room    string `json:"room"`
	Circuit string `json:"circuit"` // of the building, so that two of them prove more than one

	// One of these says how it is read.
	USB  *proto.USBRef   `json:"usb,omitempty"`
	SNMP *netscan.Access `json:"snmp,omitempty"`

	Plan PowerPlan `json:"plan"`
}

const maxUPS = 50

var upsRE = regexp.MustCompile(`^[0-9a-f]{8}$`)

func (u *UPS) source() string { return "ups:" + u.ID }

// reader is the machine that reads it: a client, or 0 for this server.
func (u *UPS) reader() int {
	if u.USB != nil {
		return u.USB.From
	}
	return 0
}

// canCut tells that this server decides how long the UPS waits before it turns off its
// output. A network card has its own setting for that, which may be too short.
func (u *UPS) canCut() bool {
	if u.USB == nil || u.USB.From != 0 {
		return false
	}
	m, _ := ups.Known(u.USB.Kind)
	return m.Driver == "usbhid-ups"
}

func (u *UPS) check(st *State) error {
	u.Name, u.Room, u.Circuit = strings.TrimSpace(u.Name), strings.TrimSpace(u.Room), strings.TrimSpace(u.Circuit)
	switch {
	case u.Name == "" || len(u.Name) > 100:
		return errors.New("enter a name for the UPS")
	case len(u.Room) > 100 || len(u.Circuit) > 100:
		return errors.New("the room or the circuit is too long")
	case (u.USB == nil) == (u.SNMP == nil):
		return errors.New("choose how the UPS is connected")
	}
	if u.USB != nil {
		if err := checkUSBRef(u.USB); err != nil {
			return err
		}
		if _, ok := ups.Known(u.USB.Kind); !ok {
			return errors.New("this USB device is not a UPS that we know")
		}
	} else if err := u.SNMP.Validate(); err != nil {
		return err
	}
	return u.Plan.check(st, u)
}

func (s *State) ups(id string) *UPS {
	for _, u := range s.UPS {
		if u.ID == id {
			return u
		}
	}
	return nil
}

func (s *State) checkUPS() error {
	if len(s.UPS) > maxUPS {
		return fmt.Errorf("up to %d UPSs are possible", maxUPS)
	}
	for _, u := range s.UPS {
		if u == nil || !upsRE.MatchString(u.ID) {
			return errors.New("its list of UPSs is damaged")
		}
		if err := u.check(s); err != nil {
			return fmt.Errorf("UPS %s: %w", u.Name, err)
		}
	}
	return nil
}

// config is for the driver that reads it.
func (u *UPS) config() proto.UPSConfig {
	c := proto.UPSConfig{ID: u.ID, Options: map[string]string{}}
	if d := u.USB; d != nil {
		m, _ := ups.Known(d.Kind)
		vendor, product, _ := strings.Cut(d.Kind, ":")
		c.Driver = m.Driver
		c.Options["port"], c.Options["vendorid"], c.Options["productid"] = "auto", vendor, product
		if d.Serial != "" && strings.Trim(d.Serial, "0 ") != "" { // many of CyberPower have 000000000000
			c.Options["serial"] = "^" + regexp.QuoteMeta(d.Serial) + " *$"
		}
		if m.Driver == "usbhid-ups" {
			// Shorter than the usual 30 seconds. The delays are for shutdown.return: CyberPower counts whole minutes.
			c.Options["pollfreq"], c.Options["offdelay"], c.Options["ondelay"] = "10", strconv.Itoa(cutDelay), strconv.Itoa(cutDelay+60)
		}
		return c
	}
	a := u.SNMP
	c.Driver = "snmp-ups"
	c.Options["port"], c.Options["mibs"], c.Options["pollfreq"] = net.JoinHostPort(a.Address, strconv.Itoa(cmp.Or(a.Port, 161))), "auto", "10"
	c.Options["snmp_retries"], c.Options["snmp_timeout"] = "2", "2"
	switch a.Version {
	case "3":
		c.Options["snmp_version"], c.Options["secName"], c.Options["secLevel"] = "v3", a.User, "noAuthNoPriv"
		if a.AuthProto != "" {
			c.Options["secLevel"], c.Options["authProtocol"], c.Options["authPassword"] = "authNoPriv", strings.ReplaceAll(a.AuthProto, "-", ""), a.AuthKey
		}
		if a.PrivProto != "" {
			c.Options["secLevel"], c.Options["privPassword"] = "authPriv", a.PrivKey
			c.Options["privProtocol"] = map[string]string{"AES-128": "AES", "AES-256": "AES256", "AES-256 (Blumenthal)": "AES256", "DES": "DES"}[a.PrivProto]
		}
	case "2c":
		c.Options["snmp_version"], c.Options["community"] = "v2c", a.Community
	default:
		c.Options["snmp_version"], c.Options["community"] = "v1", a.Community
	}
	return c
}

// ---- what they report ----

type upsLive struct {
	proto.UPSReport
	at    time.Time // of the report
	good  time.Time // of the last one with values
	added time.Time // when we began to wait for it
	seq   int
	known time.Time // what happened until then is in the timeline already, from before a restart
	asked bool      // known was looked up
	test  string    // the last result of a battery test

	onBattery bool      // as the last good values say
	blind     bool      // the change before the next one was missed
	tested    time.Time // when the last battery test was started here
	low       float64   // the lowest supply voltage of this power cut, or -1
	left      string    // the last charge of this power cut
}

type upsState struct {
	mu     sync.Mutex
	m      map[string]*upsLive
	reader *ups.Reader
	kick   chan struct{}
}

func (p *upsState) live(id string) *upsLive {
	if p.m == nil {
		p.m = map[string]*upsLive{}
	}
	if p.m[id] == nil {
		p.m[id] = &upsLive{added: time.Now(), low: -1}
	}
	return p.m[id]
}

// current returns the last report, and whether its values can be trusted.
func (s *Server) upsNow(id string) (upsLive, bool) {
	s.power.mu.Lock()
	defer s.power.mu.Unlock()
	x := *s.power.live(id)
	return x, x.Up && time.Since(x.at) < time.Minute
}

// spell writes a length of time as exactly as it makes sense.
func spell(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d s", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d min %d s", int(d.Minutes()), int(d.Seconds())%60)
	}
	return lasted(d)
}

func (s *Server) upsReports(from int, l []proto.UPSReport) {
	st, now := s.store.Get(), time.Now()
	for i := range l {
		u := st.ups(l[i].ID)
		if u == nil || u.reader() != from {
			continue // it was removed a moment ago
		}
		s.upsReport(u, &l[i], now)
	}
}

func (s *Server) upsReport(u *UPS, r *proto.UPSReport, now time.Time) {
	s.power.mu.Lock()
	x := s.power.live(u.ID)
	if !x.asked {
		x.asked = true
		for _, m := range s.timeline.between(now.AddDate(0, 0, -7), now) {
			if m.Source == u.source() {
				x.known = latestOf(x.known, m.Time, m.End)
			}
		}
	}
	again := r.Run != x.Run
	if again {
		x.seq = 0
	}
	type news struct {
		proto.UPSChange
		blind bool
	}
	var todo []news
	for _, c := range r.Changes {
		if c.Seq <= x.seq {
			continue
		}
		x.seq = c.Seq
		if again && !now.Add(-time.Duration(c.AgoMs)*time.Millisecond).After(x.known.Add(time.Second)) {
			if c.Seq != r.Changes[len(r.Changes)-1].Seq { // the last one is how it is now, and can do no harm
				continue
			}
		}
		todo = append(todo, news{c, x.blind || c.Seq == 1})
		x.blind = !c.Up
	}
	test, was := r.Vars["ups.test.result"], x.test
	x.UPSReport, x.at, x.test = *r, now, cmp.Or(test, was)
	if r.Up {
		x.good = now
		if x.onBattery = proto.OnBattery(r.Vars["ups.status"], r.Vars["input.voltage"]); x.onBattery {
			if v, err := strconv.ParseFloat(r.Vars["input.voltage"], 64); err == nil && (x.low < 0 || v < x.low) {
				x.low = v
			}
			x.left = cmp.Or(r.Vars["battery.charge"], x.left)
		}
	}
	s.power.mu.Unlock()

	for _, c := range todo {
		if c.Up {
			s.upsStatus(u, &c.UPSChange, now.Add(-time.Duration(c.AgoMs)*time.Millisecond), c.blind)
		}
	}
	if !r.Up {
		return
	}
	s.upsMeasured(u, r.Vars, now)
	if was != "" && test != was && !strings.Contains(strings.ToLower(test), "progress") && !strings.Contains(strings.ToLower(test), "no test") && test != "" {
		level := testLevel(test)
		s.timeline.add(Moment{Kind: MomentPower, Level: level, Text: "Battery test of " + u.Name + ": " + test, Room: u.Room, Source: u.source()})
		if level == levelWarn {
			s.alert(AlertPower, "", 0, "The battery test of "+u.Name+" failed", "The UPS says: "+test+".\nIts battery probably has to be replaced.")
		}
	}
	if len(todo) > 0 {
		s.kickPower()
	}
}

func latestOf(l ...time.Time) (t time.Time) {
	for _, x := range l {
		if x.After(t) {
			t = x
		}
	}
	return t
}

// upsFlags are parts of the state that are worth an entry.
var upsFlags = []struct {
	flag, key, level, text string
	alert                  bool
}{
	{"LB", "low", levelBad, "The battery of %s is nearly empty", true},
	{"RB", "replace", levelWarn, "The battery of %s has to be replaced", true},
	{"OVER", "overload", levelBad, "%s is overloaded", true},
	{"BYPASS", "bypass", levelWarn, "%s is in bypass and can't help in a power cut", true},
	{"OFF", "off", levelWarn, "The output of %s is off", false},
	{"BOOST", "boost", "", "The voltage is too low, %s raises it", false},
	{"TRIM", "trim", "", "The voltage is too high, %s lowers it", false},
	{"CAL", "test", "", "%s tests its battery", false},
}

// upsStatus puts a change of the state into the timeline. blind tells that nobody was
// looking just before it, so that it happened at that time or earlier.
func (s *Server) upsStatus(u *UPS, c *proto.UPSChange, at time.Time, blind bool) {
	key := u.source() + "/battery"
	on, open := proto.OnBattery(c.Status, c.Volts), s.timeline.lasting(key)
	charge := ""
	if c.Charge != "" {
		charge = "Battery: " + c.Charge + "%."
	}
	s.power.mu.Lock()
	x := s.power.live(u.ID)
	low, left := x.low, x.left
	if !on || open == nil { // the next power cut begins from scratch
		x.low, x.left = -1, ""
	}
	testing := time.Since(x.tested) < 5*time.Minute || strings.Contains(strings.ToLower(x.Vars["ups.test.result"]), "progress")
	s.power.mu.Unlock()
	if v, _ := strconv.ParseFloat(c.Volts, 64); on && open == nil && testing && v > 50 {
		if s.timeline.lasting(u.source()+"/test") == nil {
			s.timeline.add(Moment{Key: u.source() + "/test", Time: at, Kind: MomentPower, Text: u.Name + " tests its battery", Room: u.Room, Source: u.source()})
		}
		return
	}
	switch {
	case on && open == nil:
		if blind {
			charge += " It was not read before that, so the power may have failed earlier."
		}
		s.timeline.add(Moment{Key: key, Time: at, Kind: MomentPower, Level: levelBad, Text: "The power failed, " + u.Name + " runs on its battery", Detail: strings.TrimSpace(charge), Room: u.Room, Source: u.source()})
		s.readings.closeLook(30 * time.Minute)
	case !on && open != nil:
		t := "The power came back after " + spell(at.Sub(open.Time)) + "."
		if blind {
			t = "The power is back. Nobody could read the UPS in between, so it came back at this time or earlier."
		}
		if low >= 0 && (low < 50 || at.Sub(open.Time) > 20*time.Second) { // in the first seconds it can be an old value
			t += " Lowest supply voltage: " + strconv.FormatFloat(low, 'f', -1, 64) + " V."
		}
		if left != "" {
			t += " The battery went down to " + left + "%."
		}
		s.timeline.over(key, at, strings.Join(strings.Fields(open.Detail+" "+t), " "))
		s.readings.closeLook(5 * time.Minute)
		s.alertOver(AlertPower, key)
	}
	l := strings.Fields(c.Status)
	for _, f := range upsFlags {
		k := u.source() + "/" + f.key
		if !slices.Contains(l, f.flag) {
			if s.timeline.lasting(k) != nil {
				s.timeline.over(k, at, "")
				s.alertOver(AlertPower, k)
			}
			continue
		}
		if s.timeline.lasting(k) != nil {
			continue
		}
		text := fmt.Sprintf(f.text, u.Name)
		s.timeline.add(Moment{Key: k, Time: at, Kind: MomentPower, Level: f.level, Text: text, Detail: strings.TrimSpace(charge), Room: u.Room, Source: u.source()})
		if f.alert {
			s.alert(AlertPower, k, 0, text, text+"."+u.where())
		}
	}
}

// where names the place of a UPS, for a message.
func (u *UPS) where() (t string) {
	if u.Room != "" {
		t += "\nRoom: " + u.Room
	}
	if u.Circuit != "" {
		t += "\nCircuit: " + u.Circuit
	}
	return t
}

// upsValues are the variables of Network UPS Tools that are measured.
var upsValues = []struct {
	name, key, what, unit, label string
	scale                        float64
}{
	{"input.voltage", "", "voltage", "V", "supply", 1}, {"input.frequency", "", "frequency", "Hz", "supply", 1}, {"output.voltage", "", "voltage", "V", "output", 1},
	{"ups.load", "", "load", "%", "", 1}, {"ups.realpower", "", "power", "W", "", 1}, {"battery.charge", "", "battery", "%", "", 1}, {"battery.runtime", "", "runtime", "min", "", 1. / 60},
	{"battery.voltage", "", "voltage", "V", "battery", 1}, {"battery.temperature", "", "temperature", "°C", "battery", 1}, {"ups.temperature", "", "temperature", "°C", "inside", 1},
	{"ambient.temperature", "", "temperature", "°C", "", 1}, {"ambient.humidity", "", "humidity", "%", "", 1},
}

func (s *Server) upsMeasured(u *UPS, vars map[string]string, now time.Time) {
	for _, v := range upsValues {
		n, err := strconv.ParseFloat(vars[v.name], 64)
		if err != nil {
			continue
		}
		name := u.Name
		if v.label != "" {
			name += " (" + v.label + ")"
		}
		s.measured(Reading{Key: u.source() + "/" + v.name, Name: name, Room: u.Room, What: v.what, Unit: v.unit, Value: n * v.scale, At: now})
	}
}

// ---- asking them ----

func (s *Server) kickPower() {
	select {
	case s.power.kick <- struct{}{}:
	default:
	}
}

// watchUPS tells every machine which UPSs it reads, and looks after what they say.
func (s *Server) watchUPS() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		st := s.store.Get()
		var own []proto.UPSConfig
		for _, u := range st.UPS {
			if u.reader() == 0 {
				own = append(own, u.config())
			}
		}
		s.power.reader.Set(s.ctx, own)
		s.followUPS(st)
		s.upsReports(0, s.power.reader.Reports())
		s.checkPower(time.Now())
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		case <-s.power.reader.Changed:
		case <-s.power.kick:
		}
	}
}

// followUPS tells the clients, like followFlows.
func (s *Server) followUPS(st *State) {
	for _, c := range st.Clients {
		a := s.hub.get(c.ID)
		if a == nil || a.version != Version || a.local != nil {
			continue
		}
		want := []proto.UPSConfig{}
		for _, u := range st.UPS {
			if u.USB != nil && u.USB.From == c.ID {
				want = append(want, u.config())
			}
		}
		b, _ := json.Marshal(want)
		a.mu.Lock()
		skip := a.ups == string(b) || a.ups == "" && len(want) == 0 || a.upsBusy
		if !skip {
			a.upsBusy = true
		}
		a.mu.Unlock()
		if skip {
			continue
		}
		go func() {
			ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
			defer cancel()
			err := a.call(ctx, proto.CmdUPS, want)
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.upsBusy = false; err == nil {
				a.ups = string(b)
			}
		}()
	}
}

// upsProblem says why a UPS can't be read, and whether that is worth an alert.
func (s *Server) upsProblem(u *UPS) (string, bool) {
	x, good := s.upsNow(u.ID)
	if good {
		return "", false
	}
	if id := u.reader(); id != 0 {
		c, a := s.store.Get().client(id), s.hub.get(id)
		switch {
		case c == nil:
			return "The client that it was plugged into was deleted", true
		case a == nil && s.win.get(id) != nil:
			return c.Name + " runs its own system. The UPS can only be read while it runs our Linux", false
		case a == nil:
			return c.Name + " is off or not connected", false
		case a.version != Version:
			return c.Name + " has to restart first to get the new version of our Linux", false
		}
	}
	if x.Error != "" {
		return upperFirst(x.Error), true
	}
	return "Connecting to the UPS", true
}

const (
	upsSilent  = 2 * time.Minute
	batteryFor = 15 * time.Second // on battery, before somebody is told
)

// checkPower looks at what takes time: a power cut that lasts, and a UPS that is silent.
func (s *Server) checkPower(now time.Time) {
	st := s.store.Get()
	for _, u := range st.UPS {
		key := u.source() + "/silent"
		problem, tell := s.upsProblem(u)
		x, _ := s.upsNow(u.ID)
		since := latestOf(x.good, x.added)
		switch {
		case problem == "":
			if s.timeline.lasting(key) != nil {
				s.timeline.over(key, now, "")
				s.alertOver(AlertPower, key)
			}
		case now.Sub(since) >= upsSilent:
			if s.timeline.lasting(key) == nil {
				s.timeline.add(Moment{Key: key, Time: since, Kind: MomentPower, Level: levelWarn, Text: u.Name + " can't be read", Detail: problem + ".", Room: u.Room, Source: u.source()})
			}
			if tell {
				s.alert(AlertPower, key, 0, "The UPS "+u.Name+" can't be read", problem+"."+u.where())
			}
		}
		if o := s.timeline.lasting(u.source() + "/battery"); o != nil && problem == "" && now.Sub(o.Time) >= batteryFor {
			s.alert(AlertPower, o.Key, 0, "Power cut: "+u.Name+" runs on its battery", "The power failed at "+o.Time.In(st.zone()).Format("2006-01-02 15:04:05")+".\n"+s.batteryText(u)+u.where())
		}
	}
	s.followPowerCut(st, now)
}

// batteryText says how long the battery will last.
func (s *Server) batteryText(u *UPS) string {
	x, _ := s.upsNow(u.ID)
	t := ""
	if c := x.Vars["battery.charge"]; c != "" {
		t = "The battery is at " + c + "%"
		if r, err := strconv.ParseFloat(x.Vars["battery.runtime"], 64); err == nil && r > 0 {
			t += fmt.Sprintf(" and lasts about %d more minutes", int(r/60))
		}
		t += "."
	}
	return t
}

// ---- the page ----

type upsView struct {
	UPS
	HasCommunity bool              `json:"hasCommunity"`
	HasAuthKey   bool              `json:"hasAuthKey"`
	HasPrivKey   bool              `json:"hasPrivKey"`
	OK           bool              `json:"ok"`      // the values are current
	Problem      string            `json:"problem"` // why not
	OnBattery    bool              `json:"onBattery"`
	Since        time.Time         `json:"since,omitzero"` // of the power cut
	Status       string            `json:"status"`
	Vars         map[string]string `json:"vars"`
	CanTest      bool              `json:"canTest"`
	CanCut       bool              `json:"canCut"`
	State        string            `json:"state"` // empty, or the level of the worst that is wrong
}

// foundUPS is one that is plugged in and not set up yet.
type foundUPS struct {
	USB   proto.USBRef `json:"usb"`
	Maker string       `json:"maker"`
	On    string       `json:"on"`
}

type powerView struct {
	UPS   []upsView  `json:"ups"`
	Found []foundUPS `json:"found"`
	Cut   *PowerCut  `json:"cut"`
}

func (s *Server) powerView(st *State) powerView {
	v := powerView{UPS: []upsView{}, Found: []foundUPS{}, Cut: st.PowerCut}
	for _, u := range st.UPS {
		x, good := s.upsNow(u.ID)
		y := upsView{UPS: *u, OK: good, Status: x.UPSReport.Vars["ups.status"], Vars: map[string]string{}}
		y.Problem, _ = s.upsProblem(u)
		for _, k := range []string{"ups.mfr", "ups.model", "ups.serial", "ups.firmware", "battery.date", "battery.mfr.date", "ups.test.result", "ups.test.date", "input.voltage", "input.transfer.low", "input.transfer.high", "input.frequency", "output.voltage", "ups.load", "ups.realpower", "ups.realpower.nominal", "battery.charge", "battery.runtime", "battery.voltage", "ups.alarm", "ambient.temperature", "ambient.humidity"} {
			if t := x.Vars[k]; t != "" {
				y.Vars[k] = t
			}
		}
		y.CanTest, y.CanCut = testCommand(x.Commands) != "", u.canCut() && slices.Contains(x.Commands, cmdCut)
		if u.SNMP != nil {
			a := *u.SNMP
			y.HasCommunity, y.HasAuthKey, y.HasPrivKey = a.Community != "", a.AuthKey != "", a.PrivKey != ""
			a.Community, a.AuthKey, a.PrivKey = "", "", ""
			y.SNMP = &a
		}
		if o := s.timeline.lasting(u.source() + "/battery"); o != nil {
			y.OnBattery, y.Since = true, o.Time
		}
		for _, f := range append([]string{"battery", "silent"}, "low", "replace", "overload", "bypass", "off") {
			if o := s.timeline.lasting(u.source() + "/" + f); o != nil && y.State != levelBad {
				y.State = o.Level
			}
		}
		v.UPS = append(v.UPS, y)
	}
	machines := slices.Clone(st.Clients)
	if st.Host != nil {
		machines = append([]*Client{st.Host}, machines...)
	}
	for _, c := range machines {
		if c.Inventory == nil || c.ID != hostID && s.hub.get(c.ID) == nil {
			continue
		}
		from := c.ID
		if from == hostID {
			from = 0
		}
		for _, d := range c.Inventory.Devices {
			m, ok := ups.Known(d.Kind)
			if d.Bus != "usb" || !ok {
				continue
			}
			r := proto.USBRef{From: from, Kind: d.Kind, Serial: d.Serial, Port: d.ID, Name: d.Name}
			if !slices.ContainsFunc(st.UPS, func(u *UPS) bool { return u.USB != nil && u.USB.Same(r) }) {
				v.Found = append(v.Found, foundUPS{r, m.Maker, st.machineName(from)})
			}
		}
	}
	return v
}

// keepKeys takes over secrets of SNMP that were left empty, for the same device only.
func keepKeys(a, old *netscan.Access) {
	if a == nil || old == nil || a.Address != old.Address || a.Port != 0 && a.Port != old.Port {
		return
	}
	if a.Version == old.Version || a.Version != "3" && old.Version != "3" {
		a.Community = cmp.Or(a.Community, old.Community)
	}
	if a.Version == "3" && a.User == old.User {
		a.AuthKey, a.PrivKey = cmp.Or(a.AuthKey, old.AuthKey), cmp.Or(a.PrivKey, old.PrivKey)
	}
}

// testCommand is the one for a short battery test. CyberPower's network card has it
// under another name.
func testCommand(known []string) string {
	for _, c := range []string{"test.battery.start.quick", "test.battery.start"} {
		if slices.Contains(known, c) {
			return c
		}
	}
	return ""
}

func (s *Server) upsDo(ctx context.Context, u *UPS, command string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	d := proto.UPSDo{ID: u.ID, Command: command}
	if u.reader() == 0 {
		return s.power.reader.Do(ctx, d)
	}
	return s.send(ctx, u.reader(), proto.CmdUPSDo, d, 20*time.Second)
}

func (s *Server) powerRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	put := func(w http.ResponseWriter, r *http.Request) {
		var in UPS
		if !readJSON(w, r, &in) {
			return
		}
		in.ID = r.PathValue("id")
		if !s.save(w, func(st *State) error {
			old := st.ups(in.ID)
			if in.ID != "" && old == nil {
				return errors.New("no such UPS")
			}
			if old != nil {
				keepKeys(in.SNMP, old.SNMP)
			}
			for _, x := range st.UPS {
				if x != old && (in.USB != nil && x.USB != nil && x.USB.Same(*in.USB) || in.SNMP != nil && x.SNMP != nil && x.SNMP.Address == strings.TrimSpace(in.SNMP.Address)) {
					return fmt.Errorf("this is the UPS %s, which is in the list already", x.Name)
				}
			}
			if err := in.check(st); err != nil {
				return err
			}
			if old != nil {
				*old = in
				return nil
			}
			in.ID = randomHex(4)
			st.UPS = append(st.UPS, &in)
			st.tellAbout(AlertPower)
			return st.checkUPS()
		}) {
			return
		}
		s.events.add(r.Context(), 0, "UPS "+in.Name+" saved", nil)
		s.kickPower()
		writeJSON(w, map[string]string{"id": in.ID})
	}
	mux.HandleFunc("POST /api/ups", put)
	mux.HandleFunc("PUT /api/ups/{id}", put)
	mux.HandleFunc("DELETE /api/ups/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, name := r.PathValue("id"), ""
		if !s.save(w, func(st *State) error {
			u := st.ups(id)
			if u == nil {
				return errors.New("no such UPS")
			}
			name = u.Name
			st.UPS = slices.DeleteFunc(st.UPS, func(x *UPS) bool { return x.ID == id })
			st.tidyMaintenance()
			st.dropLimits("ups:" + id)
			return nil
		}) {
			return
		}
		s.power.mu.Lock()
		delete(s.power.m, id)
		s.power.mu.Unlock()
		s.dropLimits("ups:" + id)
		s.kickPower()
		s.events.add(r.Context(), 0, "UPS "+name+" removed", nil)
		writeJSON(w, ok)
	})
	mux.HandleFunc("POST /api/ups/{id}/test", func(w http.ResponseWriter, r *http.Request) {
		u := s.store.Get().ups(r.PathValue("id"))
		if u == nil {
			httpError(w, http.StatusNotFound, errors.New("no such UPS"))
			return
		}
		err := s.testUPS(r.Context(), u)
		s.events.add(r.Context(), 0, "Start the battery test of "+u.Name, err)
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, ok)
	})
}

// testUPS starts a short battery test.
func (s *Server) testUPS(ctx context.Context, u *UPS) error {
	if s.timeline.lasting(u.source()+"/battery") != nil {
		return errors.New("the UPS is on battery now")
	}
	x, _ := s.upsNow(u.ID)
	c := testCommand(x.Commands)
	if c == "" {
		return errors.New("this UPS can't be tested from here at the moment")
	}
	s.power.mu.Lock()
	s.power.live(u.ID).tested = time.Now()
	s.power.mu.Unlock()
	return s.upsDo(ctx, u, c)
}

// testLevel judges what a UPS says about its battery test.
func testLevel(result string) string {
	low := strings.ToLower(result)
	if strings.Contains(low, "fail") || strings.Contains(low, "warning") || strings.Contains(low, "error") || strings.Contains(low, "bad") {
		return levelWarn
	}
	return levelGood
}

// upsDir is where the drivers on this server keep their files. Nothing in it lasts.
func upsDir(c Config) string {
	if c.Dev {
		return filepath.Join(c.Root, "run/orch-ups")
	}
	return "/run/orch-ups"
}

func withoutKeys(a *netscan.Access) *netscan.Access {
	if a == nil {
		return nil
	}
	b := *a
	b.Community, b.AuthKey, b.PrivKey = "", "", ""
	return &b
}

func withoutUPSSecrets(l []*UPS) []*UPS {
	out := make([]*UPS, 0, len(l))
	for _, x := range l {
		y := *x
		y.SNMP = withoutKeys(x.SNMP)
		out = append(out, &y)
	}
	return out
}

// tellAbout turns the messages of a new kind on, once. Otherwise somebody who set up
// email long ago would not hear of a power cut.
func (s *State) tellAbout(kind string) {
	if slices.Contains(s.Told, kind) {
		return
	}
	s.Told = append(slices.Clone(s.Told), kind)
	if m := s.Mail; m != nil && len(m.Events) > 0 && !slices.Contains(m.Events, kind) {
		x := *m
		x.Events = append(slices.Clone(m.Events), kind)
		s.Mail = &x
	}
	if n := s.Notify; n != nil {
		if _, ok := n.Rules[kind]; !ok {
			r := AlertRule{Urgent: kind != AlertClimate && kind != AlertButton && kind != AlertSensor && kind != AlertMaintenance, Ways: []string{}}
			for _, w := range alertWays {
				if n.on(w) {
					r.Ways = append(r.Ways, w)
				}
			}
			if len(r.Ways) > 0 {
				x := *n
				if x.Rules = maps.Clone(n.Rules); x.Rules == nil {
					x.Rules = map[string]AlertRule{}
				}
				x.Rules[kind] = r
				s.Notify = &x
			}
		}
	}
}

func (s *State) dropLimits(source string) {
	if s.Measure == nil {
		return
	}
	m := *s.Measure
	m.Limits = maps.Clone(m.Limits)
	maps.DeleteFunc(m.Limits, func(k string, _ Limit) bool { return sourceOf(k) == source })
	s.Measure = &m
}

// powerFinding is for the lamp in the top bar.
func (s *Server) powerFinding(st *State) (finding, string) {
	if len(st.UPS) == 0 {
		return foundOff, "No UPS is set up"
	}
	worst, text := foundGood, ""
	for _, u := range st.UPS {
		for _, k := range []string{"battery", "low", "overload", "replace", "bypass", "off", "silent"} {
			m := s.timeline.lasting(u.source() + "/" + k)
			switch {
			case m == nil:
			case m.Level == levelBad:
				return foundFailure, m.Text
			case worst == foundGood:
				worst, text = foundWarning, m.Text
			}
		}
	}
	if worst == foundGood {
		text = "No UPS is on battery"
	}
	return worst, text
}
