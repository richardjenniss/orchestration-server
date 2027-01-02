package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/mqtt"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func addSensor(t *testing.T, s *Server, x Sensor) string {
	t.Helper()
	if err := s.store.Update(func(st *State) error { return st.putSensor(&x) }); err != nil {
		t.Fatal(err)
	}
	return x.ID
}

func addRoom(t *testing.T, s *Server, name string, hold int) string {
	t.Helper()
	r := Room{Name: name, Hold: hold}
	if err := s.store.Update(func(st *State) error { return st.putRoom(&r) }); err != nil {
		t.Fatal(err)
	}
	return r.ID
}

func (s *Server) momentsOf(source string) (out []Moment) {
	for _, m := range s.timeline.between(time.Now().Add(-48*time.Hour), time.Now().Add(time.Hour)) {
		if strings.HasPrefix(m.Source, source) {
			out = append(out, m)
		}
	}
	return out
}

func (s *Server) liveOf(id string) sensorLive {
	s.sense.mu.Lock()
	defer s.sense.mu.Unlock()
	return *s.sense.of(id)
}

func TestSensorChecks(t *testing.T) {
	st := newState()
	room := &Room{Name: "  Server   room ", Hold: 5}
	if err := st.putRoom(room); err != nil || room.Name != "Server room" {
		t.Fatal(err, room)
	}
	if st.putRoom(&Room{Name: "server room", Hold: 5}) == nil || st.putRoom(&Room{Name: "x"}) == nil {
		t.Error("a second room with that name, or one without a time")
	}
	usb := &proto.USBRef{From: 101, Kind: "ffff:0035", Port: "1-2", Name: "Reader"}
	good := func() *Sensor {
		return &Sensor{Name: "Front door", Kind: KindDoor, Topic: "home/door", On: "open", Off: "closed"}
	}
	for what, x := range map[string]func(*Sensor){
		"no name":               func(x *Sensor) { x.Name = "" },
		"no source":             func(x *Sensor) { x.Topic = "" },
		"two sources":           func(x *Sensor) { x.Found = "zigbee:1" },
		"a filter":              func(x *Sensor) { x.Topic = "home/#" },
		"no text for open":      func(x *Sensor) { x.On = "" },
		"unknown room":          func(x *Sensor) { x.Room = "m00000000" },
		"a door that is a card": func(x *Sensor) { x.Topic = ""; x.USB = usb; x.Mode = proto.SensorReader },
		"a press of a door":     func(x *Sensor) { x.Rules = []SensorRule{{On: OnPress, Notice: true}} },
		"a rule for nothing":    func(x *Sensor) { x.Rules = []SensorRule{{On: OnOn}} },
		"alone without a room":  func(x *Sensor) { x.Rules = []SensorRule{{On: OnOn, Notice: true, Alone: true}} },
		"half a time":           func(x *Sensor) { x.Rules = []SensorRule{{On: OnOn, Notice: true, From: "08:00"}} },
		"our own topic":         func(x *Sensor) { x.Rules = []SensorRule{{On: OnOn, Topic: "orchestration/x"}} },
	} {
		y := good()
		x(y)
		if st.putSensor(y) == nil {
			t.Error("accepted:", what)
		}
	}
	a := good()
	a.Room = room.ID
	if err := st.putSensor(a); err != nil {
		t.Fatal(err)
	}
	if err := st.putSensor(&Sensor{Name: "Reader", Kind: KindBadge, USB: usb, Mode: proto.SensorReader}); err != nil {
		t.Fatal(err)
	}
	moved := *usb
	if st.putSensor(&Sensor{Name: "Reader 2", Kind: KindBadge, USB: &moved, Mode: proto.SensorReader}) == nil {
		t.Error("one device is two sensors")
	}
	if err := st.checkSensors(); err != nil {
		t.Error(err)
	}
	if st.place(a) != "Front door (Server room)" {
		t.Error(st.place(a))
	}
}

