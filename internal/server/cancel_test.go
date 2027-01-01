package server

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/winagent"
)

func cancelAt(t *testing.T, s *Server, stage string) (int, *Client) {
	t.Helper()
	w := do(t, s.localOnly(s.api()), "DELETE", "/api/clients/100/deploy?stage="+stage, "")
	return w.Code, s.store.Get().client(100)
}

// The boot setting follows a Windows installation by itself, until the PC runs
// Windows from its own drive. Canceling takes it back where that is needed.
func TestWindowsBootSettingAndCancel(t *testing.T) {
	for _, usual := range []string{OrchHypervisor, OrchNone, "drive:/dev/sda"} {
		for _, stop := range []string{DeployWaiting, "paused", DeployInstalling, DeployStarting, DeployReady} {
			t.Run(usual+" "+stop, func(t *testing.T) {
				s := windowsServer(t)
				api, plain := s.localOnly(s.api()), s.plainHandler()
				old := &WinPC{Token: strings.Repeat("a", 32), Hostname: "old"}
				s.store.Update(func(st *State) error { c := st.client(100); c.Orchestration, c.Windows = usual, old; return nil })
				if w := do(t, api, "POST", "/api/clients/100/windows", `{"answer":"`+s.store.Get().Answers[0].ID+`","disk":"/dev/sda"}`); w.Code != 200 {
					t.Fatal(w.Body)
				}
				if b := do(t, api, "GET", "/api/state", "").Body.String(); strings.Contains(b, old.Token) {
					t.Error("the state shows the key of the old Windows")
				}
				d := s.store.Get().client(100).Deploy
				installer := func() {
					t.Helper()
					if b := bootFile(s); !strings.Contains(b, "orch.mode=hypervisor") || strings.Contains(b, "/start/") || strings.Contains(b, "sanboot") {
						t.Errorf("the client would not get to Setup:\n%s", b)
					}
				}
				canceled := func(seen string, erased bool, boots string) *Client {
					t.Helper()
					if code, _ := cancelAt(t, s, DeployFinishing); code != 409 {
						t.Error("canceled at a stage that was not confirmed")
					}
					code, c := cancelAt(t, s, seen)
					if code != 200 || c.Deploy.Stage != DeployCanceled || c.Deploy.At != seen || c.Deploy.Erased != erased || c.Orchestration != boots {
						t.Errorf("%d %+v boots %s", code, c.Deploy, c.Orchestration)
					}
					if code, _ := cancelAt(t, s, ""); code != 409 {
						t.Error("canceled twice")
					}
					// What still comes in from that installation changes nothing.
					s.installReport(100, &proto.InstallStatus{ID: d.ID, State: proto.InstallDone})
					do(t, plain, "POST", "/windows/"+d.Token+"/ready", "")
					if x := s.store.Get().client(100); x.Deploy.Stage != DeployCanceled || x.Orchestration != boots {
						t.Errorf("a late report changed it: %+v", x.Deploy)
					}
					if w := do(t, api, "POST", "/api/clients/100/windows", `{"answer":"`+s.store.Get().Answers[0].ID+`","disk":"/dev/sda"}`); w.Code != 200 {
						t.Error("no new installation possible:", w.Body)
					}
					return c
				}
				boots := usual
				if usual != OrchNone {
					boots = OrchHypervisor // the drive is empty
				}
				installer()
				if stop == DeployWaiting {
					if c := canceled(DeployWaiting, false, usual); c.Windows == nil || c.Windows.Token != old.Token {
						t.Error("the old Windows is unknown now")
					}
					return
				}
				s.updateDeploy(100, d.ID, func(_ *Client, d *Deploy) error { d.stage(DeployInstalling); d.Paused = stop == "paused"; return nil })
				installer()
				if stop == "paused" {
					if c := canceled(DeployInstalling, false, usual); c.Windows == nil || c.Windows.Token != old.Token {
						t.Error("the old Windows is unknown now")
					}
					return
				}
				if stop == DeployInstalling {
					canceled(DeployInstalling, true, boots)
					return
				}
				s.installReport(100, &proto.InstallStatus{ID: d.ID, State: proto.InstallDone, ESP: "0a1b2c3d-0000-1111-2222-0123456789ab"})
				c := s.store.Get().client(100)
				if b := bootFile(s); c.Orchestration != "drive:/dev/sda" || c.Deploy.Before != nil || !strings.Contains(b, "/start/"+c.Token+"/every") || !strings.Contains(b, "sanboot") {
					t.Errorf("the client would not go on with Windows: %s\n%s", c.Orchestration, b)
				}
				if stop == DeployStarting {
					canceled(DeployStarting, true, OrchHypervisor)
					return
				}
				// Windows restarts a few times, always from the drive, and that stays.
				for range 3 {
					if w := do(t, plain, "GET", "/start/"+c.Token+"/every", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "sanboot") {
						t.Error(w.Code, w.Body)
					}
				}
				do(t, plain, "POST", "/windows/"+d.Token+"/ready", "")
				if c := s.store.Get().client(100); c.Deploy.Stage != DeployReady || c.Orchestration != "drive:/dev/sda" {
					t.Errorf("%+v", c.Deploy)
				}
				if code, _ := cancelAt(t, s, ""); code != 409 {
					t.Error("a finished installation was canceled")
				}
			})
		}
	}
}

