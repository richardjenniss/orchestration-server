package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/svc"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// Wazuh on this server, and its agent on the other machines. The agent is
// offered like a package, but it is installed by a script, because it needs a
// key to join with that works once and for a short time.

const (
	wazuhWindows = "wazuh.agent" // the ID of the agent among the packages for Windows
	wazuhLinux   = "wazuh-agent" // the same for Linux, which is also the name of the package
	wazuhName    = "Wazuh agent"

	wazuhJob     = "wazuh-" // Builtin of the jobs for it
	wazuhInstall = wazuhJob + "install"
	wazuhRemove  = wazuhJob + "remove"

	wazuhFiles = "https://packages.wazuh.com/production/5.x/"
	wazuhKey   = "https://packages.wazuh.com/key/GPG-KEY-WAZUH"
	wazuhAdmin = "admin"
)

var wazuhProfiles = []string{"Read only", "Administrator"}

var wazuhRights = []groupRight{{svc.ReadOnly, "Read only"}, {svc.Administrators, "Administrator"}}

type wazuhService struct {
	Rights []groupRight `json:"rights"`
	// Services says that the other services of this server get the agent, too.
	Services bool          `json:"services"`
	Agents   []wazuhPacked `json:"agents,omitempty"`
}

// wazuhPacked is an installer of the agent on the storage of the service.
type wazuhPacked struct {
	Windows bool   `json:"windows,omitempty"`
	Version string `json:"version"`
	File    string `json:"file"`
	SHA256  string `json:"sha256"`
}

func (w *wazuhService) agent(windows bool) *wazuhPacked {
	for i := range w.Agents {
		if w.Agents[i].Windows == windows {
			return &w.Agents[i]
		}
	}
	return nil
}

// wazuh is the Wazuh server when agents can join it.
func (s *State) wazuh() *Service {
	if v := s.serviceOf(svcWazuh); v != nil && v.State == svcReady && v.Wazuh != nil {
		return v
	}
	return nil
}

var wazuhVersionRE = regexp.MustCompile(`^5\.[0-9]{1,4}\.[0-9]{1,4}$`)

func (w *wazuhService) check() error {
	for _, a := range w.Agents {
		if !wazuhVersionRE.MatchString(a.Version) || checkFilePath(a.File) != nil || !sha256RE.MatchString(a.SHA256) {
			return errors.New("the list of agents is damaged")
		}
	}
	return nil
}

// checkWazuhPassword knows the rule of Wazuh, which is narrower than ours.
func checkWazuhPassword(p string) error {
	ok := func(r rune) bool {
		return r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r)) || strings.ContainsRune(".,_+:@%^=~-", r)
	}
	has := func(f func(r rune) bool) bool { return strings.ContainsFunc(p, f) }
	if len(p) < svc.MinPassword || len(p) > 64 || has(func(r rune) bool { return !ok(r) }) || !has(unicode.IsLower) || !has(unicode.IsUpper) || !has(unicode.IsDigit) || !strings.ContainsAny(p, ".,_+:@%^=~-") {
		return fmt.Errorf("the password for Wazuh needs %d to 64 characters, with small letters, capital letters, digits and at least one of these: . , _ + : @ %% ^ = ~ -. Other characters are not possible", svc.MinPassword)
	}
	return nil
}

// checkAppPassword is for the local login of the program of a service.
func checkAppPassword(kind, p string) error {
	if kind == svcWazuh {
		return checkWazuhPassword(p)
	}
	return svc.CheckPassword(p)
}

// ---- deployment ----

// wazuhVars is what wazuh.sh reads.
func (s *Server) wazuhVars(ctx context.Context, st *State, v *Service) (svc.Vars, error) {
	r, err := fetch(ctx, wazuhKey)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	key, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	if !bytes.Contains(key, []byte("BEGIN PGP PUBLIC KEY BLOCK")) {
		return nil, errors.New("packages.wazuh.com did not give the key of its packages")
	}
	pw, err := st.unseal(v.App.Password)
	return svc.Vars{"REPO_KEY": string(key), "NAME": st.fqdn(v), "ADDRESS": v.Address, "ADMIN_PASSWORD": pw, "PROXY": s.proxyURL(st)}, err
}