func TestRuleTime(t *testing.T) {
	at := func(s string) time.Time { x, _ := time.Parse("2006-01-02 15:04", s); return x } // 2027-01-01 is a Friday
	night := SensorRule{From: "22:00", To: "06:00", Days: []int{5}}
	for s, want := range map[string]bool{"2027-01-01 21:59": false, "2027-01-01 22:00": true, "2027-01-02 05:59": true, "2027-01-02 06:00": false, "2027-01-02 23:00": false, "2027-01-01 03:00": false} {
		if night.now(at(s)) != want {
			t.Error(s)
		}
	}
	day := SensorRule{From: "08:00", To: "17:00"}
	if !day.now(at("2027-01-01 08:00")) || day.now(at("2027-01-01 17:00")) || !(&SensorRule{}).now(at("2027-01-01 17:00")) {
		t.Error("by day")
	}
}

func TestDoorRules(t *testing.T) {
	s, _ := testServer(t)
	room := addRoom(t, s, "Lab", 5)
	id := addSensor(t, s, Sensor{Name: "Back door", Kind: KindDoor, Room: room, Topic: "a", On: "1", Off: "0", Rules: []SensorRule{{On: OnOn, Notice: true}, {On: OnStay, After: 10, Notice: true}}})
	s.store.Update(func(st *State) error {
		st.Mail = &MailSettings{Events: []string{AlertBackup}}
		st.Told = nil
		return nil
	})
	s.store.Update(func(st *State) error { return st.putSensor(st.sensor(id)) })
	if l := s.store.Get().Mail.Events; !slices.Contains(l, AlertDoor) || slices.Contains(l, AlertMotion) {
		t.Error("nobody hears of the notice:", l)
	}
	s.store.Update(func(st *State) error { st.Mail = nil; return nil })
	now := time.Now()
	open := func() []string { return s.store.Get().openAlerts(AlertDoor) }
	s.sensorState(id, false, now.Add(-time.Hour))
	if len(open()) != 0 || len(s.momentsOf("sensor:")) != 0 {
		t.Error("a closed door is news")
	}
	s.sensorState(id, true, now.Add(-11*time.Minute))
	s.sensorState(id, true, now)
	if l := open(); len(l) != 1 {
		t.Fatal(l)
	}
	s.sensorClock(s.store.Get(), now)
	s.sensorClock(s.store.Get(), now)
	if l := open(); len(l) != 2 {
		t.Error("open for 11 minutes, but", l)
	}
	m := s.momentsOf("sensor:" + id)
	if len(m) != 1 || !m[0].lasts() || m[0].Room != "Lab" || m[0].Kind != MomentDoor {
		t.Errorf("%+v", m)
	}
	s.sensorState(id, false, now)
	if l := open(); len(l) != 0 {
		t.Error("still reported:", l)
	}
	if m = s.momentsOf("sensor:" + id); m[0].End.IsZero() {
		t.Error("the timeline has it open")
	}
}

