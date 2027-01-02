package server

import (
	"cmp"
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

	"github.com/richardjenniss/orchestration-server/internal/mqtt"
)

// Sensors over MQTT. The server keeps one connection to its own broker. Devices are
// found in two ways: Zigbee2MQTT publishes a list of them, and many others announce
// themselves in the format that Home Assistant made common. What else there is can be
// entered by hand, as a topic.

const (
	zigbeeBase     = "zigbee2mqtt"
	haBase         = "homeassistant"
	ownBase        = "orchestration" // what this server publishes
	espresense     = "espresense/devices"
	maxMQTTDevices = 1000
	maxMQTTParts   = 20000
)

// foundDevice is a device that announced itself.
type foundDevice struct {
	Key   string   `json:"key"`
	Name  string   `json:"name"`
	Model string   `json:"model"`
	Via   string   `json:"via"`  // Zigbee2MQTT or MQTT
	Room  string   `json:"room"` // as the device says
	Kind  string   `json:"kind"` // what it seems to be
	What  []string `json:"what"`
	parts []part
}

// foundPart is what one discovery topic said.
type foundPart struct {
	device foundDevice
	parts  []part
}

// Kinds of parts.
const (
	partState  = "state"  // on or off
	partNumber = "number" // measured
	partPress  = "press"  // a button
	partBadge  = "badge"  // a tag that was read
	partOnline = "online" // whether the device is there
)

// part is one thing that a device reports.
type part struct {
	kind    string
	what    string // Home Assistant's device class
	unit    string
	topic   string
	path    []string // in a JSON message
	on, off string   // for partState and partOnline. For partPress, on is the only text that counts
	label   string   // of a button
}

// route leads from a topic to a part of a sensor.
type route struct {
	sensor string
	part
}

// Which device classes make which kind of sensor.
var classKinds = map[string]string{"door": KindDoor, "garage_door": KindDoor, "opening": KindDoor, "window": KindWindow, "motion": KindMotion, "moving": KindMotion, "vibration": KindMotion, "occupancy": KindPresence, "presence": KindPresence}

// fits says whether a class is the state of a sensor of this kind.
func fits(kind, class string) bool {
	k := classKinds[class]
	same := func(a, b string) bool { return k == a && kind == b || k == b && kind == a }
	return k != "" && (k == kind || same(KindDoor, KindWindow) || same(KindMotion, KindPresence))
}

func (s *Server) initMQTT() {
	h := &s.sense
	h.mqErr = "there is no MQTT broker on this server yet"
	h.mq = mqtt.New(func() (mqtt.Options, error) {
		addr, user, password, ca, ok := h.broker()
		if !ok {
			return mqtt.Options{}, errors.New("there is no MQTT broker on this server, or it is off")
		}
		return mqtt.Options{Addr: addr, User: user, Password: password, CA: ca, Plain: ca == nil, ID: "orchestration-server", WillTopic: ownBase + "/status", Will: []byte("offline")}, nil
	})
	h.mq.Changed = func(err error) {
		h.mu.Lock()
		h.mqErr = errText(err)
		h.mu.Unlock()
		if err == nil {
			h.pub.reset()
		}
		h.look()
	}
	listen := func(filter string, f mqtt.Handler) {
		if _, err := h.mq.Subscribe(filter, f); err != nil {
			panic(err)
		}
	}
	listen(zigbeeBase+"/bridge/devices", func(_ string, b []byte, _ bool) { s.zigbeeDevices(b) })
	listen(haBase+"/#", func(t string, b []byte, _ bool) { s.announced(t, b) })
	listen(espresense+"/+/+", func(t string, b []byte, kept bool) {
		if !kept {
			s.tagHeard(t, b, time.Now())
		}
	})
	listen(ownBase+"/#", h.pub.heard)
	listen(haBase+"/+/"+ownBase+"/#", h.pub.heard)
}

// mqttListen is for other parts of the server. f must be quick.
func (s *Server) mqttListen(filter string, f func(topic string, payload []byte, retained bool)) (stop func(), err error) {
	return s.sense.mq.Subscribe(filter, f)
}

