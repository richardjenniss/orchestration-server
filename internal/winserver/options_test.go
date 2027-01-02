package winserver

import (
	"slices"
	"strings"
	"testing"
)

func full() *Options {
	return &Options{Address: "10.77.0.10", Tools: true,
		AD:     &AD{Mode: "forest", Domain: "ad.test.lan", NetBIOS: "AD"},
		CA:     &CA{Enterprise: true, Name: "Test CA", Years: 10, KeyBits: 4096},
		NPS:    &NPS{Clients: []Radius{{"ap1", "10.77.0.20"}}, Register: true},
		DHCP:   &DHCP{Address: "192.168.50.1/24", Name: "Lab", Start: "192.168.50.100", End: "192.168.50.200", Hours: 8},
		Files:  &Files{Shares: []Share{{Name: "Office", Path: `C:\Shares\Office`}}},
		IIS:    &IIS{Name: "Site", Path: `C:\inetpub\Site`, Port: 8080},
		Print:  &Print{Printers: []Printer{{"Hall", "10.77.0.30"}}},
		HyperV: &HyperV{}, WSUS: &WSUS{Path: `C:\WSUS`, Languages: []string{"en"}, At: "03:00"}, RDS: &RDS{Mode: "user"}}
}

func TestValidate(t *testing.T) {
	if err := full().Validate(); err != nil {
		t.Fatal(err)
	}
	for _, n := range full().All() {
		if !Known(n) {
			t.Errorf("Windows has no feature %q", n)
		}
	}
	for name, change := range map[string]func(*Options){
		"address":     func(o *Options) { o.Address = "10.77.0" },
		"no address":  func(o *Options) { o.Address = "" },
		"domain":      func(o *Options) { o.AD.Domain = `a"; calc` },
		"mode":        func(o *Options) { o.AD.Mode = "x" },
		"ca name":     func(o *Options) { o.CA.Name = "" },
		"radius":      func(o *Options) { o.NPS.Clients[0].Address = "x" },
		"twice":       func(o *Options) { o.NPS.Clients = append(o.NPS.Clients, o.NPS.Clients[0]) },
		"dhcp range":  func(o *Options) { o.DHCP.End = "192.168.51.1" },
		"dhcp order":  func(o *Options) { o.DHCP.End = "192.168.50.2" },
		"share path":  func(o *Options) { o.Files.Shares[0].Path = `..\x` },
		"port":        func(o *Options) { o.IIS.Port = 0 },
		"printer":     func(o *Options) { o.Print.Printers[0].Address = "" },
		"wsus time":   func(o *Options) { o.WSUS.At = "25:00" },
		"rds mode":    func(o *Options) { o.RDS.Mode = "x" },
		"enterprise":  func(o *Options) { o.AD = nil; o.NPS = nil; o.RDS = nil },
		"no feature":  func(o *Options) { o.Features = []string{"Nothing"} },
		"join, no ac": func(o *Options) { o.AD = &AD{Mode: "join", Domain: "ad.test.lan", DNS: "10.77.0.5"} },
	} {
		o := full()
		change(o)
		if o.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestSecrets(t *testing.T) {
	o := full()
	in := map[string]string{"dsrm": "Repair-this1", "radius:ap1": "a long secret", "more": "x"}
	got, err := o.CheckSecrets(in)
	if err != nil || len(got) != 2 {
		t.Fatal(got, err)
	}
	for k, bad := range map[string]string{"dsrm": "onlyletters", "radius:ap1": "short"} {
		old := in[k]
		in[k] = bad
		if _, err := o.CheckSecrets(in); err == nil {
			t.Errorf("%s: %q was accepted", k, bad)
		}
		in[k] = old
	}
	s, err := Script(StepRoles, Context{Options: o, Server: "10.77.0.1", Prefix: 24})
	if err != nil || !strings.Contains(s, "DHCP") || strings.Contains(s, "Repair-this1") {
		t.Error("wrong script", err)
	}
	s, err = Script(StepTemplate, Context{Options: &Options{}, Server: "10.77.0.1", Adapter: "52:54:00:77:00:02", DHCPAddress: "192.168.50.1/24"})
	if err != nil || !strings.Contains(s, "ORCH_DATA") || !strings.Contains(s, "function DHCPAdapter") || !strings.Contains(s, `"dhcpAddress":"192.168.50.1/24"`) {
		t.Error("wrong script for a template", err)
	}
}

func TestLowest(t *testing.T) {
	got := Lowest([]string{"NET-WCF-Services45", "NET-WCF-TCP-PortSharing45", "Web-Server", "Web-Default-Doc", "DNS", "Own"})
	if want := []string{"NET-WCF-TCP-PortSharing45", "Web-Default-Doc", "DNS", "Own"}; !slices.Equal(got, want) {
		t.Errorf("got %v", got)
	}
}
