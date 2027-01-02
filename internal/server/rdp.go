package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/richardjenniss/orchestration-server/internal/keyboard"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Desktop is a connection to the remote desktop of another computer. A client
// that uses it becomes a thin client.
type Desktop struct {
	proto.RDP
	Targets // who may use it
}

// DesktopRef is what a client knows of a connection that it may use.
type DesktopRef struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Host  string `json:"host"`
	Saved bool   `json:"saved,omitempty"` // with its password, so the client connects by itself
}

func (d *Desktop) ref() DesktopRef { return DesktopRef{d.ID, d.Name, d.Host, d.Password != ""} }

// choiceRDP and the ID of a connection is a boot choice. The client runs the
// same system as for VMs.
const choiceRDP = "rdp:"

func showsDesktop(choice string) bool { return strings.HasPrefix(choice, choiceRDP) }

const maxDesktops = 200

// desktop finds a connection by its boot choice.
func (s *State) desktop(choice string) *Desktop {
	for _, d := range s.Desktops {
		if choiceRDP+d.ID == choice {
			return d
		}
	}
	return nil
}

func (c *Client) desktop(choice string) *DesktopRef {
	for i := range c.Desktops {
		if choiceRDP+c.Desktops[i].ID == choice {
			return &c.Desktops[i]
		}
	}
	return nil
}

// followDesktops writes down for each client which connections it may use. It
// runs after every change, because groups change too. A client whose usual
// choice is gone runs the hypervisor instead.
func (s *State) followDesktops() {
	if slices.Contains(s.Desktops, nil) || slices.Contains(s.Clients, nil) || slices.Contains(s.Groups, nil) {
		return // a damaged backup, which is refused later
	}
	for _, d := range s.Desktops {
		d.Groups = slices.DeleteFunc(append([]string{}, d.Groups...), func(id string) bool { return s.group(id) == nil })
		d.Clients = slices.DeleteFunc(append([]int{}, d.Clients...), func(id int) bool { return s.client(id) == nil })
	}
	refs := map[int][]DesktopRef{}
	for _, d := range s.Desktops {
		for _, c := range s.targets(d.Targets) {
			refs[c.ID] = append(refs[c.ID], d.ref())
		}
	}
	for _, c := range s.Clients {
		c.Desktops = refs[c.ID]
		gone := func(choice string) bool { return showsDesktop(choice) && c.desktop(choice) == nil }
		if gone(c.Orchestration) {
			c.Orchestration = OrchHypervisor
		}
		if c.Next != nil && gone(c.Next.Choice) {
			c.Next = nil
		}
		if c.Back != nil && gone(c.Back.Choice) {
			c.Back.Choice = OrchHypervisor
		}
	}
}

// addDesktop lets one client use a connection. It only changes c, so that it
// can be tried. keepDesktops makes it last.
func (s *State) addDesktop(c *Client, choice string) error {
	d := s.desktop(choice)
	if d == nil {
		return errors.New("that remote desktop does not exist any more")
	}
	if c.desktop(choice) == nil {
		c.Desktops = append(slices.Clone(c.Desktops), d.ref())
	}
	return nil
}

func (s *State) keepDesktops(c *Client) {
	for _, r := range c.Desktops {
		d := s.desktop(choiceRDP + r.ID)
		if d != nil && !slices.Contains(s.targets(d.Targets), c) {
			d.Clients = append(d.Clients, c.ID)
			slices.Sort(d.Clients)
		}
	}
}

// ---- checks ----

var desktopIDRE = regexp.MustCompile(`^r[0-9a-f]{8}$`)

