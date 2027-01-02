package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/winserver"
)

// A Windows Server gets its roles after Windows has set itself up. That takes
// up to three jobs for the agent, with restarts in between: the features, the
// domain, and the settings of the roles.

// ServerSetup is what a server still gets. The passwords are only kept until
// the last of its jobs has ended. They go to the server in the environment of
// the job, and are neither in its script nor on its drive.
type ServerSetup struct {
	Options *winserver.Options `json:"options"`
	Secrets map[string]string  `json:"secrets,omitempty"`
	Adapter string             `json:"adapter,omitempty"` // MAC of the one for the DHCP role
	Remove  []string           `json:"remove,omitempty"`
	// Template is another server whose settings this one gets.
	Template *TemplateUse `json:"template,omitempty"`
}

// serverInput is what the administrator enters when a server is made, or gets more roles.
type serverInput struct {
	Address string            `json:"address"`
	Secrets map[string]string `json:"secrets"`
	Adapter string            `json:"adapter"` // MAC of the client's own adapter
	// Template brings the settings of another server along.
	Template *templateInput `json:"template"`
}

const serverJob = "server-"

// domainServer is a DNS server of a Windows domain. Our own DNS server
// forwards questions about the domain to it, so that every client finds it.
type domainServer struct {
	Domain  string `json:"domain"`
	Address string `json:"address"`
	Client  int    `json:"client,omitempty"` // one of ours, or 0 for a server somewhere else
}

// addDomain needs to run in an update of the state.
func (s *State) addDomain(d domainServer) {
	if !slices.ContainsFunc(s.Domains, func(x domainServer) bool { return x.Domain == d.Domain && x.Address == d.Address }) {
		s.Domains = append(s.Domains, d)
	}
}

func (s *State) dropDomains(client int) {
	s.Domains = slices.DeleteFunc(s.Domains, func(d domainServer) bool { return d.Client == client })
}

// forwardZones is the part of BIND's configuration for these domains.
func forwardZones(l []domainServer) string {
	m := map[string][]string{}
	for _, d := range l {
		m[d.Domain] = append(m[d.Domain], d.Address)
	}
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(m)) {
		fmt.Fprintf(&b, "zone \"%s\" { type forward; forward only; forwarders { %s; }; };\n", k, strings.Join(m[k], "; "))
	}
	return b.String()
}

