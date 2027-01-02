package vulns

import (
	"archive/zip"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestCompare(t *testing.T) {
	for _, x := range []struct {
		f    func(a, b string) int
		a, b string
		want int
	}{
		{Compare, "24.07", "24.09", -1}, {Compare, "8.10", "8.9", 1}, {Compare, "1.0", "1", 0}, {Compare, "1.0.2", "1.0.2k", -1}, {Compare, "1.0.2zf", "1.0.2k", 1},
		{Compare, "2.0rc1", "2.0", -1}, {Compare, "17.09.04a", "17.9.4", 1}, {Compare, "15.2(4)E6", "15.2(4)e7", -1}, {Compare, "21.4R3-S4.9", "21.4R3-S5", -1},
		{Compare, "21.4R3", "21.4R3-S5", -1}, {Compare, "115.9", "115.*", -1}, {Compare, "116", "115.*", 1}, {Compare, "10.0.26100.999", "10.0.26100.1000", -1},
		{compareDpkg, "1.2~rc1-1", "1.2-1", -1}, {compareDpkg, "2:1.0-1", "3.0-1", 1}, {compareDpkg, "3.0.11-1~deb12u2", "3.0.11-1", -1}, {compareDpkg, "1.0-1+b1", "1.0-1", 1},
		{compareDpkg, "1.3.4+ds-1.1build1", "1.3.4+ds-1.1ubuntu0.1", -1}, {compareDpkg, "6.12.41-1", "6.12.9-1", 1}, {compareDpkg, "1.0a", "1.0", 1},
		{compareRPM, "3.0.7-27.el9", "3.0.7-27.el9_4", -1}, {compareRPM, "1:1.0-1", "2.0-1", 1}, {compareRPM, "0:5.14.0-427.13.1.el9_4", "5.14.0-427.13.1.el9_4", 0},
		{compareRPM, "1.0~rc1-1", "1.0-1", -1}, {compareRPM, "1.0^git1-1", "1.0-1", 1}, {compareRPM, "1.10-1", "1.9-1", 1}, {compareRPM, "1.0.1-1", "1.0a-1", 1},
		{compareAPK, "3.3.1-r0", "3.3.1-r3", -1}, {compareAPK, "1.2_rc1-r0", "1.2-r0", -1}, {compareAPK, "1.2_p1-r0", "1.2-r5", 1}, {compareAPK, "1.1.1b-r0", "1.1.1a-r9", 1}, {compareAPK, "1.36.1-r28", "1.36.1-r5", 1},
	} {
		if got := x.f(x.a, x.b); got != x.want {
			t.Errorf("%s and %s: %d, want %d", x.a, x.b, got, x.want)
		}
		if got := x.f(x.b, x.a); got != -x.want {
			t.Errorf("%s and %s: %d, want %d", x.b, x.a, got, -x.want)
		}
	}
}

// A small copy of the real forms. Names and numbers are made up where they don't matter.
const nvdFile = `{"resultsPerPage":9,"format":"NVD_CVE","vulnerabilities":[
{"cve":{"id":"CVE-2026-0001","published":"2026-01-02T10:00:00.000","lastModified":"2026-03-01T10:00:00.000","vulnStatus":"Analyzed","descriptions":[{"lang":"es","value":"no"},{"lang":"en","value":"A flaw in\n 7-Zip."}],
 "metrics":{"cvssMetricV31":[{"type":"Secondary","cvssData":{"baseScore":5.0}},{"type":"Primary","cvssData":{"baseScore":7.8}}],"ssvcV203":[{"ssvcData":{"options":[{"exploitation":"poc"},{"automatable":"no"}]}}]},
 "configurations":[{"nodes":[{"operator":"OR","negate":false,"cpeMatch":[{"vulnerable":true,"criteria":"cpe:2.3:a:7-zip:7-zip:*:*:*:*:*:*:*:*","versionEndExcluding":"24.09"}]}]}]}},
{"cve":{"id":"CVE-2026-0002","published":"2026-01-03T10:00:00.000","lastModified":"2026-03-02T10:00:00.000","vulnStatus":"Awaiting Analysis","descriptions":[{"lang":"en","value":"Firefox."}],"metrics":{},
 "affected":[{"affectedData":[{"vendor":"Mozilla","product":"Firefox","defaultStatus":"affected","versions":[{"version":"140.5","lessThanOrEqual":"140.*","status":"unaffected"},{"version":"145","lessThanOrEqual":"*","status":"unaffected"}]}]}]}},
{"cve":{"id":"CVE-2026-0003","published":"2026-01-03T10:00:00.000","lastModified":"2026-03-02T10:00:00.000","vulnStatus":"Awaiting Analysis","descriptions":[{"lang":"en","value":"Chrome."}],"metrics":{"cvssMetricV31":[{"type":"Secondary","cvssData":{"baseScore":9.6}}]},
 "affected":[{"affectedData":[{"vendor":"Google","product":"Chrome","defaultStatus":"unaffected","versions":[{"version":"145.0.7339.80","lessThan":"145.0.7339.80","status":"affected"}]}]}]}},
{"cve":{"id":"CVE-2026-0004","published":"2026-01-13T10:00:00.000","lastModified":"2026-03-02T10:00:00.000","vulnStatus":"Analyzed","descriptions":[{"lang":"en","value":"Windows."}],"metrics":{"cvssMetricV31":[{"type":"Primary","cvssData":{"baseScore":8.1}}]},
 "affected":[{"affectedData":[
  {"vendor":"Microsoft","product":"Windows 11 Version 24H2","versions":[{"version":"10.0.26100.0","lessThan":"10.0.26100.7000","status":"affected"},{"version":"10.0.26100.0","lessThan":"10.0.26100.6900","status":"affected"}]},
  {"vendor":"Microsoft","product":"Windows Server 2025 (Server Core installation)","versions":[{"version":"10.0.26100.0","lessThan":"10.0.26100.7000","status":"affected"}]}]}]}},
{"cve":{"id":"CVE-2026-0005","published":"2026-01-13T10:00:00.000","lastModified":"2026-03-02T10:00:00.000","vulnStatus":"Rejected","descriptions":[{"lang":"en","value":"Withdrawn."}],"metrics":{},
 "configurations":[{"nodes":[{"cpeMatch":[{"vulnerable":true,"criteria":"cpe:2.3:a:7-zip:7-zip:*:*:*:*:*:*:*:*","versionEndExcluding":"99"}]}]}]}},
{"cve":{"id":"CVE-2026-0006","published":"2026-01-13T10:00:00.000","lastModified":"2026-03-02T10:00:00.000","vulnStatus":"Analyzed","descriptions":[{"lang":"en","value":"Only on a phone, and only on a Mac."}],"metrics":{},
 "configurations":[{"nodes":[{"cpeMatch":[{"vulnerable":true,"criteria":"cpe:2.3:a:7-zip:7-zip:*:*:*:*:*:android:*:*","versionEndExcluding":"99"}]}]},
  {"operator":"AND","nodes":[{"cpeMatch":[{"vulnerable":true,"criteria":"cpe:2.3:a:7-zip:7-zip:*:*:*:*:*:*:*:*","versionEndExcluding":"99"}]},{"cpeMatch":[{"vulnerable":false,"criteria":"cpe:2.3:o:apple:macos:-:*:*:*:*:*:*:*"}]}]}]}},
{"cve":{"id":"CVE-2026-0007","published":"2026-01-13T10:00:00.000","lastModified":"2026-03-02T10:00:00.000","vulnStatus":"Analyzed","descriptions":[{"lang":"en","value":"A switch."}],"metrics":{},
 "configurations":[{"nodes":[{"cpeMatch":[{"vulnerable":true,"criteria":"cpe:2.3:o:cisco:ios:15.2\\(4\\)e6:*:*:*:*:*:*:*"}]}]}]}},
{"cve":{"id":"CVE-2026-0008","published":"2026-01-13T10:00:00.000","lastModified":"2026-03-02T10:00:00.000","vulnStatus":"Received","descriptions":[{"lang":"en","value":"Words."}],"metrics":{},
 "affected":[{"affectedData":[{"vendor":"Example Soft","product":"Frobnicator","versions":[{"version":">= 2.0, < 2.5.1","status":"affected"}]}]}]}},
{"cve":{"id":"CVE-2025-0009","published":"2025-01-13T10:00:00.000","lastModified":"2026-03-02T10:00:00.000","vulnStatus":"Analyzed","descriptions":[{"lang":"en","value":"OpenSSL."}],"metrics":{"cvssMetricV31":[{"type":"Primary","cvssData":{"baseScore":9.8}}]}}}
]}`

const kevFile = `{"title":"CISA","dateReleased":"2026-12-31T00:00:00Z","count":1,"vulnerabilities":[{"cveID":"CVE-2026-0001","dateAdded":"2026-02-01","knownRansomwareCampaignUse":"Known"}]}`

const lifeFile = `{"schema_version":"1.2.1","generated_at":"2026-12-31T00:00:00+00:00","total":2,"result":[
{"name":"windows","releases":[{"name":"11-24h2-w","label":"11 24H2 (W)","isEol":false,"eolFrom":"2026-10-13","latest":{"name":"10.0.26100"}},{"name":"11-24h2-e","isEol":false,"eolFrom":"2027-10-12","latest":null}]},
{"name":"debian","releases":[{"name":"13","isEol":false,"eolFrom":"2030-06-30","eoesFrom":"2035-06-30","latest":{"name":"13.8"}}]}]}`

func testDB(t *testing.T) *DB {
	t.Helper()
	d, at := &DB{Dir: t.TempDir()}, time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	for _, err := range []error{d.PutYear(2026, strings.NewReader(nvdFile), at, "x"), d.PutKEV(strings.NewReader(kevFile), at, ""), d.PutLifetimes(strings.NewReader(lifeFile), at, "")} {
		if err != nil {
			t.Fatal(err)
		}
	}
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for n, s := range map[string]string{
		"DEBIAN-CVE-2025-0009.json": `{"id":"DEBIAN-CVE-2025-0009","upstream":["CVE-2025-0009"],"published":"2025-01-13T10:00:00Z","affected":[
			{"package":{"name":"openssl","ecosystem":"Debian:13"},"ranges":[{"type":"ECOSYSTEM","events":[{"introduced":"0"},{"fixed":"3.5.2-1"}]}]},
			{"package":{"name":"openssl","ecosystem":"Debian:12"},"ranges":[{"type":"ECOSYSTEM","events":[{"introduced":"0"}]}]}]}`,
		"DEBIAN-CVE-2025-0010.json": `{"id":"DEBIAN-CVE-2025-0010","upstream":["CVE-2025-0010"],"affected":[
			{"package":{"name":"linux","ecosystem":"Debian:13"},"ranges":[{"type":"ECOSYSTEM","events":[{"introduced":"0"},{"fixed":"6.12.50-1"}]}]},
			{"package":{"name":"zlib","ecosystem":"Debian:13"},"ranges":[{"type":"ECOSYSTEM","events":[{"introduced":"0"}]}],"ecosystem_specific":{"urgency":"unimportant"}}]}`,
		"DEBIAN-CVE-2025-0011.json": `{"id":"DEBIAN-CVE-2025-0011","withdrawn":"2025-02-01T00:00:00Z","upstream":["CVE-2025-0011"],"affected":[{"package":{"name":"openssl","ecosystem":"Debian:13"},"ranges":[{"type":"ECOSYSTEM","events":[{"introduced":"0"}]}]}]}`,
		"DSA-1-1.json":              `{"id":"DSA-1-1","affected":[{"package":{"name":"openssl","ecosystem":"Debian:13"},"ranges":[{"type":"ECOSYSTEM","events":[{"introduced":"0"}]}]}]}`,
	} {
		w, _ := z.Create(n)
		w.Write([]byte(s))
	}
	z.Close()
	if err := d.PutDistro(FindDistro("debian"), bytes.NewReader(b.Bytes()), int64(b.Len()), at, "", nil); err != nil {
		t.Fatal(err)
	}
	return d
}

func check(t *testing.T, d *DB, m ...Machine) []*Result {
	t.Helper()
	r, err := d.Check(m, time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func ids(r *Result) (out []string) {
	for _, f := range r.Findings {
		for _, v := range f.Vulns {
			out = append(out, f.Name+" "+v.ID+" "+v.Fixed)
		}
	}
	slices.Sort(out)
	return out
}

func same2(t *testing.T, got []string, want ...string) {
	t.Helper()
	if slices.Sort(want); !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func win(build string, l ...proto.Software) Machine {
	return Machine{Systems: []proto.Windows{{Product: "Windows 11 Pro", Edition: "Professional", Release: "24H2", Build: build, Software: l}}}
}

func TestCheckWindows(t *testing.T) {
	d := testDB(t)
	r := check(t, d, win("10.0.26100.6584",
		proto.Software{Name: "7-Zip 24.07 (x64)", Version: "24.07", Publisher: "Igor Pavlov"},
		proto.Software{Name: "Google Chrome", Version: "144.0.1.1", Publisher: "Google LLC"},
		proto.Software{Name: "Microsoft Edge", Version: "144.0.2.2", Publisher: "Microsoft Corporation"},
		proto.Software{Name: "Mozilla Firefox (x64 en-US)", Version: "144.0", Publisher: "Mozilla"},
		proto.Software{Name: "Frobnicator 2.4 (64-bit)", Version: "2.4.0", Publisher: "Example Soft GmbH"},
		proto.Software{Name: "Something Else", Version: "1.0", Publisher: "Nobody"},
		proto.Software{Name: "Security Update for Windows (KB5000001)", Version: "1", Publisher: "Microsoft"},
	), win("10.0.26100.6900",
		proto.Software{Name: "7-Zip 24.09 (x64)", Version: "24.09", Publisher: "Igor Pavlov"},
		proto.Software{Name: "Google Chrome", Version: "145.0.7339.80"},
		proto.Software{Name: "Mozilla Firefox ESR (x64 en-US)", Version: "140.5.0"},
		proto.Software{Name: "Frobnicator", Version: "2.4.0", Publisher: "Other People"}))
	same2(t, ids(r[0]), "7-Zip CVE-2026-0001 24.09", "Google Chrome CVE-2026-0003 145.0.7339.80", "Microsoft Edge CVE-2026-0003 145", "Mozilla Firefox CVE-2026-0002 145",
		"Frobnicator 2.4 (64-bit) CVE-2026-0008 2.5.1", "Windows 11 Pro 24H2 CVE-2026-0004 10.0.26100.6900")
	same2(t, ids(r[1]))
	same2(t, r[0].Unknown, "Something Else")
	if r[0].Programs != 6 {
		t.Error(r[0].Programs)
	}
	f := r[0].Findings[0] // one that attackers use comes first
	if f.Name != "7-Zip" || !f.Sure || !f.Vulns[0].Exploited || !f.Vulns[0].Ransom || !f.Vulns[0].Code || f.Vulns[0].Score != 7.8 || f.Vulns[0].Text != "A flaw in 7-Zip." || f.Counts.High != 1 || f.Counts.Exploited != 1 {
		t.Errorf("%+v", f)
	}
	for _, f := range r[0].Findings {
		if f.Sure != !strings.HasPrefix(f.Name, "Frob") {
			t.Error(f.Name, f.Sure)
		}
	}
	if e := r[0].Ends; len(e) != 1 || !e[0].Ended || e[0].Date != "2026-10-13" {
		t.Errorf("%+v", e)
	}
}

func TestCheckLinux(t *testing.T) {
	d := testDB(t)
	deb := func(l ...proto.Software) Machine {
		return Machine{Systems: []proto.Windows{{Linux: true, Product: "Debian GNU/Linux", Distro: "debian", DistroVersion: "13", Software: l}}}
	}
	r := check(t, d, deb(proto.Software{Name: "libssl3t64", Version: "3.5.1-1", Source: "openssl"}, proto.Software{Name: "openssl", Version: "3.5.1-1"}, proto.Software{Name: "zlib1g", Version: "1", Source: "zlib"},
		proto.Software{Name: "linux-image-6.12.41+deb13-amd64", Version: "6.12.41-1", Source: "linux-signed-amd64", SourceVersion: "6.12.41+1"}, proto.Software{Name: "linux-libc-dev", Version: "6.12.41-1", Source: "linux"}),
		deb(proto.Software{Name: "openssl", Version: "3.5.2-1"}, proto.Software{Name: "linux-libc-dev", Version: "6.12.41-1", Source: "linux"},
			proto.Software{Name: "linux-image-6.12.41+deb13-amd64", Version: "6.12.41-1", Source: "linux-signed-amd64"}, proto.Software{Name: "linux-image-6.12.57+deb13-amd64", Version: "6.12.57-1", Source: "linux-signed-amd64"}),
		Machine{Systems: []proto.Windows{{Linux: true, Product: "Arch Linux", Distro: "arch"}}}, Machine{Systems: []proto.Windows{{Linux: true, Product: "Debian"}}})
	same2(t, ids(r[0]), "openssl CVE-2025-0009 3.5.2-1", "linux CVE-2025-0010 6.12.50-1")
	same2(t, ids(r[1]))
	if f := r[0].Findings[0]; f.Vulns[0].Score != 9.8 || f.Vulns[0].Text != "OpenSSL." || f.Kind != KindPackage {
		t.Errorf("%+v", f)
	}
	if len(r[2].Notes) != 1 || len(r[3].Notes) != 1 {
		t.Error(r[2].Notes, r[3].Notes)
	}
}

func TestCheckDevice(t *testing.T) {
	d := testDB(t)
	r := check(t, d, Machine{Device: &Device{Vendor: 9, Maker: "Cisco", Model: "WS-C2960X", Descr: "Cisco IOS Software, C2960X Software, Version 15.2(4)E6, RELEASE SOFTWARE (fc4)"}},
		Machine{Device: &Device{Vendor: 9, Maker: "Cisco", Model: "MS120-8", Descr: "Meraki MS120-8 Cloud Managed Switch"}})
	same2(t, ids(r[0]), "Cisco IOS CVE-2026-0007 ")
	if len(r[1].Findings) != 0 || len(r[1].Notes) != 1 {
		t.Errorf("%+v", r[1])
	}
}

// What changed later counts more than the file of the year.
func TestMerge(t *testing.T) {
	d := testDB(t)
	zip := win("10.0.26100.9999", proto.Software{Name: "7-Zip", Version: "24.07"})
	at := time.Now()
	if _, err := d.Merge(strings.NewReader(strings.NewReplacer("24.09", "24.05", "2026-03-02", "2026-04-02").Replace(nvdFile)), at); err != nil {
		t.Fatal(err)
	}
	same2(t, ids(check(t, d, zip)[0]))
	if _, err := d.Merge(strings.NewReader(`{"vulnerabilities":[{"cve":{"id":"CVE-2026-0001","vulnStatus":"Analyzed","published":"2026-01-02T10:00:00.000","lastModified":"2026-05-02T10:00:00.000","configurations":[{"nodes":[{"cpeMatch":[{"vulnerable":true,"criteria":"cpe:2.3:a:7-zip:7-zip:*:*:*:*:*:*:*:*","versionEndExcluding":"24.08"}]}]}]}}]}`), at); err != nil {
		t.Fatal(err)
	}
	same2(t, ids(check(t, d, zip)[0]), "7-Zip CVE-2026-0001 24.08")
	if i := d.Info()[FileChanges]; i.Count != 9 || i.Date.Month() != 5 {
		t.Errorf("%+v", i)
	}
	// A download that broke off changes nothing.
	if err := d.PutYear(2026, strings.NewReader(nvdFile[:len(nvdFile)/2]), at, ""); err == nil {
		t.Error("half a file was taken")
	}
	if i := d.Info()[FileYear(2026)]; i.Count != 9 || i.Tag != "x" {
		t.Errorf("%+v", i)
	}
}

func TestRemote(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), 1<<19) // 8 MB
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"one"`)
		http.ServeContent(w, r, "all.zip", time.Time{}, bytes.NewReader(data))
	}))
	defer h.Close()
	r, err := OpenRemote(context.Background(), h.Client(), h.URL)
	if err != nil || r.Size != int64(len(data)) || r.Tag != `"one"` {
		t.Fatal(r, err)
	}
	b := make([]byte, 100)
	if _, err := r.ReadAt(b, partSize-50); err != nil || !bytes.Equal(b, data[partSize-50:partSize+50]) {
		t.Error(err, string(b))
	}
	if n, err := r.ReadAt(b, r.Size-10); n != 10 || err == nil {
		t.Error(n, err)
	}
}

func TestLives(t *testing.T) {
	l, skipped, err := ReadLives("Cisco Meraki", "Product\tEnd-of-Sale Announcement\tEnd-of-Sale Date\tEnd-of-Support Date\nMR33\tJan 14, 2021\tJul 14, 2021\tJul 21, 2026\nMS120-8, MS120-8LP\tMar 28, 2024\tMar 28, 2025\tMar 28, 2030\nMX65,\"July 26, 2026\"\n")
	if err != nil || len(l) != 4 || len(skipped) != 1 {
		t.Fatal(l, skipped, err)
	}
	if x := FindLife(l, "Cisco", "MS120-8LP-HW"); x == nil || x.Sale != "2025-03-28" || x.Support != "2030-03-28" {
		t.Errorf("%+v", x)
	}
	if x := FindLife(l, "Cisco Meraki", "MX65"); x == nil || x.Support != "2026-07-26" || x.Sale != "" {
		t.Errorf("%+v", x)
	}
	if x := FindLife(l, "Netgear", "MR33"); x != nil {
		t.Errorf("%+v", x)
	}
	l = append(l, Life{Maker: "Cisco", Model: "WS-C2960X-*", Support: "2027-10-31"})
	if x := FindLife(l, "Cisco Systems", "", "WS-C2960X-48TS-L"); x == nil || x.Support != "2027-10-31" {
		t.Errorf("%+v", x)
	}
}

func TestCisco(t *testing.T) {
	var asked string
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			if r.FormValue("client_secret") != "s" {
				w.WriteHeader(401)
				return
			}
			w.Write([]byte(`{"access_token":"T"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer T" {
			t.Error("no token")
		}
		asked = r.URL.Path
		w.Write([]byte(`{"PaginationResponseRecord":{"PageIndex":1,"LastIndex":1},"EOXRecord":[
			{"EOLProductID":"WS-C2960X-48TS-L","EndOfSaleDate":{"value":"2022-10-31"},"EndOfSecurityVulSupportDate":{"value":"2027-10-31"},"LastDateOfSupport":{"value":"2027-10-31"},"EOXMigrationDetails":{"MigrationProductId":"C9200L-48T-4G-E"}},
			{"EOLProductID":"","EndOfSaleDate":{"value":""},"EOXInputValue":"C9300-48P"}]}`))
	}))
	defer h.Close()
	c := &Cisco{ID: "i", Secret: "s", Client: h.Client(), TokenURL: h.URL + "/token", BaseURL: h.URL}
	l, err := c.Lives(context.Background(), []string{"WS-C2960X-48TS-L", "C9300-48P"})
	if err != nil || len(l) != 1 || l[0].Last() != "2027-10-31" || !strings.Contains(l[0].Note, "C9200L") || asked != "/supporttools/eox/rest/5/EOXByProductID/1/WS-C2960X-48TS-L,C9300-48P" {
		t.Error(l, err, asked)
	}
	c.Secret = "wrong"
	if _, err := c.Lives(context.Background(), []string{"X"}); err == nil {
		t.Error("the wrong secret was taken")
	}
}

