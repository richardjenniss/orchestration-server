package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/richardjenniss/orchestration-server/internal/agent"
	"github.com/richardjenniss/orchestration-server/internal/mqtt"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Sensors: doors, motion, buttons and readers for badges. They come over MQTT (see
// sensormqtt.go) or are USB devices of a client or of this server. Here is what
// they are and what they say. What follows from that is in sensorrules.go, and who
// is in a room in presence.go.

// Kinds of sensors.
const (
	KindDoor     = "door"
	KindWindow   = "window"
	KindMotion   = "motion"   // somebody moved
	KindPresence = "presence" // somebody is there, also without moving
	KindButton   = "button"
	KindBadge    = "badge"   // reads cards and the like
	KindMeasure  = "measure" // only values, such as a temperature
)

var sensorKinds = []string{KindDoor, KindWindow, KindMotion, KindPresence, KindButton, KindBadge, KindMeasure}

// What a badge at a reader means.
const (
	TapToggle = "toggle" // in, and out again
	TapIn     = "in"
	TapOut    = "out"
)

// Room is a place with sensors.
type Room struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Hold is for how many minutes after the last motion somebody is still there.
	Hold int `json:"hold"`
	// Station is what Bluetooth receivers (ESPresense) call this room, when it is not its name.
	Station string `json:"station,omitempty"`
}

// Sensor is saved. It has one source: USB, Found or Topic.
type Sensor struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
	Room string `json:"room,omitempty"`

	USB  *proto.USBRef `json:"usb,omitempty"`
	Mode string        `json:"mode,omitempty"` // proto.SensorReader and so on
	Baud int           `json:"baud,omitempty"`

	Found string `json:"device,omitempty"` // key of a device that was found over MQTT

	Topic string `json:"topic,omitempty"` // entered by hand
	Field string `json:"field,omitempty"` // in a JSON message, such as state.contact
	// On and Off are the texts for open, motion and the like, and for the opposite. They
	// are for a topic and for the lines of a serial port.
	On  string `json:"onText,omitempty"`
	Off string `json:"offText,omitempty"`

	Invert bool         `json:"invert,omitempty"`
	Tap    string       `json:"tap,omitempty"` // for badges
	Silent int          `json:"silent"`        // hours without a word until it counts as broken, 0 for never
	Rules  []SensorRule `json:"rules"`
}

const (
	maxSensors = 500
	maxRooms   = 200
	maxMembers = 500
	maxRules   = 10
)

var (
	sensorIDRE = regexp.MustCompile(`^n[0-9a-f]{8}$`)
	roomIDRE   = regexp.MustCompile(`^m[0-9a-f]{8}$`)
	memberIDRE = regexp.MustCompile(`^w[0-9a-f]{8}$`)
	errSensor  = errors.New("that sensor does not exist any more")
)

func (s *State) sensor(id string) *Sensor {
	for _, x := range s.Sensors {
		if x.ID == id {
			return x
		}
	}
	return nil
}

func (s *State) room(id string) *Room {
	for _, x := range s.Rooms {
		if x.ID == id {
			return x
		}
	}
	return nil
}

func (s *State) roomName(id string) string {
	if r := s.room(id); r != nil {
		return r.Name
	}
	return ""
}

// place names a sensor with its room, for a message.
func (s *State) place(x *Sensor) string {
	if r := s.roomName(x.Room); r != "" && !strings.Contains(strings.ToLower(x.Name), strings.ToLower(r)) {
		return x.Name + " (" + r + ")"
	}
	return x.Name
}

// lasting says whether a sensor of this kind has two states.
func lasting(kind string) bool {
	return kind == KindDoor || kind == KindWindow || kind == KindMotion || kind == KindPresence
}

func cleanName(what, n string) (string, error) {
	n = strings.Join(strings.Fields(n), " ")
	if n == "" || utf8.RuneCountInString(n) > 60 || strings.ContainsFunc(n, unicode.IsControl) {
		return "", fmt.Errorf("enter a name for the %s, up to 60 characters", what)
	}
	return n, nil
}