func TestLinuxBootSettingAndCancel(t *testing.T) {
	for _, stop := range []string{DeployWaiting, DeployInstalling, DeployStarting, DeployReady} {
		t.Run(stop, func(t *testing.T) {
			s := linuxServer(t)
			api, plain, web := s.localOnly(s.api()), s.plainHandler(), s.webHandler()
			s.store.Update(func(st *State) error { st.client(100).Orchestration = "drive:/dev/sda"; return nil })
			if w := do(t, api, "POST", "/api/clients/100/linux", linuxBody(nil)); w.Code != 200 {
				t.Fatal(w.Body)
			}
			d := s.store.Get().client(100).Deploy
			at := "/linux/" + d.Token
			report := func(r proto.LinuxReport) int {
				b, _ := json.Marshal(r)
				return do(t, web, "POST", "/linux/report", string(b), "Authorization", "Bearer "+d.Token).Code
			}
			check := func(erased bool, boots string) {
				t.Helper()
				code, c := cancelAt(t, s, stop)
				if code != 200 || c.Deploy.Stage != DeployCanceled || c.Deploy.Erased != erased || c.Orchestration != boots || c.Deploy.Linux.PasswordHash != "" || c.Deploy.Linux.GrubPassword != "" {
					t.Errorf("%d %+v boots %s", code, c.Deploy, c.Orchestration)
				}
				if strings.Contains(bootFile(s), at) || do(t, plain, "GET", at+"/boot", "").Code == 200 || do(t, plain, "GET", at+"/answers.cpio", "").Code != 404 {
					t.Error("the client still gets the installer")
				}
				if report(proto.LinuxReport{State: proto.InstallRunning}) != 410 || report(proto.LinuxReport{State: proto.InstallDone}) != 410 {
					t.Error("the installer is not told to stop")
				}
				if s.store.Get().client(100).Deploy.Stage != DeployCanceled {
					t.Error("a late report changed it")
				}
			}
			if stop == DeployWaiting {
				check(false, "drive:/dev/sda")
				return
			}
			do(t, plain, "GET", at+"/boot", "")
			if !strings.Contains(bootFile(s), at+"/boot") {
				t.Error("the boot file changed too early")
			}
			if stop == DeployInstalling {
				check(true, OrchHypervisor)
				return
			}
			report(proto.LinuxReport{State: proto.InstallDone, Disk: &proto.Disk{Table: "gpt", TableID: "ABCDEF12-0000-0000-0000-000000000001", BIOSBoot: true}})
			c := s.store.Get().client(100)
			if b := bootFile(s); c.Orchestration != "drive:/dev/sda" || strings.Contains(b, at) || !strings.Contains(b, "sanboot --no-describe --uuid abcdef12-") {
				t.Errorf("the client would not start the new Linux: %s\n%s", c.Orchestration, b)
			}
			if stop == DeployStarting {
				check(true, OrchHypervisor)
			}
		})
	}
}

