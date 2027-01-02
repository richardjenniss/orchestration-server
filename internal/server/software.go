package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/winagent"
)

// Software is what the administrator can install on Windows PCs.
type Software struct {
	Packages []proto.WinPackage `json:"packages"`
	Lists    []PackageList      `json:"lists"`
	Commands []SavedCommand     `json:"commands"`
}

type PackageList struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Packages []string `json:"packages"` // IDs, in the order of installation
}

type SavedCommand struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Script string `json:"script"`
}

var (
	wingetRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_+-]*(\.[A-Za-z0-9_+-]+){1,7}$`)
	wgVersion  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+ -]{0,63}$`)
	clockRE    = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
	listIDRE   = regexp.MustCompile(`^l[0-9a-f]{8}$`)
	filePkgRE  = regexp.MustCompile(`^f[0-9a-f]{8}$`)
	commandRE  = regexp.MustCompile(`^c[0-9a-f]{8}$`)
	maxScript  = 100_000
	maxMinutes = 24 * 60
)

func (s *Software) list(id string) *PackageList {
	if s != nil {
		for i := range s.Lists {
			if s.Lists[i].ID == id {
				return &s.Lists[i]
			}
		}
	}
	return nil
}

func (s *Software) packages(ids []string) []proto.WinPackage {
	var out []proto.WinPackage
	if s == nil {
		s = &Software{}
	}
	for _, id := range ids {
		if strings.EqualFold(id, wazuhWindows) { // see splitWazuh
			out = append(out, proto.WinPackage{ID: wazuhWindows, Name: wazuhName})
		} else if i := slices.IndexFunc(s.Packages, func(p proto.WinPackage) bool { return strings.EqualFold(p.ID, id) }); i >= 0 {
			out = append(out, s.Packages[i])
		}
	}
	return out
}

// updateFiles are the packages with these IDs that are updates for Windows.
func (s *Software) updateFiles(ids []string) []proto.WinPackage {
	return slices.DeleteFunc(s.packages(ids), func(p proto.WinPackage) bool { return !p.IsUpdate() })
}

func title(what, n string) (string, error) {
	n = strings.TrimSpace(n)
	if n == "" || len(n) > 80 || strings.ContainsFunc(n, func(r rune) bool { return r < ' ' }) {
		return "", fmt.Errorf("give %s a name of up to 80 characters", what)
	}
	return n, nil
}

// validate checks everything and tidies it up. New entries get an ID.
func (s *Software) validate() error {
	var err error
	if len(s.Packages) > 500 || len(s.Lists) > 100 || len(s.Commands) > 100 {
		return errors.New("there are too many entries")
	}
	seen := map[string]bool{wazuhWindows: true} // it comes with the Wazuh of this server, so lists can have it
	for i := range s.Packages {
		p := &s.Packages[i]
		p.ID, p.Version = strings.TrimSpace(p.ID), strings.TrimSpace(p.Version)
		if len(p.Files) > 0 {
			if err := checkFiles(p); err != nil {
				return err
			}
		} else if p.Files, p.Args = nil, ""; len(p.ID) > 128 || !wingetRE.MatchString(p.ID) {
			return fmt.Errorf("%q is not a winget ID. An ID looks like 7zip.7zip", p.ID)
		}
		if p.Version != "" && !wgVersion.MatchString(p.Version) {
			return fmt.Errorf("the version of %s is not valid", p.ID)
		}
		if strings.TrimSpace(p.Name) == "" {
			p.Name = p.ID
		}
		if p.Name, err = title("the package", p.Name); err != nil {
			return err
		}
		if seen[strings.ToLower(p.ID)] {
			return fmt.Errorf("the package %s is there already", p.ID)
		}
		seen[strings.ToLower(p.ID)] = true
	}
	names, ids := map[string]bool{}, map[string]bool{}
	for i := range s.Lists {
		l := &s.Lists[i]
		if l.Name, err = title("the package list", l.Name); err != nil {
			return err
		}
		if l.ID == "" {
			l.ID = "l" + randomHex(4)
		}
		if k := strings.ToLower(l.Name); names[k] || ids[l.ID] || !listIDRE.MatchString(l.ID) {
			return fmt.Errorf("another package list is already named %q", l.Name)
		} else {
			names[k], ids[l.ID] = true, true
		}
		if len(l.Packages) == 0 {
			return fmt.Errorf("the package list %q is empty", l.Name)
		}
		in := map[string]bool{}
		for _, p := range l.Packages {
			if k := strings.ToLower(p); !seen[k] || in[k] {
				return fmt.Errorf("the package list %q names %s, which is not among the packages, or twice", l.Name, p)
			} else {
				in[k] = true
			}
		}
	}
	return checkCommands(s.Commands)
}