// checkServer makes sure that the options fit this network and this client.
// nics are the adapters as a Windows that runs already sees them, or nil.
// domain is the one that this Windows is in.
func checkServer(st *State, c *Client, o *winserver.Options, in *serverInput, nics []proto.NetRate, domain string) (*ServerSetup, error) {
	if o == nil && in.Template != nil {
		o = &winserver.Options{}
	}
	if o == nil {
		return nil, nil
	}
	b, _ := json.Marshal(o) // the address can be another one than in the answer file
	o = &winserver.Options{}
	if err := json.Unmarshal(b, o); err != nil {
		return nil, err
	}
	if in.Address != "" {
		o.Address = in.Address
	}
	use, err := in.Template.plan(st, c, o, domain)
	if err != nil {
		return nil, err
	}
	if o.AD != nil && o.AD.Mode == "present" && domain == "" {
		return nil, errors.New("this server is not in a domain. Choose one under Active Directory")
	}
	if err := o.Validate(); err != nil {
		return nil, err
	}
	here := st.Settings.lanFor(c)
	if o.Address != "" {
		a := netip.MustParseAddr(o.Address)
		if !here.host(a) {
			return nil, fmt.Errorf("the address of the server must be in %s", here.name())
		}
		if here.inRange(a) {
			return nil, fmt.Errorf("the address %s is one that this server hands out to clients (%s to %s). Choose one outside of that range", a, here.start, here.end)
		}
		if who := st.Settings.takenBy(o.Address); who != "" {
			return nil, fmt.Errorf("the address %s is taken by %s", a, who)
		}
		for _, x := range st.Clients {
			if x.ID != c.ID && (x.LastIP == o.Address || x.hasStatic(o.Address) || x.Windows != nil && x.Windows.Setup != nil && x.Windows.Setup.Options.Address == o.Address ||
				x.Deploy.active() && x.Deploy.Server != nil && x.Deploy.Server.Options.Address == o.Address) {
				return nil, fmt.Errorf("the address %s already belongs to %s", a, x.Name)
			}
		}
	}
	if o.AD != nil && strings.EqualFold(o.AD.Domain, st.Settings.Domain) {
		return nil, fmt.Errorf("%s is the DNS domain of this orchestration server. The Windows domain needs another name, such as ad.%s", o.AD.Domain, st.Settings.Domain)
	}
	setup := &ServerSetup{Options: o, Template: use}
	if setup.Secrets, err = o.CheckSecrets(in.Secrets); err != nil {
		return nil, err
	}
	dhcp := ""
	if o.DHCP != nil {
		dhcp = o.DHCP.Address
	} else if use != nil {
		dhcp = use.DHCPAddress
	}
	if dhcp != "" {
		if p, _ := netip.ParsePrefix(dhcp); slices.ContainsFunc(st.Settings.lans(), func(l lan) bool { return l.prefix.Overlaps(p) }) {
			return nil, errors.New("this server hands out the addresses in the client network. The DHCP role needs another network")
		}
		setup.Adapter = strings.ToLower(in.Adapter)
		if i := slices.IndexFunc(nics, func(n proto.NetRate) bool { return strings.EqualFold(n.MAC, setup.Adapter) }); i >= 0 {
			if nics[i].Main {
				return nil, errOwnNetwork
			}
			return setup, nil
		}
		if nics != nil || c.Inventory == nil || !slices.ContainsFunc(c.Inventory.NICs, func(n proto.NIC) bool { return n.MAC == setup.Adapter }) {
			return nil, errors.New("choose the network adapter for the DHCP role")
		}
		if setup.Adapter == c.BootMAC {
			return nil, errOwnNetwork
		}
	}
	return setup, nil
}

var errOwnNetwork = errors.New("this adapter is on the client network, where this server hands out the addresses. The DHCP role needs another adapter")

// jobs are the steps that this server needs, in their order.
func (x *ServerSetup) jobs() (features, rest []*WinRecord) {
	job := func(step, name string) *WinRecord {
		return &WinRecord{Name: name, Job: proto.WinJob{Kind: proto.WinCommand, Builtin: serverJob + step, Settings: true, Minutes: 180, Restart: proto.RestartAlways}}
	}
	o := x.Options
	if o.Address != "" || len(o.All()) > 0 || len(x.Remove) > 0 {
		features = append(features, job(winserver.StepFeatures, "Roles and features"))
	}
	if o.AD != nil && o.AD.Mode != "present" {
		rest = append(rest, job(winserver.StepDomain, "Domain "+o.AD.Domain))
	}
	if o.HasRoles() {
		rest = append(rest, job(winserver.StepRoles, "Settings of the roles"))
	}
	if x.Template != nil {
		r := job(winserver.StepTemplate, "Settings from the template "+x.Template.Name)
		r.Job.Input = true
		rest = append(rest, r, readJob("Read the settings to compare them", &ReadFor{}))
	}
	return features, rest
}