func (s *Server) mqttPublish(topic string, payload []byte, retain bool) error {
	return s.sense.mq.Publish(s.ctx, topic, payload, retain)
}

// ---- Zigbee2MQTT ----

type zigbeeExpose struct {
	Type     string         `json:"type"`
	Name     string         `json:"name"`
	Property string         `json:"property"`
	Unit     string         `json:"unit"`
	Category string         `json:"category"`
	ValueOn  any            `json:"value_on"`
	ValueOff any            `json:"value_off"`
	Access   int            `json:"access"`
	Features []zigbeeExpose `json:"features"`
}

// Names of Zigbee2MQTT that Home Assistant calls otherwise.
var zigbeeClasses = map[string]string{"contact": "door", "occupancy": "motion", "presence": "presence", "vibration": "vibration", "moving": "moving", "water_leak": "moisture", "gas": "gas", "smoke": "smoke", "carbon_monoxide": "carbon_monoxide", "co2": "carbon_dioxide", "illuminance_lux": "illuminance", "soil_moisture": "moisture_level", "battery_low": "battery_low", "tamper": "tamper", "voc": "volatile_organic_compounds"}

func (s *Server) zigbeeDevices(b []byte) {
	var l []struct {
		IEEE       string `json:"ieee_address"`
		Type       string `json:"type"`
		Name       string `json:"friendly_name"`
		Disabled   bool   `json:"disabled"`
		Definition *struct {
			Model       string         `json:"model"`
			Vendor      string         `json:"vendor"`
			Description string         `json:"description"`
			Exposes     []zigbeeExpose `json:"exposes"`
		} `json:"definition"`
	}
	if json.Unmarshal(b, &l) != nil {
		return
	}
	found := map[string]*foundDevice{}
	for _, x := range l {
		if x.Type == "Coordinator" || x.Definition == nil || x.Disabled || x.IEEE == "" || len(found) >= maxMQTTDevices || mqtt.CheckTopic(x.Name, false) != nil {
			continue
		}
		topic := zigbeeBase + "/" + x.Name
		d := &foundDevice{Key: "zigbee:" + x.IEEE, Name: clip(x.Name, 60), Model: clip(strings.TrimSpace(x.Definition.Vendor+" "+x.Definition.Model+", "+x.Definition.Description), 200), Via: "Zigbee2MQTT"}
		for _, e := range x.Definition.Exposes {
			name := cmp.Or(e.Property, e.Name)
			p := part{topic: topic, path: []string{name}, what: cmp.Or(zigbeeClasses[name], name), unit: e.Unit}
			switch {
			case name == "" || name == "linkquality" || e.Category == "config":
				continue
			case e.Type == "enum" && name == "action":
				p.kind = partPress
			case e.Type == "binary" && (classKinds[p.what] != "" || alarmClass[p.what] || p.what == "battery_low"):
				p.kind, p.on, p.off = partState, textOf(e.ValueOn), textOf(e.ValueOff)
			case e.Type == "numeric" && (e.Category == "" || name == "battery"):
				p.kind = partNumber
			default:
				continue
			}
			d.parts = append(d.parts, p)
		}
		d.parts = append(d.parts, part{kind: partOnline, topic: topic + "/availability", path: []string{"state"}, on: "online", off: "offline"})
		d.describe()
		found[d.Key] = d
	}
	h := &s.sense
	h.mu.Lock()
	maps.DeleteFunc(h.found, func(k string, _ *foundDevice) bool { return strings.HasPrefix(k, "zigbee:") })
	maps.Copy(h.found, found)
	h.mu.Unlock()
	h.look()
}

// Classes of states that the history keeps as 0 and 1.
var alarmClass = map[string]bool{"smoke": true, "gas": true, "moisture": true, "carbon_monoxide": true, "heat": true, "problem": true, "safety": true, "tamper": true, "power": true, "cold": true}