func checkCommands(l []SavedCommand) (err error) {
	names, ids := map[string]bool{}, map[string]bool{}
	for i := range l {
		c := &l[i]
		if c.Name, err = title("the command", c.Name); err != nil {
			return err
		}
		if c.ID == "" {
			c.ID = "c" + randomHex(4)
		}
		if k := strings.ToLower(c.Name); names[k] || ids[c.ID] || !commandRE.MatchString(c.ID) {
			return fmt.Errorf("another command is already named %q", c.Name)
		} else {
			names[k], ids[c.ID] = true, true
		}
		if err := checkScript(c.Script); err != nil {
			return err
		}
	}
	return nil
}

// checkFiles checks a package that consists of files on a storage.
func checkFiles(p *proto.WinPackage) error {
	if p.ID == "" {
		p.ID = "f" + randomHex(4)
	}
	if !filePkgRE.MatchString(p.ID) {
		return errors.New("a package from files has an ID that this server makes")
	}
	if strings.TrimSpace(p.Name) == "" {
		p.Name = p.Files[0].Name()
	}
	p.Version, p.Args = "", strings.TrimSpace(p.Args)
	if len(p.Files) > 20 {
		return errors.New("a package can have up to 20 files")
	}
	if len(p.Args) > 2000 || strings.ContainsFunc(p.Args, func(r rune) bool { return r < ' ' }) {
		return errors.New("the options must be one line of up to 2000 characters")
	}
	first, names := proto.FileKind(p.Files[0].Path), map[string]bool{}
	if first == "" {
		return errors.New("only .msu, .cab, .msi and .exe files can be installed")
	}
	for _, f := range p.Files {
		if f.Storage == "" {
			return errors.New("choose the files again")
		}
		if err := checkFilePath(f.Path); err != nil {
			return fmt.Errorf("%s can't be used: %w", f.Name(), err)
		}
		if n := strings.ToLower(f.Name()); names[n] {
			return fmt.Errorf("two files of this package are named %s", f.Name())
		} else {
			names[n] = true
		}
		if first == proto.FileUpdate && proto.FileKind(f.Path) != first {
			return errors.New("a package with updates can only have .msu and .cab files")
		}
	}
	if first == proto.FileUpdate {
		p.Args = ""
	}
	return nil
}

func checkScript(s string) error {
	if strings.TrimSpace(s) == "" {
		return errors.New("the command is empty")
	}
	if len(s) > maxScript || strings.ContainsRune(s, 0) {
		return errors.New("the command is too long")
	}
	return nil
}

// view never holds a null list.
func (s *Software) view() Software {
	v := Software{Packages: []proto.WinPackage{}, Lists: []PackageList{}, Commands: []SavedCommand{}}
	if s != nil {
		v.Packages, v.Lists, v.Commands = append(v.Packages, s.Packages...), append(v.Lists, s.Lists...), append(v.Commands, s.Commands...)
	}
	return v
}

type winRequest struct {
	Clients  []sysID                 `json:"clients"`
	Linux    bool                    `json:"linux"` // the clients run Linux
	Kind     string                  `json:"kind"`
	List     string                  `json:"list"`     // software: a package list
	Packages []string                `json:"packages"` // or these
	Updates  *proto.WinUpdateOptions `json:"updates"`
	Script   string                  `json:"script"`
	Name     string                  `json:"name"` // command: what to call it
	Minutes  int                     `json:"minutes"`
	Builtin  string                  `json:"builtin"` // command: one that comes with the server
	Check    bool                    `json:"check"`   // only check, change nothing
}

