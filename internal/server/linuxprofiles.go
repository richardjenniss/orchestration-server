package server

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/debinst"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// LinuxChoices are the answers that many clients can share.
type LinuxChoices struct {
	User     string   `json:"user"`
	Agent    bool     `json:"agent"`
	Fixed    bool     `json:"fixed,omitempty"`    // each client gets a fixed address, which is asked for
	DNS      []string `json:"dns,omitempty"`      // instead of the usual name servers
	Packages []string `json:"packages,omitempty"` // of Debian, which the agent installs afterwards
	Updates  bool     `json:"updates,omitempty"`  // the agent installs them first

	// In an installation they are only kept until it has ended.
	PasswordHash string `json:"passwordHash,omitempty"`
	GrubPassword string `json:"grubPassword,omitempty"` // the Debian installer needs it readable
}

// LinuxProfile is saved for installations to come.
type LinuxProfile struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	System  string    `json:"system"` // of linuxSystems
	Updated time.Time `json:"updated"`
	LinuxChoices
}

// linuxChoicesInput is what the web interface sends.
type linuxChoicesInput struct {
	User         string   `json:"user"`
	Password     string   `json:"password"`
	GrubPassword string   `json:"grubPassword"`
	Agent        bool     `json:"agent"`
	Fixed        bool     `json:"fixed"`
	DNS          []string `json:"dns"`
	Packages     []string `json:"packages"`
	Updates      bool     `json:"updates"`
}

