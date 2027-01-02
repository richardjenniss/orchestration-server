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
	"net/url"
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

// Desktop is a saved remote terminal: a connection to the desktop, the text
// console or a page of another computer. A client that uses it becomes a thin client.
type Desktop struct {
	proto.Terminal
	Targets // who may use it
}

// DesktopRef is what a client knows of a connection that it may use.
type DesktopRef struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Host  string `json:"host"`
	Saved bool   `json:"saved,omitempty"` // nobody has to type anything, so the client connects by itself
}

func (d *Desktop) ref() DesktopRef {
	return DesktopRef{d.ID, d.Name, d.Type(), d.Where(), !d.Asks()}
}

// terminalHints are for the menu on the client's monitor.
var terminalHints = map[string]string{proto.TerminalRDP: "remote desktop (RDP)", proto.TerminalVNC: "screen of another computer (VNC)", proto.TerminalSPICE: "VM on another computer (SPICE)",
	proto.TerminalX11: "Linux or Unix (X11)", proto.TerminalX2Go: "Linux desktop (X2Go)", proto.TerminalSSH: "text terminal (SSH)", proto.TerminalWeb: "web page"}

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
		if c.Terminal != "" && gone(choiceRDP+c.Terminal) {
			c.Terminal = ""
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
		return errors.New("that remote terminal does not exist any more")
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

// terminalHost checks an address of a remote computer.
func terminalHost(h string) error {
	host, port, err := net.SplitHostPort(h)
	if err != nil {
		host, port = h, "1"
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || !hostRE.MatchString(host) {
		return fmt.Errorf("%q is not an address like 10.77.0.5, pc7.example.com or pc7.example.com:3390", h)
	}
	return nil
}

var vmNumberRE = regexp.MustCompile(`^[1-9][0-9]{1,8}$`)

// onlyOf keeps what this kind of terminal has. The form has more when somebody
// changes the kind in it.
func onlyOf(r *proto.Terminal) (proto.Terminal, error) {
	n := proto.Terminal{ID: r.ID, Name: r.Name, Kind: r.Type(), Layout: r.Layout, Certs: r.Certs}
	address := func() { n.Host, n.AskHost = r.Host, r.AskHost }
	account := func() { n.User, n.Password = r.User, r.Password }
	switch n.Kind {
	case proto.TerminalRDP:
		address()
		account()
		n.Gateway, n.GatewayUser, n.GatewayPassword = r.Gateway, r.GatewayUser, r.GatewayPassword
		n.Sound, n.Microphone, n.Monitors, n.USBDrives, n.Printers, n.PrinterDriver = r.Sound, r.Microphone, r.Monitors, r.USBDrives, r.Printers, r.PrinterDriver
	case proto.TerminalVNC:
		address()
		n.Monitors, n.ViewOnly = r.Monitors, r.ViewOnly
		if n.Open = r.Open; !n.Open {
			n.Password = r.Password
		}
		if n.SSH = r.SSH; n.SSH {
			n.Gateway, n.GatewayUser, n.GatewayPassword = r.Gateway, r.GatewayUser, r.GatewayPassword
		}
	case proto.TerminalSPICE:
		n.Sound = r.Sound
		if n.VM = r.VM; n.VM != "" {
			n.Host = r.Host
			account()
			break
		}
		address()
		if n.Open = r.Open; !n.Open {
			n.Password = r.Password
		}
	case proto.TerminalX11:
		address()
		if n.XDMCP = r.XDMCP; !n.XDMCP {
			account()
			n.Desktop, n.Command, n.OldSSH = r.Desktop, r.Command, r.OldSSH
		}
	case proto.TerminalX2Go:
		address()
		account()
		n.Command = r.Command
	case proto.TerminalSSH:
		address()
		account()
		n.OldSSH, n.Zoom = r.OldSSH, r.Zoom
	case proto.TerminalWeb:
		n.URL, n.Zoom = r.URL, r.Zoom
	default:
		return n, errors.New("unknown kind of remote terminal")
	}
	return n, nil
}

func (d *Desktop) validate() error {
	r := &d.Terminal
	for _, s := range []*string{&r.Host, &r.User, &r.Gateway, &r.GatewayUser, &r.PrinterDriver, &r.VM, &r.Command, &r.URL} {
		*s = strings.TrimSpace(*s)
	}
	n, err := onlyOf(r)
	if err != nil {
		return err
	}
	*r = n
	r.Name = strings.Join(strings.Fields(r.Name), " ")
	if r.Name == "" || len(r.Name) > 40 || unsafeText.MatchString(r.Name) {
		return errors.New("give the remote terminal a name of up to 40 letters, digits and spaces")
	}
	for _, s := range []string{r.User, r.Password, r.GatewayUser, r.GatewayPassword, r.PrinterDriver, r.Command} {
		if utf8.RuneCountInString(s) > 250 || strings.ContainsFunc(s, func(x rune) bool { return x < 32 || x == 127 }) {
			return errors.New("a user name, a password, a command or the name of the driver is too long or has a character that can't be used")
		}
	}
	if r.Layout != "" && keyboard.Get(r.Layout) == nil {
		return errors.New("unknown keyboard layout")
	}
	if r.Zoom != 0 && (r.Zoom < 50 || r.Zoom > 400) {
		return errors.New("the size of the text can be from 50 to 400 percent")
	}
	if r.Kind == proto.TerminalWeb {
		u, err := url.Parse(r.URL)
		if err != nil || u.Scheme != "http" && u.Scheme != "https" || !hostRE.MatchString(u.Hostname()) || len(r.URL) > 2000 || strings.ContainsFunc(r.URL, func(x rune) bool { return x <= 32 || x == 127 }) {
			return errors.New("enter the address of the page, like https://home.example.com:8123/dashboard")
		}
		if u.User != nil {
			return errors.New("the address of the page can't contain a password")
		}
		return nil
	}
	if r.Host != "" {
		if err := terminalHost(r.Host); err != nil {
			return err
		}
	} else if !r.AskHost {
		return errors.New("enter the address of the computer, or let the person at the client enter one")
	}
	if r.VM != "" && !vmNumberRE.MatchString(r.VM) {
		return errors.New("enter the number that the VM has on the Proxmox server, like 101")
	}
	user, _ := r.SignIn()
	if user && r.Password != "" && r.User == "" {
		return errors.New("a saved password needs a user name")
	}
	if r.AskHost && (r.Password != "" || r.Kind != proto.TerminalRDP && r.GatewayPassword != "") {
		return errors.New("a password can't be saved when the person at the client enters the address, because it would be sent to any computer")
	}
	if r.UsesSSH() && (strings.HasPrefix(r.User, "-") || strings.HasPrefix(r.GatewayUser, "-")) {
		return errors.New("a user name can't begin with -")
	}
	if r.Command == "" && (r.Kind == proto.TerminalX2Go || r.Kind == proto.TerminalX11 && !r.XDMCP) {
		return errors.New("enter the command that starts the desktop or the program there")
	}
	if r.Gateway != "" {
		if err := terminalHost(r.Gateway); err != nil {
			return err
		}
	}
	if r.Kind == proto.TerminalRDP {
		if r.Gateway == "" {
			r.GatewayUser, r.GatewayPassword = "", ""
		}
		if (r.GatewayUser == "") != (r.GatewayPassword == "") {
			return errors.New("an account of its own for the gateway needs a user name and a password")
		}
		// FreeRDP gets them in a list with commas.
		if strings.ContainsAny(r.GatewayUser+r.GatewayPassword, `,"'`) {
			return errors.New("the user name and password for the gateway can't contain commas or quotation marks")
		}
	} else if r.GatewayPassword != "" && r.GatewayUser == "" {
		return errors.New("a saved password for the SSH server needs a user name")
	}
	if strings.ContainsAny(r.PrinterDriver, `,"'`) {
		return errors.New("the name of the printer driver can't contain commas or quotation marks")
	}
	if !r.Printers {
		r.PrinterDriver = ""
	}
	return nil
}

func (s *State) checkDesktops() error {
	ids := map[string]bool{}
	for _, d := range s.Desktops {
		if d == nil || !desktopIDRE.MatchString(d.ID) || ids[d.ID] {
			return errors.New("its list of remote terminals is damaged")
		}
		ids[d.ID] = true
		if err := d.validate(); err != nil {
			return err
		}
		for n, pem := range d.Certs {
			if !goodCert(n, pem) {
				return errors.New("its list of remote terminals is damaged")
			}
		}
	}
	return nil
}

func (s *State) putDesktop(d *Desktop) error {
	if slices.ContainsFunc(s.Desktops, func(x *Desktop) bool { return x.ID != d.ID && strings.EqualFold(x.Name, d.Name) }) {
		return errors.New("another remote terminal already has that name")
	}
	if len(d.Groups)+len(d.Clients) > 0 { // it may be for nobody yet
		if err := s.checkTargets(&d.Targets); err != nil {
			return err
		}
	}
	if d.ID != "" {
		old := s.desktop(choiceRDP + d.ID)
		if old == nil {
			return errors.New("that remote terminal does not exist any more")
		}
		d.Certs = old.Certs
		*old = *d
		return nil
	}
	if len(s.Desktops) >= maxDesktops {
		return errors.New("there are too many remote terminals")
	}
	d.ID, d.Certs = "r"+randomHex(4), nil
	s.Desktops = append(s.Desktops, d)
	return nil
}

// ---- saved passwords ----

// keepPasswords fills in the passwords that the web interface never gets. Not
// for another address, which could belong to somebody who collects them.
func (d *Desktop) keepPasswords(old *Desktop) {
	if d.Type() != old.Type() {
		return
	}
	if d.Password == "" && d.User == old.User && d.Host == old.Host {
		d.Password = old.Password
	}
	// Without an SSH server of its own, VNC signs in at the computer itself.
	if d.GatewayPassword == "" && d.GatewayUser == old.GatewayUser && d.Gateway == old.Gateway && (d.Gateway != "" || d.Host == old.Host) {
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
		if x.GatewayPassword != "" && x.Type() == proto.TerminalRDP { // one without the other is refused
			x.GatewayUser = ""
		}
		x.GatewayPassword = ""
		out[i] = &x
	}
	return out
}

// ---- certificates ----

// A client reports the certificate or SSH key of a computer that it sees for the
// first time. From then on, all clients only accept that one.

var (
	certNameRE = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,255}_[0-9]{1,5}\.(pem|ssh)$`)
	sshKeyRE   = regexp.MustCompile(`^[a-z0-9@.-]{1,60} [A-Za-z0-9+/]+={0,2}$`)
)

const maxCerts = 200 // for one connection

func goodCert(name, text string) bool {
	if !certNameRE.MatchString(name) || len(text) >= 32<<10 {
		return false
	}
	if strings.HasSuffix(name, ".ssh") {
		return sshKeyRE.MatchString(text)
	}
	return strings.HasPrefix(text, "-----BEGIN CERTIFICATE-----")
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
		s.events.add(s.ctx, client, "Certificate or key of "+strings.Join(added, ", ")+" saved", nil)
		s.sendDesktops()
	}
}

// certHost turns the name of such a file into an address.
func certHost(n string) string {
	n, key := strings.CutSuffix(strings.TrimSuffix(n, ".pem"), ".ssh")
	i := strings.LastIndexByte(n, '_')
	if i < 0 {
		return n
	}
	host, port := n[:i], n[i+1:]
	if !(port == "3389" && !key || port == "22" && key) {
		host += ":" + port
	}
	if key {
		host += " (SSH key)"
	}
	return host
}

// ---- what the clients get ----

func (d *Desktop) forClient(c *Client) *proto.Terminal {
	r := d.Terminal
	r.Layout = cmp.Or(r.Layout, c.Console.Layout, keyboard.Default)
	r.Client, r.Display = c.Name, c.Display
	return &r
}

// homeDesktop is the one that a client shows whenever nothing else runs on it.
// With the menu on its monitor, that is there instead.
func (s *State) homeDesktop(c *Client, a *agentConn) *proto.Terminal {
	choice := c.onMonitor(a)
	d := s.desktop(choice)
	if a.mode != proto.ModeHypervisor || a.fallback || c.Menu.On || c.Deploy.active() || d == nil || c.desktop(choice) == nil {
		return nil
	}
	return d.forClient(c)
}

// sendDesktop tells a client which remote terminal to show, if that has changed.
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
	if err := a.call(ctx, proto.CmdTerminalHome, home); err != nil {
		if home != nil {
			s.events.add(ctx, id, "Show remote terminal "+home.Name, err)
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

// startDesktop shows a remote terminal now, as it was chosen in the menu.
func (s *Server) startDesktop(ctx context.Context, id int, choice string) error {
	st := s.store.Get()
	c, d := st.client(id), st.desktop(choice)
	if c == nil || d == nil || c.desktop(choice) == nil {
		return errors.New("that remote terminal is not available for this client any more")
	}
	return s.command(ctx, id, "Show remote terminal "+d.Name, proto.CmdTerminalStart, d.forClient(c), 20*time.Second)
}

// retryDesktop connects again after an error, without waiting for the client to.
func (s *Server) retryDesktop(ctx context.Context, id int) error {
	a := s.hub.get(id)
	if a == nil {
		return errOffline
	}
	a.mu.Lock()
	choice, busy := "", false
	if a.status != nil && a.status.Terminal != nil {
		choice, busy = choiceRDP+a.status.Terminal.ID, a.status.Terminal.Busy()
	}
	a.mu.Unlock()
	if choice == "" || busy {
		return errors.New("this client doesn't wait for a remote terminal")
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
	if a.status == nil || !a.status.Terminal.Busy() {
		return nil
	}
	return errors.New("somebody uses a remote terminal on this client")
}

// serveTerminalPack gives clients the programs for remote terminals, and with
// web-page the browser. They load them when they use the first one.
func (s *Server) serveTerminalPack(w http.ResponseWriter, r *http.Request) {
	s.serveAddition(w, r, strings.TrimPrefix(r.URL.Path, "/agent/")+".squashfs")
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
var additions = []string{"remote-desktop.squashfs", "web-page.squashfs", "graphics-amd.squashfs", "graphics-intel.squashfs"}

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
	Where              string   `json:"where"` // the address as people know it
	Asks               bool     `json:"asks"`  // somebody at the client has to type something
	HasPassword        bool     `json:"hasPassword"`
	HasGatewayPassword bool     `json:"hasGatewayPassword"`
	Certificates       []string `json:"certificates"` // addresses whose certificate is known
	UsedBy             []int    `json:"usedBy"`       // clients that may use it
}

func (s *State) desktopViews() []desktopView {
	out := []desktopView{}
	for _, d := range s.Desktops {
		v := desktopView{Desktop: *d, Where: d.Where(), Asks: d.Asks(), HasPassword: d.Password != "", HasGatewayPassword: d.GatewayPassword != "", Certificates: []string{}, UsedBy: []int{}}
		v.Kind, v.Password, v.GatewayPassword, v.Certs = d.Type(), "", "", nil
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

// readDesktop takes what somebody has typed, with the saved passwords that the
// web interface doesn't know. save tells that they want to keep it.
func (s *Server) readDesktop(w http.ResponseWriter, r *http.Request, id string, save bool) (*Desktop, error) {
	var in struct {
		Desktop
		NoPassword        bool `json:"noPassword"` // the person at the client types it
		NoGatewayPassword bool `json:"noGatewayPassword"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		return nil, errors.New("invalid request")
	}
	d := &in.Desktop
	d.ID = id
	had := false
	if old := s.store.Get().desktop(choiceRDP + d.ID); old != nil {
		had = old.Password != ""
		d.keepPasswords(old)
		if !save {
			d.Certs = old.Certs
		}
	}
	if in.NoPassword {
		d.Password = ""
	}
	if in.NoGatewayPassword {
		d.GatewayPassword = ""
	}
	if err := d.validate(); err != nil {
		return nil, err
	}
	if _, needs := d.SignIn(); needs && !in.NoPassword && d.Password == "" {
		if had {
			return nil, errors.New("enter the password again, because the address or the user name has changed")
		}
		return nil, errors.New("enter the password")
	}
	if d.Type() == proto.TerminalVNC && d.SSH && !in.NoGatewayPassword && d.GatewayPassword == "" {
		return nil, errors.New("enter the password for the SSH server")
	}
	return d, nil
}

func (s *Server) desktopRoutes(mux *http.ServeMux) {
	ok := map[string]bool{"ok": true}
	put := func(w http.ResponseWriter, r *http.Request) {
		d, err := s.readDesktop(w, r, r.PathValue("id"), true)
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		if s.save(w, func(st *State) error { return st.putDesktop(d) }) {
			s.events.add(r.Context(), 0, "Remote terminal "+d.Name+" saved", nil)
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
				return errors.New("that remote terminal does not exist any more")
			}
			name = d.Name
			st.Desktops = slices.DeleteFunc(st.Desktops, func(x *Desktop) bool { return x == d })
			return nil
		}) {
			s.events.add(r.Context(), 0, "Remote terminal "+name+" deleted", nil)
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
				return errors.New("that remote terminal does not exist any more")
			}
			name, d.Certs = d.Name, nil
			return nil
		}) {
			s.events.add(r.Context(), 0, "Certificates of the remote terminal "+name+" forgotten", nil)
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
			s.events.add(r.Context(), id, "Picture of remote terminals changed", nil)
			writeJSON(w, ok)
		}
	})
}
