package server

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/winserver"
)

const serverSettings = `{"kind":"source","data":{"host":"FILES","os":"Windows Server 2019","build":"17763","domain":"","address":"10.77.0.20","addresses":["10.77.0.20","192.168.50.1"],"read":"2027-01-02T10:00:00Z"}}
{"kind":"feature","name":"DHCP","data":{}}
{"kind":"feature","name":"FS-SMB1","data":{}}
{"kind":"share","name":"Office","data":{"path":"D:\\Office","access":[{"account":"S-1-5-32-544","right":"Full"}]}}
{"kind":"scope","name":"192.168.50.0","data":{"label":"Lab","mask":"255.255.255.0","start":"192.168.50.100","end":"192.168.50.200","lease":28800,"active":true,"options":[{"id":3,"value":"192.168.50.1"}]}}
{"kind":"radius","name":"AP","data":{"address":"10.77.0.30"}}
{"kind":"end"}
`

func packed(s string) []byte {
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	io.WriteString(z, s)
	z.Close()
	return b.Bytes()
}

func TestServerTemplates(t *testing.T) {
	s := dcServer(t)
	_, ts := testServer(t)
	ts.Config.Handler = s.webHandler()
	token := strings.Repeat("a", 32)
	s.store.Update(func(st *State) error {
		st.client(100).Windows = &WinPC{Token: token}
		return nil
	})
	pc := connectPC(t, s, ts.URL, token, proto.WinHello{Hostname: "FILES", UUID: uuidA, MACs: []string{macA}, OS: "Windows Server 2019"})
	nics := []proto.NetRate{{MAC: macA, Name: "Ethernet", Main: true}, {MAC: macA2, Name: "Ethernet 2"}}
	idle := proto.WinStatus{UptimeSec: 10, NICs: nics}
	pc.status(idle)
	api := s.localOnly(s.api())
	post := func(path, body string, code int, want string) {
		t.Helper()
		if w := do(t, api, "POST", path, body); w.Code != code || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("%s %s: %d %s", path, body, w.Code, w.Body)
		}
	}
	agent := func(method, path string, body []byte) (int, string) {
		t.Helper()
		r, _ := http.NewRequest(method, ts.URL+path, bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	// read plays the server that tells its settings.
	read := func(text string) {
		t.Helper()
		var j proto.WinJob
		pc.command(&j)
		if !j.Output || !strings.Contains(j.Script, "ORCH_RESULT") {
			t.Fatalf("%+v", j)
		}
		if code, b := agent("POST", "/winagent/result/"+j.ID, packed("nothing useful")); code != 400 {
			t.Error("took a damaged result", code, b)
		}
		if code, b := agent("POST", "/winagent/result/"+j.ID, packed(text)); code != 204 {
			t.Fatal(code, b)
		}
		x := idle
		x.Job = &proto.WinJobStatus{ID: j.ID, Kind: j.Kind, State: proto.JobPassed}
		pc.status(x)
		until(t, "the job goes on", func() bool { return s.store.Get().client(100).Windows.running() == nil })
	}

	post("/api/clients/100/windows/template", `{"name":"Files and DHCP"}`, 200, "job")
	post("/api/clients/100/windows/template", `{"name":"Again"}`, 400, "being read already")
	read(serverSettings)
	until(t, "no template", func() bool { return len(s.store.Get().ServerTemplates) == 1 })
	tpl := s.store.Get().ServerTemplates[0]
	if tpl.Name != "Files and DHCP" || tpl.Client != 100 || tpl.Counts["features"] != 1 || len(tpl.Off) != 1 || tpl.Off[0] != "feature/fs-smb1" {
		t.Fatalf("%+v", tpl)
	}
	if v := do(t, api, "GET", "/api/state", "").Body.String(); strings.Contains(v, `"data":"H4sI`) || !strings.Contains(v, "Files and DHCP") {
		t.Error("the state has the content of a template, or not its name")
	}
	if err := checkBackup(s.store.Get()); err != nil {
		t.Error(err)
	}
	var d templateDetail
	json.Unmarshal(do(t, api, "GET", "/api/windows/templates/"+tpl.ID, "").Body.Bytes(), &d)
	if len(d.Items) != 5 || len(d.Drives) != 1 || len(d.Radius) != 1 || len(d.Networks) != 1 {
		t.Fatalf("%+v", d)
	}

	// Another server gets it.
	use := func(more string) string {
		return `{"options":{"features":[]},"template":{"id":"` + tpl.ID + `"` + more + `}`
	}
	const roles = "/api/clients/100/windows/roles"
	post(roles, use(`}`), 400, "drive D:")
	post(roles, use(`,"drives":{"D":"E"}}`), 400, "RADIUS secret")
	const secrets = `,"secrets":{"radius:AP":"long-secret"}`
	post(roles, use(`,"drives":{"D":"E"},"dhcpAddress":"10.77.0.9/24"}`+secrets+`,"adapter":"`+macA2+`"`), 400, "another network")
	post(roles, use(`,"drives":{"D":"E"},"dhcpAddress":"192.168.50.7/24"}`+secrets+`,"adapter":"`+macA+`"`), 400, "client network")
	post(roles, use(`,"drives":{"D":"E"},"dhcpAddress":"192.168.50.7/24"}`+secrets+`,"adapter":"`+macA2+`"`), 200, "ok")
	if w := do(t, api, "DELETE", "/api/windows/templates/"+tpl.ID, ""); w.Code != 400 {
		t.Error("deleted a template in use")
	}
	for _, step := range []string{winserver.StepFeatures, winserver.StepRoles, winserver.StepTemplate} {
		var j proto.WinJob
		pc.command(&j)
		code, text := agent("GET", "/winagent/data/"+j.ID, nil)
		if step == winserver.StepFeatures && (!strings.Contains(j.Script, `"DHCP"`) || strings.Contains(j.Script, "FS-SMB1") || !strings.Contains(j.Script, `"FS-FileServer"`)) {
			t.Error("wrong features", j.Script[:600])
		}
		if step != winserver.StepTemplate {
			if code != 403 {
				t.Error(step, "got settings", code)
			}
		} else {
			if code != 200 || !strings.Contains(text, `E:\\Office`) || !strings.Contains(text, `192.168.50.7`) || strings.Contains(text, `"radius"`) || strings.Contains(text, `"feature"`) {
				t.Error(code, text)
			}
			if !strings.Contains(j.Script, `"dhcpAddress":"192.168.50.7/24"`) || !strings.Contains(j.Script, macA2) {
				t.Error("the adapter for DHCP is missing")
			}
		}
		x := idle
		x.Job = &proto.WinJobStatus{ID: j.ID, Kind: j.Kind, State: proto.JobPassed, Output: "Installed: DHCP\n"}
		pc.status(x)
	}
	read(strings.NewReplacer(`D:\\`, `E:\\`, `192.168.50.1"`, `192.168.50.7"`, `{"kind":"feature","name":"FS-SMB1","data":{}}`, "").Replace(serverSettings))
	compare := func() (x comparison) {
		json.Unmarshal(do(t, api, "GET", "/api/clients/100/windows/template/"+tpl.ID, "").Body.Bytes(), &x)
		return
	}
	if x := compare(); x.At.IsZero() || len(x.Diffs) != 0 {
		t.Errorf("%+v", x)
	}

	// The schedule tells what was changed since, once.
	s.store.Update(func(st *State) error { st.client(100).Windows.From = nil; return nil })
	sched := Schedule{Name: "Look", Kind: SchedServers, When: When{Every: "day", At: "02:00"}}
	if err := sched.validate(s.store.Get()); err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(serverSettings, "192.168.50.200", "192.168.50.220", 1)
	for n := range 2 {
		done := make(chan error)
		i := s.store.Get().compareItems()
		if len(i) != 1 {
			t.Fatal(i)
		}
		go func() { done <- s.compareScheduled(t.Context(), i[0]) }()
		read(changed)
		if err := <-done; err != nil || i[0].Detail != "1 difference" || !strings.Contains(fmt.Sprint(i[0].Notes), "220") {
			t.Fatal(err, i[0])
		}
		if r := s.store.Get().client(100).Windows.Reading; r.Told == "" {
			t.Error("not remembered", n)
		}
	}

	// A file for another orchestration server.
	f := do(t, api, "GET", "/api/windows/templates/"+tpl.ID+"/file", "").Body.String()
	post("/api/windows/templates?name=Copy", f, 200, "id")
	post("/api/windows/templates?name=Bad", "x", 400, "not a file")
	if w := do(t, api, "PUT", "/api/windows/templates/"+tpl.ID, `{"name":"Copy","note":"","off":[]}`); w.Code != 400 {
		t.Error("two templates with one name")
	}
	if w := do(t, api, "PUT", "/api/windows/templates/"+tpl.ID, `{"name":"Files","note":"n","off":["scope/192.168.50.0","x"]}`); w.Code != 200 {
		t.Error(w.Body)
	}
	if x := s.store.Get().serverTemplate(tpl.ID); x.Counts["dhcp"] != 0 || len(x.Off) != 1 {
		t.Errorf("%+v", x)
	}
	if w := do(t, api, "DELETE", "/api/windows/templates/"+tpl.ID, ""); w.Code != 200 {
		t.Error(w.Body)
	}
}