// describe finds out what a device seems to be.
func (d *foundDevice) describe() {
	d.Kind, d.What = "", []string{}
	rank := map[string]int{KindDoor: 6, KindWindow: 6, KindPresence: 5, KindMotion: 4, KindBadge: 7, KindButton: 3, KindMeasure: 1}
	for _, p := range d.parts {
		k := ""
		switch p.kind {
		case partState:
			k = cmp.Or(classKinds[p.what], KindMeasure)
			if p.what == "vibration" {
				k = KindMeasure // a door often has that besides
			}
		case partNumber:
			k = KindMeasure
		case partPress:
			k = KindButton
		case partBadge:
			k = KindBadge
		default:
			continue
		}
		if w := strings.ReplaceAll(cmp.Or(p.what, p.kind), "_", " "); !slices.Contains(d.What, w) {
			d.What = append(d.What, w)
		}
		if rank[k] > rank[d.Kind] {
			d.Kind = k
		}
	}
	d.Kind = cmp.Or(d.Kind, KindMeasure)
	slices.Sort(d.What)
}

// textOf makes a text of a value in JSON, as it is compared.
func textOf(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// ---- the format of Home Assistant ----

// Short names that devices may use in their announcements.
var haShort = map[string]string{"stat_t": "state_topic", "t": "topic", "val_tpl": "value_template", "pl_on": "payload_on", "pl_off": "payload_off", "pl": "payload", "dev_cla": "device_class", "unit_of_meas": "unit_of_measurement",
	"uniq_id": "unique_id", "dev": "device", "avty": "availability", "avty_t": "availability_topic", "avty_tpl": "availability_template", "pl_avail": "payload_available", "pl_not_avail": "payload_not_available",
	"ids": "identifiers", "cns": "connections", "mf": "manufacturer", "mdl": "model", "sa": "suggested_area", "ent_cat": "entity_category", "stype": "subtype", "cmps": "components", "p": "platform", "atype": "automation_type"}

func haLong(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, y := range x {
			out[cmp.Or(haShort[k], k)] = haLong(y)
		}
		return out
	case []any:
		for i := range x {
			x[i] = haLong(x[i])
		}
	}
	return v
}

var (
	templateRE     = regexp.MustCompile(`^\{\{\s*value_json((?:\.\w+|\[\s*(?:'[^']+'|"[^"]+"|\d+)\s*\])+)\s*(?:\|[^{}]*)?\}\}$`)
	templateStepRE = regexp.MustCompile(`\.(\w+)|\[\s*(?:'([^']+)'|"([^"]+)"|(\d+))\s*\]`)
	plainRE        = regexp.MustCompile(`^(\{\{\s*value\s*(\|[^{}]*)?\}\})?$`)
)

// templatePath understands the simple templates that only name a field. Others are
// small programs, which this server does not run.
func templatePath(t string) (path []string, ok bool) {
	t = strings.TrimSpace(t)
	if plainRE.MatchString(t) {
		return nil, true
	}
	m := templateRE.FindStringSubmatch(t)
	if m == nil {
		return nil, false
	}
	for _, x := range templateStepRE.FindAllStringSubmatch(m[1], -1) {
		path = append(path, cmp.Or(x[1], x[2], x[3], x[4]))
	}
	return path, true
}

// announced takes one message of homeassistant/<component>/[<node>/]<object>/config.
func (s *Server) announced(topic string, b []byte) {
	l := strings.Split(topic, "/")
	if len(l) < 4 || l[len(l)-1] != "config" || l[2] == ownBase {
		return
	}
	h := &s.sense
	h.mu.Lock()
	defer h.mu.Unlock()
	old, had := h.parts[topic]
	var now foundPart
	if len(b) > 0 {
		now = announcement(l[1], topic, b)
	}
	if len(now.parts) == 0 {
		if !had {
			return
		}
		delete(h.parts, topic)
	} else if had || len(h.parts) < maxMQTTParts {
		h.parts[topic] = now
	}
	for _, k := range slices.Compact([]string{old.device.Key, now.device.Key}) {
		if k != "" {
			h.collect(k)
		}
	}
	h.look()
}

