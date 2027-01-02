package server

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func modelList(l ...PrinterModel) []byte {
	b := []byte("Content-Type: application/ipp\n\n\x01\x01\x00\x00\x00\x00\x00\x01")
	put := func(tag byte, name, v string) {
		b = append(b, tag)
		b = append(binary.BigEndian.AppendUint16(b, uint16(len(name))), name...)
		b = append(binary.BigEndian.AppendUint16(b, uint16(len(v))), v...)
	}
	b = append(b, 1)
	put(0x47, "attributes-charset", "utf-8")
	for _, m := range l {
		b = append(b, 4)
		put(0x42, "ppd-name", m.ID)
		put(0x41, "ppd-make-and-model", m.Name)
		put(0x41, "ppd-product", "(a)")
		put(0x41, "", "(b)")
		put(0x41, "ppd-device-id", m.device)
	}
	return append(b, 3)
}

func TestPrinterModels(t *testing.T) {
	const z = "foo2zjs:0/ppd/foo2zjs/HP-LaserJet_Pro_P1102"
	l := parseModels(modelList(
		PrinterModel{z + ".ppd", "HP LaserJet Pro P1102 Foomatic/foo2zjs-z2 (recommended)", "MFG:Hewlett-Packard;MDL:HP LaserJet Professional P1102;"},
		PrinterModel{"drv:///hpcups.drv/x.ppd", "HP LaserJet Professional P1102w, hpcups 3.22.10, requires proprietary plugin", "MDL:HP LaserJet Professional P1102w;"},
		PrinterModel{z + "w.ppd", "HP LaserJet Pro P1102w Foomatic/foo2zjs-z2 (recommended)", "MFG:Hewlett-Packard;MDL:HP LaserJet Professional P1102w;"},
		PrinterModel{"drv:///brlaser.drv/brl2300.ppd", "Brother HL-L2300D series, using brlaser v6", ""},
		PrinterModel{"../../etc/passwd", "x", ""}))
	if len(l) != 4 || l[0].Name[:7] != "Brother" {
		t.Fatalf("%+v", l)
	}
	if m := suggestModels(l, "HP, Inc LaserJet Professional P1102w"); len(m) != 2 || m[0].ID != z+"w.ppd" {
		t.Errorf("%+v", m)
	}
	if m := suggestModels(l, "Brother HL-L2300D series"); len(m) != 1 {
		t.Errorf("%+v", m)
	}
	if m := suggestModels(l, "Printing Support"); len(m) != 0 {
		t.Errorf("%+v", m)
	}
	if b := modelList(l...); len(parseModels(b[:len(b)-30])) > len(l) {
		t.Error("cut off")
	}
}