var (
	linuxProfileRE = regexp.MustCompile(`^p[0-9a-f]{8}$`)
	// Names of Debian packages. They go into a command line, so none may start with a dash.
	debNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]{1,127}$`)
)

// checkDebs tidies up a list of packages.
func checkDebs(l []string) ([]string, error) {
	out := []string{}
	for _, p := range l {
		if p = strings.ToLower(strings.TrimSpace(p)); p == "" || slices.Contains(out, p) {
			continue
		}
		if !debNameRE.MatchString(p) {
			return nil, fmt.Errorf("%q is not the name of a Debian package. Names look like htop or python3-venv", clip(p, 60))
		}
		out = append(out, p)
	}
	if len(out) > 200 {
		return nil, errors.New("a list can have up to 200 packages")
	}
	return out, nil
}

// choices checks the input. Passwords that are left out stay as in old.
func (in *linuxChoicesInput) choices(old *LinuxChoices) (*LinuxChoices, error) {
	c := &LinuxChoices{User: strings.TrimSpace(in.User), Agent: in.Agent, Fixed: in.Fixed, Updates: in.Updates, DNS: in.DNS}
	if err := debinst.CheckUser(c.User); err != nil {
		return nil, err
	}
	if in.Password == "" && old != nil {
		c.PasswordHash = old.PasswordHash
	} else if err := debinst.CheckPassword(in.Password); err != nil {
		return nil, err
	}
	if c.GrubPassword = in.GrubPassword; in.GrubPassword == "" && old != nil {
		c.GrubPassword = old.GrubPassword
	} else if err := debinst.CheckGrubPassword(in.GrubPassword); err != nil {
		return nil, err
	}
	if err := validateDNS(proto.DNS{Servers: c.DNS}); err != nil {
		return nil, err
	}
	var err error
	if c.Packages, err = checkDebs(in.Packages); err != nil {
		return nil, err
	}
	if !c.Agent && (c.Updates || len(c.Packages) > 0) {
		return nil, errors.New("updates and packages are installed by the agent. Install the agent too, or leave them out")
	}
	if c.PasswordHash == "" {
		c.PasswordHash, err = hashPassword(in.Password)
	}
	return c, err
}

// jobs are what the new system gets from its agent.
func (l *LinuxInstall) jobs() (out []*WinRecord) {
	if l.Updates {
		out = append(out, &WinRecord{Name: "Updates", Job: proto.WinJob{Kind: proto.WinUpdates, Updates: &proto.WinUpdateOptions{Restart: proto.RestartAlways}}})
	}
	if len(l.Packages) > 0 {
		out = append(out, &WinRecord{Name: "Packages", Job: proto.WinJob{Kind: proto.WinSoftware, Packages: debPackages(l.Packages), Restart: proto.RestartAuto}})
	}
	return
}

func debPackages(names []string) (out []proto.WinPackage) {
	for _, n := range names {
		out = append(out, proto.WinPackage{ID: n, Name: n})
	}
	return
}

// hasFixed says whether Linux on this client was installed with this address.
func (c *Client) hasFixed(address string) bool {
	return c.Deploy.linux() && (c.Deploy.active() || c.Deploy.installed()) && c.Deploy.Linux.Address == address
}

// fixedAddress checks the address that one client gets.
func (s *State) fixedAddress(c *Client, fixed bool, address string) (string, error) {
	if !fixed {
		return "", nil
	}
	a, err := parseV4("the fixed address", strings.TrimSpace(address))
	if err != nil {
		return "", errors.New("enter the fixed address of this client, such as 10.77.0.20")
	}
	p, err := netip.ParsePrefix(s.Settings.Address)
	if err != nil {
		return "", err
	}
	if !p.Contains(a) || a == p.Masked().Addr() || a == lastAddr(p) {
		return "", fmt.Errorf("the fixed address must be in the client network %s", p.Masked())
	}
	lo, _ := netip.ParseAddr(s.Settings.DHCPStart)
	hi, _ := netip.ParseAddr(s.Settings.DHCPEnd)
	if lo.IsValid() && hi.IsValid() && !a.Less(lo) && !hi.Less(a) {
		return "", fmt.Errorf("the address %s is one that this server hands out to clients (%s to %s). Choose one outside of that range", a, lo, hi)
	}
	if x := a.String(); x == s.Settings.IP() || x == s.Settings.Router || x == s.Settings.DNS2 {
		return "", fmt.Errorf("the address %s is taken by this server, the router or the secondary DNS server", a)
	}
	for _, r := range s.Reservations {
		if r.Address == a.String() && !slices.Contains(c.MACs, r.MAC) {
			return "", fmt.Errorf("the address %s is kept for another machine, under Network, DHCP", a)
		}
	}
	for _, x := range s.Services {
		if x.Address == a.String() && !slices.Contains(c.MACs, x.MAC) {
			return "", fmt.Errorf("the address %s belongs to %s on this server", a, x.name())
		}
	}
	for _, x := range s.Clients {
		if x.ID != c.ID && (x.LastIP == a.String() || x.hasFixed(a.String())) {
			return "", fmt.Errorf("the address %s already belongs to %s", a, x.Name)
		}
	}
	return a.String(), nil
}

func (s *State) linuxProfile(id string) *LinuxProfile {
	for _, p := range s.LinuxProfiles {
		if p.ID == id {
			return p
		}
	}
	return nil
}

// linuxProfileViews leaves the passwords out.
func (s *State) linuxProfileViews() []LinuxProfile {
	out := []LinuxProfile{}
	for _, p := range s.LinuxProfiles {
		x := *p
		x.PasswordHash, x.GrubPassword = "", ""
		out = append(out, x)
	}
	return out
}

func (s *State) checkLinuxProfiles() error {
	for _, p := range s.LinuxProfiles {
		if p == nil || !linuxProfileRE.MatchString(p.ID) || debinst.CheckUser(p.User) != nil || p.PasswordHash == "" || debinst.CheckGrubPassword(p.GrubPassword) != nil {
			return errors.New("its list of Linux profiles is damaged")
		}
		if _, err := checkDebs(p.Packages); err != nil {
			return err
		}
		if err := validateDNS(proto.DNS{Servers: p.DNS}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) linuxProfileRoutes(mux *http.ServeMux) {
	put := func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name   string `json:"name"`
			System string `json:"system"`
			linuxChoicesInput
			From string `json:"from"` // for a copy: the profile whose passwords it takes
		}
		if !readJSON(w, r, &in) {
			return
		}
		id, st := r.PathValue("id"), s.store.Get()
		var old *LinuxChoices
		for _, x := range []string{in.From, id} {
			if x == "" {
				continue
			}
			p := st.linuxProfile(x)
			if p == nil {
				httpError(w, http.StatusNotFound, errors.New("no such profile"))
				return
			}
			old = &p.LinuxChoices
		}
		name, err := title("the profile", in.Name)
		if err == nil && linuxSystemByID(in.System) == nil {
			err = errors.New("choose the Linux to install")
		}
		var c *LinuxChoices
		if err == nil {
			c, err = in.choices(old)
		}
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		p := &LinuxProfile{ID: id, Name: name, System: in.System, Updated: time.Now(), LinuxChoices: *c}
		if p.ID == "" {
			p.ID = "p" + randomHex(4)
		}
		if s.save(w, func(st *State) error {
			if slices.ContainsFunc(st.LinuxProfiles, func(x *LinuxProfile) bool { return x.ID != p.ID && strings.EqualFold(x.Name, name) }) {
				return errors.New("another profile already has that name")
			}
			if x := st.linuxProfile(p.ID); x != nil {
				*x = *p
			} else if id != "" {
				return errors.New("no such profile")
			} else {
				st.LinuxProfiles = append(st.LinuxProfiles, p)
			}
			return nil
		}) {
			s.events.add(r.Context(), 0, "Linux profile "+name+" saved", nil)
			writeJSON(w, map[string]string{"id": p.ID})
		}
	}
	mux.HandleFunc("POST /api/linux/profiles", put)
	mux.HandleFunc("PUT /api/linux/profiles/{id}", put)
	mux.HandleFunc("DELETE /api/linux/profiles/{id}", func(w http.ResponseWriter, r *http.Request) {
		if s.save(w, func(st *State) error {
			st.LinuxProfiles = slices.DeleteFunc(st.LinuxProfiles, func(p *LinuxProfile) bool { return p.ID == r.PathValue("id") })
			return nil
		}) {
			s.events.add(r.Context(), 0, "Linux profile removed", nil)
			writeJSON(w, map[string]bool{"ok": true})
		}
	})
}