// collect puts a device together from its announcements. It needs the lock.
func (h *sensorHub) collect(key string) {
	var d *foundDevice
	for _, t := range slices.Sorted(maps.Keys(h.parts)) {
		p := h.parts[t]
		if p.device.Key != key {
			continue
		}
		if d == nil {
			x := p.device
			d = &x
		}
		for _, q := range p.parts {
			if !slices.ContainsFunc(d.parts, func(y part) bool { return y.same(&q) }) {
				d.parts = append(d.parts, q)
			}
		}
	}
	if d == nil {
		delete(h.found, key)
		return
	}
	if h.found[key] == nil && len(h.found) >= maxMQTTDevices {
		return
	}
	d.describe()
	h.found[key] = d
}

func (p *part) same(q *part) bool {
	return p.kind == q.kind && p.topic == q.topic && p.what == q.what && p.on == q.on && slices.Equal(p.path, q.path)
}

func announcement(component, topic string, b []byte) (out foundPart) {
	var raw any
	if json.Unmarshal(b, &raw) != nil {
		return out
	}
	m, _ := haLong(raw).(map[string]any)
	if m == nil {
		return out
	}
	str := func(m map[string]any, k string) string { return strings.TrimSpace(textOf(m[k])) }
	dev, _ := m["device"].(map[string]any)
	id := ""
	switch x := dev["identifiers"].(type) {
	case string:
		id = x
	case []any:
		if len(x) > 0 {
			id = textOf(x[0])
		}
	}
	if id == "" {
		if c, _ := dev["connections"].([]any); len(c) > 0 {
			id = textOf(c[0])
		}
	}
	if strings.HasPrefix(id, "zigbee2mqtt_") || strings.HasPrefix(id, ownBase) {
		return out // known already, with more about it
	}
	d := foundDevice{Key: "ha:" + clip(cmp.Or(id, str(m, "unique_id"), topic), 250), Name: clip(cmp.Or(str(dev, "name"), str(m, "name"), id), 60), Via: "MQTT", Room: clip(str(dev, "suggested_area"), 60),
		Model: clip(strings.TrimSpace(str(dev, "manufacturer")+" "+str(dev, "model")), 200)}
	comps := map[string]map[string]any{component: m}
	if component == "device" { // all parts of a device in one message
		comps = map[string]map[string]any{}
		l, _ := m["components"].(map[string]any)
		for k, v := range l {
			if x, _ := v.(map[string]any); x != nil {
				for _, n := range []string{"state_topic", "availability", "availability_topic", "availability_template", "payload_available", "payload_not_available", "~"} {
					if x[n] == nil && m[n] != nil {
						x[n] = m[n]
					}
				}
				comps[k] = x
			}
		}
	}
	for _, k := range slices.Sorted(maps.Keys(comps)) {
		x := comps[k]
		kind := component
		if component == "device" {
			kind = str(x, "platform")
		}
		base := str(x, "~")
		full := func(t string) string {
			if base != "" {
				if r, ok := strings.CutPrefix(t, "~"); ok {
					t = base + r
				} else if r, ok := strings.CutSuffix(t, "~"); ok {
					t = r + base
				}
			}
			return t
		}
		p := part{topic: full(cmp.Or(str(x, "state_topic"), str(x, "topic"))), what: str(x, "device_class"), unit: str(x, "unit_of_measurement")}
		path, ok := templatePath(str(x, "value_template"))
		if !ok || mqtt.CheckTopic(p.topic, false) != nil {
			continue
		}
		p.path = path
		switch kind {
		case "binary_sensor":
			if p.what == "battery" {
				p.what = "battery_low"
			}
			if classKinds[p.what] == "" && !alarmClass[p.what] && p.what != "battery_low" {
				continue
			}
			p.kind, p.on, p.off = partState, cmp.Or(str(x, "payload_on"), "ON"), cmp.Or(str(x, "payload_off"), "OFF")
		case "sensor":
			if c := str(x, "entity_category"); p.what == "" || p.what == "timestamp" || p.what == "enum" || c != "" && p.what != "battery" {
				continue
			}
			p.kind = partNumber
		case "event":
			if p.what != "" && p.what != "button" && p.what != "doorbell" {
				continue
			}
			p.kind, p.what = partPress, ""
			if p.path == nil {
				p.path = []string{"event_type"}
			}
		case "device_automation":
			if !strings.HasPrefix(str(x, "type"), "button_") && str(x, "type") != "action" && str(x, "type") != "click" {
				continue
			}
			p.kind, p.on, p.what = partPress, str(x, "payload"), ""
			p.label = strings.ReplaceAll(strings.TrimSpace(str(x, "subtype")+" "+str(x, "type")), "_", " ")
		case "tag":
			p.kind, p.what = partBadge, ""
		default:
			continue
		}
		out.parts = append(out.parts, p)
		av := []any{map[string]any{"topic": x["availability_topic"], "value_template": x["availability_template"]}}
		if l, ok := x["availability"].([]any); ok {
			av = l
		}
		for _, a := range av {
			a, _ := a.(map[string]any)
			t := full(str(a, "topic"))
			path, ok := templatePath(str(a, "value_template"))
			if t == "" || !ok || mqtt.CheckTopic(t, false) != nil {
				continue
			}
			q := part{kind: partOnline, topic: t, path: path, on: cmp.Or(str(a, "payload_available"), str(x, "payload_available"), "online"), off: cmp.Or(str(a, "payload_not_available"), str(x, "payload_not_available"), "offline")}
			if !slices.ContainsFunc(out.parts, func(y part) bool { return y.same(&q) }) {
				out.parts = append(out.parts, q)
			}
		}
	}
	out.device = d
	return out
}