func (s *State) putRoom(r *Room) (err error) {
	if r.Name, err = cleanName("room", r.Name); err != nil {
		return err
	}
	if slices.ContainsFunc(s.Rooms, func(x *Room) bool { return x.ID != r.ID && strings.EqualFold(x.Name, r.Name) }) {
		return errors.New("another room already has that name")
	}
	if r.Hold < 1 || r.Hold > 240 {
		return errors.New("the time after the last motion must be between 1 and 240 minutes")
	}
	if r.Station = strings.TrimSpace(r.Station); len(r.Station) > 100 || strings.ContainsAny(r.Station, "/+#") {
		return errors.New("the name of the Bluetooth receiver is not valid")
	}
	if r.ID != "" {
		old := s.room(r.ID)
		if old == nil {
			return errors.New("that room does not exist any more")
		}
		*old = *r
		return nil
	}
	if len(s.Rooms) >= maxRooms {
		return errors.New("there are too many rooms")
	}
	r.ID = "m" + randomHex(4)
	s.Rooms = append(s.Rooms, r)
	return nil
}

func (s *State) checkSensor(x *Sensor) (err error) {
	if x.Name, err = cleanName("sensor", x.Name); err != nil {
		return err
	}
	if !slices.Contains(sensorKinds, x.Kind) {
		return errors.New("choose what the sensor is")
	}
	if x.Room != "" && s.room(x.Room) == nil {
		return errors.New("that room does not exist any more")
	}
	n := 0
	for _, on := range []bool{x.USB != nil, x.Found != "", x.Topic != ""} {
		if on {
			n++
		}
	}
	if n != 1 || len(x.Found) > 300 {
		return errors.New("choose where the sensor is connected")
	}
	if x.USB == nil {
		x.Mode, x.Baud = "", 0
	} else {
		if err := checkUSBRef(x.USB); err != nil {
			return err
		}
		if x.USB.From == hostID {
			x.USB.From = 0
		}
		switch x.Mode {
		case proto.SensorReader, proto.SensorButton, proto.SensorPins:
			x.Baud = 0
		case proto.SensorSerial:
			if x.Baud == 0 {
				x.Baud = 9600
			}
			if !slices.Contains(proto.Bauds, x.Baud) {
				return errors.New("choose the speed of the serial port")
			}
		default:
			return errors.New("choose how the device reports")
		}
		if x.Mode == proto.SensorReader && x.Kind != KindBadge || x.Mode == proto.SensorButton && x.Kind != KindButton || x.Mode == proto.SensorPins && !lasting(x.Kind) && x.Kind != KindButton {
			return errors.New("a device that reports this way can't be such a sensor")
		}
	}
	if x.Topic = strings.TrimSpace(x.Topic); x.Topic == "" {
		x.Field = ""
	} else if err := mqtt.CheckTopic(x.Topic, false); err != nil {
		return err
	}
	if x.Kind == KindMeasure && x.Found == "" {
		return errors.New("only a device that was found by itself can be for measured values alone")
	}
	x.Field, x.On, x.Off = strings.TrimSpace(x.Field), strings.TrimSpace(x.On), strings.TrimSpace(x.Off)
	if len(x.Field) > 200 || len(x.On) > 200 || len(x.Off) > 200 {
		return errors.New("the field or a text is too long")
	}
	if x.Found != "" || x.USB != nil && x.Mode != proto.SensorSerial {
		x.On, x.Off = "", ""
	} else if lasting(x.Kind) && (x.On == "" || strings.EqualFold(x.On, x.Off)) {
		return errors.New("enter what the sensor sends, such as open and closed")
	}
	if x.Kind != KindBadge {
		x.Tap = ""
	} else if x.Tap == "" {
		x.Tap = TapToggle
	} else if x.Tap != TapToggle && x.Tap != TapIn && x.Tap != TapOut {
		return errors.New("choose what a badge means at this reader")
	}
	if x.Silent < 0 || x.Silent > 24*60 {
		return errors.New("the hours without a word must be between 0 and 1440")
	}
	if len(x.Rules) > maxRules {
		return fmt.Errorf("a sensor can have up to %d rules", maxRules)
	}
	if x.Rules == nil {
		x.Rules = []SensorRule{}
	}
	for i := range x.Rules {
		if err := s.checkRule(x, &x.Rules[i]); err != nil {
			return err
		}
	}
	for _, y := range s.Sensors {
		if y.ID == x.ID {
			continue
		}
		if strings.EqualFold(y.Name, x.Name) && y.Room == x.Room {
			return errors.New("another sensor in this room already has that name")
		}
		if x.USB != nil && y.USB != nil && x.USB.Same(*y.USB) || x.Found != "" && x.Found == y.Found {
			return fmt.Errorf("this device is the sensor %s already", y.Name)
		}
	}
	return nil
}

