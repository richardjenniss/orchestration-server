package server

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

const sha = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func testLVFS(t *testing.T) *lvfs {
	t.Helper()
	release := func(v, urgency, extra string) string {
		return `<release id="1" version="` + v + `" timestamp="1767225600" urgency="` + urgency + `"><location>` + v + `.cab</location><checksum type="sha256" filename="x" target="content">` + strings.Repeat("f", 64) + `</checksum>` + extra +
			`<artifacts><artifact type="binary"><location>https://fwupd.org/downloads/` + v + `.cab</location><filename>` + v + `.cab</filename><checksum type="sha1">aa</checksum><checksum type="sha256">` + sha + `</checksum><size type="installed">9</size><size type="download">2048</size></artifact></artifacts></release>`
	}
	m, err := readLVFS(strings.NewReader(`<?xml version="1.0"?><components origin="lvfs" version="0.9">
<component type="firmware"><id>a</id><name>BIOS</name><provides><firmware type="flashed">AAAA</firmware></provides><requires><firmware compare="ge" version="1.5"/><firmware compare="eq" version="DMI:x">vendor-id</firmware></requires><releases>` +
		release("1.2.0", "low", "") + release("1.10.0", "critical", `<issues><issue type="cve">CVE-2026-1</issue></issues><description><p>Fixes   a hole.</p></description>`) + `</releases></component>
<component type="firmware"><provides><firmware type="flashed">bbbb</firmware></provides><requires><hardware>h1|h2</hardware></requires><releases>` + release("16908290", "high", "") + `</releases></component>
<component type="firmware"><branch>coreboot</branch><provides><firmware type="flashed">aaaa</firmware></provides><releases>` + release("9", "high", "") + `</releases></component>
</components>`))
	if err != nil {
		t.Fatal(err)
	}
	return &lvfs{parts: m, date: time.Now(), tried: time.Now()}
}

func TestFixes(t *testing.T) {
	l := testLVFS(t)
	h := &proto.Health{HWIDs: []string{"h2"}, Devices: []proto.FirmwarePart{
		{ID: "1", Name: "System Firmware", GUIDs: []string{"aaaa"}, Version: "1.9.0", Updatable: true},
		{ID: "2", Name: "Dock", GUIDs: []string{"bbbb"}, Version: "1.2.0.1", Raw: 0x01020001, Format: "quad"},
	}}
	f := l.fixes(h)
	if len(f) != 2 || f[0].Version != "1.10.0" || f[0].SHA256 != sha || f[0].Size != 2048 || f[0].Summary != "Fixes a hole." || !slices.Equal(f[0].Issues, []string{"CVE-2026-1"}) || !f[0].Install || f[0].Released != "2026-01-01" || f[1].Version != "1.2.0.2" || f[1].Install {
		t.Fatalf("%+v", f)
	}
	if x := judge(&HealthRecord{Health: *h}, f, time.Now()); healthLevel(x) != levelBad || !strings.Contains(x[0].Text, "CVE-2026-1") {
		t.Errorf("%+v", x)
	}
	h.HWIDs, h.Devices[0].Version = nil, "1.10.0"
	if f := l.fixes(h); len(f) != 0 {
		t.Errorf("offered %+v", f)
	}
	h.Devices[0].Version = "1.4.0" // needs 1.5 first
	if f := l.fixes(h); len(f) != 0 {
		t.Errorf("offered %+v", f)
	}
	for _, x := range []struct {
		a, b string
		want int
	}{{"1.10", "1.9", 1}, {"1.2", "1.2.1", -1}, {"010", "9", 1}, {"0x20", "0x1f", 1}, {"1.2-3", "1.2.3", 0}, {"N2HET75W", "N2HET74W", 1}} {
		if got := compareVersions(x.a, x.b); got != x.want {
			t.Errorf("%s %s: %d", x.a, x.b, got)
		}
	}
}

func TestJudge(t *testing.T) {
	now := time.Now()
	good := &HealthRecord{Health: proto.Health{Security: []proto.SecurityFact{
		{ID: "Spi.Bioswe", Result: "not-enabled", Want: "not-enabled", Flags: []string{"success"}}, {ID: "Uefi.SecureBoot", Result: "not-enabled"},
		{ID: "Spi.Ble", Result: ""}, {ID: "Mei.Version", Result: "x", Flags: []string{"missing-data"}}, {ID: "Kernel.Tainted", Result: "tainted"}},
		Drives: []proto.DriveHealth{{Path: "a", Temp: 40}}}}
	if l := judge(good, nil, now); healthLevel(l) != "good" || len(l) != 1 {
		t.Errorf("%+v", l)
	}
	for want, h := range map[string]proto.Health{
		"drive:a": {Drives: []proto.DriveHealth{{Path: "a", Failed: "the drive is failing"}}}, "memory": {Uncorrected: 1},
		"fw:Uefi.Pk": {Security: []proto.SecurityFact{{ID: "Uefi.Pk", Result: "not-valid"}}}} {
		if l := judge(&HealthRecord{Health: h}, nil, now); len(l) != 1 || l[0].Level != levelBad || l[0].ID != want {
			t.Errorf("%s: %+v", want, l)
		}
	}
}