func TestLoad(t *testing.T) {
	a, b := testDB(t), &DB{Dir: t.TempDir()}
	var f bytes.Buffer
	if err := a.Export(&f); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	load := func(name string, data []byte) (string, error) {
		return b.Load(name, bytes.NewReader(data), int64(len(data)), now, nil)
	}
	if what, err := load("data.zip", f.Bytes()); err != nil {
		t.Fatal(what, err)
	}
	zip := win("10.0.26100.9999", proto.Software{Name: "7-Zip", Version: "24.07"})
	same2(t, ids(check(t, b, zip)[0]), ids(check(t, a, zip)[0])...)
	if x, y := a.Info(), b.Info(); len(x) != len(y) || y[FileYear(2026)].Count != x[FileYear(2026)].Count || y[FileYear(2026)].Tag != "" {
		t.Errorf("%+v\n%+v", x, y)
	}
	// The name of a year's file says which one it is.
	feed := []byte(strings.Replace(nvdFile, "{", `{"format":"NVD_CVE",`, 1))
	if what, err := load("nvdcve-2.0-2025.json", feed); err != nil || what != "The flaws of 2025" || b.Info()[FileYear(2025)].Count != 9 {
		t.Error(what, err)
	}
	if what, err := load("nvdcve-2.0-modified.json", feed); err != nil || b.Info()[FileChanges].Count != 9 {
		t.Error(what, err)
	}
	if _, err := load("cves.json", feed); err == nil {
		t.Error("a file without a year was taken")
	}
	for _, s := range []string{"", "MZ and more", "PK\x03\x04", `{"a":1}`} {
		if _, err := load("x", []byte(s)); err == nil {
			t.Errorf("%q was taken", s)
		}
	}
}