func (s *State) putSensor(x *Sensor) error {
	if err := s.checkSensor(x); err != nil {
		return err
	}
	s.tellAbout(AlertSensor)
	for _, r := range x.Rules {
		if r.Notice {
			s.tellAbout(alertOfKind[x.Kind])
		}
	}
	if x.ID != "" {
		old := s.sensor(x.ID)
		if old == nil {
			return errSensor
		}
		*old = *x
		return nil
	}
	if len(s.Sensors) >= maxSensors {
		return errors.New("there are too many sensors")
	}
	x.ID = "n" + randomHex(4)
	s.Sensors = append(s.Sensors, x)
	return nil
}

// checkSensors is for a backup that is restored.
func (s *State) checkSensors() error {
	bad := errors.New("its list of sensors or rooms is damaged")
	ids := map[string]bool{}
	for _, r := range s.Rooms {
		if r == nil || !roomIDRE.MatchString(r.ID) || ids[r.ID] {
			return bad
		}
		ids[r.ID] = true
	}
	for _, x := range s.Sensors {
		if x == nil || !sensorIDRE.MatchString(x.ID) || ids[x.ID] || s.checkSensor(x) != nil {
			return bad
		}
		ids[x.ID] = true
	}
	for _, m := range s.Members {
		if m == nil || !memberIDRE.MatchString(m.ID) || ids[m.ID] {
			return bad
		}
		ids[m.ID] = true
	}
	return nil
}

// ---- what they say ----

// sensorLive is what is known about a sensor since the server started.
type sensorLive struct {
	Known   bool      `json:"known"` // On has a meaning
	On      bool      `json:"on"`
	Since   time.Time `json:"since,omitzero"`
	Seen    time.Time `json:"seen,omitzero"` // it has said something
	Last    string    `json:"last,omitempty"`
	LastAt  time.Time `json:"lastAt,omitzero"` // a button was pressed or a badge was read
	Battery *int      `json:"battery,omitempty"`
	Low     *bool     `json:"low,omitempty"` // the battery, as the device itself says
	Error   string    `json:"error,omitempty"`
	Values  []Value   `json:"values"` // measured, by name

	silent bool
	moved  time.Time // motion, the last time
	rules  map[string]*ruleLive
}

// Value is something measured that a sensor has besides.
type Value struct {
	What  string  `json:"what"`
	Value float64 `json:"value"`
	Unit  string  `json:"unit"`
}

type sensorHub struct {
	kick chan struct{}
	own  *agent.Sensors // the USB devices of this server
	mq   *mqtt.Client
	pub  publisher
	// broker is mqttBroker, or the one of a test.
	broker func() (addr, user, password string, ca []byte, ok bool)

	mu      sync.Mutex
	started time.Time
	live    map[string]*sensorLive
	found   map[string]*foundDevice // over MQTT, by key
	parts   map[string]foundPart    // what a discovery topic had said
	byTopic map[string][]route
	topics  map[string]func() // subscriptions, by topic
	mqErr   string
	here    map[string]*Stay // who is where, by member
	tags    map[string]*tagSeen
	unknown []unknownBadge
	taps    map[string]time.Time
	rooms   map[string]*roomLive
	dirty   bool // here has changed since it was saved
}

func (s *Server) initSensors() {
	h := &s.sense
	h.kick, h.started = make(chan struct{}, 1), time.Now()
	h.live, h.found, h.parts = map[string]*sensorLive{}, map[string]*foundDevice{}, map[string]foundPart{}
	h.byTopic, h.topics = map[string][]route{}, map[string]func(){}
	h.here, h.tags, h.taps, h.rooms = map[string]*Stay{}, map[string]*tagSeen{}, map[string]time.Time{}, map[string]*roomLive{}
	h.own = agent.NewSensors(h.look)
	h.pub.sent = map[string]string{}
	h.broker = s.mqttBroker
	s.loadPresence()
	s.initMQTT()
}

func (h *sensorHub) look() {
	select {
	case h.kick <- struct{}{}:
	default:
	}
}

// of returns what is known about a sensor. It needs the lock.
func (h *sensorHub) of(id string) *sensorLive {
	l := h.live[id]
	if l == nil {
		l = &sensorLive{Values: []Value{}, rules: map[string]*ruleLive{}}
		h.live[id] = l
	}
	return l
}