// ---- messages ----

// routes lists what the topics of a sensor mean.
func (x *Sensor) routes(d *foundDevice) (out []route) {
	if x.Topic != "" {
		p := part{topic: x.Topic, kind: "hand"}
		if x.Field != "" {
			p.path = strings.Split(x.Field, ".")
		}
		return []route{{x.ID, p}}
	}
	if x.Found == "" || d == nil {
		return nil
	}
	for _, p := range d.parts {
		out = append(out, route{x.ID, p})
	}
	return out
}

// followTopics subscribes to what the sensors need, and to nothing else.
func (s *Server) followTopics(st *State) {
	h := &s.sense
	h.mu.Lock()
	want := map[string][]route{}
	for _, x := range st.Sensors {
		for _, r := range x.routes(h.found[x.Found]) {
			want[r.topic] = append(want[r.topic], r)
		}
		if x.Found != "" {
			l := h.of(x.ID)
			if h.found[x.Found] == nil {
				l.Error = "the device is not known to the MQTT broker at the moment"
			} else if l.Error != "" && !strings.HasPrefix(l.Error, "the device itself") {
				l.Error = ""
			}
		}
	}
	h.byTopic = want
	var gone []func()
	for t, stop := range h.topics {
		if want[t] == nil {
			gone = append(gone, stop)
			delete(h.topics, t)
		}
	}
	var fresh []string
	for t := range want {
		if h.topics[t] == nil {
			h.topics[t] = func() {}
			fresh = append(fresh, t)
		}
	}
	h.mu.Unlock()
	for _, stop := range gone {
		stop()
	}
	for _, t := range fresh {
		if stop, err := h.mq.Subscribe(t, s.sensorMessage); err == nil {
			h.mu.Lock()
			h.topics[t] = stop
			h.mu.Unlock()
		}
	}
}

// dig finds a field in a JSON message.
func dig(v any, path []string) (any, bool) {
	for _, k := range path {
		switch x := v.(type) {
		case map[string]any:
			y, ok := x[k]
			if !ok {
				return nil, false
			}
			v = y
		case []any:
			n, err := strconv.Atoi(k)
			if err != nil || n < 0 || n >= len(x) {
				return nil, false
			}
			v = x[n]
		default:
			return nil, false
		}
	}
	return v, v != nil
}