func TestHealthCheck(t *testing.T) {
	old := healthDelay
	healthDelay = 0
	t.Cleanup(func() { healthDelay = old })
	s, url, _, _ := schedServer(t)
	pc := connectClient(t, s, url, false, false)
	ask := func() (q proto.HealthRequest) {
		t.Helper()
		for {
			var m proto.Message
			if err := wsjson.Read(t.Context(), pc.ws, &m); err != nil {
				t.Fatal(err)
			}
			if m.Name != proto.CmdHealth {
				continue
			}
			json.Unmarshal(m.Data, &q)
			b, _ := json.Marshal(pcHealth)
			wsjson.Write(t.Context(), pc.ws, proto.Message{Type: proto.MsgResult, ID: m.ID, Data: b})
			return
		}
	}
	rec := func() *HealthRecord { return s.store.Get().client(100).Health }
	// Never checked, so this is a full check.
	if ask().Quick {
		t.Error("only a quick check")
	}
	until(t, "not saved", func() bool { return rec() != nil && s.checking.by(100) == "" && len(rec().Seen) == 1 })
	if r := rec(); r.Changed != "" || r.Full.IsZero() || r.Seen[0] != "drive:a" {
		t.Errorf("%+v", r)
	}
	h := s.localOnly(s.api())
	check := func() {
		t.Helper()
		if w := do(t, h, "POST", "/api/health/100/check", `{}`); w.Code != 200 {
			t.Fatal(w.Body)
		}
	}
	// A new BIOS that nobody installed from here is reported, until the next check.
	at := rec().Full
	pcHealth.BIOS = "X 2"
	check()
	ask()
	until(t, "no change", func() bool { return rec().Full.After(at) && s.checking.by(100) == "" })
	if x := rec().Changed; !strings.Contains(x, "X 1") || !strings.Contains(x, "X 2") {
		t.Error(x)
	}
	at = rec().Full
	check()
	ask()
	until(t, "not again", func() bool { return rec().Full.After(at) && s.checking.by(100) == "" })
	if rec().Changed != "" {
		t.Error(rec().Changed)
	}
	// After an installation from here, a new version is no surprise.
	s.checkAgain(100, true)
	at = rec().Full
	pcHealth.BIOS = "X 3"
	check()
	ask()
	until(t, "not again", func() bool { return rec().Full.After(at) && s.checking.by(100) == "" })
	if r := rec(); r.Changed != "" || r.Again || r.Updated {
		t.Errorf("%+v", r)
	}
	// What the list doesn't offer can't be installed.
	if w := do(t, h, "POST", "/api/health/100/install", `{"device":"x","sha256":"`+sha+`"}`); w.Code == 200 {
		t.Error("installed something unknown")
	}
	if n := s.notices(s.store.Get()); len(n) == 0 || n[len(n)-1].Level != NoticeBad {
		t.Errorf("%+v", n)
	}
}

var pcHealth = proto.Health{BIOS: "X 1", Board: "B", Drives: []proto.DriveHealth{{Path: "a", Name: "sda", Known: true, Failed: "the drive is failing"}}}

func TestHealthMail(t *testing.T) {
	s, _ := testServer(t)
	h := &proto.Health{Uncorrected: 1}
	s.saveHealth(0, h, false)
	r := s.store.Get().HostHealth
	if len(r.Seen) != 1 || len(r.Mailed) != 0 {
		t.Fatalf("%+v", r)
	}
	// Once email is set up, the open problem is mailed, and only once.
	s.store.Update(func(st *State) error {
		st.Mail = &MailSettings{Server: "127.0.0.1", Port: 1, Security: MailPlain, From: "a@b", To: []string{"a@b"}, Events: []string{AlertFirmware}}
		return nil
	})
	s.reportHealth(0)
	if r := s.store.Get().HostHealth; len(r.Seen) != 1 || !slices.Equal(r.Mailed, []string{"memory"}) {
		t.Fatalf("%+v", r)
	}
}