func TestReportPrinter(t *testing.T) {
	good := ReportPrinter{Name: " Office  printer ", Via: PrintIPP, Host: "10.77.0.9", Model: "drv:///sample.drv/laserjet.ppd", Paper: "Letter"}
	if err := good.validate(); err != nil || good.Name != "Office printer" || good.Port != 631 || good.Model != "" {
		t.Errorf("%+v %v", good, err)
	}
	for name, f := range map[string]func(*ReportPrinter){
		"no model":    func(p *ReportPrinter) { p.Via = PrintRaw; p.Port = 0 },
		"option":      func(p *ReportPrinter) { p.Via = PrintRaw; p.Model = "-x.ppd" },
		"path":        func(p *ReportPrinter) { p.Via = PrintRaw; p.Model = "lsb/../../x.ppd" },
		"host":        func(p *ReportPrinter) { p.Host = "a/b" },
		"paper":       func(p *ReportPrinter) { p.Paper = "Letter;x" },
		"usb no name": func(p *ReportPrinter) { p.USB = &proto.USBRef{Kind: "03f0:002a"} },
	} {
		p := good
		if f(&p); p.validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPaperJobs(t *testing.T) {
	s, _ := testServer(t)
	p := &ReportPrinter{ID: "q00000001", Name: "Laser", Via: PrintRaw, Host: "10.77.0.9", Port: 9100, Model: "a.ppd", Paper: "Letter"}
	s.store.Update(func(st *State) error {
		st.ReportPrinters, st.Paper = []*ReportPrinter{p}, &PaperRules{Printer: p.ID, Events: []string{AlertBackup}}
		return nil
	})
	m := &s.paper
	off, broken := true, 0
	var printed []*Document
	m.ready = func(*ReportPrinter) error {
		if off {
			return errors.New("the printer does not answer")
		}
		return nil
	}
	m.convert = func(_ context.Context, _ *ReportPrinter, d *Document, _ string) (string, error) {
		printed = append(printed, d)
		return "x", nil
	}
	m.send = func(context.Context, *ReportPrinter, string, string) error {
		if broken > 0 {
			broken--
			return errors.New("the connection was lost")
		}
		return nil
	}
	job := func(title string) PaperJob {
		for _, j := range s.paperView(s.store.Get()).Jobs {
			if j.Title == title {
				return j
			}
		}
		return PaperJob{}
	}
	now := time.Now()
	round := func() { // one look, and wait until nothing is printing
		now = now.Add(time.Hour)
		s.startPaper(t.Context(), now)
		for range 200 {
			m.mu.Lock()
			n := len(m.stop)
			m.mu.Unlock()
			if n == 0 {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("still printing")
	}
	if _, err := s.printDoc(t.Context(), p.ID, testPage(p)); err != nil {
		t.Fatal(err)
	}
	s.alert(AlertBackup, "", 0, "Backup failed", "password: hunter2hunter2")
	s.alert(AlertBackup, "", 0, "Backup failed again", "x")
	s.alert(AlertVirus, "", 0, "not wanted", "x")
	round()
	if j := job("Test page, Laser"); j.State != proto.JobWaiting || j.Error == "" || len(printed) != 0 {
		t.Errorf("%+v", j)
	}
	// What waits is still there after a restart.
	m.jobs = nil
	convert, send, ready := m.convert, m.send, m.ready
	s.initPaper()
	m.convert, m.send, m.ready = convert, send, ready
	off, broken = false, 1
	round()
	if j := job("Test page, Laser"); j.State != proto.JobWaiting || j.Tries != 1 {
		t.Errorf("%+v", j)
	}
	round()
	round()
	if a, b := job("Test page, Laser"), job("Events"); a.State != proto.JobPassed || b.State != proto.JobPassed || a.Doc != nil {
		t.Errorf("%+v %+v", a, b)
	}
	d := printed[len(printed)-1]
	if len(d.Sections) != 2 || strings.Contains(d.Sections[0].Text, "hunter2") {
		t.Errorf("%+v", d)
	}
	broken = 10
	s.printDoc(t.Context(), p.ID, &Document{Title: "Lost"})
	for range paperTries {
		round()
	}
	if j := job("Lost"); j.State != proto.JobFailed {
		t.Errorf("%+v", j)
	}
}

func TestSummaryDue(t *testing.T) {
	s, _ := testServer(t)
	p := &ReportPrinter{ID: "q00000001", Name: "Laser", Via: PrintIPP, Host: "10.77.0.9", Port: 631, Paper: "Letter"}
	now := time.Now()
	s.store.Update(func(st *State) error {
		st.ReportPrinters, st.Paper = []*ReportPrinter{p}, &PaperRules{Printer: p.ID, Summary: &When{Every: "day", At: "06:00"}, Next: now.Add(time.Hour)}
		return nil
	})
	s.summaryDue(now)
	if len(s.paper.jobs) != 0 {
		t.Error("too early")
	}
	s.summaryDue(now.Add(2 * time.Hour))
	s.summaryDue(now.Add(2 * time.Hour))
	if len(s.paper.jobs) != 1 || s.paper.jobs[0].Title != "Summary" {
		t.Errorf("%+v", s.paper.jobs)
	}
}

// Reports must not contain secrets, and what a machine calls itself is only text.
func TestReports(t *testing.T) {
	s, _ := testServer(t)
	s.store.Update(func(st *State) error {
		st.Clients = []*Client{{ID: 100, Name: "a", Token: "SECRETtoken", Inventory: &proto.Inventory{Product: "<script>x</script>", WindowsKey: "SECRETwin", Disks: []proto.Disk{{Name: "sda", Path: "/dev/sda"}}},
			Shares: []*Share{{Share: proto.Share{Password: "SECRETshare"}}}, Test: &JobRecord{JobStatus: proto.JobStatus{State: proto.JobPassed, Tests: []proto.TestResult{{Name: "CPU", State: proto.JobPassed}}}}, Health: &HealthRecord{}}}
		st.BitLocker = []*BitLockerKey{{Key: "SECRETkey"}}
		return nil
	})
	for _, k := range []string{ReportHardware, ReportHealth, ReportTests, ReportVirus, ReportBackups, ReportNetwork, ReportSummary, ReportVulns} {
		d, err := s.report(k, 100)
		if err != nil {
			t.Errorf("%s: %v", k, err)
			continue
		}
		b, err := d.html(s.store.Get(), "Letter")
		if err != nil || strings.Contains(string(b), "SECRET") || strings.Contains(string(b), "<script") || strings.Contains(string(b), "ZgotmplZ") {
			t.Errorf("%s: %v %s", k, err, b)
		}
		if n := d.fileName(s.store.Get()); !strings.HasSuffix(n, ".pdf") || strings.ContainsAny(n, " \"/") {
			t.Error(n)
		}
	}
	if _, err := s.report("nonsense", 0); err == nil {
		t.Error("nonsense")
	}
}
