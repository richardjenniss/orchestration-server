package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// wazuhServer has a finished GLPI and a finished Wazuh, which both run.
func wazuhServer(t *testing.T) (*Server, *fakeHost, string) {
	t.Helper()
	s, h, glpi := serviceServer(t)
	h.token = "token-that-works-only-once-0123456789"
	v := newService(svcWazuh)
	v.Storage, v.Template = "s00000001", "t00000001"
	if err := s.addService(v, "wazuh", "10.77.0.23"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.cfg.StorageDir, "s00000001", "containers", serviceBackups)
	os.MkdirAll(dir, 0o755)
	var l []wazuhPacked
	for _, n := range []string{"wazuh-agent_5.0.0_amd64.deb", "wazuh-agent-5.0.0.msi"} {
		os.WriteFile(filepath.Join(dir, n), []byte(n), 0o644)
		l = append(l, wazuhPacked{strings.HasSuffix(n, "msi"), "5.0.0", "containers/" + serviceBackups + "/" + n, strings.Repeat("a", 64)})
	}
	s.store.Update(func(st *State) error {
		v := st.service(v.ID)
		v.State, v.Version, v.Wazuh.Agents = svcReady, "5.0.0", l
		return nil
	})
	h.on[glpi], h.on[v.ID] = proto.StartCT{}, proto.StartCT{}
	return s, h, v.ID
}

func TestWazuhPasswords(t *testing.T) {
	for p, ok := range map[string]bool{"Abcdefg-2345678": true, "Ab-2": false, "abcdefg-2345678": false, "Abcdefg2345678x": false, "Abcdefg-abcdefgh": false, "Abcdefg-2345 678": false, "Abcdefg-2345ö78": false, "Abcdefg-2345'78": false} {
		if (checkWazuhPassword(p) == nil) != ok {
			t.Errorf("%q: %v", p, !ok)
		}
	}
	for range 200 {
		if p := newAppPassword(svcWazuh); checkWazuhPassword(p) != nil {
			t.Error(p)
		}
	}
	s, _, id := wazuhServer(t)
	if c := caller(t, s)("PUT", "/api/services/"+id+"/password", map[string]string{"which": "app", "password": "No#Good#For#Wazuh#7"}, nil); c == 200 {
		t.Error("a password that Wazuh does not take was accepted")
	}
	if err := s.store.Get().checkServices(); err != nil {
		t.Error(err)
	}
}

func TestWazuhSettles(t *testing.T) {
	s, h, id := wazuhServer(t)
	s.lookAtServices()
	s.idle(t)
	h.mu.Lock()
	all := strings.Join(h.scripts, "\n")
	h.mu.Unlock()
	v := s.store.Get().service(id)
	if !strings.Contains(all, "HEAP='2048'") || !strings.Contains(all, `"ldap":null`) || !strings.Contains(all, "PORTS='443 1517'") || v.Applied["app"] == "" || v.Applied["wazuh"] != "" {
		t.Errorf("Wazuh was not set up: %v", v.Applied)
	}
	// The other service gets the agent, with a key that nobody sees.
	g := s.store.Get().serviceOf(svcGLPI)
	if g.Applied["wazuh"] == "" || !strings.Contains(all, "TOKEN='"+h.token+"'") || !strings.Contains(all, "URL='http://10.77.0.1/wazuh/agent/wazuh-agent_5.0.0_amd64.deb'") {
		t.Errorf("GLPI has no agent: %v", g.Applied)
	}
	b, _ := json.Marshal(s.events.list())
	if strings.Contains(string(b), h.token) {
		t.Error("the key is in the task list")
	}
	h.ran("")
	if s.lookAtServices(); h.ran("") != 0 {
		t.Error("they are changed again and again")
	}
	in := map[string]any{"host": "wazuh", "address": "10.77.0.23", "cores": 4, "memoryMb": 8192, "rights": wazuhRights, "services": false}
	if c := caller(t, s)("PUT", "/api/services/"+id, in, nil); c != 200 {
		t.Fatal(c)
	}
	s.lookAtServices()
	s.idle(t)
	if h.ran("REMOVE='1'") != 1 || s.store.Get().serviceOf(svcGLPI).Applied["wazuh"] != "" {
		t.Error("the agent stays in GLPI")
	}
}

