package server

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/glpi/glpitest"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// labelStub stands for a PT-E550W at the end of a printer connection.
type labelStub struct {
	tape byte // 0: there is none
	got  chan int
}

func (l *labelStub) open() (net.Conn, error) {
	mine, theirs := net.Pipe()
	go func() {
		defer theirs.Close()
		say := func(kind byte) {
			b := make([]byte, 32)
			copy(b, "\x80\x20B0f0")
			b[10], b[11], b[18] = l.tape, 1, kind
			proto.WriteFrame(theirs, proto.FrameData, b)
		}
		pages := 0
		for {
			kind, b, err := proto.ReadFrame(theirs)
			if err != nil || kind == proto.FrameEnd {
				if pages > 0 {
					l.got <- pages
				}
				proto.WriteFrame(theirs, proto.FrameEnd, nil)
				return
			}
			if strings.HasSuffix(string(b), "\x1biS") {
				say(0)
			} else {
				pages++
				say(1)
				say(6)
			}
		}
	}()
	return mine, nil
}

func TestLabels(t *testing.T) {
	s, ts := testServer(t)
	h, g := s.localOnly(s.api()), &glpitest.GLPI{}
	gs := httptest.NewServer(g)
	defer gs.Close()
	hello := hello(uuidA, proto.ModeHypervisor, macA)
	hello.Inventory.Serial = "SER-1"
	fakeClient(t, ts.URL, hello, func(proto.Message) (any, string) {
		return proto.Record{Hardware: proto.Hardware{Serial: "SER-1", UUID: uuidA}, Volumes: []proto.WinVolume{}, Windows: []proto.Windows{}, Notes: []string{}}, ""
	})
	set := func(more string) int {
		return do(t, h, "PUT", "/api/glpi", `{"address":"`+gs.URL+`","url":"`+gs.URL+`","user":"orch","password":"secret","allowHttp":true,"entity":-1`+more+`}`).Code
	}
	preview := `{"clients":[100]}`
	if set("") != 200 || do(t, h, "POST", "/api/labels/preview", preview).Code != 409 {
		t.Error("a label with an IP address")
	}
	for _, bad := range []string{"https://10.0.0.5", "https://a..b", "ftp://x.lan", `https://x.lan/\"`, "https://x.lan/?a=1"} {
		if set(`,"link":"`+bad+`"`) != 400 {
			t.Errorf("accepted: %s", bad)
		}
	}
	if set(`,"link":"glpi.orch.lan/","linkDns":true`) != 200 || s.store.Get().GLPI.Link != "https://glpi.orch.lan" || dnsNames(s.store.Get())["glpi"] != "127.0.0.1" {
		t.Fatalf("%+v", s.store.Get().GLPI)
	}

	stub := &labelStub{got: make(chan int, 9)}
	s.labelling.open = stub.open
	s.host.mu.Lock()
	s.host.inv = &proto.Inventory{Devices: []proto.Device{{Bus: "usb", ID: "1-2", Kind: "04f9:2060", Name: "Brother PT-E550W"}}}
	s.host.mu.Unlock()

	var out struct {
		Labels, Missing []labelItem
		Tape            int
		Problem         string
	}
	look := func() string {
		w := do(t, h, "POST", "/api/labels/preview", preview)
		out.Labels, out.Missing, out.Problem = nil, nil, ""
		json.Unmarshal(w.Body.Bytes(), &out)
		return w.Body.String()
	}
	if b := look(); len(out.Missing) != 1 || len(out.Labels) != 0 || !strings.Contains(out.Problem, "no tape") {
		t.Fatal(b)
	}
	jobs := func() []PaperJob { return s.paperView(s.store.Get()).Jobs }
	now := time.Now()
	round := func(state string) {
		t.Helper()
		now = now.Add(time.Hour)
		s.startPaper(t.Context(), now)
		eventually(t, state, func() bool { return jobs()[0].State == state })
	}

	// Sending it with a label prints it, as soon as there is a tape.
	var rec struct{ ID string }
	json.Unmarshal(do(t, h, "POST", "/api/clients/100/record", "{}").Body.Bytes(), &rec)
	if w := do(t, h, "POST", "/api/clients/100/glpi", `{"record":"`+rec.ID+`","name":"PC1","windows":-1,"label":true}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	eventually(t, "transfer", s.finished(1))
	if l := jobs(); len(l) != 1 || l[0].Title != "Label for PC1" || l[0].State != proto.JobWaiting {
		t.Fatalf("%+v", l)
	}
	s.startPaper(t.Context(), now.Add(time.Hour))
	eventually(t, "no tape", func() bool {
		return jobs()[0].State == proto.JobWaiting && strings.Contains(jobs()[0].Error, "no tape")
	})
	stub.tape = 24
	now = now.Add(time.Hour)
	round(proto.JobPassed)
	if <-stub.got != 1 {
		t.Error("not one label")
	}

	if b := look(); len(out.Labels) != 1 || out.Tape != 24 || out.Problem != "" || out.Labels[0].Name != "PC1" || !strings.HasPrefix(out.Labels[0].URL, "https://glpi.orch.lan/front/computer.form.php?id=") || !strings.HasPrefix(out.Labels[0].Image, "data:image/png") {
		t.Fatal(b)
	}
	l, _ := json.Marshal(out.Labels[0].Label)
	if w := do(t, h, "POST", "/api/labels/print", `{"copies":3,"labels":[`+string(l)+`]}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	round(proto.JobPassed)
	if n := <-stub.got; n != 3 {
		t.Errorf("%d copies", n)
	}
	for _, bad := range []string{`{"labels":[{"name":"x","url":"https://evil.lan/front/a"}]}`, `{"copies":101,"labels":[` + string(l) + `]}`, `{"labels":[]}`} {
		if do(t, h, "POST", "/api/labels/print", bad).Code < 400 {
			t.Errorf("accepted: %s", bad)
		}
	}

	// A connection that breaks before anything is printed is tried again, and a printer that is gone is waited for.
	s.labelling.open = func() (net.Conn, error) { return nil, errors.New("busy") }
	do(t, h, "POST", "/api/labels/test", "")
	s.startPaper(t.Context(), now.Add(time.Hour))
	eventually(t, "busy", func() bool { return jobs()[0].State == proto.JobWaiting && jobs()[0].Error == "busy" })
	s.host.mu.Lock()
	s.host.inv = &proto.Inventory{}
	s.host.mu.Unlock()
	s.startPaper(t.Context(), now.Add(3*time.Hour))
	if jobs()[0].Error != errNoLabelPrinter.Error() {
		t.Errorf("%+v", jobs()[0])
	}
	if do(t, s.webHandler(), "POST", "/api/labels/test", "").Code != 401 {
		t.Error("printed without signing in")
	}
}

func TestGLPIName(t *testing.T) {
	s, _ := testServer(t)
	st := s.store.Get()
	st.GLPI = &GLPISettings{LinkDNS: true}
	st.GLPI.Address, st.GLPI.Link = "http://172.17.2.5/glpi", "https://assets.example.com/glpi"
	_, local, fwd, _, glpi := bindFiles(st)
	if !strings.Contains(local, `zone "assets.example.com" { type primary;`) || !strings.Contains(glpi, "@ IN A 172.17.2.5\n") || strings.Contains(fwd, "172.17") {
		t.Error(local, glpi)
	}
	st.GLPI.Link = "https://glpi.orch.lan"
	if _, local, fwd, _, glpi := bindFiles(st); glpi != "" || strings.Contains(local, "glpi") || !strings.Contains(fwd, "glpi IN A 172.17.2.5\n") {
		t.Error(local, fwd)
	}
	st.GLPI.Address = "glpi.example.com"
	if st.GLPI.checkLink() == nil {
		t.Error("a name without an address was accepted")
	}
}

// Labels have no port. What answers without it has to lead to the same page.
func TestLabelPort(t *testing.T) {
	s, _ := testServer(t)
	st := s.store.Get()
	for in, want := range map[string]string{
		"http://glpi.orch.lan:8090":       "http://glpi.orch.lan",
		"https://glpi.orch.lan:8443/glpi": "https://glpi.orch.lan/glpi",
		"https://glpi.orch.lan":           "https://glpi.orch.lan",
	} {
		st.GLPI = &GLPISettings{}
		st.GLPI.Link = in
		if got, err := st.labelBase(); err != nil || got != want {
			t.Error(in, got, err)
		}
	}
	if x := withoutPort("http://a.lan:8090/front/computer.form.php?id=3"); x != "http://a.lan/front/computer.form.php?id=3" {
		t.Error(x)
	}
	if _, other := st.GLPI.checkName(t.Context(), "http://a.lan:8090", "http://a.lan"); other != "" {
		t.Error("the address without the port is fine in GLPI too")
	}

	glpi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/index.php" {
			http.Redirect(w, r, "/index.php?redirect="+url.QueryEscape(r.URL.String()), http.StatusFound)
		}
	}))
	defer glpi.Close()
	for name, c := range map[string]struct {
		front http.HandlerFunc
		want  bool
	}{
		"redirect": {func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://a.lan:8090"+r.URL.String(), 302)
		}, true},
		"proxy":     {glpi.Config.Handler.ServeHTTP, true},
		"lost page": {func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "http://a.lan:8090/", 302) }, false},
		"other":     {func(w http.ResponseWriter, r *http.Request) {}, false},
		"nothing":   {nil, false},
	} {
		front := httptest.NewServer(c.front)
		if c.front == nil {
			front.Close()
		}
		dial := func(ctx context.Context, n, addr string) (net.Conn, error) {
			to := front
			if addr == "a.lan:8090" {
				to = glpi
			} else if addr != "a.lan:80" {
				t.Error(addr)
			}
			return new(net.Dialer).DialContext(ctx, n, to.Listener.Addr().String())
		}
		if samePage(t.Context(), dial, "http://a.lan", "http://a.lan:8090") != c.want {
			t.Error(name)
		}
		front.Close()
	}
}