// wazuhSetup is for wazuh-setup.sh.
func (s *State) wazuhSetup(v *Service) (svc.Vars, error) {
	pw, err := s.unseal(v.App.Password)
	if err != nil {
		return nil, err
	}
	in := m{"admin": m{"user": v.App.User, "password": pw}, "ldap": nil}
	if l := s.ldap(); l != nil {
		d, err := s.directory()
		if err != nil {
			return nil, err
		}
		bind, err := s.unseal(v.Bind)
		if err != nil {
			return nil, err
		}
		in["ldap"] = m{"host": s.fqdn(l), "base": l.LDAP.Base, "user": d.Service(v.Kind), "password": bind, "rights": v.Wazuh.Rights}
	}
	b, err := json.Marshal(in)
	// A quarter for the database leaves room for its files in the cache, and for the other two programs.
	return svc.Vars{"SETUP": svc.WazuhSetup(), "SETTINGS": string(b), "NAME": s.fqdn(v), "ADDRESS": v.Address, "HEAP": fmt.Sprint(max(1024, min(v.MemoryMB/4, 31<<10)))}, err
}

// fetchWazuhAgents puts the installers of the agent, in the version of the
// server, on the storage of the service.
func (s *Server) fetchWazuhAgents(ctx context.Context, id string, t *work) error {
	v := s.store.Get().service(id)
	if v == nil || v.Wazuh == nil {
		return errNoService
	}
	if !wazuhVersionRE.MatchString(v.Version) {
		return fmt.Errorf("the version %q of Wazuh is not known here", v.Version)
	}
	var l []wazuhPacked
	for _, x := range []struct {
		windows   bool
		dir, name string
	}{{false, "apt/pool/main/w/wazuh-agent/", "wazuh-agent_" + v.Version + "_amd64.deb"}, {true, "windows/", "wazuh-agent-" + v.Version + ".msi"}} {
		file := path.Join("containers", serviceBackups, x.name)
		sum, err := s.fetchWazuhFile(ctx, v, x.dir+x.name, x.name, file, t)
		if err != nil {
			return err
		}
		l = append(l, wazuhPacked{x.windows, v.Version, file, sum})
	}
	old := v.Wazuh.Agents
	if err := s.store.Update(func(st *State) error {
		v := st.service(id)
		if v == nil {
			return errNoService
		}
		w := *v.Wazuh
		w.Agents = l
		v.Wazuh = &w
		return nil
	}); err != nil {
		return err
	}
	for _, a := range old {
		if !slices.ContainsFunc(l, func(x wazuhPacked) bool { return x.File == a.File }) {
			s.removeFile(v.Storage, a.File)
		}
	}
	return nil
}

