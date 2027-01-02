package server

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/glpi"
	"github.com/richardjenniss/orchestration-server/internal/glpi/glpitest"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/vulns"
)

func flaw(id, fixed, score string) string {
	return `{"format":"NVD_CVE","vulnerabilities":[{"cve":{"id":"` + id + `","published":"2026-01-02T10:00:00.000","lastModified":"2026-03-01T10:00:00.000","vulnStatus":"Analyzed","descriptions":[{"lang":"en","value":"A flaw <b>in</b> 7-Zip."}],
"metrics":{"cvssMetricV31":[{"type":"Primary","cvssData":{"baseScore":` + score + `}}]},"configurations":[{"nodes":[{"cpeMatch":[{"vulnerable":true,"criteria":"cpe:2.3:a:7-zip:7-zip:*:*:*:*:*:*:*:*","versionEndExcluding":"` + fixed + `"}]}]}]}}]}`
}

// vulnWeb stands in for the makers of the lists.
type vulnWeb struct {
	asked   map[string]int
	changes string
	kev     string
}

func (v *vulnWeb) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := filepath.Base(r.URL.Path)
	v.asked[n]++
	zipped := func(s string) {
		z := gzip.NewWriter(w)
		z.Write([]byte(s))
		z.Close()
	}
	switch {
	case strings.HasSuffix(n, ".meta"):
		fmt.Fprintf(w, "lastModifiedDate:2026-01-02T03:00:00-05:00\r\nsize:1\r\nsha256:%064d\r\n", len(n))
	case n == "nvdcve-2.0-modified.json.gz":
		zipped(v.changes)
	case n == "nvdcve-2.0-2024.json.gz":
		zipped(flaw("CVE-2024-0001", "24.09", "7.8"))
	case strings.HasPrefix(n, "nvdcve-"):
		zipped(`{"format":"NVD_CVE","vulnerabilities":[]}`)
	case n == "mirror.json":
		fmt.Fprintf(w, `{"catalogVersion":"2026.01.02","dateReleased":"2026-01-02T12:00:00.0000Z","vulnerabilities":[%s]}`, v.kev)
	case n == "full":
		w.Header().Set("ETag", `"life"`)
		if r.Header.Get("If-None-Match") == `"life"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		fmt.Fprint(w, `{"schema_version":"1.2.0","generated_at":"2026-01-02T00:00:00+00:00","result":[{"name":"windows","releases":[{"name":"10-22h2","label":"10 22H2","isEol":true,"eolFrom":"2025-10-14"}]},{"name":"debian","releases":[{"name":"13","isEol":false,"eolFrom":"2028-08-09"}]}]}`)
	case n == "all.zip":
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		f, _ := z.Create("DEBIAN-CVE-2026-1.json")
		f.Write([]byte(`{"id":"DEBIAN-CVE-2026-1","upstream":["CVE-2026-1"],"affected":[{"package":{"name":"curl","ecosystem":"Debian:13"},"ranges":[{"type":"ECOSYSTEM","events":[{"introduced":"0"},{"fixed":"8.14.1-2"}]}]}]}`))
		z.Close()
		w.Header().Set("ETag", `"deb"`)
		http.ServeContent(w, r, n, time.Time{}, bytes.NewReader(b.Bytes()))
	default:
		http.NotFound(w, r)
	}
}

func TestVulns(t *testing.T) {
	web := &vulnWeb{asked: map[string]int{}, changes: `{"format":"NVD_CVE","vulnerabilities":[]}`, kev: `{"cveID":"CVE-2020-0001"}`}
	up := httptest.NewServer(web)
	defer up.Close()
	old := vulnURLs
	defer func() { vulnURLs = old }()
	vulnURLs.NVD, vulnURLs.KEV, vulnURLs.KEVMirror, vulnURLs.Lifetimes = up.URL+"/", up.URL+"/gone.json", up.URL+"/mirror.json", up.URL+"/full"
	vulnURLs.Distro = func(*vulns.Distro) string { return up.URL + "/all.zip" }

	s, ts := testServer(t)
	s.ctx = t.Context()
	h := s.localOnly(s.api())
	g := &glpitest.GLPI{}
	gs := httptest.NewServer(g)
	defer gs.Close()

	// The first run loads everything, the second one only what changed.
	for n := range 2 {
		if err := s.updateVulns(t.Context(), s.distrosInUse()); err != nil {
			t.Fatal(err)
		}
		if a := web.asked; a["nvdcve-2.0-2024.json.gz"] != 1 || a["nvdcve-2.0-modified.json.gz"] != n+1 || a["mirror.json"] != n+1 || a["full"] != n+1 {
			t.Fatal(n, a)
		}
	}
	if l := s.vulnSources(); len(l) != 4 || l[0].Count != 1 || l[3].Name != "Packages of Debian" || l[3].Count != 1 {
		t.Errorf("%+v", l)
	}

	// A client is read and compared.
	version := "24.07"
	fakeClient(t, ts.URL, hello(uuidA, proto.ModeHypervisor, macA), func(m proto.Message) (any, string) {
		if m.Name != proto.CmdRecord {
			return nil, ""
		}
		if version == "" {
			return proto.Record{Hardware: proto.Hardware{Serial: "S1"}, Notes: []string{"The drive is locked."}}, ""
		}
		return proto.Record{DrivesRead: true, Hardware: proto.Hardware{Serial: "S1", Manufacturer: "Dell Inc.", Model: "OptiPlex 7010"}, Windows: []proto.Windows{{Hostname: "PC1", Product: "Windows 10 Pro", Edition: "Professional", Release: "22H2", Build: "10.0.19045.5000", Owner: "SECRETowner",
			Keys: []proto.ProductKey{{Key: "SECRETkey"}}, Software: []proto.Software{{Name: "7-Zip " + version + " (x64)", Version: version, Publisher: "Igor Pavlov"}}}}}, ""
	})
	eventually(t, "connection", func() bool { return s.hub.get(100) != nil })
	s.store.Update(func(st *State) error {
		st.Clients = append(st.Clients, &Client{ID: 101, Name: "Off"})
		st.GLPI = &GLPISettings{Login: glpi.Login{Address: gs.URL, User: "orch", Password: "secret", AllowHTTP: true}, URL: gs.URL}
		st.Mail = &MailSettings{Events: []string{AlertBackup}}
		st.Vulns = &VulnSettings{Ticket: true, Lives: []vulns.Life{{Maker: "Dell", Model: "OptiPlex 70*", Support: "2020-01-31"}}}
		return nil
	})
	check := func(keys string) *Run {
		t.Helper()
		w := do(t, h, "POST", "/api/vulns/check", `{"machines":[`+keys+`]}`)
		var x struct{ ID string }
		if json.Unmarshal(w.Body.Bytes(), &x); x.ID == "" {
			t.Fatal(w.Code, w.Body)
		}
		eventually(t, "end of the run", func() bool { return s.store.Get().run(x.ID).State != proto.JobRunning })
		return s.store.Get().run(x.ID)
	}
	r := check(`"100","101"`)
	if len(r.Items) != 3 || r.State != proto.JobPassed || r.Items[1].State != proto.JobSkipped || r.Items[0].Detail != "Windows 10 Pro 22H2" || r.Items[2].Detail != "0 critical, 1 high, 0 used in attacks" {
		for _, i := range r.Items {
			t.Errorf("%+v", i)
		}
		t.Fatal(r.Error)
	}
	get := func() *Assessment {
		t.Helper()
		w := do(t, h, "GET", "/api/vulns/machines/100", "")
		if strings.Contains(w.Body.String(), "SECRET") {
			t.Error("the result has private things", w.Body)
		}
		a := &Assessment{}
		if err := json.Unmarshal(w.Body.Bytes(), a); err != nil {
			t.Fatal(w.Body, err)
		}
		return a
	}
	a := get()
	if a.Urgent != 0 || a.Counts.High != 1 || len(a.Result.Ends) != 1 || !a.Result.Ends[0].Ended || a.Life == nil || a.Life.Date != "2020-01-31" || !a.Life.Ended || len(a.History) != 1 || a.Ticket != 0 {
		t.Errorf("%+v %+v", a, a.Result)
	}
	st := s.store.Get()
	if !st.wantsMail(AlertVuln) {
		t.Error("the new kind of message is off")
	}
	if n := s.notices(st); len(n) != 1 || n[0].Link != "#server/vulns" || !strings.Contains(n[0].Text, "1 machine") {
		t.Errorf("%+v", n)
	}

	// The same flaw is used in attacks now: a ticket is opened, without asking the client.
	web.kev = `{"cveID":"CVE-2024-0001","dateAdded":"2026-01-02","knownRansomwareCampaignUse":"Known"}`
	version = ""
	if err := s.updateVulns(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	s.compareAgain(t.Context())
	if a = get(); a.Urgent != 1 || a.Counts.Exploited != 1 || a.Ticket != 1 || len(a.History) != 1 {
		t.Errorf("%+v", a)
	}
	if k := g.Rows("Ticket"); len(k) != 1 || !strings.Contains(fmt.Sprint(k[0]["content"]), "Update to 24.09") {
		t.Error(k)
	}
	if text := a.judge(time.Now()); !strings.Contains(text, "7-Zip 24.07: 1 urgent flaw, 1 of them used in attacks. Update to 24.09") || a.judge(time.Now()) != "" {
		t.Error("not told once:", text)
	}

	// What is known stays when the client can't be read, and the report is clean.
	r = check(`"100"`)
	if a = get(); r.Items[0].State != proto.JobFailed || a.Missed != "The drive is locked" || len(a.Systems) != 1 || a.Urgent != 1 {
		t.Errorf("%+v %+v", r.Items[0], a)
	}
	for _, k := range []string{ReportVulns, ReportVulns + "-100"} {
		d, err := s.report(k, 0)
		if err != nil {
			t.Fatal(err)
		}
		b, err := d.html(s.store.Get(), "Letter")
		if x := string(b); err != nil || !strings.Contains(x, "24.09") || !strings.Contains(x, "Over since 2025-10-14") || strings.Contains(x, "<b>in") || strings.Contains(x, "SECRET") {
			t.Error(k, err, x)
		}
	}
	if _, err := s.report(ReportVulns+"-../100", 0); err == nil {
		t.Error("a report about nothing")
	}

	// After the update the ticket is solved.
	version = "26.01"
	check(`"100"`)
	if a = get(); a.Urgent != 0 || a.Counts.Total() != 0 || a.Ticket != 0 || a.Missed != "" {
		t.Errorf("%+v", a)
	}

	// A deleted client takes its result along.
	s.store.Update(func(st *State) error { st.Clients = st.Clients[1:]; return nil })
	s.compareAgain(t.Context())
	if k := s.vuln.cur.keys(); len(k) != 0 {
		t.Error(k)
	}
}

// A server without a way to the internet gets the lists as files.
func TestVulnFiles(t *testing.T) {
	s, _ := testServer(t)
	s.ctx = t.Context()
	h := s.localOnly(s.api())
	if w := do(t, h, "GET", "/api/vulns/export", ""); w.Code != 409 {
		t.Error(w.Code)
	}
	if w := do(t, h, "PUT", "/api/vulns/files/nvdcve-2.0-2024.json", flaw("CVE-2024-0001", "24.09", "9.8")); w.Code != 200 || !strings.Contains(w.Body.String(), "2024") {
		t.Fatal(w.Code, w.Body)
	}
	if w := do(t, h, "PUT", "/api/vulns/files/holiday.jpg", "JFIF and more"); w.Code != 400 {
		t.Error(w.Code, w.Body)
	}
	w := do(t, h, "GET", "/api/vulns/export", "")
	data := w.Body.Bytes()
	if w.Code != 200 || len(data) < 200 {
		t.Fatal(w.Code)
	}

	// The same file from a USB drive at another server.
	s, _ = testServer(t)
	s.ctx = t.Context()
	h = s.localOnly(s.api())
	dir := filepath.Join(s.cfg.StorageDir, "s00000001", "lists")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "data.zip"), data, 0o644)
	os.WriteFile(filepath.Join(dir, "nvdcve-2.0-modified.json"), []byte(flaw("CVE-2024-0002", "24.10", "5")), 0o644)
	os.WriteFile(filepath.Join(dir, "other.json"), []byte(`{"a":1}`), 0o644)
	s.store.Update(func(st *State) error {
		st.Storages = []*Storage{{ID: "s00000001", Name: "USB", Kind: "usb"}}
		return nil
	})
	load := func(p string) *httptest.ResponseRecorder {
		return do(t, h, "POST", "/api/vulns/load", `{"storage":"s00000001","path":"`+p+`"}`)
	}
	if w := load("lists"); w.Code != 409 {
		t.Error("read from a drive that is not there", w.Code)
	}
	s.storage.live["s00000001"] = &StorageLive{Online: true}
	if w := load("lists"); w.Code != 200 || !s.haveVulns() || strings.Count(w.Body.String(), "The ") != 2 {
		t.Error(w.Code, w.Body)
	}
	if w := load("../x"); w.Code == 200 {
		t.Error("left the storage")
	}
	if w := do(t, h, "GET", "/api/vulns/script", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "osv-debian.zip") || !strings.Contains(w.Body.String(), "2002..") {
		t.Error(w.Code, w.Body)
	}

	// The own list with ends of support, and the access to Cisco.
	w = do(t, h, "POST", "/api/vulns/lives/read", `{"maker":"Cisco Meraki","text":"Product\tEnd-of-Sale Date\tEnd-of-Support Date\nMR33\tJul 14, 2021\tJul 21, 2026"}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "2026-07-21") {
		t.Error(w.Code, w.Body)
	}
	for body, code := range map[string]int{`{"lives":[{"maker":"HP","model":"2530-24G","support":"31 Jan 2027"}]}`: 200, `{"lives":[{"maker":"HP","model":"*","support":"2027-01-31"}]}`: 400, `{"lives":[{"maker":"HP","model":"x"}]}`: 400} {
		if w := do(t, h, "PUT", "/api/vulns/lives", body); w.Code != code {
			t.Error(body, w.Code, w.Body)
		}
	}
	if w := do(t, h, "PUT", "/api/vulns/settings", `{"ciscoId":"abc"}`); w.Code == 200 {
		t.Error("no secret")
	}
	if w := do(t, h, "PUT", "/api/vulns/settings", `{"ciscoId":"abc","ciscoSecret":"SECRETcisco","manual":true}`); w.Code != 200 {
		t.Error(w.Code, w.Body)
	}
	if v := s.store.Get().vulns(); len(v.Lives) != 1 || v.Lives[0].Support != "2027-01-31" || v.CiscoSecret == "" {
		t.Errorf("%+v", v)
	}
	b, _ := s.settingsBackup("")
	for _, x := range []string{string(b), do(t, h, "GET", "/api/vulns", "").Body.String(), do(t, h, "GET", "/api/state", "").Body.String()} {
		if strings.Contains(x, "SECRETcisco") {
			t.Error("the secret left the server")
		}
	}
	if s.store.Get().vulns().CiscoSecret == "" {
		t.Error("the backup changed the settings")
	}
}
