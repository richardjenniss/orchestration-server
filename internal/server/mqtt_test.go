package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestTopicFilter(t *testing.T) {
	for f, want := range map[string]bool{"a": true, "a/b/#": true, "#": true, "+/state": true, "a/+/c": true, "my sensor/x": true, "": false, "a#": false, "a/#/b": false, "a/b+": false, "a\nuser x": false} {
		if topicFilter(f) != want {
			t.Errorf("%q: not %v", f, want)
		}
	}
}

func TestReadVisits(t *testing.T) {
	v := readVisits(strings.Split(`1767342000: New connection from 10.77.0.60:50112 on port 1883.
1767342000: New client connected from 10.77.0.60:50112 as DVES_1 (p2, c1, k30, u'button').
1767342001: New connection from 10.77.0.61:50113 on port 1883.
1767342001: Client <unknown> disconnected, not authorised.
1767342002: New connection from 10.77.0.62:50114 on port 8883.
1767342002: New client connected from 10.77.0.62:50114 as door (p5, c1, k60, u'door').
1767342009: Client DVES_1 closed its connection.`, "\n"))
	if b := v.Devices["button"]; b.On || b.Address != "10.77.0.60" || b.At.Unix() != 1767342009 {
		t.Errorf("button: %+v", b)
	}
	if d := v.Devices["door"]; !d.On || d.Address != "10.77.0.62" {
		t.Errorf("door: %+v", d)
	}
	if len(v.Refused) != 1 || v.Refused[0].Address != "10.77.0.61" {
		t.Errorf("refused: %+v", v.Refused)
	}
}

func TestMQTT(t *testing.T) {
	s, h, _ := serviceServer(t)
	v := newService(svcMQTT)
	v.Storage, v.Template = "s00000001", "t00000001"
	if err := s.addService(v, "mqtt", "10.77.0.30"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, ok := s.mqttBroker(); ok {
		t.Error("the broker is there before its deployment is over")
	}
	s.store.Update(func(st *State) error { st.service(v.ID).State = svcReady; return nil })
	h.on[v.ID] = proto.StartCT{}
	addr, user, pw, ca, ok := s.mqttBroker()
	if !ok || addr != "10.77.0.30:8883" || user != apiUser || len(pw) < 14 || !strings.Contains(string(ca), "CERTIFICATE") {
		t.Errorf("broker: %q %q %v", addr, user, ok)
	}

	api := s.api()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		return do(t, api, method, "/api/services/"+v.ID+path, body, "Content-Type", "application/json")
	}
	r := call("POST", "/devices", `{"name":"door","topics":["door/#"," homeassistant/# "]}`)
	var got struct{ User, Password string }
	if json.Unmarshal(r.Body.Bytes(), &got); r.Code != 200 || got.User != "door" || len(got.Password) < 14 {
		t.Fatalf("add: %d %s", r.Code, r.Body)
	}
	for _, bad := range []string{`{"name":"door","topics":[]}`, `{"name":"localadmin"}`, `{"name":"node-red"}`, `{"name":"a b"}`, `{"name":"x","topics":["a/#/b"]}`, `{"name":"x","password":"short"}`} {
		if r := call("POST", "/devices", bad); r.Code == 200 {
			t.Errorf("%s was taken", bad)
		}
	}
	st := s.store.Get()
	in, err := st.mqttSetup(st.service(v.ID))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(in["DEVICE_RIGHTS"], "user door\ntopic readwrite door/#\ntopic readwrite homeassistant/#\n") || strings.Contains(in["DEVICES"], apiUser) || !strings.Contains(in["USERS"], apiUser+":$7$") || strings.Contains(in["USERS"]+in["DEVICES"], got.Password) {
		t.Errorf("accounts: %v", in)
	}
	again, _ := st.mqttSetup(st.service(v.ID))
	if digest(in) != digest(again) {
		t.Error("the accounts change without a reason")
	}
	if p := st.service(v.ID).ports(); p != "8883 1883" {
		t.Errorf("ports %q", p)
	}

	// Without the passwords, as in a backup of the settings, devices can go on.
	x := *st
	x.withoutServiceSecrets()
	b, _ := json.Marshal(x.Services)
	if strings.Contains(string(b), "devicePassword") || strings.Contains(string(b), `"keys"`) || !strings.Contains(string(b), "$7$") {
		t.Errorf("backup without secrets: %s", b)
	}
	if err := x.checkServices(); err != nil {
		t.Error(err)
	}
	if st.service(v.ID).mqttDevice("door").Password == nil {
		t.Error("the password is gone here, too")
	}

	old := st.service(v.ID).mqttDevice("door").Hash
	if r := call("PUT", "/devices/door", `{"renew":true}`); r.Code != 200 || s.store.Get().service(v.ID).mqttDevice("door").Hash == old {
		t.Errorf("new password: %d %s", r.Code, r.Body)
	}
	if r := call("PUT", "/devices/door", `{"topics":[]}`); r.Code != 200 {
		t.Errorf("topics: %d %s", r.Code, r.Body)
	}
	st = s.store.Get()
	if in, _ := st.mqttSetup(st.service(v.ID)); !strings.Contains(in["DEVICE_RIGHTS"], "user door\ntopic readwrite #\n") {
		t.Errorf("all topics: %q", in["DEVICE_RIGHTS"])
	}
	if r := call("DELETE", "/devices/door", ""); r.Code != 200 || s.store.Get().service(v.ID).mqttDevice("door") != nil {
		t.Errorf("delete: %d %s", r.Code, r.Body)
	}
}