func (s *Server) watchSensors() {
	go s.sense.mq.Run(s.ctx)
	go func() {
		for {
			e, done, err := s.sense.own.Next(s.ctx)
			if err != nil {
				return
			}
			done(true)
			s.usbSensed(0, &e)
		}
	}()
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			s.savePresence()
			return
		case <-t.C:
		case <-s.sense.kick:
		}
		st := s.store.Get()
		s.followSensors(st)
		s.followTopics(st)
		s.sensorClock(st, time.Now())
		s.publishAll(st)
		s.savePresence()
	}
}

// seen notes that a sensor works.
func (l *sensorLive) seen(at time.Time) {
	if at.After(l.Seen) {
		l.Seen = at
	}
}

// sensorState takes the state of a door, of motion and so on.
func (s *Server) sensorState(id string, on bool, at time.Time) {
	st := s.store.Get()
	x := st.sensor(id)
	if x == nil {
		return
	}
	on = on != x.Invert
	s.sense.mu.Lock()
	l := s.sense.of(id)
	l.seen(at)
	first := !l.Known
	if l.Known && l.On == on {
		s.sense.mu.Unlock()
		return
	}
	l.Known, l.On, l.Since = true, on, at
	if on || !first {
		l.moved = at
	}
	s.sense.mu.Unlock()
	if x.Kind == KindButton { // wired like a switch
		if on && !first {
			s.sensorPressed(id, "", at)
		}
		return
	}
	if !lasting(x.Kind) {
		return
	}
	if door := x.Kind == KindDoor || x.Kind == KindWindow; door {
		s.noteDoor(st, x, on, at)
	}
	// After a restart, a door that was open already is known: its alert is still there,
	// and so is its entry in the timeline. Motion is just a state then.
	if !first || x.Kind == KindDoor || x.Kind == KindWindow {
		what := OnOff
		if on {
			what = OnOn
		}
		s.runRules(st, x, what, at)
	}
	s.roomsNow(st, time.Now())
	s.sense.look()
}

func (s *Server) noteDoor(st *State, x *Sensor, open bool, at time.Time) {
	key := "door:" + x.ID
	if open {
		s.timeline.add(Moment{Key: key, Kind: MomentDoor, Time: at, Text: x.Name + " open", Room: st.roomName(x.Room), Source: "sensor:" + x.ID})
	} else {
		s.timeline.over(key, at, "")
	}
}

// sensorPressed is for a button. key tells the buttons of one device apart.
func (s *Server) sensorPressed(id, key string, at time.Time) {
	st := s.store.Get()
	x := st.sensor(id)
	if x == nil || x.Kind != KindButton {
		return
	}
	s.sense.mu.Lock()
	l := s.sense.of(id)
	l.seen(at)
	l.Last, l.LastAt = clip(key, 60), at
	s.sense.mu.Unlock()
	t := x.Name + " pressed"
	if key != "" {
		t += " (" + clip(key, 60) + ")"
	}
	s.timeline.add(Moment{Kind: MomentPresence, Time: at, Text: t, Room: st.roomName(x.Room), Source: "sensor:" + x.ID})
	s.publishEvent(x, map[string]any{"event": "press", "key": key})
	s.runRules(st, x, OnPress, at)
}

// sensorText is for a line that a device sent, or the message of a topic.
func (s *Server) sensorText(x *Sensor, text string, at time.Time) {
	switch {
	case x.Kind == KindBadge:
		s.badgeRead(x.ID, text, at)
	case x.Kind == KindButton:
		if x.On == "" || strings.EqualFold(text, x.On) {
			s.sensorPressed(x.ID, text, at)
		}
	case strings.EqualFold(text, x.On):
		s.sensorState(x.ID, true, at)
	case x.Off == "" || strings.EqualFold(text, x.Off):
		if x.Off == "" && x.USB != nil { // a serial port may say other things too
			return
		}
		s.sensorState(x.ID, false, at)
	}
}