// sensorMessage takes a message of a topic that belongs to one or more sensors.
func (s *Server) sensorMessage(topic string, b []byte, kept bool) {
	h := &s.sense
	h.mu.Lock()
	l := h.byTopic[topic]
	h.mu.Unlock()
	now := time.Now()
	st := s.store.Get()
	var body any
	parsed := json.Unmarshal(b, &body) == nil
	for _, r := range l {
		x := st.sensor(r.sensor)
		if x == nil {
			continue
		}
		text := strings.TrimSpace(string(b))
		if len(r.path) > 0 {
			v, ok := any(nil), false
			if parsed {
				v, ok = dig(body, r.path)
			}
			if !ok {
				// Some say whether they are there in JSON or as a word, by their settings.
				if r.kind != partOnline {
					continue
				}
			} else {
				text = strings.TrimSpace(textOf(v))
			}
		}
		if r.kind != partOnline && !kept {
			h.mu.Lock()
			h.of(x.ID).seen(now)
			h.mu.Unlock()
		}
		switch r.kind {
		case "hand":
			if text != "" && len(text) <= 500 && (!kept || lasting(x.Kind)) {
				s.sensorText(x, text, now)
			}
		case partState:
			on := strings.EqualFold(text, r.on)
			if !on && !strings.EqualFold(text, r.off) {
				continue
			}
			switch {
			case r.what == "battery_low":
				h.mu.Lock()
				h.of(x.ID).Low = &on
				h.mu.Unlock()
			case fits(x.Kind, r.what):
				if s.mainPart(x, r.part) {
					s.sensorState(x.ID, on, now)
				}
			case alarmClass[r.what]:
				v := 0.0
				if on {
					v = 1
				}
				s.sensorValue(x.ID, r.what, v, "", now)
			}
		case partNumber:
			if v, err := strconv.ParseFloat(text, 64); err == nil {
				s.sensorValue(x.ID, r.what, v, r.unit, now)
			}
		case partPress:
			if kept || text == "" || r.on != "" && text != r.on {
				continue
			}
			s.sensorPressed(x.ID, cmp.Or(r.label, strings.ReplaceAll(text, "_", " ")), now)
		case partBadge:
			if !kept && text != "" && len(text) <= 500 {
				s.badgeRead(x.ID, text, now)
			}
		case partOnline:
			off := strings.EqualFold(text, r.off)
			h.mu.Lock()
			if lv := h.of(x.ID); off {
				lv.Error = "the device itself is not connected"
			} else if strings.HasPrefix(lv.Error, "the device itself") {
				lv.Error = ""
			}
			h.mu.Unlock()
		}
	}
}

// mainPart is for a device with several states that fit, such as motion and presence:
// the one that is exactly what the sensor is counts, or else the first.
func (s *Server) mainPart(x *Sensor, p part) bool {
	s.sense.mu.Lock()
	defer s.sense.mu.Unlock()
	d := s.sense.found[x.Found]
	if d == nil {
		return true
	}
	var best *part
	for i := range d.parts {
		q := &d.parts[i]
		if q.kind == partState && fits(x.Kind, q.what) && (best == nil || classKinds[best.what] != x.Kind && classKinds[q.what] == x.Kind) {
			best = q
		}
	}
	return best == nil || best.same(&p)
}

// ---- what this server publishes ----

// publisher keeps the topics of this server at the broker as they should be. Each has
// its last message there, so that Node-RED and Home Assistant know the state at once.
type publisher struct {
	own []byte // the list of USB sensors that this machine has, see followSensors

	mu   sync.Mutex
	sent map[string]string
}

func (p *publisher) reset() {
	p.mu.Lock()
	p.sent = map[string]string{}
	p.mu.Unlock()
}

// heard learns what the broker has kept from before, so that it can be taken away.
func (p *publisher) heard(topic string, b []byte, kept bool) {
	if !kept || topic == ownBase+"/status" {
		return
	}
	p.mu.Lock()
	if _, ok := p.sent[topic]; !ok {
		p.sent[topic] = string(b)
	}
	p.mu.Unlock()
}

var slugRE = regexp.MustCompile(`[^a-z0-9]+`)

func slug(n string) string {
	return strings.Trim(slugRE.ReplaceAllString(strings.ToLower(n), "_"), "_")
}