// job checks a request from the web interface.
func (r *winRequest) job(sw *Software) (string, proto.WinJob, error) {
	j := proto.WinJob{Kind: r.Kind}
	switch r.Kind {
	case proto.WinSoftware:
		ids, name := r.Packages, ""
		if r.List != "" {
			l := sw.list(r.List)
			if l == nil {
				return "", j, errors.New("no such package list")
			}
			ids, name = l.Packages, "Package list "+l.Name
		}
		j.Packages = sw.packages(ids)
		if len(j.Packages) == 0 || len(j.Packages) != len(ids) {
			return "", j, errors.New("choose at least one package")
		}
		j.Restart = proto.RestartAuto
		if name == "" {
			if name = "Install " + j.Packages[0].Name; len(j.Packages) > 1 {
				name = fmt.Sprintf("Install %d packages", len(j.Packages))
			}
		}
		return name, j, nil
	case proto.WinUpdates:
		u := r.Updates
		if u == nil {
			return "", j, errors.New("choose what to do about a restart")
		}
		if u.CheckOnly {
			u.Restart = proto.RestartWait
		}
		if !slices.Contains([]string{proto.RestartAuto, proto.RestartAlways, proto.RestartWait, proto.RestartAt}, u.Restart) {
			return "", j, errors.New("choose what to do about a restart")
		}
		if u.Restart != proto.RestartAt {
			u.At = ""
		} else if !clockRE.MatchString(u.At) {
			return "", j, errors.New("enter the time of the restart, such as 03:00")
		}
		j.Updates = u
		if u.OnlyDrivers && u.CheckOnly {
			return "Look for Windows drivers", j, nil
		}
		if u.CheckOnly {
			return "Look for Windows updates", j, nil
		}
		return "Windows updates", j, nil
	case proto.WinCommand:
		if r.Builtin == wazuhRemove {
			x := wazuhRecord(true, r.Linux)
			return x.Name, x.Job, nil
		}
		if r.Builtin != "" {
			b := builtin(r.Builtin)
			if b == nil || r.Linux { // they are for Windows
				return "", j, errors.New("no such command")
			}
			j.Builtin, j.Settings, j.Minutes, j.CheckOnly = b.ID, true, 60, r.Check && b.Check
			if j.CheckOnly {
				return "Check: " + b.Name, j, nil
			}
			return "Command: " + b.Name, j, nil
		}
		if err := checkScript(r.Script); err != nil {
			return "", j, err
		}
		if r.Minutes == 0 {
			r.Minutes = 60
		}
		if r.Minutes < 1 || r.Minutes > maxMinutes {
			return "", j, errors.New("the time limit must be between 1 minute and 24 hours")
		}
		j.Script, j.Minutes = r.Script, r.Minutes
		name := clip(strings.Join(strings.Fields(r.Name), " "), 80)
		if name == "" {
			name = strings.TrimSpace(strings.SplitN(strings.TrimSpace(r.Script), "\n", 2)[0])
			if len(name) > 60 {
				name = clip(name, 57) + "..."
			}
		}
		return "Command: " + name, j, nil
	}
	return "", j, errors.New("unknown job")
}

