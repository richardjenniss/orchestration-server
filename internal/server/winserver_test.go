package server

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/unattend"
	"github.com/richardjenniss/orchestration-server/internal/winserver"
)

// dcServer has an answer file for a new domain with a DHCP role.
func dcServer(t *testing.T) *Server {
	s := windowsServer(t)
	if err := s.store.Update(func(st *State) error {
		o := unattend.ServerDefaults()
		o.ISO, o.VirtIO, o.AdminPassword = &proto.ISORef{Storage: "s00000001", Path: "server.iso"}, false, "Passw0rd!"
		o.Image = unattend.Image{Index: 4, Name: "Windows Server 2025 Datacenter", Edition: "ServerDatacenterEval", Build: "26100", Arch: "x64", Languages: []string{"en-US"}}
		o.Server = &winserver.Options{Address: "10.77.0.10", AD: &winserver.AD{Mode: "forest", Domain: "ad.example.com", NetBIOS: "EXAMPLE"},
			DHCP: &winserver.DHCP{Address: "192.168.50.1/24", Name: "Lab", Start: "192.168.50.100", End: "192.168.50.200", Hours: 8}}
		c := st.Clients[0]
		c.Inventory.NICs = append(c.Inventory.NICs, proto.NIC{MAC: macA2, Name: "eth1"})
		c.MACs = append(c.MACs, macA2)
		c.first().Config.Firmware, c.first().Config.Disks = "uefi", []proto.VMDisk{{ID: "disk9", Kind: proto.DiskDrive, Bus: "sata", Path: "/dev/sda"}}
		return saveAnswer(st, &Answer{Name: "DC", Options: o})
	}); err != nil {
		t.Fatal(err)
	}
	s.cfg.WinAgent = t.TempDir() + "/a.exe"
	put(t, strings.TrimSuffix(s.cfg.WinAgent, "/a.exe"), map[string]string{"a.exe": "MZ"})
	return s
}