// sensorValue takes something measured. The battery stays here.
func (s *Server) sensorValue(id, what string, v float64, unit string, at time.Time) {
	st := s.store.Get()
	x := st.sensor(id)
	if x == nil {
		return
	}
	s.sense.mu.Lock()
	l := s.sense.of(id)
	l.seen(at)
	if what == "battery" {
		n := int(max(0, min(100, v)))
		l.Battery = &n
		s.sense.mu.Unlock()
		return
	}
	i := slices.IndexFunc(l.Values, func(y Value) bool { return y.What == what })
	if i < 0 {
		i = len(l.Values)
		l.Values = append(l.Values, Value{})
	}
	l.Values[i] = Value{what, v, unit}
	slices.SortFunc(l.Values, func(a, b Value) int { return strings.Compare(a.What, b.What) })
	s.sense.mu.Unlock()
	s.sensorReading(x.ID, x.Name, st.roomName(x.Room), what, v, unit, at)
}

// ---- USB ----

// usbSensed takes what a USB device of a client said, or of this server with 0.
func (s *Server) usbSensed(client int, e *proto.SensorEvent) {
	x := s.store.Get().sensor(e.ID)
	if x == nil || x.USB == nil || x.USB.From != client || e.Check() != nil {
		return
	}
	at := time.Now().Add(-time.Duration(min(e.Ago, (7*24*time.Hour).Milliseconds())) * time.Millisecond)
	switch {
	case e.What == proto.SensorPin && x.Mode == proto.SensorPins:
		// A switch at a door is closed while the door is.
		s.sensorState(x.ID, e.On != (x.Kind == KindDoor || x.Kind == KindWindow), at)
	case e.What == proto.SensorPress && x.Mode == proto.SensorButton:
		s.sensorPressed(x.ID, keyName(e.Text), at)
	case e.What == proto.SensorText && (x.Mode == proto.SensorReader || x.Mode == proto.SensorSerial):
		s.sensorText(x, e.Text, at)
	}
}

var keyNames = map[string]string{"28": "Enter", "96": "Enter", "57": "Space", "1": "Esc", "15": "Tab", "14": "Backspace", "103": "Up", "108": "Down", "105": "Left", "106": "Right", "104": "Page Up", "109": "Page Down", "115": "Volume up", "114": "Volume down", "113": "Mute", "164": "Play", "272": "Left button", "273": "Right button", "274": "Middle button"}

// keyName names a key by its number in Linux.
func keyName(code string) string {
	if n := keyNames[code]; n != "" {
		return n
	}
	n, _ := strconv.Atoi(code)
	const row1, row2, row3 = "QWERTYUIOP", "ASDFGHJKL", "ZXCVBNM"
	switch {
	case n >= 2 && n <= 10:
		return strconv.Itoa(n - 1)
	case n == 11:
		return "0"
	case n >= 16 && n < 16+len(row1):
		return row1[n-16 : n-15]
	case n >= 30 && n < 30+len(row2):
		return row2[n-30 : n-29]
	case n >= 44 && n < 44+len(row3):
		return row3[n-44 : n-43]
	case n >= 59 && n <= 68:
		return "F" + strconv.Itoa(n-58)
	}
	return "Key " + code
}

// sensorAt is the sensor in a USB port, or nil.
func (s *Server) sensorAt(st *State, at usbPort) *Sensor {
	for _, x := range st.Sensors {
		if x.USB == nil || x.USB.From != at.From {
			continue
		}
		if l, _, err := s.usbDevices(st, at.From); err == nil {
			if d, err := x.USB.Find(l); err == nil && d.ID == at.Port {
				return x
			}
		}
	}
	return nil
}

