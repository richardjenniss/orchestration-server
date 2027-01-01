package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/winagent"
)

// LinuxSoftware is what the administrator can use on PCs that run Linux. The
// packages are Debian's own, so only their names are kept.
type LinuxSoftware struct {
	Lists    []PackageList  `json:"lists"`
	Commands []SavedCommand `json:"commands"` // for bash
}

func (s *LinuxSoftware) list(id string) *PackageList {
	if s != nil {
		for i := range s.Lists {
			if s.Lists[i].ID == id {
				return &s.Lists[i]
			}
		}
	}
	return nil
}

func (s *LinuxSoftware) validate() error {
	if len(s.Lists) > 100 || len(s.Commands) > 100 {
		return errors.New("there are too many entries")
	}
	names, ids := map[string]bool{}, map[string]bool{}
	for i := range s.Lists {
		l := &s.Lists[i]
		var err error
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
		if l.Packages, err = checkDebs(l.Packages); err != nil {
			return err
		}
		if len(l.Packages) == 0 {
			return fmt.Errorf("the package list %q is empty", l.Name)
		}
	}
	return checkCommands(s.Commands)
}

// view never holds a null list.
func (s *LinuxSoftware) view() LinuxSoftware {
	v := LinuxSoftware{Lists: []PackageList{}, Commands: []SavedCommand{}}
	if s != nil {
		v.Lists, v.Commands = append(v.Lists, s.Lists...), append(v.Commands, s.Commands...)
	}
	return v
}

// linuxJob checks a request for PCs that run Linux.
func (r *winRequest) linuxJob(sw *LinuxSoftware) (string, proto.WinJob, error) {
	j := proto.WinJob{Kind: r.Kind}
	switch r.Kind {
	case proto.WinSoftware:
		names, name := r.Packages, ""
		if r.List != "" {
			l := sw.list(r.List)
			if l == nil {
				return "", j, errors.New("no such package list")
			}
			names, name = l.Packages, "Package list "+l.Name
		}
		names, err := checkDebs(names)
		if err != nil {
			return "", j, err
		}
		if len(names) == 0 {
			return "", j, errors.New("enter at least one package")
		}
		j.Packages, j.Restart = debPackages(names), proto.RestartWait
		if name == "" {
			if name = "Install " + names[0]; len(names) > 1 {
				name = fmt.Sprintf("Install %d packages", len(names))
			}
		}
		return name, j, nil
	case proto.WinUpdates:
		_, j, err := r.job(nil)
		if err != nil {
			return "", j, err
		}
		j.Updates.Optional, j.Updates.Drivers = false, false
		if j.Updates.CheckOnly {
			return "Look for updates", j, nil
		}
		return "Updates", j, nil
	}
	return r.job(nil)
}

// linuxSetup is the agent that sets itself up for this server.
func (s *Server) linuxSetup() ([]byte, error) {
	b, _, err := s.agentProgram(true)
	if err != nil {
		return nil, err
	}
	return winagent.AppendConfig(b, s.winConfig(s.store.Get(), ""))
}

// linuxCommand downloads the agent and starts it, if the checksum is right.
// That came over HTTPS. Many systems forbid programs in /tmp.
func linuxCommand(url, sum string) string {
	const f = "/usr/local/sbin/" + proto.LinuxAgentFile + ".setup"
	return `sudo sh -c 'f=` + f + `; u=` + url + `; { command -v curl >/dev/null && curl -fsSo $f $u || wget -qO $f $u; } && echo "` + sum + `  $f" | sha256sum -c --status && chmod 700 $f && $f install || echo "The agent was not set up."; rm -f $f'`
}

func (s *Server) linuxPCRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/linux/agent", func(w http.ResponseWriter, r *http.Request) {
		b, err := s.linuxSetup()
		if err != nil {
			httpError(w, http.StatusNotFound, err)
			return
		}
		st := s.store.Get()
		url := "http://" + st.Settings.IP() + "/linux/agent/" + st.WinKey + "/" + proto.LinuxAgentFile
		writeJSON(w, map[string]string{"command": linuxCommand(url, winagent.Hash(b)), "version": Version})
	})
	mux.HandleFunc("PUT /api/linux/software", func(w http.ResponseWriter, r *http.Request) {
		var in LinuxSoftware
		if !readJSON(w, r, &in) {
			return
		}
		if s.save(w, func(st *State) error {
			if err := in.validate(); err != nil {
				return err
			}
			st.LinuxSoftware = &in
			return nil
		}) {
			writeJSON(w, in.view())
		}
	})
}

// handleLinuxSetup serves the command that the web interface shows. That
// command has the checksum, so this needs no encryption.
func (s *Server) handleLinuxSetup(w http.ResponseWriter, r *http.Request) {
	if k := s.store.Get().WinKey; k == "" || r.PathValue("key") != k {
		http.NotFound(w, r)
		return
	}
	b, err := s.linuxSetup()
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(b)
}

func checkLinuxSoftware(s *LinuxSoftware) error {
	if s == nil {
		return nil
	}
	b, _ := json.Marshal(s)
	var x LinuxSoftware
	if json.Unmarshal(b, &x) != nil {
		return errors.New("its list of Linux packages is damaged")
	}
	return x.validate()
}