func (s *Server) fetchWazuhFile(ctx context.Context, v *Service, from, name, file string, t *work) (string, error) {
	r, err := fetch(ctx, wazuhFiles+"checksums/wazuh/"+v.Version+"/"+name+".sha512")
	if err != nil {
		return "", err
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	r.Body.Close()
	if err != nil {
		return "", err
	}
	want, _, _ := strings.Cut(strings.TrimSpace(string(b)), " ")
	if len(want) != 128 {
		return "", errors.New("packages.wazuh.com has no checksum for " + name)
	}
	if r, err = fetch(ctx, wazuhFiles+from); err != nil {
		return "", err
	}
	defer r.Body.Close()
	w, err := s.createFile(v.Storage, file, max(r.ContentLength, 1), true)
	if err != nil {
		return "", err
	}
	defer w.Abort()
	big, small := sha512.New(), sha256.New()
	if _, err := io.Copy(io.MultiWriter(w, big, small), &followed{r: io.LimitReader(r.Body, 1<<30), t: t, what: "Downloading " + name, total: r.ContentLength}); err != nil {
		return "", cmp.Or(ctx.Err(), err)
	}
	if !strings.EqualFold(hex.EncodeToString(big.Sum(nil)), want) {
		return "", errors.New("the checksum of " + name + " is wrong")
	}
	return hex.EncodeToString(small.Sum(nil)), w.Commit()
}

// tryWazuh signs in to the web page like a person. That uses all three parts:
// the page, the database that knows the accounts, and the manager behind it.
func (s *State) tryWazuh(ctx context.Context, v *Service) error {
	pw, err := s.unseal(v.App.Password)
	if err != nil {
		return err
	}
	conf := &tls.Config{ServerName: s.fqdn(v)}
	if v.OwnCert {
		want := fingerprintOf(v.Cert)
		conf.InsecureSkipVerify = true
		conf.VerifyConnection = func(c tls.ConnectionState) error {
			if h := sha256.Sum256(c.PeerCertificates[0].Raw); hex.EncodeToString(h[:]) != want {
				return errors.New("the web page shows another certificate than it should")
			}
			return nil
		}
	} else if s.ServiceCA != nil {
		conf.RootCAs = x509.NewCertPool()
		conf.RootCAs.AppendCertsFromPEM([]byte(s.ServiceCA.Cert))
	}
	tr := &http.Transport{TLSClientConfig: conf, DisableKeepAlives: true}
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Transport: tr, Jar: jar, Timeout: 60 * time.Second}
	ask := func(what, url string, in any) error {
		b, _ := json.Marshal(in)
		r, err := http.NewRequestWithContext(ctx, "POST", "https://"+v.Address+url, bytes.NewReader(b))
		if err != nil {
			return err
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("osd-xsrf", "true")
		a, err := c.Do(r)
		if err != nil {
			return err
		}
		defer a.Body.Close()
		text, _ := io.ReadAll(io.LimitReader(a.Body, 300))
		if a.StatusCode != http.StatusOK {
			return fmt.Errorf("%s did not work: %s %s", what, a.Status, strings.Join(strings.Fields(string(text)), " "))
		}
		return nil
	}
	if err := ask("the sign-in as "+v.App.User, "/auth/login", m{"username": v.App.User, "password": pw}); err != nil {
		return err
	}
	return ask("the connection to the manager of Wazuh", "/api/login", m{"idHost": "default"})
}

// ---- the agent ----

func isWazuhAgent(id string) bool {
	return strings.EqualFold(id, wazuhWindows) || strings.EqualFold(id, wazuhLinux)
}

// withoutWazuh takes the agent out of a list of packages.
func withoutWazuh(l []proto.WinPackage) ([]proto.WinPackage, bool) {
	is := func(p proto.WinPackage) bool { return isWazuhAgent(p.ID) && len(p.Files) == 0 }
	if !slices.ContainsFunc(l, is) {
		return l, false
	}
	return slices.DeleteFunc(slices.Clone(l), is), true
}

func wazuhRecord(remove, linux bool) *WinRecord {
	r := &WinRecord{Name: "Install the " + wazuhName, Linux: linux, Job: proto.WinJob{Kind: proto.WinCommand, Builtin: wazuhInstall, Minutes: 30}}
	if remove {
		r.Name, r.Job.Builtin = "Remove the "+wazuhName, wazuhRemove
	}
	return r
}

var errNoWazuh = errors.New("there is no Wazuh on this server. Deploy it first, under Server > Deployments > Server services")

// splitWazuh turns the job for a list with the agent in it into two. Without a
// Wazuh here, wazuh-agent is a package like any other on Linux.
func (s *State) splitWazuh(records []*WinRecord, linux bool) (out []*WinRecord, err error) {
	for _, r := range records {
		rest, found := withoutWazuh(r.Job.Packages)
		if !found || linux && s.serviceOf(svcWazuh) == nil {
			out = append(out, r)
			continue
		}
		if len(rest) > 0 {
			x := *r
			x.Job.Packages = rest
			out = append(out, &x)
		}
		if s.wazuh() == nil {
			err = errNoWazuh
			continue
		}
		out = append(out, wazuhRecord(false, linux))
	}
	return out, err
}

// wazuhWaits tells whether a job has to wait until Wazuh runs again. An
// installation does not wait, because it would never end then.
func (s *Server) wazuhWaits(st *State, r *WinRecord) bool {
	v := st.wazuh()
	return r.Deploy == "" && r.Job.Builtin == wazuhInstall && v != nil && !s.svc.running(v.ID)
}

// wazuhScript fills in what an agent job does. The key in it is made now.
func (s *Server) wazuhScript(ctx context.Context, c *Client, w *WinPC, job *proto.WinJob, t *work) error {
	linux := w.Linux
	if job.Builtin == wazuhRemove {
		job.Script = svc.WazuhAgent(linux, svc.Vars{"REMOVE": "1"})
		return nil
	}
	st := s.store.Get()
	vars, err := s.agentVars(ctx, st, !linux, fmt.Sprintf("%d %s", c.ID, c.Name))
	if err != nil {
		return err
	}
	t.hide(vars["TOKEN"])
	if !linux { // it goes in by the environment there
		job.Secrets = vars["TOKEN"]
		delete(vars, "TOKEN")
	}
	job.Script = svc.WazuhAgent(linux, vars)
	return nil
}

// agentVars is what an installation of the agent needs.
func (s *Server) agentVars(ctx context.Context, st *State, windows bool, who string) (svc.Vars, error) {
	v := st.wazuh()
	if v == nil {
		return nil, errNoWazuh
	}
	a := v.Wazuh.agent(windows)
	if a == nil {
		return nil, errors.New("the installer of the Wazuh agent is missing. Update Wazuh, which loads it again")
	}
	token, err := s.wazuhToken(ctx, st, v, who)
	if err != nil {
		return nil, err
	}
	return svc.Vars{"REMOVE": "", "URL": "http://" + st.Settings.IP() + "/wazuh/agent/" + path.Base(a.File), "SUM": a.SHA256, "VERSION": a.Version, "NAME": st.fqdn(v), "TOKEN": token}, nil
}

// wazuhToken asks Wazuh for a key that lets one machine join.
func (s *Server) wazuhToken(ctx context.Context, st *State, v *Service, who string) (string, error) {
	h, err := s.svc.containers()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(trace.Off(ctx), 2*time.Minute) // the task list must not show it
	defer cancel()
	token := ""
	err = h.Script(ctx, v.ID, svc.Script(svc.Vars{"NAME": st.fqdn(v), "TTL": "2h", "USES": "1", "WHO": who}, "wazuh-token"), func(l string) {
		if x, ok := strings.CutPrefix(l, "TOKEN "); ok {
			token = strings.TrimSpace(x)
		}
	})
	if err == nil && token == "" {
		err = errors.New("Wazuh gave no key for the agent")
	}
	return token, err
}

// handleWazuhAgent hands out the installers. They are public, and whoever
// installs one knows its checksum.
func (s *Server) handleWazuhAgent(w http.ResponseWriter, r *http.Request) {
	st := s.store.Get()
	v := st.serviceOf(svcWazuh)
	if v == nil || v.Wazuh == nil {
		http.NotFound(w, r)
		return
	}
	i := slices.IndexFunc(v.Wazuh.Agents, func(a wazuhPacked) bool { return path.Base(a.File) == r.PathValue("file") })
	if i < 0 {
		http.NotFound(w, r)
		return
	}
	root, err := os.OpenRoot(filepath.Join(s.cfg.StorageDir, v.Storage))
	if err != nil {
		http.Error(w, "the storage of Wazuh is not available", http.StatusServiceUnavailable)
		return
	}
	defer root.Close()
	f, err := root.Open(v.Wazuh.Agents[i].File)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", time.Time{}, f)
}

// wazuhDone remembers which PCs have the agent.
func wazuhDone(p *WinPC, r *WinRecord, version string) {
	switch {
	case r.Status.State != proto.JobPassed:
	case r.Job.Builtin == wazuhRemove:
		p.Wazuh = ""
	case r.Job.Builtin == wazuhInstall:
		p.Wazuh = version
	}
}

// failedLine is the reason that one of our scripts gives.
func failedLine(out string) string {
	for l := range strings.Lines(out) {
		if why, ok := strings.CutPrefix(strings.TrimSpace(l), "FAILED "); ok {
			return why
		}
	}
	return ""
}

// queueWazuh installs or removes the agent on all PCs for which pick is true.
func (s *Server) queueWazuh(ctx context.Context, remove bool, pick func(w *WinPC) bool) (n int, err error) {
	for _, linux := range []bool{false, true} {
		var ids []sysID
		for _, c := range s.store.Get().machines() {
			for _, id := range c.systems() {
				if w := c.win(id.VM); w.Token != "" && w.Linux == linux && pick(w) {
					ids = append(ids, id)
				}
			}
		}
		for _, id := range ids { // one that can't take it must not keep the others from it
			r := wazuhRecord(remove, linux)
			if e := s.queueJobs(ctx, []sysID{id}, r.Name, r.Job, linux); e != nil {
				err = errors.Join(err, e)
			} else {
				n++
			}
		}
	}
	return n, err
}

// agentPart installs the agent in the container of another service, or removes it.
func (s *Server) agentPart(ctx context.Context, st *State, v *Service, want bool) (err error) {
	h, err := s.svc.containers()
	if err != nil {
		return err
	}
	vars := svc.Vars{"REMOVE": "1"}
	if want {
		if vars, err = s.agentVars(ctx, st, false, v.Host); err != nil {
			return err
		}
		s.svc.hide(s, v.ID, vars["TOKEN"])
		defer s.packages(st, v)()
		vars["PROXY"] = s.proxyURL(st)
	}
	if err := h.Script(ctx, v.ID, svc.WazuhAgent(true, vars), func(string) {}); err != nil {
		return err
	}
	if want && v.Kind == svcSyslog {
		if err := s.inService(ctx, v, nil, "syslog-feed"); err != nil {
			return err
		}
	}
	if v.State != svcReady {
		return nil // the deployment records the files in the end
	}
	return s.inService(ctx, v, nil, "seal") // those of the agent are new
}

// hide keeps something out of the task that works on a service.
func (x *serviceHub) hide(s *Server, id, secret string) {
	x.mu.Lock()
	b := x.busy[id]
	x.mu.Unlock()
	if b != nil {
		(&work{l: s.events, id: b.Task}).hide(secret)
	}
}

// manyMaps lets the database of Wazuh map its files. The kernel is that of this
// server, so the container can't ask for it.
func (s *Server) manyMaps() {
	const file, need = "/proc/sys/vm/max_map_count", 262144
	b, _ := os.ReadFile(file)
	if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && n < need && !s.cfg.Dev {
		if err := os.WriteFile(file, []byte(strconv.Itoa(need)), 0o644); err != nil {
			log.Printf("Wazuh: %v", err)
		}
	}
}

// wazuhRestored gets the agents for the version that a backup had. The
// other services make sure that they can still sign in to it.
func (s *Server) wazuhRestored(ctx context.Context, id string) error {
	ctx, t := s.events.begin(ctx, 0, doAgents)
	err := s.fetchWazuhAgents(ctx, id, t)
	t.end(err)
	if err != nil {
		return err
	}
	return s.store.Update(func(st *State) error {
		for _, x := range st.Services {
			if x.ID != id && x.Applied["wazuh"] != "" {
				x.Applied = with(x.Applied, "wazuh", "again")
			}
		}
		return nil
	})
}

func with(l map[string]string, key, value string) map[string]string {
	out := without(l, key)
	out[key] = value
	return out
}

// forgetWazuh takes the agent out of everything that installs packages, after
// Wazuh was deleted. The other services remove it by themselves.
func (s *Server) forgetWazuh(ctx context.Context, v *Service, agents bool, t *work) {
	for _, a := range v.Wazuh.Agents {
		s.removeFile(v.Storage, a.File)
	}
	if agents {
		n, err := s.queueWazuh(ctx, true, func(w *WinPC) bool { return w.Wazuh != "" })
		if err != nil {
			t.note("Not every agent can be removed: " + err.Error())
		}
		if n > 0 {
			t.note(fmt.Sprintf("The agent is removed from %d computers.", n))
		}
	}
	drop := func(l []PackageList, id string) (out []PackageList, gone []string) {
		for _, x := range l {
			x.Packages = slices.DeleteFunc(slices.Clone(x.Packages), func(p string) bool { return strings.EqualFold(p, id) })
			if len(x.Packages) > 0 {
				out = append(out, x)
			} else {
				gone = append(gone, x.ID)
			}
		}
		return out, gone
	}
	s.store.Update(func(st *State) error {
		if st.Software != nil {
			var gone []string
			st.Software.Lists, gone = drop(st.Software.Lists, wazuhWindows)
			for i := range st.Answers {
				if o := &st.Answers[i].Options; slices.Contains(gone, o.Software) {
					o.Software = ""
				}
			}
		}
		if st.LinuxSoftware != nil {
			st.LinuxSoftware.Lists, _ = drop(st.LinuxSoftware.Lists, wazuhLinux)
		}
		for i := range st.LinuxProfiles {
			p := st.LinuxProfiles[i]
			p.Packages = slices.DeleteFunc(p.Packages, func(x string) bool { return x == wazuhLinux })
		}
		return nil
	})
}

// ---- views ----

type wazuhView struct {
	Services bool          `json:"services"`
	Missing  bool          `json:"missing"` // an installer is not here
	On       []wazuhMember `json:"on"`
}

type wazuhMember struct {
	Client  int    `json:"client"`
	Name    string `json:"name"`
	System  string `json:"system"`
	Version string `json:"version"`
}

func (s *State) wazuhView(v *Service) *wazuhView {
	x := &wazuhView{Services: v.Wazuh.Services, Missing: v.State == svcReady && (v.Wazuh.agent(true) == nil || v.Wazuh.agent(false) == nil), On: []wazuhMember{}}
	for _, c := range s.machines() {
		for _, id := range c.systems() {
			if w := c.win(id.VM); w.Wazuh != "" {
				x.On = append(x.On, wazuhMember{c.ID, c.systemName(id.VM), w.system(), w.Wazuh})
			}
		}
	}
	return x
}

// offeredAgent is what the software pages know about the agent.
type offeredAgent struct {
	Name    string `json:"name"`
	Windows string `json:"windows"` // what it is called in lists
	Linux   string `json:"linux"`
	Version string `json:"version"`
	Running bool   `json:"running"`
}

func (s *Server) offeredAgent(st *State) *offeredAgent {
	v := st.wazuh()
	if v == nil {
		return nil
	}
	return &offeredAgent{wazuhName, wazuhWindows, wazuhLinux, v.Version, s.svc.running(v.ID)}
}