// serverScript fills in a step when the server is about to get it.
func (s *Server) serverScript(id int, job *proto.WinJob) error {
	st := s.store.Get()
	c := st.client(id)
	if c == nil || c.Windows == nil || c.Windows.Setup == nil {
		return errors.New("the settings for this server are gone")
	}
	x, step := c.Windows.Setup, strings.TrimPrefix(job.Builtin, serverJob)
	here := st.Settings.lanFor(c)
	if l := st.Settings.lanOf(x.Options.Address); l != nil {
		here = *l
	}
	var err error
	if a := x.Options.AD; step == winserver.StepDomain && a != nil && a.DNS != "" {
		// From now on everybody here finds the domain, this server first of all.
		if err := s.store.Update(func(st *State) error { st.addDomain(domainServer{Domain: a.Domain, Address: a.DNS}); return nil }); err != nil {
			return err
		}
		s.changed()
		time.Sleep(3 * time.Second) // BIND takes the new zone
	}
	adapter := x.Adapter
	if s.hub.get(id) != nil { // it runs in the client's VM, whose adapters have addresses of their own
		for _, n := range c.windowsVM().Config.NICs {
			if n.Adapter == x.Adapter {
				adapter = n.MAC
			}
		}
	}
	dhcp := ""
	if x.Template != nil {
		if dhcp = x.Template.DHCPAddress; step == winserver.StepTemplate && st.serverTemplate(x.Template.ID) == nil {
			return errTemplateGone
		}
	}
	if job.Script, err = winserver.Script(step, winserver.Context{Options: x.Options, Server: st.Settings.IP(), Prefix: here.prefix.Bits(), Gateway: here.router,
		DNS: []string{st.Settings.IP()}, Adapter: adapter, Remove: x.Remove, DHCPAddress: dhcp}); err != nil {
		return err
	}
	if len(x.Secrets) > 0 {
		b, err := json.Marshal(x.Secrets)
		if err != nil {
			return err
		}
		job.Secrets = string(b)
	}
	return nil
}

// installedVM is the VM for a Windows that was just put on one of the
// client's drives. Other drives stay as they are, behind the new one.
func installedVM(c *Client, d *Deploy) proto.VMConfig {
	v := defaultVM(c)
	v.UUID, v.Screen, v.AutoStart, v.LocalTime = c.VM.UUID, c.VM.Screen, true, true
	if v.Firmware == "uefi" {
		v.TPM, v.SecureBoot = proto.TPMVirtual, true
	}
	bus, model := "sata", "e1000e"
	if d.VirtIO && d.Drivers > 0 {
		bus, model = "virtio", "virtio"
	}
	v.Disks = []proto.VMDisk{{Kind: proto.DiskDrive, Path: d.Disk, Bus: bus}}
	for _, x := range c.VM.Disks {
		if x.Kind != proto.DiskDrive || x.Path != d.Disk {
			v.Disks = append(v.Disks, x)
		}
	}
	v.SetIDs()
	v.NICs[0].Model = model
	if d.Server != nil && d.Server.Adapter != "" {
		v.NICs = append(v.NICs, proto.VMNIC{Adapter: d.Server.Adapter, Model: model, MAC: newMAC()})
	}
	return v
}

var installedRE = regexp.MustCompile(`(?m)^Installed: ([A-Za-z0-9_,.-]+)\r?$`)

// serverStepDone runs in the update that saves the outcome of a job.
func serverStepDone(st *State, c *Client, r *WinRecord, j *proto.WinJobStatus) {
	w := c.Windows
	if m := installedRE.FindStringSubmatch(j.Output); m != nil {
		w.Features = strings.Split(m[1], ",")
	}
	if x := w.Setup; x != nil && x.Options.AD != nil && r.Job.Builtin == serverJob+winserver.StepDomain && j.State == proto.JobPassed && x.Options.AD.Mode != "join" {
		st.addDomain(domainServer{Domain: x.Options.AD.Domain, Address: x.Options.Address, Client: c.ID})
	}
	if x := w.Setup; x != nil && r.Job.Builtin == serverJob+winserver.StepTemplate {
		w.From = x.Template
	}
	w.forgetSetup()
}

// forgetSetup drops the passwords once no job needs them any more.
func (p *WinPC) forgetSetup() {
	if p.Setup != nil && !slices.ContainsFunc(p.Jobs, func(r *WinRecord) bool { return r.open() && strings.HasPrefix(r.Job.Builtin, serverJob) }) {
		p.Setup = nil
	}
}