// While the updates and programs are installed, the step that runs is finished
// and the others are left out.
func TestCancelWhileFinishing(t *testing.T) {
	s, hs := linuxServer(t), (*httptest.Server)(nil)
	hs = httptest.NewServer(s.webHandler())
	defer hs.Close()
	api := s.localOnly(s.api())
	if w := do(t, api, "POST", "/api/clients/100/linux", linuxBody(map[string]any{"updates": true, "packages": []string{"htop", " Curl ", "htop"}})); w.Code != 200 {
		t.Fatal(w.Body)
	}
	c := s.store.Get().client(100)
	do(t, s.plainHandler(), "GET", "/linux/"+c.Deploy.Token+"/boot", "")
	if err := s.linuxDone(100, c.Deploy, nil); err != nil {
		t.Fatal(err)
	}
	pc := connectPC(t, s, hs.URL, c.Windows.Token, proto.WinHello{Hostname: "deb", OS: "Debian", UUID: uuidA, MACs: []string{macA}, Linux: true})
	pc.status(proto.WinStatus{})
	until(t, "no jobs", func() bool { return len(s.store.Get().client(100).Windows.Jobs) == 2 })
	jobs := s.store.Get().client(100).Windows.Jobs
	if u, p := jobs[0].Job, jobs[1].Job; u.Kind != proto.WinUpdates || p.Kind != proto.WinSoftware || len(p.Packages) != 2 || p.Packages[1].ID != "curl" {
		t.Errorf("%+v %+v", u, p)
	}
	var j proto.WinJob
	pc.command(&j)
	pc.status(proto.WinStatus{Job: &proto.WinJobStatus{ID: j.ID, State: proto.JobRunning}})
	until(t, "not running", func() bool { return s.store.Get().client(100).Windows.Jobs[0].Status.State == proto.JobRunning })
	code, c := cancelAt(t, s, DeployFinishing)
	if code != 200 || c.Orchestration != "drive:/dev/sda" || c.Windows.Jobs[0].Status.State != proto.JobRunning || c.Windows.Jobs[1].Status.State != proto.JobCanceled {
		t.Errorf("%d %+v %+v", code, c.Windows.Jobs[0].Status, c.Windows.Jobs[1].Status)
	}
	pc.status(proto.WinStatus{Job: &proto.WinJobStatus{ID: j.ID, State: proto.JobPassed}})
	until(t, "not finished", func() bool { return s.store.Get().client(100).Windows.Jobs[0].Status.State == proto.JobPassed })
	time.Sleep(50 * time.Millisecond)
	if c := s.store.Get().client(100); c.Deploy.Stage != DeployCanceled || slices.ContainsFunc(c.Windows.Jobs, (*WinRecord).open) {
		t.Errorf("%+v", c.Deploy)
	}
}