// outgoing is everything that should be at the broker. Names of people are not in it.
func (s *Server) outgoing(st *State) map[string]string {
	out := map[string]string{ownBase + "/status": "online"}
	put := func(topic string, v any) {
		b, _ := json.Marshal(v)
		out[topic] = string(b)
	}
	// An announcement, in the format that Home Assistant reads by itself.
	announce := func(id, name, class, topic, device, on, off string) {
		put(haBase+"/binary_sensor/"+ownBase+"/"+id+"/config", map[string]any{"name": name, "unique_id": ownBase + "_" + id, "state_topic": topic, "value_template": "{{ value_json.state }}", "payload_on": on, "payload_off": off,
			"device_class": class, "availability_topic": ownBase + "/status", "device": map[string]any{"identifiers": []string{ownBase + "_" + device}, "name": map[string]string{"rooms": "Rooms", "pcs": "PCs", "sensors": "USB sensors"}[device], "manufacturer": "Orchestration Server"}})
	}
	h := &s.sense
	h.mu.Lock()
	for _, x := range st.Sensors {
		if x.USB == nil {
			continue
		}
		l := h.of(x.ID)
		v := map[string]any{"name": x.Name, "kind": x.Kind, "room": st.roomName(x.Room), "connected": l.Error == ""}
		topic := ownBase + "/sensors/" + x.ID
		if lasting(x.Kind) {
			if l.Known {
				v["state"] = map[bool]string{true: "on", false: "off"}[l.On]
			}
			class := x.Kind
			if class == KindPresence {
				class = "occupancy"
			}
			announce(x.ID, st.place(x), class, topic, "sensors", "on", "off")
		}
		put(topic, v)
	}
	for _, r := range st.Rooms {
		n := 0
		for _, p := range h.here {
			if p.Room == r.ID {
				n++
			}
		}
		state := "empty"
		if x := h.rooms[r.ID]; x != nil && x.Occupied {
			state = "occupied"
		}
		topic := ownBase + "/rooms/" + cmp.Or(slug(r.Name), r.ID)
		if _, taken := out[topic]; taken {
			topic += "_" + r.ID
		}
		put(topic, map[string]any{"name": r.Name, "state": state, "people": n})
		announce("room_"+r.ID, r.Name, "occupancy", topic, "rooms", "occupied", "empty")
	}
	h.mu.Unlock()
	for _, c := range st.Clients {
		v := map[string]any{"name": c.Name, "state": "off"}
		if a := s.hub.get(c.ID); a != nil {
			l := []string{}
			for _, x := range a.running() {
				l = append(l, c.usbUserName(x.VMID))
			}
			v["state"], v["vms"] = "on", l
		} else if s.windowsOnline(c.ID) {
			v["state"], v["vms"] = "on", []string{}
		}
		topic := fmt.Sprintf("%s/clients/%d", ownBase, c.ID)
		put(topic, v)
		announce(fmt.Sprintf("client_%d", c.ID), c.Name, "running", topic, "pcs", "on", "off")
	}
	return out
}

// publishAll brings the broker up to date. Only what changed is sent.
func (s *Server) publishAll(st *State) {
	h := &s.sense
	if !h.mq.Connected() {
		return
	}
	want := s.outgoing(st)
	h.pub.mu.Lock()
	sent := maps.Clone(h.pub.sent)
	h.pub.mu.Unlock()
	for t := range sent {
		if _, ok := want[t]; !ok {
			want[t] = "" // an empty message takes the old one away
		}
	}
	for _, t := range slices.Sorted(maps.Keys(want)) {
		if old, ok := sent[t]; ok && old == want[t] {
			continue
		}
		if s.mqttPublish(t, []byte(want[t]), true) != nil {
			return
		}
		h.pub.mu.Lock()
		if h.pub.sent[t] = want[t]; want[t] == "" {
			delete(h.pub.sent, t)
		}
		h.pub.mu.Unlock()
	}
}

// publishEvent is for what has no state: a button or a badge at a USB device. Others
// are at the broker already.
func (s *Server) publishEvent(x *Sensor, v map[string]any) {
	if x.USB != nil && s.sense.mq.Connected() {
		v["name"] = x.Name
		b, _ := json.Marshal(v)
		go s.mqttPublish(ownBase+"/sensors/"+x.ID+"/event", b, false)
	}
}