func (p *WinPC) isServer() bool { return p != nil && !p.Linux && strings.Contains(p.OS, "Server") }

// handleRoles adds or removes roles of a server that runs. Without any it
// only asks which ones the server has.
func (s *Server) handleRoles(w http.ResponseWriter, r *http.Request) {
	id, found := s.pathClient(w, r)
	if !found {
		return
	}
	var in struct {
		serverInput
		Options winserver.Options `json:"options"`
		Remove  []string          `json:"remove"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	var nics []proto.NetRate
	domain := ""
	if conn := s.win.get(id); conn != nil {
		if x := conn.last(); x != nil {
			nics, domain = x.NICs, x.Domain
		}
	}
	var added []*WinRecord
	if !s.save(w, func(st *State) error {
		c := st.client(id)
		if c == nil || !c.Windows.isServer() {
			return errors.New("this client has no Windows Server with our agent")
		}
		if c.Windows.Setup != nil {
			return errors.New("this server is still being set up. Wait until that has finished")
		}
		for _, f := range in.Remove {
			if !winserver.Known(f) {
				return fmt.Errorf("the feature %q is not known", f)
			}
		}
		x, err := checkServer(st, c, &in.Options, &in.serverInput, nics, domain)
		if err != nil {
			return err
		}
		x.Remove = in.Remove
		if x.Template != nil {
			for _, r := range c.Windows.Jobs {
				if r.Status.State == proto.JobWaiting {
					return errors.New("this server still has other jobs. Wait until those have finished")
				}
			}
		}
		first, rest := x.jobs()
		name := "Roles and features"
		if len(first) == 0 {
			first, _ = (&ServerSetup{Options: &winserver.Options{Address: "-"}}).jobs()
			name = "Look which roles are installed"
		}
		first[0].Name = name
		c.Windows.Setup = x
		for _, j := range append(first, rest...) {
			c.Windows.add(j)
			added = append(added, j)
		}
		return nil
	}) {
		return
	}
	for _, j := range added {
		s.beginWinJob(r.Context(), id, j)
	}
	go s.pumpWindows(id)
	writeJSON(w, map[string]bool{"ok": true})
}

// ---- domains that our DNS server forwards ----

func (s *Server) domainRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("POST /api/clients/{id}/windows/roles", s.handleRoles)
	mux.HandleFunc("POST /api/windows/domains", func(w http.ResponseWriter, r *http.Request) {
		var in domainServer
		if !readJSON(w, r, &in) {
			return
		}
		in.Client, in.Domain = 0, strings.ToLower(strings.TrimSpace(in.Domain))
		if s.save(w, func(st *State) error {
			a, err := netip.ParseAddr(strings.TrimSpace(in.Address))
			if err != nil || !a.Is4() {
				return errors.New("the address of the DNS server must look like 10.77.0.5")
			}
			if in.Address = a.String(); in.Address == st.Settings.IP() {
				return errors.New("that is this server itself")
			}
			if !winserver.ValidDomain(in.Domain) || in.Domain == st.Settings.Domain {
				return errors.New("enter the name of the Windows domain, such as ad.example.com. It can't be this server's own domain")
			}
			st.addDomain(in)
			return nil
		}) {
			s.changed()
			s.events.add(r.Context(), 0, "DNS questions about "+in.Domain+" go to "+in.Address, nil)
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("DELETE /api/windows/domains/{domain}/{address}", func(w http.ResponseWriter, r *http.Request) {
		d, a := r.PathValue("domain"), r.PathValue("address")
		if s.save(w, func(st *State) error {
			st.Domains = slices.DeleteFunc(st.Domains, func(x domainServer) bool { return x.Domain == d && x.Address == a })
			return nil
		}) {
			s.changed()
			s.events.add(r.Context(), 0, "DNS questions about "+d+" don't go to "+a+" any more", nil)
			writeJSON(w, ok)
		}
	})
}