func TestWhoIsThere(t *testing.T) {
	s, _ := testServer(t)
	lab, office := addRoom(t, s, "Lab", 5), addRoom(t, s, "Living room", 5)
	a := addSensor(t, s, Sensor{Name: "Lab reader", Kind: KindBadge, Room: lab, Topic: "a", Rules: []SensorRule{{On: OnUnknown, Notice: true}}})
	b := addSensor(t, s, Sensor{Name: "Office reader", Kind: KindBadge, Room: office, Topic: "b", Tap: TapIn})
	eye := addSensor(t, s, Sensor{Name: "Eye", Kind: KindMotion, Room: lab, Topic: "c", On: "1", Off: "0", Rules: []SensorRule{{On: OnOn, Notice: true, Alone: true}}})
	kim := Member{Name: "Kim", Badges: []string{"04:a2 b3"}, Tags: []string{"phone:kim"}}
	s.store.Update(func(st *State) error { return st.putMember(&kim) })
	where := func() string {
		s.sense.mu.Lock()
		defer s.sense.mu.Unlock()
		if y := s.sense.here[kim.ID]; y != nil {
			return s.store.Get().roomName(y.Room)
		}
		return ""
	}
	busy := func(id string) bool { s.sense.mu.Lock(); defer s.sense.mu.Unlock(); return s.sense.rooms[id].Occupied }
	now := time.Now().Add(-time.Hour)
	tap := func(sensor, number, want string) {
		t.Helper()
		now = now.Add(time.Minute)
		s.badgeRead(sensor, number, now)
		if where() != want {
			t.Errorf("in %q, want %q", where(), want)
		}
	}
	tap(a, "04A2B3", "Lab")
	s.badgeRead(a, "04A2B3", now.Add(time.Second)) // the card is still there
	tap(b, "04-a2-b3", "Living room")
	tap(b, "04A2B3", "Living room") // this reader only lets in
	tap(a, "04A2B3", "Lab")
	tap(a, "04A2B3", "")
	tap(a, "999", "")
	if l := s.store.Get().Alarms; len(l) != 0 {
		t.Error("an alarm without anybody who wants it")
	}
	if n := len(s.sense.unknown); n != 1 || s.sense.unknown[0].Number != "999" {
		t.Error(s.sense.unknown)
	}
	// Motion counts for some minutes, and says nothing while somebody known is there.
	now = time.Now()
	s.sensorState(eye, false, now.Add(-3*time.Hour))
	s.roomsNow(s.store.Get(), now)
	if busy(lab) {
		t.Error("the lab is occupied without motion")
	}
	s.sensorState(eye, true, now.Add(-2*time.Minute))
	s.sensorState(eye, false, now.Add(-time.Minute))
	s.roomsNow(s.store.Get(), now)
	if !busy(lab) || busy(office) {
		t.Error("motion does not count")
	}
	if s.liveOf(eye).rules[s.store.Get().sensor(eye).Rules[0].ID] == nil {
		t.Error("the rule for motion did not run")
	}
	s.roomsNow(s.store.Get(), now.Add(6*time.Minute))
	if busy(lab) {
		t.Error("still occupied")
	}
	// Tags: the nearest room, but not for a few centimeters.
	heard := func(room string, d float64, want string) {
		t.Helper()
		now = now.Add(time.Second)
		s.tagHeard("espresense/devices/phone:kim/"+room, []byte(fmt.Sprintf(`{"id":"phone:kim","distance":%f}`, d)), now)
		if where() != want {
			t.Errorf("%s at %f: in %q, want %q", room, d, where(), want)
		}
	}
	heard("living_room", 3, "Living room")
	heard("lab", 2.8, "Living room")
	heard("lab", 1, "Lab")
	s.sense.mu.Lock()
	s.leaveAll(s.store.Get(), now.Add(2*time.Minute))
	s.sense.mu.Unlock()
	if where() != "" {
		t.Error("the tag is gone, the person is not")
	}
	for _, m := range s.momentsOf("") {
		if strings.Contains(m.Text+m.Detail, "Kim") {
			t.Errorf("the name would stay forever: %+v", m)
		}
		if strings.HasPrefix(m.Source, "member:") && (m.Person != "Kim" || m.Forget.IsZero()) {
			t.Errorf("%+v", m)
		}
	}
	// Over a restart.
	tap(a, "04A2B3", "Lab")
	s.savePresence()
	s.sense.here = map[string]*Stay{}
	s.loadPresence()
	if where() != "Lab" {
		t.Error("forgotten over a restart")
	}
	// What others get to see.
	out, _ := json.Marshal(s.sensorsView(s.store.Get()))
	if b, _ := json.Marshal(s.outgoing(s.store.Get())); strings.Contains(string(b)+string(out), "Kim") || strings.Contains(string(b)+string(out), "04A2B3") {
		t.Error("the name or badge is not for everybody")
	}
	if plain, _ := s.settingsBackup(""); strings.Contains(string(plain), "04A2B3") {
		t.Error("a badge is in a backup without a password")
	}
	if r, _ := http.NewRequest("GET", "/api/presence", nil); readOnlyRoute(r) {
		t.Error("who is where is not for the group Read only")
	}
	h := s.localOnly(s.api())
	w := do(t, h, "GET", "/api/presence", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"person":"Kim"`) {
		t.Error(w.Code, w.Body)
	}
	if w = do(t, h, "PUT", "/api/presence/people/"+kim.ID+"/room", `{"room":""}`); w.Code != 200 || where() != "" {
		t.Error(w.Code, w.Body)
	}
}

func TestAnnouncements(t *testing.T) {
	for _, c := range []struct{ component, body, kind, what string }{
		{"binary_sensor", `{"name":"Door","stat_t":"~/state","~":"dev1","dev_cla":"door","val_tpl":"{{ value_json['contact'].open }}","pl_on":true,"dev":{"ids":["a"],"name":"Dev"}}`, KindDoor, "dev1/state contact,open true"},
		{"tag", `{"topic":"rfid/t","value_template":"{{ value_json.PN532.UID }}","device":{"identifiers":"b"}}`, KindBadge, "rfid/t PN532,UID "},
		{"device_automation", `{"atype":"trigger","t":"btn","pl":"1","type":"button_short_press","stype":"button_1","dev":{"ids":"c"}}`, KindButton, "btn  1"},
		{"event", `{"stat_t":"bell","dev_cla":"doorbell","dev":{"ids":"d"}}`, KindButton, "bell event_type "},
		{"device", `{"dev":{"ids":"e","name":"All"},"stat_t":"all","cmps":{"x":{"p":"sensor","dev_cla":"temperature","unit_of_meas":"°C","val_tpl":"{{ value_json.t | round(1) }}"},"y":{"p":"binary_sensor","dev_cla":"occupancy","stat_t":"all/y"}}}`, KindPresence, "all t "},
		{"binary_sensor", `{"stat_t":"x","dev_cla":"door","val_tpl":"{{ 'ON' if value_json.a > 3 else 'OFF' }}","dev":{"ids":"f"}}`, "", ""},
		{"binary_sensor", `{"stat_t":"x","dev_cla":"door","dev":{"ids":"zigbee2mqtt_0x1"}}`, "", ""},
		{"switch", `{"stat_t":"x","dev":{"ids":"g"}}`, "", ""},
		{"sensor", `[]`, "", ""},
	} {
		p := announcement(c.component, "homeassistant/x/y/config", []byte(c.body))
		if c.kind == "" {
			if len(p.parts) != 0 {
				t.Errorf("%s: %+v", c.body, p)
			}
			continue
		}
		if len(p.parts) == 0 {
			t.Errorf("%s: nothing", c.body)
			continue
		}
		p.device.parts = p.parts
		p.device.describe()
		q := p.parts[0]
		if got := q.topic + " " + strings.Join(q.path, ",") + " " + q.on; p.device.Kind != c.kind || got != c.what {
			t.Errorf("%s: %s %q", c.body, p.device.Kind, got)
		}
	}
}

// TestSensorBroker plays Zigbee2MQTT and other devices at a real Mosquitto.
func TestSensorBroker(t *testing.T) {
	bin := "/usr/sbin/mosquitto"
	if _, err := os.Stat(bin); err != nil {
		t.Skip("mosquitto is not installed")
	}
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	l.Close()
	_, port, _ := net.SplitHostPort(addr)
	conf := filepath.Join(t.TempDir(), "m.conf")
	os.WriteFile(conf, []byte("listener "+port+" 127.0.0.1\nallow_anonymous true\n"), 0o644)
	cmd := exec.Command(bin, "-c", conf)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })

	s, _ := testServer(t)
	s.sense.broker = func() (string, string, string, []byte, bool) { return addr, "", "", nil, true }
	ctx, cancel := context.WithCancel(t.Context())
	s.ctx = ctx
	var wg sync.WaitGroup
	wg.Go(s.watchSensors)
	t.Cleanup(func() { cancel(); wg.Wait() })

	dev := mqtt.New(func() (mqtt.Options, error) { return mqtt.Options{Addr: addr, ID: "devices", Plain: true}, nil })
	var mu sync.Mutex
	seen := map[string]string{}
	dev.Subscribe("#", func(topic string, b []byte, _ bool) { mu.Lock(); seen[topic] = string(b); mu.Unlock() })
	got := func(topic string) string { mu.Lock(); defer mu.Unlock(); return seen[topic] }
	go dev.Run(ctx)
	until(t, "no broker", func() bool { return dev.Connected() && s.sense.mq.Connected() })
	send := func(topic, text string, keep bool) {
		t.Helper()
		if err := dev.Publish(ctx, topic, []byte(text), keep); err != nil {
			t.Fatal(err)
		}
	}
	send("zigbee2mqtt/bridge/devices", `[{"ieee_address":"0x0","type":"Coordinator","friendly_name":"Coordinator"},
		{"ieee_address":"0x1","type":"EndDevice","friendly_name":"attic/door","definition":{"model":"SNZB-04","vendor":"SONOFF","description":"Contact sensor","exposes":[
		{"type":"binary","property":"contact","value_on":false,"value_off":true,"access":1},{"type":"numeric","property":"battery","unit":"%","category":"diagnostic"},{"type":"numeric","property":"temperature","unit":"°C"},{"type":"numeric","property":"linkquality"}]}},
		{"ieee_address":"0x2","type":"EndDevice","friendly_name":"button","definition":{"model":"TS004F","vendor":"Tuya","description":"Button","exposes":[{"type":"enum","property":"action","values":["single","double"]}]}}]`, true)
	send("homeassistant/tag/rfid/config", `{"topic":"rfid/read","value_template":"{{ value_json.uid }}","device":{"identifiers":["esp"],"name":"Desk reader"}}`, true)
	var v sensorsView
	until(t, "not found", func() bool { v = s.sensorsView(s.store.Get()); return len(v.Found) == 3 })
	if v.Found[0].Name != "attic/door" || v.Found[0].Kind != KindDoor || !slices.Contains(v.Found[0].What, "temperature") || v.Found[2].Kind != KindBadge || v.Problem != "" {
		t.Errorf("%+v", v.Found[0])
	}
	room := addRoom(t, s, "Attic", 5)
	door := addSensor(t, s, Sensor{Name: "Attic door", Kind: KindDoor, Room: room, Found: "zigbee:0x1", Rules: []SensorRule{{On: OnOn, Notice: true, Topic: "bell/ring", Text: "ding"}}})
	button := addSensor(t, s, Sensor{Name: "Button", Kind: KindButton, Found: "zigbee:0x2"})
	reader := addSensor(t, s, Sensor{Name: "Desk", Kind: KindBadge, Found: v.Found[2].Key})
	hand := addSensor(t, s, Sensor{Name: "Window", Kind: KindWindow, Room: room, Topic: "w/state", Field: "a.b", On: "Open", Off: "Closed"})
	s.sense.look()
	until(t, "not subscribed", func() bool { s.sense.mu.Lock(); defer s.sense.mu.Unlock(); return len(s.sense.topics) >= 5 })
	time.Sleep(200 * time.Millisecond)
	send("zigbee2mqtt/attic/door", `{"contact":true,"battery":80,"temperature":21.5}`, false)
	until(t, "no state", func() bool { l := s.liveOf(door); return l.Known && !l.On && l.Battery != nil && *l.Battery == 80 })
	send("zigbee2mqtt/attic/door", `{"contact":false,"battery":9}`, false)
	until(t, "the door is not open", func() bool { return s.liveOf(door).On && len(s.store.Get().openAlerts(AlertDoor)) == 1 })
	until(t, "no MQTT message of the rule", func() bool { return got("bell/ring") == "ding" })
	until(t, "the battery is not reported", func() bool { return len(s.store.Get().openAlerts(AlertSensor)) == 1 })
	if r := s.readings.latest(); len(r) != 1 || r[0].What != "temperature" || r[0].Value != 21.5 || r[0].Room != "Attic" {
		t.Errorf("%+v", r)
	}
	send("zigbee2mqtt/button", `{"action":""}`, false)
	send("zigbee2mqtt/button", `{"action":"double"}`, false)
	until(t, "the button", func() bool { return s.liveOf(button).Last == "double" })
	send("rfid/read", `{"uid":"04 A2"}`, false)
	until(t, "the badge", func() bool { return s.liveOf(reader).Last == "An unknown badge" })
	send("w/state", `{"a":{"b":"open"}}`, true)
	until(t, "the window", func() bool { return s.liveOf(hand).On })
	until(t, "the room is not published", func() bool { return strings.Contains(got("orchestration/rooms/attic"), `"state":"empty"`) })
	if got("orchestration/status") != "online" || !strings.Contains(got("homeassistant/binary_sensor/orchestration/room_"+room+"/config"), "occupancy") {
		t.Error("not published")
	}
	send("zigbee2mqtt/attic/door/availability", `{"state":"offline"}`, true)
	until(t, "still there", func() bool { return s.liveOf(door).Error != "" })
	send("zigbee2mqtt/attic/door/availability", `online`, true)
	until(t, "not back", func() bool { return s.liveOf(door).Error == "" })
	s.store.Update(func(st *State) error { st.Rooms = nil; return nil })
	s.sense.look()
	until(t, "the topic of the room stays", func() bool { return got("orchestration/rooms/attic") == "" })
}

func TestUSBSensor(t *testing.T) {
	s, ts := testServer(t)
	dev := proto.Device{Bus: "usb", ID: "1-4", Kind: "ffff:0035", Name: "Card reader", Class: "Human interface"}
	p := usbClient(t, s, ts.URL, uuidA, macA, dev)
	room := addRoom(t, s, "Hall", 5)
	ref := refTo(100, dev)
	h := s.localOnly(s.api())
	b, _ := json.Marshal(Sensor{Name: "Hall reader", Kind: KindBadge, Room: room, USB: &ref, Mode: proto.SensorReader})
	if w := do(t, h, "POST", "/api/sensors", string(b)); w.Code != 200 {
		t.Fatal(w.Body)
	}
	id := s.store.Get().Sensors[0].ID
	p.run(proto.VMStopped)
	until(t, "no status", func() bool { a := s.hub.get(100); a.mu.Lock(); defer a.mu.Unlock(); return a.status != nil })
	s.followSensors(s.store.Get())
	until(t, "the client was not told", func() bool {
		a := s.hub.get(100)
		a.mu.Lock()
		defer a.mu.Unlock()
		return strings.Contains(a.sensors, `"port":"1-4"`)
	})
	if err := s.usbTaken(s.store.Get(), usbPort{100, "1-4"}); err == nil {
		t.Error("a VM may take the reader")
	}
	e, _ := json.Marshal(proto.SensorEvent{ID: id, What: proto.SensorText, Text: "0012345678", Ago: 60000})
	wsjson.Write(t.Context(), p.ws, proto.Message{Type: proto.MsgSensor, Data: e})
	until(t, "no badge", func() bool { return s.liveOf(id).Last == "An unknown badge" })
	if d := time.Since(s.liveOf(id).LastAt); d < 59*time.Second || d > 70*time.Second {
		t.Error("it was read a minute ago, not", d)
	}
	if w := do(t, h, "DELETE", "/api/sensors/"+id, ""); w.Code != 200 || s.usbTaken(s.store.Get(), usbPort{100, "1-4"}) != nil {
		t.Error("the device is not free again:", w.Body)
	}
}