// rdpHost checks an address of a remote computer.
func rdpHost(h string) error {
	host, port, err := net.SplitHostPort(h)
	if err != nil {
		host, port = h, "3389"
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || !hostRE.MatchString(host) {
		return fmt.Errorf("%q is not an address like 10.77.0.5, pc7.example.com or pc7.example.com:3390", h)
	}
	return nil
}

func (d *Desktop) validate() error {
	r := &d.RDP
	r.Client, r.Display = "", proto.Display{} // these belong to the client
	r.Name = strings.Join(strings.Fields(r.Name), " ")
	if r.Name == "" || len(r.Name) > 40 || unsafeText.MatchString(r.Name) {
		return errors.New("give the remote desktop a name of up to 40 letters, digits and spaces")
	}
	for _, s := range []*string{&r.Host, &r.User, &r.Gateway, &r.GatewayUser, &r.PrinterDriver} {
		*s = strings.TrimSpace(*s)
	}
	for _, s := range []string{r.User, r.Password, r.GatewayUser, r.GatewayPassword, r.PrinterDriver} {
		if utf8.RuneCountInString(s) > 250 || strings.ContainsFunc(s, func(x rune) bool { return x < 32 || x == 127 }) {
			return errors.New("a user name, a password or the name of the driver is too long or has a character that can't be used")
		}
	}
	if r.Host != "" {
		if err := rdpHost(r.Host); err != nil {
			return err
		}
	} else if !r.AskHost {
		return errors.New("enter the address of the computer, or let the person at the client enter one")
	}
	if r.Password != "" && r.User == "" {
		return errors.New("a saved password needs a user name")
	}
	if r.Password != "" && r.AskHost {
		return errors.New("a password can't be saved when the person at the client enters the address, because it would be sent to any computer")
	}
	if r.Gateway == "" {
		r.GatewayUser, r.GatewayPassword = "", ""
	} else {
		if err := rdpHost(r.Gateway); err != nil {
			return err
		}
		if (r.GatewayUser == "") != (r.GatewayPassword == "") {
			return errors.New("an account of its own for the gateway needs a user name and a password")
		}
		// FreeRDP gets them in a list with commas.
		if strings.ContainsAny(r.GatewayUser+r.GatewayPassword, `,"'`) {
			return errors.New("the user name and password for the gateway can't contain commas or quotation marks")
		}
	}
	if strings.ContainsAny(r.PrinterDriver, `,"'`) {
		return errors.New("the name of the printer driver can't contain commas or quotation marks")
	}
	if !r.Printers {
		r.PrinterDriver = ""
	}
	if r.Layout != "" && keyboard.Get(r.Layout) == nil {
		return errors.New("unknown keyboard layout")
	}
	return nil
}

func (s *State) checkDesktops() error {
	ids := map[string]bool{}
	for _, d := range s.Desktops {
		if d == nil || !desktopIDRE.MatchString(d.ID) || ids[d.ID] {
			return errors.New("its list of remote desktops is damaged")
		}
		ids[d.ID] = true
		if err := d.validate(); err != nil {
			return err
		}
		for n, pem := range d.Certs {
			if !goodCert(n, pem) {
				return errors.New("its list of remote desktops is damaged")
			}
		}
	}
	return nil
}

func (s *State) putDesktop(d *Desktop) error {
	if slices.ContainsFunc(s.Desktops, func(x *Desktop) bool { return x.ID != d.ID && strings.EqualFold(x.Name, d.Name) }) {
		return errors.New("another remote desktop already has that name")
	}
	if len(d.Groups)+len(d.Clients) > 0 { // it may be for nobody yet
		if err := s.checkTargets(&d.Targets); err != nil {
			return err
		}
	}
	if d.ID != "" {
		old := s.desktop(choiceRDP + d.ID)
		if old == nil {
			return errors.New("that remote desktop does not exist any more")
		}
		d.Certs = old.Certs
		*old = *d
		return nil
	}
	if len(s.Desktops) >= maxDesktops {
		return errors.New("there are too many remote desktops")
	}
	d.ID, d.Certs = "r"+randomHex(4), nil
	s.Desktops = append(s.Desktops, d)
	return nil
}

// ---- saved passwords ----

// keepPasswords fills in the passwords that the web interface never gets. Not
// for another address, which could belong to somebody who collects them.
func (d *Desktop) keepPasswords(old *Desktop) {
	if d.Password == "" && d.User == old.User && d.Host == old.Host {
		d.Password = old.Password
	}
	if d.GatewayPassword == "" && d.GatewayUser == old.GatewayUser && d.Gateway == old.Gateway {
		d.GatewayPassword = old.GatewayPassword
	}
}

// keepDesktopPasswords is for a backup without a password, which has none of them.
func (s *State) keepDesktopPasswords(old *State) {
	for _, d := range s.Desktops {
		if o := old.desktop(choiceRDP + d.ID); o != nil && !d.AskHost {
			d.keepPasswords(o)
		}
	}
}

func withoutPasswords(l []*Desktop) []*Desktop {
	out := slices.Clone(l)
	for i, d := range l {
		x := *d
		x.Password = ""
		if x.GatewayPassword != "" { // one without the other is refused
			x.GatewayUser, x.GatewayPassword = "", ""
		}
		out[i] = &x
	}
	return out
}

// ---- certificates ----

// A client reports the certificate of a computer that it sees for the first
// time. From then on, all clients only accept that one.

var certNameRE = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,255}_[0-9]{1,5}\.pem$`)

const maxCerts = 200 // for one connection

func goodCert(name, pem string) bool {
	return certNameRE.MatchString(name) && len(pem) < 32<<10 && strings.HasPrefix(pem, "-----BEGIN CERTIFICATE-----")
}

func (s *Server) learnCerts(client int, id string, l map[string]string) {
	var added []string
	err := s.store.Update(func(st *State) error {
		c, d := st.client(client), st.desktop(choiceRDP+id)
		if c == nil || d == nil || c.desktop(choiceRDP+id) == nil {
			return errors.New("not its own")
		}
		for n, pem := range l {
			if goodCert(n, pem) && d.Certs[n] == "" && len(d.Certs) < maxCerts {
				if d.Certs == nil {
					d.Certs = map[string]string{}
				}
				d.Certs[n] = pem
				added = append(added, certHost(n))
			}
		}
		if len(added) == 0 {
			return errors.New("nothing new")
		}
		return nil
	})
	if err == nil {
		s.events.add(s.ctx, client, "Certificate of "+strings.Join(added, ", ")+" saved", nil)
		s.sendDesktops()
	}
}

// certHost turns the name of FreeRDP's file into an address.
func certHost(n string) string {
	n = strings.TrimSuffix(n, ".pem")
	i := strings.LastIndexByte(n, '_')
	if i < 0 {
		return n
	}
	if n[i+1:] == "3389" {
		return n[:i]
	}
	return n[:i] + ":" + n[i+1:]
}

// ---- what the clients get ----

func (d *Desktop) forClient(c *Client) *proto.RDP {
	r := d.RDP
	r.Layout = cmp.Or(r.Layout, c.Console.Layout, keyboard.Default)
	r.Client, r.Display = c.Name, c.Display
	return &r
}

// homeDesktop is the one that a client shows whenever nothing else runs on it.
// With the menu on its monitor, that is there instead.
func (s *State) homeDesktop(c *Client, a *agentConn) *proto.RDP {
	choice := c.Orchestration
	if a.once && c.LastStart != nil {
		choice = c.LastStart.Choice
	}
	d := s.desktop(choice)
	if a.mode != proto.ModeHypervisor || a.fallback || c.Menu.On || c.Deploy.active() || d == nil || c.desktop(choice) == nil {
		return nil
	}
	return d.forClient(c)
}

// sendDesktop tells a client which remote desktop to show, if that has changed.
func (s *Server) sendDesktop(id int, a *agentConn) {
	a.homeMu.Lock()
	defer a.homeMu.Unlock()
	st := s.store.Get()
	c := st.client(id)
	if c == nil || a.mode != proto.ModeHypervisor || a.version != Version {
		return // one that runs another version gets it after its restart
	}
	home := st.homeDesktop(c, a)
	b, _ := json.Marshal(home)
	if bytes.Equal(a.home, b) {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
	defer cancel()
	if err := a.call(ctx, proto.CmdRDPHome, home); err != nil {
		if home != nil {
			s.events.add(ctx, id, "Show remote desktop "+home.Name, err)
		}
		return
	}
	a.home = b
}

// sendDesktops is sendDesktop for all clients. It runs after every change.
func (s *Server) sendDesktops() {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	for id, a := range s.hub.conns {
		if a.mode == proto.ModeHypervisor && a.local == nil {
			go s.sendDesktop(id, a)
		}
	}
}

// startDesktop shows a remote desktop now, as it was chosen in the menu.
func (s *Server) startDesktop(ctx context.Context, id int, choice string) error {
	st := s.store.Get()
	c, d := st.client(id), st.desktop(choice)
	if c == nil || d == nil || c.desktop(choice) == nil {
		return errors.New("that remote desktop is not available for this client any more")
	}
	return s.command(ctx, id, "Show remote desktop "+d.Name, proto.CmdRDPStart, d.forClient(c), 20*time.Second)
}

// retryDesktop connects again after an error, without waiting for the client to.
func (s *Server) retryDesktop(ctx context.Context, id int) error {
	a := s.hub.get(id)
	if a == nil {
		return errOffline
	}
	a.mu.Lock()
	choice, busy := "", false
	if a.status != nil && a.status.RDP != nil {
		choice, busy = choiceRDP+a.status.RDP.ID, a.status.RDP.Busy()
	}
	a.mu.Unlock()
	if choice == "" || busy {
		return errors.New("this client doesn't wait for a remote desktop")
	}
	return s.startDesktop(ctx, id, choice)
}

func (s *Server) desktopBusy(id int) error {
	a := s.hub.get(id)
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.status == nil || !a.status.RDP.Busy() {
		return nil
	}
	return errors.New("somebody uses a remote desktop on this client")
}

const desktopProgram = "remote-desktop.squashfs"

// serveDesktopProgram gives clients what a remote desktop needs. They load it
// when they use the first one.
func (s *Server) serveDesktopProgram(w http.ResponseWriter, r *http.Request) {
	s.serveAddition(w, r, desktopProgram)
}

// serveGraphics gives clients the driver of their graphics chip, see graphics.go of the agent.
func (s *Server) serveGraphics(w http.ResponseWriter, r *http.Request) {
	p := r.PathValue("pack")
	if p != "intel" && p != "amd" {
		http.NotFound(w, r)
		return
	}
	s.serveAddition(w, r, "graphics-"+p+".squashfs")
}

// additions are the files of serveAddition.
var additions = []string{desktopProgram, "graphics-amd.squashfs", "graphics-intel.squashfs"}

// missingAdditions is empty on a server that is complete.
func (s *Server) missingAdditions() []string {
	return slices.DeleteFunc(slices.Clone(additions), func(f string) bool { return s.addition(f) != "" })
}

// addition finds such a file. It is part of the server's own system. Beside the
// clients' boot files it would be lost on a local drive, where updates from
// version 1.15 and older copy only the clientFiles.
func (s *Server) addition(name string) string {
	for _, d := range []string{s.cfg.AddDir, s.cfg.BootDir} {
		if f := filepath.Join(d, name); d != "" {
			if _, err := os.Stat(f); err == nil {
				return f
			}
		}
	}
	return ""
}

// serveAddition gives clients a file that adds something to their system.
func (s *Server) serveAddition(w http.ResponseWriter, r *http.Request, name string) {
	t := bearer(r)
	if !tokenRE.MatchString(t) || !slices.ContainsFunc(s.store.Get().Clients, func(c *Client) bool { return c.Token == t }) {
		http.Error(w, "unknown key", http.StatusForbidden)
		return
	}
	file := s.addition(name)
	if file == "" {
		http.Error(w, "this server has no "+name, http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeFile(w, r, file)
}

// ---- web interface ----

type desktopView struct {
	Desktop
	HasPassword        bool     `json:"hasPassword"`
	HasGatewayPassword bool     `json:"hasGatewayPassword"`
	Certificates       []string `json:"certificates"` // addresses whose certificate is known
	UsedBy             []int    `json:"usedBy"`       // clients that may use it
}

func (s *State) desktopViews() []desktopView {
	out := []desktopView{}
	for _, d := range s.Desktops {
		v := desktopView{Desktop: *d, HasPassword: d.Password != "", HasGatewayPassword: d.GatewayPassword != "", Certificates: []string{}, UsedBy: []int{}}
		v.Password, v.GatewayPassword, v.Certs = "", "", nil
		for _, n := range slices.Sorted(maps.Keys(d.Certs)) {
			v.Certificates = append(v.Certificates, certHost(n))
		}
		for _, c := range s.targets(d.Targets) {
			v.UsedBy = append(v.UsedBy, c.ID)
		}
		out = append(out, v)
	}
	return out
}

func (s *Server) desktopRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	put := func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Desktop
			NoPassword bool `json:"noPassword"` // the person at the client types it
		}
		if !readJSON(w, r, &in) {
			return
		}
		d := &in.Desktop
		d.ID = r.PathValue("id")
		had := false
		if old := s.store.Get().desktop(choiceRDP + d.ID); old != nil {
			had = old.Password != ""
			d.keepPasswords(old)
		}
		if in.NoPassword {
			d.Password = ""
		} else if d.Password == "" {
			msg := "enter the password to save"
			if had {
				msg = "enter the password again, because the address or the user name has changed"
			}
			httpError(w, http.StatusBadRequest, errors.New(msg))
			return
		}
		if err := d.validate(); err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		if s.save(w, func(st *State) error { return st.putDesktop(d) }) {
			s.events.add(r.Context(), 0, "Remote desktop "+d.Name+" saved", nil)
			s.menuChanged(0)
			writeJSON(w, map[string]string{"id": d.ID})
		}
	}
	mux.HandleFunc("POST /api/desktops", put)
	mux.HandleFunc("PUT /api/desktops/{id}", put)
	mux.HandleFunc("DELETE /api/desktops/{id}", func(w http.ResponseWriter, r *http.Request) {
		name := ""
		if s.save(w, func(st *State) error {
			d := st.desktop(choiceRDP + r.PathValue("id"))
			if d == nil {
				return errors.New("that remote desktop does not exist any more")
			}
			name = d.Name
			st.Desktops = slices.DeleteFunc(st.Desktops, func(x *Desktop) bool { return x == d })
			return nil
		}) {
			s.events.add(r.Context(), 0, "Remote desktop "+name+" deleted", nil)
			s.menuChanged(0)
			writeJSON(w, ok)
		}
	})
	// A computer that was set up again has a new certificate.
	mux.HandleFunc("DELETE /api/desktops/{id}/certificates", func(w http.ResponseWriter, r *http.Request) {
		name := ""
		if s.save(w, func(st *State) error {
			d := st.desktop(choiceRDP + r.PathValue("id"))
			if d == nil {
				return errors.New("that remote desktop does not exist any more")
			}
			name, d.Certs = d.Name, nil
			return nil
		}) {
			s.events.add(r.Context(), 0, "Certificates of the remote desktop "+name+" forgotten", nil)
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("PUT /api/clients/{id}/display", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		var in proto.Display
		if !found || !readJSON(w, r, &in) {
			return
		}
		if s.save(w, func(st *State) error {
			c := st.client(id)
			if c == nil {
				return errors.New("no such client")
			}
			c.Display = in
			return nil
		}) {
			s.events.add(r.Context(), id, "Picture of remote desktops changed", nil)
			writeJSON(w, ok)
		}
	})
}