func TestLinuxProfiles(t *testing.T) {
	s := linuxServer(t)
	api := s.localOnly(s.api())
	body := func(change map[string]any) string {
		m := map[string]any{"name": "Office", "system": "debian-cis", "user": "sysadm", "password": "Correct-Horse-77", "grubPassword": "Boot-Loader-77x", "agent": true, "fixed": true, "dns": []string{"10.77.0.53"}, "packages": []string{"htop"}}
		for k, v := range change {
			m[k] = v
		}
		b, _ := json.Marshal(m)
		return string(b)
	}
	for _, bad := range []map[string]any{{"name": ""}, {"system": "x"}, {"password": ""}, {"grubPassword": ""}, {"packages": []string{"-y"}}, {"packages": []string{"a b"}}, {"agent": false}, {"dns": []string{"x"}}, {"from": "p00000000"}} {
		if w := do(t, api, "POST", "/api/linux/profiles", body(bad)); w.Code < 400 {
			t.Errorf("%v was accepted", bad)
		}
	}
	save := func(method, path, b string) string {
		t.Helper()
		w := do(t, api, method, "/api/linux/profiles"+path, b)
		var out struct{ ID string }
		if json.Unmarshal(w.Body.Bytes(), &out); w.Code != 200 {
			t.Fatal(w.Body)
		}
		return out.ID
	}
	id := save("POST", "", body(nil))
	if w := do(t, api, "POST", "/api/linux/profiles", body(map[string]any{"name": "office"})); w.Code < 400 {
		t.Error("two profiles with one name")
	}
	// Passwords that are left out stay, in the profile itself and in a copy.
	hash := s.store.Get().linuxProfile(id).PasswordHash
	empty := map[string]any{"password": "", "grubPassword": "", "packages": []string{"vim"}}
	save("PUT", "/"+id, body(empty))
	empty["name"], empty["from"] = "Copy", id
	second := save("POST", "", body(empty))
	for _, x := range []string{id, second} {
		if p := s.store.Get().linuxProfile(x); p.PasswordHash != hash || p.GrubPassword != "Boot-Loader-77x" || p.Packages[0] != "vim" {
			t.Errorf("%+v", p)
		}
	}
	if b := do(t, api, "GET", "/api/state", "").Body.String(); strings.Contains(b, "$6$") || strings.Contains(b, "Boot-Loader") || !strings.Contains(b, `"name":"Copy"`) {
		t.Error("the state shows secrets, or no profiles")
	}
	s.store.Update(func(st *State) error {
		st.Settings.Address, st.Settings.Router, st.Settings.DHCPStart, st.Settings.DHCPEnd = "10.77.0.1/24", "10.77.0.254", "10.77.0.100", "10.77.0.200"
		return nil
	})
	install := func(address string) int {
		b, _ := json.Marshal(map[string]any{"system": "debian-cis", "iso": proto.ISORef{Storage: "s00000001", Path: linuxISO}, "disk": "/dev/sda", "bytes": uint64(1 << 40), "hostname": "deb", "profile": id, "address": address})
		return do(t, api, "POST", "/api/clients/100/linux", string(b)).Code
	}
	for _, bad := range []string{"", "x", "10.78.0.5", "10.77.0.0", "10.77.0.255", "10.77.0.1", "10.77.0.254", "10.77.0.150"} {
		if install(bad) < 400 {
			t.Errorf("the address %q was accepted", bad)
		}
	}
	if c := install("10.77.0.20"); c != 200 {
		t.Fatal(c)
	}
	l := s.store.Get().client(100).Deploy.Linux
	if l.Profile != id || l.Address != "10.77.0.20" || l.PasswordHash != hash || l.User != "sysadm" {
		t.Errorf("%+v", l)
	}
	fakeKea(t, s, func(string, map[string]any) string { return `{"result":0,"arguments":{"leases":[]}}` })
	// Fixed addresses and the ones that DHCP keeps for a machine don't collide.
	keep := func(address string) int {
		return do(t, api, "PUT", "/api/network/reservations/02:00:00:00:00:99", `{"address":"`+address+`"}`).Code
	}
	if keep("10.77.0.20") < 400 || keep("10.77.0.21") != 200 {
		t.Error("DHCP keeps the fixed address of a client for another machine, or refuses a free one")
	}
	do(t, api, "DELETE", "/api/clients/100/deploy", "")
	if install("10.77.0.21") < 400 {
		t.Error("the address is kept for another machine")
	}
	if p := s.store.Get().linuxProfile(id); p.PasswordHash != hash || p.GrubPassword == "" {
		t.Error("canceling emptied the profile")
	}
	if st := s.store.Get(); st.checkLinuxProfiles() != nil {
		t.Error("a backup with these profiles would be refused")
	}
	do(t, api, "DELETE", "/api/linux/profiles/"+id, "")
	if install("10.77.0.20") < 400 {
		t.Error("installed from a removed profile")
	}
}