// followSensors tells each machine which of its USB devices are sensors, and learns
// how they are doing.
func (s *Server) followSensors(st *State) {
	lists, errs := map[int][]proto.USBSensor{}, map[string]string{}
	for _, x := range st.Sensors {
		if x.USB == nil {
			continue
		}
		l, _, err := s.usbDevices(st, x.USB.From)
		var d *proto.Device
		if err == nil {
			d, err = x.USB.Find(l)
		}
		if err == nil {
			err = s.usbTakenBy(st, usbPort{x.USB.From, d.ID}, false)
		}
		if err != nil {
			errs[x.ID] = err.Error()
			continue
		}
		lists[x.USB.From] = append(lists[x.USB.From], proto.USBSensor{ID: x.ID, Port: d.ID, Kind: d.Kind, Mode: x.Mode, Baud: x.Baud})
	}
	learn := func(l []proto.USBSensor, status []proto.SensorStatus) {
		for _, x := range l {
			i := slices.IndexFunc(status, func(y proto.SensorStatus) bool { return y.ID == x.ID })
			if i < 0 {
				errs[x.ID] = "it is being connected"
			} else if status[i].Error != "" {
				errs[x.ID] = status[i].Error
			}
		}
	}
	if b, _ := json.Marshal(lists[0]); !bytes.Equal(b, s.sense.pub.own) {
		if err := s.sense.own.Set(lists[0]); err == nil {
			s.sense.pub.own = b
		}
	}
	learn(lists[0], s.sense.own.Status())
	for _, c := range st.Clients {
		a := s.hub.get(c.ID)
		if a == nil || a.version != Version {
			continue
		}
		want := lists[c.ID]
		b, _ := json.Marshal(want)
		a.mu.Lock()
		var status []proto.SensorStatus
		if a.status != nil {
			status = a.status.Sensors
		}
		same := a.sensors == string(b) || a.sensors == "" && len(want) == 0 && a.status != nil && len(status) == 0
		now := a.status != nil && !a.sensorsBusy
		if now && !same {
			a.sensorsBusy = true
		}
		a.mu.Unlock()
		learn(want, status)
		if same || !now {
			continue
		}
		go func() {
			ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
			defer cancel()
			err := a.call(ctx, proto.CmdSensors, want)
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.sensorsBusy = false; err == nil {
				a.sensors = string(b)
			}
		}()
	}
	now := time.Now()
	s.sense.mu.Lock()
	defer s.sense.mu.Unlock()
	for _, x := range st.Sensors {
		if x.USB == nil {
			continue
		}
		l := s.sense.of(x.ID)
		if l.Error = errs[x.ID]; l.Error == "" {
			l.seen(now)
		}
	}
	for id := range maps.Keys(s.sense.live) {
		if st.sensor(id) == nil {
			delete(s.sense.live, id)
		}
	}
}

// ---- trouble ----

const lowBattery = 15 // percent

// sensorClock looks at what only time brings: rules that wait, sensors that went silent,
// empty batteries, and people who left.
func (s *Server) sensorClock(st *State, now time.Time) {
	for _, x := range st.Sensors {
		s.waitingRules(st, x, now)
		s.sense.mu.Lock()
		l := s.sense.of(x.ID)
		since := l.Seen
		if since.IsZero() {
			since = s.sense.started
		}
		quiet := x.Silent > 0 && now.Sub(since) > time.Duration(x.Silent)*time.Hour
		l.silent = quiet
		why := "It has not reported anything since " + since.In(st.zone()).Format("2006-01-02 15:04") + "."
		if l.Error != "" {
			why = sentenceOf(l.Error) + "."
		}
		said := l.Low != nil && *l.Low
		low := said || l.Battery != nil && *l.Battery <= lowBattery
		fine := !said && (l.Battery != nil && *l.Battery > lowBattery+5 || l.Battery == nil && l.Low != nil)
		level := ""
		if l.Battery != nil {
			level = fmt.Sprintf(" It is at %d%%.", *l.Battery)
		}
		s.sense.mu.Unlock()
		if quiet {
			s.alert(AlertSensor, "silent:"+x.ID, 0, "The sensor "+st.place(x)+" no longer reports", why+"\n\nCheck its battery and its distance to the receiver, or whether the PC that it is plugged into is on.")
		} else {
			s.alertOver(AlertSensor, "silent:"+x.ID)
		}
		if low {
			s.alert(AlertSensor, "battery:"+x.ID, 0, "The battery of the sensor "+st.place(x)+" is nearly empty", "Replace the battery soon."+level)
		} else if fine {
			s.alertOver(AlertSensor, "battery:"+x.ID)
		}
	}
	s.sense.mu.Lock()
	s.leaveAll(st, now)
	s.sense.mu.Unlock()
	s.roomsNow(st, now)
}

// forgetSensor ends everything that lasts about a sensor that is deleted.
func (s *Server) forgetSensor(x *Sensor) {
	now := time.Now()
	s.timeline.over("door:"+x.ID, now, "The sensor was removed.")
	for _, r := range x.Rules {
		s.alertOver(alertOfKind[x.Kind], x.ID+"/"+r.ID)
	}
	s.alertOver(AlertSensor, "silent:"+x.ID)
	s.alertOver(AlertSensor, "battery:"+x.ID)
	s.sense.mu.Lock()
	delete(s.sense.live, x.ID)
	s.sense.mu.Unlock()
	s.sense.look()
}
