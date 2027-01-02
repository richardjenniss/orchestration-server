package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/signin"
)

func TestHomeImage(t *testing.T) {
	blobs := map[string]string{}
	blob := func(s string) string {
		h := sha256.Sum256([]byte(s))
		d := "sha256:" + hex.EncodeToString(h[:])
		blobs[d] = s
		return d
	}
	config := blob(`{"config":{"Labels":{"io.hass.version":"2026.12.4"}}}`)
	layer := blob("a layer")
	one := blob(`{"config":{"digest":"` + config + `"},"layers":[{"digest":"` + layer + `","size":7}]}`)
	all := `{"manifests":[{"digest":"sha256:` + strings.Repeat("1", 64) + `","platform":{"architecture":"arm64","os":"linux"}},{"digest":"` + one + `","platform":{"architecture":"amd64","os":"linux"}}]}`
	down := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch p := r.URL.Path; {
		case p == "/token":
			io.WriteString(w, `{"token":"abc"}`)
		case r.Header.Get("Authorization") != "Bearer abc" || down:
			w.WriteHeader(http.StatusForbidden)
		case p == "/v2/a/b/manifests/stable":
			io.WriteString(w, all)
		case blobs[p[strings.LastIndex(p, "/")+1:]] != "":
			io.WriteString(w, blobs[p[strings.LastIndex(p, "/")+1:]])
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := homeRegistries
	defer func() { homeRegistries = old }()
	good := registry{srv.URL + "/token", "x", srv.URL, "a/b"}
	homeRegistries = []registry{{srv.URL + "/token", "x", srv.URL, "not/there"}, good}

	l, err := homeImages(t.Context(), "")
	if err != nil || len(l) != 1 || l[0].Version != "2026.12.4" || len(l[0].Layers) != 1 || l[0].Layers[0].Digest != layer {
		t.Fatalf("%+v %v", l, err)
	}
	if _, err := homeImages(t.Context(), "2029.1.1"); err == nil || !strings.Contains(err.Error(), "no version 2029.1.1") {
		t.Error(err)
	}
	blobs[config] = `{"config":{"Labels":{"io.hass.version":"6.6.6"}}}`
	if _, err := homeImages(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Error("somebody else's image was taken:", err)
	}
	down = true
	if _, err := homeImages(t.Context(), ""); err == nil {
		t.Error("no error")
	}
}

func TestHomeRelease(t *testing.T) {
	for v, ok := range map[string]bool{"": true, "2026.12.4": true, "2027.1.0": true, "2026.12.3": false, "2025.1.1": false, "latest": false, "2026.12.4 x": false} {
		if err := (&homeService{Release: v}).check(); (err == nil) != ok {
			t.Errorf("%q: %v", v, err)
		}
	}
}

// Node-RED and Home Assistant know the LDAP server and the MQTT broker, and hear
// when something about them changes.
func TestNodeAndHome(t *testing.T) {
	s, h, _ := serviceServer(t)
	api := s.localOnly(s.api())
	ids := map[string]string{}
	for i, kind := range []string{svcNodeRED, svcHome} {
		v := newService(kind)
		v.Storage, v.Template = "s00000001", "t00000001"
		if err := s.addService(v, kind, fmt.Sprintf("10.77.0.%d", 40+i)); err != nil {
			t.Fatal(err)
		}
		ids[kind] = v.ID
		s.store.Update(func(st *State) error { st.service(v.ID).State = svcReady; return nil })
	}
	part := func(kind, key string) string { st := s.store.Get(); return st.wanted(st.service(ids[kind]))[key] }
	st := s.store.Get()
	if err := st.checkServices(); err != nil {
		t.Error(err)
	}
	for kind, id := range ids {
		if x, ok := st.wanted(st.service(id))["mqtt"]; !ok || x != "" {
			t.Errorf("%s: %q %v", kind, x, ok)
		}
		b, err := st.signInFile(st.service(id))
		var c signin.Config
		if json.Unmarshal([]byte(b), &c); err != nil || c.Host != "" || len(c.Order) < 2 {
			t.Errorf("%s: %s %v", kind, b, err)
		}
	}

	q := newService(svcMQTT)
	q.Storage, q.Template = "s00000001", "t00000001"
	if err := s.addService(q, "mqtt", "10.77.0.45"); err != nil {
		t.Fatal(err)
	}
	if part(svcHome, "mqtt") != "" {
		t.Error("the broker is not ready yet")
	}
	s.store.Update(func(st *State) error { st.service(q.ID).State = svcReady; return nil })
	first := part(svcHome, "mqtt")
	if first == "" || part(svcNodeRED, "mqtt") == "" {
		t.Error("they don't hear of the broker")
	}
	st = s.store.Get()
	waits := func() bool {
		return strings.Contains(strings.Join(s.unsettled(st, st.service(ids[svcHome])), " "), "mqtt")
	}
	if waits() {
		t.Error("the broker does not run yet")
	}
	h.mu.Lock()
	h.on[q.ID] = proto.StartCT{}
	h.mu.Unlock()
	if !waits() {
		t.Error("the broker runs now")
	}
	s.store.Update(func(st *State) error {
		x := *st.service(q.ID).MQTT
		x.Keys = map[string][]byte{}
		st.service(q.ID).MQTT = &x
		return st.fillSecrets(st.service(q.ID))
	})
	if part(svcHome, "mqtt") == first {
		t.Error("the broker has new passwords, and nobody hears of it")
	}

	before := part(svcNodeRED, "app")
	if w := do(t, api, "PUT", "/api/services/"+ids[svcNodeRED], `{"host":"flows","address":"10.77.0.40","cores":2,"memoryMb":1024,"nodered":{"open":true},"rights":[{"group":"administrators","profile":"Editor"}]}`); w.Code != 200 {
		t.Error(w.Code, w.Body)
	}
	st = s.store.Get()
	if in, err := st.nodeSetup(st.service(ids[svcNodeRED])); err != nil || in["OPEN"] != "1" || part(svcNodeRED, "app") == before {
		t.Error(in["OPEN"], err)
	}
	for body, want := range map[string]int{`"home":{"release":"2027.1.2"},"rights":[{"group":"users","profile":"User"}]`: 200, `"home":{"release":"1.0"},"rights":[]`: 400, `"rights":[{"group":"users","profile":"Editor"}]`: 400} {
		if w := do(t, api, "PUT", "/api/services/"+ids[svcHome], `{"host":"home","address":"10.77.0.41","cores":2,"memoryMb":2048,`+body+`}`); w.Code != want {
			t.Error(body, w.Code, w.Body)
		}
	}
	if x := s.store.Get().service(ids[svcHome]).Home; x.Release != "2027.1.2" || len(x.Rights) != 1 {
		t.Errorf("%+v", x)
	}
}