func TestLinuxPCs(t *testing.T) {
	s := linuxServer(t)
	hs := httptest.NewServer(s.webHandler())
	defer hs.Close()
	api := s.localOnly(s.api())
	// An existing PC sets itself up with the command.
	var cmd struct{ Command string }
	json.Unmarshal(do(t, api, "GET", "/api/linux/agent", "").Body.Bytes(), &cmd)
	_, path, _ := strings.Cut(cmd.Command, "u=http://"+s.store.Get().Settings.IP())
	path, _, _ = strings.Cut(path, ";")
	w := do(t, s.plainHandler(), "GET", path, "")
	if w.Code != 200 || !strings.Contains(cmd.Command, winagent.Hash(w.Body.Bytes())) {
		t.Fatal(w.Code, path, cmd.Command)
	}
	if do(t, s.plainHandler(), "GET", "/linux/agent/"+strings.Repeat("0", 32)+"/orch-linux-agent", "").Code != 404 {
		t.Error("a wrong key was accepted")
	}
	for _, bad := range []string{`{"lists":[{"name":"","packages":["a1"]}]}`, `{"lists":[{"name":"A","packages":[]}]}`, `{"lists":[{"name":"A","packages":["--x"]}]}`, `{"commands":[{"name":"","script":"id"}]}`} {
		if w := do(t, api, "PUT", "/api/linux/software", bad); w.Code < 400 {
			t.Errorf("%s was accepted", bad)
		}
	}
	if w := do(t, api, "PUT", "/api/linux/software", `{"lists":[{"name":"Tools","packages":["htop","vim"]}],"commands":[{"name":"Disk","script":"df -h"}]}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	list := s.store.Get().LinuxSoftware.Lists[0].ID
	s.store.Update(func(st *State) error {
		st.client(100).Windows = &WinPC{Token: strings.Repeat("b", 32), Linux: true}
		return nil
	})
	pc := connectPC(t, s, hs.URL, strings.Repeat("b", 32), proto.WinHello{Hostname: "deb", OS: "Debian", UUID: uuidA, MACs: []string{macA}, Linux: true})
	pc.status(proto.WinStatus{})
	job := func(extra string) int {
		return do(t, api, "POST", "/api/windows/jobs", `{"clients":[100],"linux":true,`+extra+`}`).Code
	}
	for _, bad := range []string{`"kind":"software"`, `"kind":"software","packages":["-o"]`, `"kind":"software","list":"l00000000"`, `"kind":"server"`} {
		if job(bad) < 400 {
			t.Errorf("%s was accepted", bad)
		}
	}
	for i, good := range []string{fmt.Sprintf(`"kind":"software","list":%q`, list), `"kind":"software","packages":["htop"]`, `"kind":"updates","updates":{"restart":"auto"}`} {
		if c := job(good); c != 200 {
			t.Errorf("%s: %d", good, c)
		}
		if n := len(s.store.Get().client(100).Windows.Jobs); n != i+1 {
			t.Error(n, "jobs")
		}
	}
	if j := s.store.Get().client(100).Windows.Jobs[0]; j.Name != "Package list Tools" || len(j.Job.Packages) != 2 {
		t.Errorf("%+v", j)
	}
}

func TestAnswerDrafts(t *testing.T) {
	s := windowsServer(t)
	api := s.localOnly(s.api())
	save := func(method, path, b string) (int, string) {
		w := do(t, api, method, "/api/windows/answers"+path, b)
		var out struct{ ID string }
		json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out.ID
	}
	code, id := save("POST", "", `{"name":"","draft":true,"options":{}}`)
	_, second := save("POST", "", `{"name":"Office","draft":true,"options":{}}`)
	st := s.store.Get()
	if code != 200 || !st.answer(id).Draft || st.answer(id).Name == "" || st.answer(second).Name != "Office (2)" {
		t.Fatal(code, st.answer(id), st.answer(second))
	}
	if w := do(t, api, "POST", "/api/clients/100/windows", `{"answer":"`+id+`","disk":"/dev/sda"}`); w.Code != 400 || !strings.Contains(w.Body.String(), "draft") {
		t.Error("a draft was installed", w.Body)
	}
	if do(t, api, "GET", "/api/windows/answers/"+id+"/autounattend.xml", "").Code != 409 {
		t.Error("a draft was downloaded")
	}
	if c, _ := save("PUT", "/"+id, `{"name":"x","options":{}}`); c < 400 {
		t.Error("an unfinished answer file was accepted")
	}
	if c, _ := save("PUT", "/"+st.Answers[0].ID, `{"name":"x","draft":true,"options":{}}`); c < 400 {
		t.Error("a finished answer file became a draft")
	}
	b, _ := json.Marshal(map[string]any{"name": "Done", "options": st.Answers[0].Options})
	if c, _ := save("PUT", "/"+id, string(b)); c != 200 || s.store.Get().answer(id).Draft {
		t.Error("the draft can't be finished", c)
	}
	if do(t, api, "GET", "/api/state", "").Code != 200 {
		t.Error("no state")
	}
}