func TestServerDeployment(t *testing.T) {
	s := dcServer(t)
	api := s.localOnly(s.api())
	a := s.store.Get().Answers[1].ID
	post := func(more string) string {
		w := do(t, api, "POST", "/api/clients/100/windows", `{"answer":"`+a+`","vm":{"disk":"disk9"}`+more+`}`)
		if w.Code == 200 {
			return ""
		}
		return w.Body.String()
	}
	const dsrm = `,"secrets":{"dsrm":"Secret-12345"}`
	for more, want := range map[string]string{
		``: "Recovery password", `,"secrets":{"dsrm":"short"}`: "at least 8", dsrm: "adapter for the DHCP",
		dsrm + `,"adapter":"` + macA + `"`:                          "another adapter",
		dsrm + `,"adapter":"` + macA2 + `","address":"10.78.0.1"`:   "must be in the client network",
		dsrm + `,"adapter":"` + macA2 + `","address":"10.77.0.150"`: "hands out",
		dsrm + `,"adapter":"` + macA2 + `","address":"10.77.0.1"`:   "taken",
	} {
		if got := post(more); !strings.Contains(got, want) {
			t.Errorf("%s: %q", more, got)
		}
	}
	if got := post(dsrm + `,"adapter":"` + macA2 + `"`); got != "" {
		t.Fatal(got)
	}
	d := s.store.Get().client(100).Deploy
	if v := do(t, api, "GET", "/api/state", "").Body.String(); strings.Contains(v, "Secret-12345") || strings.Contains(v, "Passw0rd!") {
		t.Error("the state shows a password")
	}
	s.updateDeploy(100, d.ID, func(_ *Client, d *Deploy) error { d.stage(DeployInstalling); return nil })
	s.installReport(100, &proto.InstallStatus{ID: d.ID, State: proto.InstallDone})
	c := s.store.Get().client(100)
	if c.Orchestration != OrchHypervisor || len(c.first().Config.Disks) != 1 || c.first().Config.Disks[0].Path != "/dev/sda" || len(c.first().Config.NICs) != 2 || c.first().Config.NICs[1].Adapter != macA2 || c.first().Config.Disks[0].ID == "" || !c.first().Config.AutoStart {
		t.Errorf("%s %+v", c.Orchestration, c.first().Config)
	}

	_, ts := testServer(t)
	ts.Config.Handler = s.webHandler()
	pc := connectPC(t, s, ts.URL, c.first().Windows.Token, proto.WinHello{Hostname: "DC", UUID: c.first().Config.UUID, MACs: []string{macA}, OS: "Windows Server 2025 Datacenter"})
	pc.status(proto.WinStatus{UptimeSec: 10})
	s.deployReady(100, d.ID)
	for _, step := range []string{"Roles and features", "Domain ad.example.com", "Settings of the roles"} {
		pc.status(proto.WinStatus{UptimeSec: 10})
		var j proto.WinJob
		pc.command(&j)
		var secrets map[string]string
		json.Unmarshal([]byte(j.Secrets), &secrets)
		if j.Script == "" || secrets["dsrm"] != "Secret-12345" || secrets["admin"] != "Passw0rd!" || strings.Contains(j.Script, "Secret-12345") || strings.Contains(j.Script, "Passw0rd!") || j.Restart != proto.RestartAlways {
			t.Fatalf("%s: %+v", step, j)
		}
		if b, _ := json.Marshal(s.store.Get().client(100).first().Windows.Jobs); strings.Contains(string(b), "Secret-12345") {
			t.Error("a saved job has a password")
		}
		pc.status(proto.WinStatus{UptimeSec: 10, Job: &proto.WinJobStatus{ID: j.ID, Kind: j.Kind, State: proto.JobPassed, Output: "x\nInstalled: DHCP,DNS\n"}})
	}
	until(t, "the passwords were kept", func() bool { return s.store.Get().client(100).first().Windows.Setup == nil })
	st := s.store.Get()
	if w := st.client(100).first().Windows; strings.Join(w.Features, " ") != "DHCP DNS" {
		t.Error(w.Features)
	}
	if b, _ := json.Marshal(st.Clients); strings.Contains(string(b), "Secret-12345") || strings.Contains(string(b), "Passw0rd!") {
		t.Error("the client still has a password")
	}
	if _, local, _, _, _ := bindFiles(st); !strings.Contains(local, `zone "ad.example.com" { type forward; forward only; forwarders { 10.77.0.10; }; };`) {
		t.Error(local)
	}

	if w := do(t, api, "POST", "/api/windows/jobs", `{"clients":["100:"],"kind":"command","builtin":"harden"}`); w.Code != 400 || !strings.Contains(w.Body.String(), "Windows Server") {
		t.Error("the hardening for Windows 11 runs on a server", w.Body)
	}
	// More roles for a server that is in a domain already.
	pc.status(proto.WinStatus{UptimeSec: 20, Domain: "ad.example.com"})
	more := `{"options":{"features":[],"ca":{"enterprise":true,"name":"CA","years":10,"keyBits":4096},"ad":{"mode":"present","domain":"ad.example.com","user":"%s"}},"secrets":{"join":"Passw0rd!"}}`
	until(t, "the domain was not seen", func() bool { return s.win.get(sysID{100, ""}).last().Domain != "" })
	if w := do(t, api, "POST", "/api/clients/100/windows/roles?vm=", fmt.Sprintf(more, "")); w.Code != 400 || !strings.Contains(w.Body.String(), "account") {
		t.Error("an authority of a domain without an account", w.Body)
	}
	if w := do(t, api, "POST", "/api/clients/100/windows/roles?vm=", fmt.Sprintf(more, "Administrator")); w.Code != 200 {
		t.Fatal(w.Body)
	}
	x := s.store.Get().client(100).first().Windows.Setup
	if x == nil || x.Options.AD.User != "Administrator@ad.example.com" || x.Secrets["join"] != "Passw0rd!" {
		t.Fatal(x)
	}
	first, rest := x.jobs()
	if len(first) != 1 || len(rest) != 1 || rest[0].Job.Builtin != serverJob+winserver.StepRoles {
		t.Error("the domain is set up again", first, rest)
	}
}

func TestForwardZones(t *testing.T) {
	z := forwardZones([]domainServer{{Domain: "b.lan", Address: "10.0.0.1"}, {Domain: "a.lan", Address: "10.0.0.2"}, {Domain: "b.lan", Address: "10.0.0.3"}})
	if z != "zone \"a.lan\" { type forward; forward only; forwarders { 10.0.0.2; }; };\nzone \"b.lan\" { type forward; forward only; forwarders { 10.0.0.1; 10.0.0.3; }; };\n" {
		t.Error(z)
	}
	if _, err := exec.LookPath("named-checkconf"); err != nil {
		t.Skip("no BIND here")
	}
	p := t.TempDir()
	put(t, p, map[string]string{"c": z})
	if out, err := exec.Command("named-checkconf", p+"/c").CombinedOutput(); err != nil {
		t.Error(string(out))
	}
}