func TestWazuhAgentPackage(t *testing.T) {
	s, h, id := wazuhServer(t)
	s.store.Update(func(st *State) error {
		st.Clients = []*Client{{ID: 100, Name: "win", Windows: &WinPC{Token: strings.Repeat("a", 32)}}, {ID: 101, Name: "deb", Windows: &WinPC{Token: strings.Repeat("b", 32), Linux: true}}}
		st.LinuxSoftware = &LinuxSoftware{Lists: []PackageList{{ID: "l00000002", Name: "Both", Packages: []string{"htop", wazuhLinux}}}}
		return nil
	})
	call := caller(t, s)
	sw := Software{Packages: []proto.WinPackage{{ID: "7zip.7zip"}}, Lists: []PackageList{{ID: "l00000001", Name: "Office", Packages: []string{"7zip.7zip", wazuhWindows}}, {ID: "l00000003", Name: "Only", Packages: []string{wazuhWindows}}}}
	if c := call("PUT", "/api/windows/software", sw, nil); c != 200 {
		t.Fatal(c)
	}
	names := func(id int) (out []string) {
		for _, r := range s.store.Get().client(id).Windows.Jobs {
			out = append(out, r.Name)
		}
		return out
	}
	for _, in := range []map[string]any{{"clients": []int{100}, "kind": "software", "list": "l00000001"}, {"clients": []int{101}, "linux": true, "kind": "software", "list": "l00000002"}} {
		if c := call("POST", "/api/windows/jobs", in, nil); c != 200 {
			t.Fatal(c)
		}
	}
	if a, b := names(100), names(101); !slices.Equal(a, []string{"Package list Office", "Install the Wazuh agent"}) || !slices.Equal(b, []string{"Package list Both", "Install the Wazuh agent"}) {
		t.Errorf("%q %q", a, b)
	}
	if j := s.store.Get().client(100).Windows.Jobs[0].Job; len(j.Packages) != 1 {
		t.Errorf("%+v", j)
	}

	// The key is made for the PC that gets the job. Windows has it in its environment.
	for _, c := range s.store.Get().Clients {
		r := c.Windows.Jobs[1]
		_, task, _ := s.events.of(s.ctx, r.task())
		job := r.Job
		if err := s.wazuhScript(t.Context(), c, c.Windows, &job, task); err != nil {
			t.Fatal(err)
		}
		if c.Windows.Linux != strings.Contains(job.Script, h.token) || c.Windows.Linux == (job.Secrets == h.token) || !strings.Contains(job.Script, "wazuh.orch.internal") {
			t.Errorf("%s: %q %.300s", c.Name, job.Secrets, job.Script)
		}
		if b, _ := json.Marshal(s.store.Get()); strings.Contains(string(b), h.token) {
			t.Error("the key is in the settings")
		}
	}
	if w := do(t, s.plainHandler(), "GET", "/wazuh/agent/wazuh-agent-5.0.0.msi", ""); w.Code != 200 || w.Body.String() != "wazuh-agent-5.0.0.msi" {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if w := do(t, s.plainHandler(), "GET", "/wazuh/agent/x.qcow2", ""); w.Code != 404 {
		t.Error(w.Code)
	}
	r := s.store.Get().client(100).Windows.Jobs[1]
	if s.wazuhWaits(s.store.Get(), r) {
		t.Error("it waits although Wazuh runs")
	}
	delete(h.on, id)
	if !s.wazuhWaits(s.store.Get(), r) {
		t.Error("it does not wait for Wazuh")
	}

	// Without Wazuh the agent is gone from everywhere.
	s.store.Update(func(st *State) error { st.client(100).Windows.Wazuh = "5.0.0"; return nil })
	if c := call("DELETE", "/api/services/"+id+"?agents=1", nil, nil); c != 200 {
		t.Fatal(c)
	}
	s.idle(t)
	st := s.store.Get()
	if l := st.Software.Lists; len(l) != 1 || !slices.Equal(l[0].Packages, []string{"7zip.7zip"}) || !slices.Equal(st.LinuxSoftware.Lists[0].Packages, []string{"htop"}) {
		t.Errorf("%+v %+v", st.Software.Lists, st.LinuxSoftware.Lists)
	}
	if l := names(100); l[len(l)-1] != "Remove the Wazuh agent" || len(names(101)) != 2 {
		t.Errorf("%q", l)
	}
	if _, err := os.Stat(filepath.Join(s.cfg.StorageDir, "s00000001/containers", serviceBackups, "wazuh-agent-5.0.0.msi")); err == nil {
		t.Error("the installers stay")
	}
	if c := call("POST", "/api/windows/jobs", map[string]any{"clients": []int{100}, "kind": "software", "packages": []string{wazuhWindows}}, nil); c == 200 {
		t.Error("the agent can be installed without Wazuh")
	}
}

func TestWazuhInInstallation(t *testing.T) {
	s, _, _ := wazuhServer(t)
	st := s.store.Get()
	l, err := st.splitWazuh((&LinuxInstall{LinuxChoices: LinuxChoices{Packages: []string{wazuhLinux}}}).jobs(), true)
	if err != nil || len(l) != 1 || l[0].Job.Builtin != wazuhInstall || !l[0].Linux {
		t.Errorf("%v %+v", err, l)
	}
	none := &State{}
	if l, err := none.splitWazuh((&LinuxInstall{LinuxChoices: LinuxChoices{Packages: []string{wazuhLinux}}}).jobs(), true); err != nil || l[0].Job.Kind != proto.WinSoftware {
		t.Error("without Wazuh here it is not a package of the system")
	}
	if failedLine("a\nFAILED the reason\n") != "the reason" {
		t.Error("the reason is lost")
	}
}

// The start page of the wiki links to Wazuh as long as there is one.
func TestWikiKnowsWazuh(t *testing.T) {
	s, _, id := wazuhServer(t)
	has := func() bool {
		b, _ := json.Marshal(s.store.Get().wikiLinks(nil))
		return strings.Contains(string(b), `"https://wazuh.`)
	}
	if !has() {
		t.Error("the start page does not link to Wazuh")
	}
	s.store.Update(func(st *State) error { st.service(id).State = svcDeploying; return nil })
	if has() {
		t.Error("the start page links to a Wazuh that is not finished")
	}
}