func (s *Server) softwareRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	s.domainRoutes(mux)
	s.serverTemplateRoutes(mux)
	mux.HandleFunc("GET /api/windows/agent", func(w http.ResponseWriter, r *http.Request) {
		b, err := s.winSetup()
		if err != nil {
			httpError(w, http.StatusNotFound, err)
			return
		}
		st := s.store.Get()
		url := "http://" + st.Settings.IP() + "/windows/agent/" + st.WinKey + "/" + proto.WinAgentFile
		// One line for a PowerShell window. The checksum came over HTTPS.
		cmd := `$f = "$env:TEMP\` + proto.WinAgentFile + `"; (New-Object Net.WebClient).DownloadFile('` + url + `', $f); if ((Get-FileHash $f).Hash -eq '` +
			strings.ToUpper(winagent.Hash(b)) + `') { & $f install } else { 'The download is damaged. Try again.' }; Remove-Item $f`
		writeJSON(w, map[string]string{"command": cmd, "version": Version})
	})
	mux.HandleFunc("GET /api/windows/agent/"+proto.WinAgentFile, func(w http.ResponseWriter, r *http.Request) { s.sendWinSetup(w) })
	mux.HandleFunc("PUT /api/windows/software", func(w http.ResponseWriter, r *http.Request) {
		var in Software
		if !readJSON(w, r, &in) {
			return
		}
		if s.save(w, func(st *State) error {
			if err := in.validate(); err != nil {
				return err
			}
			for _, a := range st.Answers {
				if a.Draft {
					continue
				}
				if id := a.Options.Software; id != "" && in.list(id) == nil {
					return fmt.Errorf("the answer file %q installs this package list", a.Name)
				}
				if l := a.Options.UpdateFiles; len(in.updateFiles(l)) != len(l) {
					return fmt.Errorf("the answer file %q installs this update", a.Name)
				}
			}
			for _, c := range st.Clients {
				if d := c.Deploy; d != nil && (d.active() || d.Stage == DeployStarting) {
					if d.Software != "" && in.list(d.Software) == nil {
						return fmt.Errorf("%s is about to install this package list", c.Name)
					}
					if len(in.updateFiles(d.UpdateFiles)) != len(d.UpdateFiles) {
						return fmt.Errorf("%s is about to install this update", c.Name)
					}
				}
			}
			st.Software = &in
			return nil
		}) {
			writeJSON(w, in.view())
		}
	})
	mux.HandleFunc("GET /api/windows/builtin/{id}", func(w http.ResponseWriter, r *http.Request) {
		text := builtinScript(r.PathValue("id"), r.FormValue("check") != "")
		if text == "" {
			httpError(w, http.StatusNotFound, errors.New("no such command"))
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, text)
	})
	mux.HandleFunc("POST /api/windows/jobs", func(w http.ResponseWriter, r *http.Request) {
		var in winRequest
		if !readJSON(w, r, &in) {
			return
		}
		st := s.store.Get()
		name, j, err := in.job(st.Software)
		if in.Linux {
			name, j, err = in.linuxJob(st.LinuxSoftware)
		}
		if err == nil {
			var l []*WinRecord
			l, err = st.splitWazuh([]*WinRecord{{Name: name, Job: j}}, in.Linux)
			for _, x := range l {
				if err == nil {
					err = s.queueJobs(r.Context(), in.Clients, x.Name, x.Job, in.Linux)
				}
			}
		}
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, ok)
	})
	mux.HandleFunc("GET /api/clients/{id}/windows/jobs/{job}", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		at, rec := s.store.Get().client(id).winJob(r.PathValue("job"))
		if rec == nil {
			httpError(w, http.StatusNotFound, errors.New("no such job"))
			return
		}
		writeJSON(w, rec.live(s.win.get(at)))
	})
	mux.HandleFunc("DELETE /api/clients/{id}/windows/jobs/{job}", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		if err := s.cancelWinJob(r.Context(), id, r.PathValue("job")); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, ok)
	})
}

// restoreWindows keeps jobs of an old backup from running now.
func restoreWindows(in *State) {
	for _, c := range in.Clients {
		for _, id := range c.systems() {
			if d := c.Deploy; d != nil && d.Stage == DeployFinishing {
				d.stage(DeployReady)
			}
			for _, r := range c.win(id.VM).Jobs {
				if r.open() {
					r.Status.State, r.Status.Error, r.Finished = proto.JobCanceled, "The server's settings were restored from a backup", time.Now()
				}
			}
		}
	}
}

func checkWindows(in *State) error {
	bad := errors.New("its list of Windows PCs is damaged")
	if err := errors.Join(in.checkLinuxProfiles(), checkLinuxSoftware(in.LinuxSoftware)); err != nil {
		return err
	}
	if in.WinKey != "" && !tokenRE.MatchString(in.WinKey) {
		return bad
	}
	if in.Software != nil {
		b, _ := json.Marshal(in.Software)
		var x Software
		if json.Unmarshal(b, &x) != nil {
			return bad
		}
		if err := x.validate(); err != nil {
			return err
		}
	}
	if err := in.checkServerTemplates(); err != nil {
		return err
	}
	for _, c := range in.Clients {
		for _, id := range c.systems() {
			if w := c.win(id.VM); !tokenRE.MatchString(w.Token) || slices.Contains(w.Jobs, nil) {
				return bad
			}
		}
	}
	return nil
}
