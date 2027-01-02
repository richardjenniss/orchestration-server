package agent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// plan prepares the program for one kind of terminal. It returns a result when
// it is clear already that the connection fails.
func (r *terminalManager) plan(ctx context.Context, c *proto.Terminal, p *place, prog *program) *endResult {
	var err error
	switch c.Type() {
	case proto.TerminalRDP:
		err = r.planRDP(ctx, c, p, prog)
	case proto.TerminalVNC:
		err = r.planVNC(ctx, c, p, prog)
	case proto.TerminalSPICE:
		err = r.planSPICE(ctx, c, p, prog)
	case proto.TerminalX11:
		err = r.planX11(c, p, prog)
	case proto.TerminalX2Go:
		err = r.planX2Go(c, p, prog)
	case proto.TerminalSSH:
		err = r.planSSH(c, p, prog)
	case proto.TerminalWeb:
		err = r.planWeb(ctx, c, p, prog)
	default:
		err = final{errors.New("this client doesn't know this kind of remote terminal. Restart it, so that it loads the version of the server")}
	}
	if err == nil {
		return nil
	}
	return &endResult{err: err, again: !errors.As(err, new(final))}
}

// final is an error that another try would not change.
type final struct{ error }

func (f final) Unwrap() error { return f.error }

func endedFor(format string, a ...any) endResult { return endResult{err: fmt.Errorf(format, a...)} }
func tryAgain(format string, a ...any) endResult { return endResult{fmt.Errorf(format, a...), true} }

// ---- VNC ----

func (r *terminalManager) planVNC(ctx context.Context, c *proto.Terminal, p *place, prog *program) error {
	host, port := c.Address()
	to := host + "::" + strconv.Itoa(port)
	if c.SSH {
		via, viaPort := host, 22
		if c.Gateway != "" {
			via, viaPort = proto.SplitHost(c.Gateway, 22)
		} else {
			host = "localhost" // often nobody else may connect to it
		}
		socket, stop, err := r.tunnel(ctx, c, p, via, viaPort, host, port)
		if err != nil {
			return err
		}
		prog.stop = append(prog.stop, stop)
		to = socket
	}
	prog.args = vncArgs(c, to)
	prog.env = append(prog.env, "VNC_USERNAME="+c.User, "VNC_PASSWORD="+c.Password)
	prog.wm = true
	prog.connected = func(l string) bool { return strings.Contains(l, "Using pixel format") }
	prog.patience = 2 * time.Minute // somebody may have to agree there
	prog.end = func(e ended) endResult { return endOfVNC(e, c.Where()) }
	return nil
}

func vncArgs(c *proto.Terminal, to string) []string {
	mode := "Current"
	if c.Monitors {
		mode = "All"
	}
	return []string{"/usr/bin/xtigervncviewer", "-FullScreen=1", "-FullScreenMode=" + mode, "-AlertOnFatalError=0", "-ReconnectOnError=0", "-RemoteResize=1", "-Shared=1",
		"-MenuKey=", "-AcceptClipboard=0", "-SendClipboard=0", "-SendPrimary=0", "-ViewOnly=" + strconv.FormatBool(c.ViewOnly), "-Log=*:stderr:30", to}
}

func endOfVNC(e ended, host string) endResult {
	switch {
	case e.says("uthentication failure", "uthentication failed", "assword check failed", "Too many security failures", "Too many authentication failures"):
		return endResult{err: errBadLogin}
	case e.says("No matching security types", "no supported security types", "No password configured"):
		return endedFor("%s wants another kind of sign-in than a VNC password", host)
	case e.late:
		return tryAgain("%s doesn't answer as a VNC server", host)
	case e.connected:
		return tryAgain("the connection to %s was lost", host)
	case e.says("nable to resolve", "ame or service not known", "ame resolution"):
		return tryAgain("there is no computer with the name %s", host)
	}
	return tryAgain("%s can't be reached, or no VNC server runs there", host)
}

// ---- SPICE ----

func (r *terminalManager) planSPICE(ctx context.Context, c *proto.Terminal, p *place, prog *program) error {
	host, port := c.Address()
	v := map[string]string{"type": "spice", "host": host, "port": strconv.Itoa(port)}
	if c.Password != "" {
		v["password"] = c.Password
	}
	if c.VM != "" {
		var err error
		if v, err = r.proxmoxSPICE(ctx, c, host, port); err != nil {
			return err
		}
	} else if conn, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port))); err != nil {
		return fmt.Errorf("%s can't be reached, or no SPICE server runs there", host)
	} else {
		conn.Close()
	}
	text, err := viewerFile(v)
	if err != nil {
		return err
	}
	file, err := p.file("vm.vv", text)
	if err != nil {
		return err
	}
	prog.args = []string{"/usr/bin/remote-viewer", "--kiosk", "--kiosk-quit=on-disconnect"}
	if !c.Sound {
		prog.args = append(prog.args, "--spice-disable-audio")
	}
	prog.args = append(prog.args, file)
	prog.env = append(prog.env, "GDK_BACKEND=x11", "NO_AT_BRIDGE=1", "GSETTINGS_BACKEND=memory", "G_MESSAGES_DEBUG=virt-viewer")
	prog.wm = true
	prog.connected = spiceUp
	prog.stuck = spiceStuck
	prog.patience = time.Minute
	prog.end = func(e ended) endResult { return endOfSPICE(e, c.Where()) }
	return nil
}

func spiceUp(l string) bool { return strings.Contains(l, "main channel: opened") }

// spiceStuck tells that remote-viewer only shows a dialog about an error now.
func spiceStuck(l string) bool {
	return strings.Contains(l, "main channel: auth failure") || strings.Contains(l, "main channel: failed to connect")
}

func endOfSPICE(e ended, host string) endResult {
	switch {
	case e.says("auth failure", "authentication failed"):
		return endResult{err: errBadLogin}
	case e.connected:
		return tryAgain("the connection to %s was lost, or the VM was shut down", host)
	}
	return tryAgain("%s doesn't answer as a SPICE server", host)
}

// viewerFile is what remote-viewer reads. It deletes the file itself.
func viewerFile(v map[string]string) (string, error) {
	var b strings.Builder
	b.WriteString("[virt-viewer]\n")
	for _, k := range []string{"type", "host", "port", "tls-port", "password", "proxy", "ca", "host-subject"} {
		if s := v[k]; s != "" {
			if k == "ca" {
				s = strings.ReplaceAll(strings.TrimSpace(s), "\n", `\n`)
			}
			if strings.ContainsAny(s, "\r\n\x00") {
				return "", errors.New("the connection has a character that can't be used")
			}
			b.WriteString(k + "=" + s + "\n")
		}
	}
	return b.String() + "fullscreen=1\ndelete-this-file=1\n", nil
}

// proxmoxSPICE asks a Proxmox server for a ticket to the screen of a VM. It is
// good for half a minute.
func (r *terminalManager) proxmoxSPICE(ctx context.Context, c *proto.Terminal, host string, port int) (map[string]string, error) {
	tc := r.trust(c, host, port)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cl := &http.Client{Transport: &http.Transport{TLSClientConfig: tc, Proxy: nil}}
	defer cl.CloseIdleConnections()
	h := http.Header{}
	ask := func(method, path string, form url.Values, out any) error {
		q, err := http.NewRequestWithContext(ctx, method, fmt.Sprintf("https://%s/api2/json%s", net.JoinHostPort(host, strconv.Itoa(port)), path), strings.NewReader(form.Encode()))
		if err != nil {
			return err
		}
		q.Header = h.Clone()
		if method == "POST" {
			q.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		a, err := cl.Do(q)
		if err != nil {
			if errors.As(err, new(final)) {
				return err
			}
			return fmt.Errorf("%s can't be reached, or it is not a Proxmox server", host)
		}
		defer a.Body.Close()
		b, err := io.ReadAll(io.LimitReader(a.Body, 8<<20))
		if err != nil {
			return err
		}
		switch a.StatusCode {
		case 200:
		case 401:
			return final{errBadLogin}
		case 403:
			return final{fmt.Errorf("this account may not open the console of VM %s", c.VM)}
		default: // Proxmox has the reason in the status line
			_, why, _ := strings.Cut(a.Status, " ")
			return fmt.Errorf("%s says: %s", host, cmp.Or(strings.TrimSpace(why), a.Status))
		}
		if err := json.Unmarshal(b, &struct{ Data any }{out}); err != nil {
			return fmt.Errorf("%s gave an answer that makes no sense", host)
		}
		return nil
	}
	if strings.Contains(c.User, "!") { // user@realm!name is an API token
		h.Set("Authorization", "PVEAPIToken="+c.User+"="+c.Password)
	} else {
		name := c.User
		if !strings.Contains(name, "@") {
			name += "@pam"
		}
		var t struct {
			Ticket string `json:"ticket"`
			CSRF   string `json:"CSRFPreventionToken"`
			TFA    any    `json:"NeedTFA"`
		}
		if err := ask("POST", "/access/ticket", url.Values{"username": {name}, "password": {c.Password}}, &t); err != nil {
			return nil, err
		}
		if t.TFA != nil {
			return nil, final{errors.New("this account wants a second factor. Use an API token of it, such as root@pam!terminal")}
		}
		h.Set("Cookie", "PVEAuthCookie="+url.QueryEscape(t.Ticket))
		h.Set("CSRFPreventionToken", t.CSRF)
	}
	var vms []struct {
		VMID json.Number `json:"vmid"`
		Node string      `json:"node"`
		Type string      `json:"type"`
	}
	if err := ask("GET", "/cluster/resources?type=vm", nil, &vms); err != nil {
		return nil, err
	}
	for _, x := range vms {
		if x.VMID.String() != c.VM {
			continue
		}
		var v map[string]any
		if err := ask("POST", "/nodes/"+url.PathEscape(x.Node)+"/"+url.PathEscape(x.Type)+"/"+c.VM+"/spiceproxy", url.Values{"proxy": {host}}, &v); err != nil {
			return nil, err
		}
		out := map[string]string{}
		for k, s := range v {
			out[k] = fmt.Sprint(s)
			if f, ok := s.(float64); ok {
				out[k] = strconv.Itoa(int(f))
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("%s has no VM %s, or this account may not see it", host, c.VM)
}

// ---- certificates ----

func certName(host string, port int) string { return host + "_" + strconv.Itoa(port) + ".pem" }

// trust checks the certificate of a computer. One that no authority vouches for
// is accepted if it is the first one, and from then on only that one.
func (r *terminalManager) trust(c *proto.Terminal, host string, port int) *tls.Config {
	name := certName(host, port)
	return &tls.Config{InsecureSkipVerify: true, VerifyConnection: func(cs tls.ConnectionState) error {
		if vouched(cs, host) {
			return nil
		}
		got := certText(cs)
		if old := c.Certs[name]; old == "" {
			r.report(c, map[string]string{name: got})
		} else if old != got {
			return final{errOther(host)}
		}
		return nil
	}}
}

func certText(cs tls.ConnectionState) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cs.PeerCertificates[0].Raw}))
}

func vouched(cs tls.ConnectionState, host string) bool {
	pool := x509.NewCertPool()
	for _, x := range cs.PeerCertificates[1:] {
		pool.AddCert(x)
	}
	_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{DNSName: host, Intermediates: pool})
	return err == nil
}

// ---- SSH ----

// askPass gives ssh the password without showing it in the list of processes.
const askPass = "#!/bin/sh\nexec cat \"$HOME/.secret\"\n"

// oldSSH are the methods of devices that are no longer safe enough for ssh itself.
var oldSSH = []string{"-o", "KexAlgorithms=+diffie-hellman-group14-sha1,diffie-hellman-group-exchange-sha1,diffie-hellman-group1-sha1", "-o", "HostKeyAlgorithms=+ssh-rsa",
	"-o", "Ciphers=+aes128-cbc,aes256-cbc,3des-cbc", "-o", "MACs=+hmac-sha1,hmac-sha1-96,hmac-md5", "-o", "RequiredRSASize=1024"}

type sshSetup struct {
	args  []string // up to the computer, without a command
	env   []string
	mark  string // a file that appears once it is signed in
	known string
	log   string
	host  string
}

// ssh prepares a connection with a password.
func (p *place) ssh(c *proto.Terminal, host string, port int, user, password string) (*sshSetup, error) {
	if strings.HasPrefix(user, "-") || strings.ContainsAny(user+password, "\r\n\x00") {
		return nil, final{errors.New("the user name or password has a character that can't be used")}
	}
	if _, err := p.file(".secret", password+"\n"); err != nil {
		return nil, err
	}
	ask, err := p.file("askpass", askPass)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(ask, 0o700); err != nil {
		return nil, err
	}
	known, err := p.file("known_hosts", knownHosts(c.Certs))
	if err != nil {
		return nil, err
	}
	s := &sshSetup{mark: filepath.Join(p.home, "signed-in"), known: known, log: filepath.Join(p.home, "ssh.log"), host: host}
	s.env = []string{"SSH_ASKPASS=" + ask, "SSH_ASKPASS_REQUIRE=force"}
	s.args = []string{"/usr/bin/ssh", "-F", "none", "-E", s.log, "-p", strconv.Itoa(port), "-l", user}
	for _, o := range []string{"StrictHostKeyChecking=accept-new", "UserKnownHostsFile=" + known, "GlobalKnownHostsFile=none", "HashKnownHosts=no", "UpdateHostKeys=no", "CheckHostIP=no",
		"PubkeyAuthentication=no", "PreferredAuthentications=password,keyboard-interactive", "NumberOfPasswordPrompts=1", "ConnectTimeout=15", "ServerAliveInterval=15", "ServerAliveCountMax=3",
		"PermitLocalCommand=yes", "LocalCommand=touch " + s.mark} {
		s.args = append(s.args, "-o", o)
	}
	if c.OldSSH {
		s.args = append(s.args, oldSSH...)
	}
	return s, nil
}

// knownHosts makes ssh's list out of the saved keys.
func knownHosts(certs map[string]string) string {
	out := ""
	for n, key := range certs {
		if n, ok := strings.CutSuffix(n, ".ssh"); ok {
			i := strings.LastIndexByte(n, '_')
			if i < 0 || strings.ContainsAny(key, "\r\n") {
				continue
			}
			if host, port := n[:i], n[i+1:]; port == "22" {
				out += host + " " + key + "\n"
			} else {
				out += "[" + host + "]:" + port + " " + key + "\n"
			}
		}
	}
	return out
}

// hostKeys is the way back.
func hostKeys(list string) map[string]string {
	out := map[string]string{}
	for _, l := range strings.Split(list, "\n") {
		f := strings.Fields(l)
		if len(f) < 3 {
			continue
		}
		host, port := proto.SplitHost(f[0], 22)
		if n := strings.Trim(host, "[]") + "_" + strconv.Itoa(port) + ".ssh"; out[n] == "" {
			out[n] = f[1] + " " + f[2]
		}
	}
	return out
}

func (r *terminalManager) reportKeys(c *proto.Terminal, s *sshSetup) {
	r.report(c, hostKeys(readFile(s.known)))
}

// failed explains why ssh could not connect, or is nil if it did. The caller
// adds what ssh wrote to its log.
func (s *sshSetup) failed(e ended) *endResult {
	e.lines = append(slices.Clone(e.lines), strings.Split(readFile(s.log), "\n")...)
	var res endResult
	switch {
	case e.says("IDENTIFICATION HAS CHANGED", "Host key verification failed"):
		res = endResult{err: errOther(s.host)}
	case e.says("Permission denied", "Too many authentication failures"):
		res = endResult{err: errBadLogin}
	case e.says("Unable to negotiate", "Invalid key length"):
		res = endedFor("%s only knows old kinds of encryption. The administrator can allow them for this remote terminal", s.host)
	case e.says("Could not resolve"):
		res = tryAgain("there is no computer with the name %s", s.host)
	case e.says("administratively prohibited", "open failed"):
		res = endedFor("%s does not pass connections on. Its SSH server has to allow TCP forwarding", s.host)
	case e.connected:
		return nil
	default:
		res = tryAgain("%s can't be reached, or SSH is off there", s.host)
	}
	return &res
}

// tunnel makes a socket on this client that leads through an SSH server.
func (r *terminalManager) tunnel(ctx context.Context, c *proto.Terminal, p *place, via string, viaPort int, host string, port int) (socket string, stop func(), err error) {
	s, err := p.ssh(c, via, viaPort, c.GatewayUser, c.GatewayPassword)
	if err != nil {
		return "", nil, err
	}
	socket = filepath.Join(p.home, "tunnel")
	args := append(s.args[1:], "-N", "-o", "ExitOnForwardFailure=yes", "-L", socket+":"+net.JoinHostPort(host, strconv.Itoa(port)), via)
	cmd := trace.Plain(ctx, s.args[0], args...)
	cmd.Env = append(p.env(), s.env...)
	kill, done, err := p.start(cmd)
	if err != nil {
		return "", nil, err
	}
	up := func() bool { _, err := os.Stat(socket); _, err2 := os.Stat(s.mark); return err == nil && err2 == nil }
	for end := time.Now().Add(30 * time.Second); ; {
		select {
		case <-done:
			f := s.failed(ended{})
			if f.again {
				return "", nil, f.err
			}
			return "", nil, final{f.err}
		case <-ctx.Done():
			kill()
			return "", nil, context.Cause(ctx)
		case <-time.After(100 * time.Millisecond):
		}
		if up() {
			r.reportKeys(c, s)
			return socket, kill, nil
		}
		if time.Now().After(end) {
			kill()
			return "", nil, fmt.Errorf("the SSH server %s doesn't answer", via)
		}
	}
}

func (r *terminalManager) planSSH(c *proto.Terminal, p *place, prog *program) error {
	host, port := c.Address()
	s, err := p.ssh(c, host, port, c.User, c.Password)
	if err != nil {
		return err
	}
	// xterm doesn't tell how its program ended.
	code := filepath.Join(p.home, "code")
	script, err := p.file("run", "\"$@\"\necho $? > "+code+"\n")
	if err != nil {
		return err
	}
	prog.sized = func(p *place) {
		prog.args = append([]string{"/usr/bin/xterm", "-fullscreen", "-fa", "DejaVu Sans Mono", "-fs", strconv.Itoa(fontSize(p.h, c.Zoom)), "-bg", "#101418", "-fg", "#e6e6e6", "-sl", "10000", "-bc",
			"-xrm", "XTerm*allowWindowOps: false", "-xrm", "XTerm*borderWidth: 0", "-tn", "xterm-256color", "-e", "/bin/sh", script}, append(s.args, "-t", host)...)
	}
	prog.args = []string{"/usr/bin/xterm"}
	prog.env = append(prog.env, s.env...)
	prog.wm = true
	prog.mark = s.mark
	prog.up = func() { r.reportKeys(c, s) }
	prog.end = func(e ended) endResult {
		if res := s.failed(e); res != nil {
			return *res
		}
		if strings.TrimSpace(readFile(code)) == "255" {
			return tryAgain("the connection to %s was lost", host)
		}
		return endResult{} // signed out
	}
	return nil
}

// fontSize gives about 50 lines on the monitor.
func fontSize(height, zoom int) int {
	return max(6, 11*max(height, 768)/1080*cmp.Or(zoom, 100)/100)
}

// ---- X11 ----

func (r *terminalManager) planX11(c *proto.Terminal, p *place, prog *program) error {
	host, port := c.Address()
	if c.XDMCP {
		// The other computer connects to our X server, which then only lets that one in.
		prog.x = []string{"-listen", "tcp", "-once", "-port", strconv.Itoa(port), "-query", host}
		prog.look = xUsed
		prog.patience = 45 * time.Second
		prog.end = func(e ended) endResult {
			if !e.connected {
				return tryAgain("%s doesn't offer a login screen (XDMCP), or a firewall is in the way", host)
			}
			return endResult{again: true} // the next login screen
		}
		return nil
	}
	s, err := p.ssh(c, host, port, c.User, c.Password)
	if err != nil {
		return err
	}
	prog.args = append(s.args, "-Y", "-C", "-o", "ExitOnForwardFailure=yes", host, c.Command)
	prog.env = append(prog.env, s.env...)
	prog.wm = !c.Desktop
	prog.mark = s.mark
	prog.up = func() { r.reportKeys(c, s) }
	prog.end = func(e ended) endResult { return endOfX11(s, e, c) }
	return nil
}

func endOfX11(s *sshSetup, e ended, c *proto.Terminal) endResult {
	if res := s.failed(e); res != nil {
		return *res
	}
	if log := readFile(s.log); strings.Contains(log, "X11 forwarding request failed") {
		return endedFor("%s does not allow X11 over SSH. Its SSH server needs X11Forwarding and the program xauth", s.host)
	}
	switch {
	case e.code == 127:
		return endedFor("%s has no program %s", s.host, strings.Fields(c.Command + " ?")[0])
	case e.code == 255:
		return tryAgain("the connection to %s was lost", s.host)
	case e.says("annot open display", "an't open display"):
		return endedFor("%s does not allow X11 over SSH. Its SSH server needs X11Forwarding and the program xauth", s.host)
	}
	return endResult{}
}

// xUsed tells whether another computer has a connection to the X server.
func xUsed(display string) bool {
	n, err := strconv.Atoi(strings.TrimPrefix(display, ":"))
	if err != nil {
		return false
	}
	return tcpInUse(readFile("/proc/net/tcp")+"\n"+readFile("/proc/net/tcp6"), 6000+n)
}

func tcpInUse(table string, port int) bool {
	end := fmt.Sprintf(":%04X", port)
	for _, l := range strings.Split(table, "\n") {
		if f := strings.Fields(l); len(f) > 3 && strings.HasSuffix(f[1], end) && f[3] == "01" {
			return true
		}
	}
	return false
}

// ---- X2Go ----

//go:embed terminal_x2go.sh
var x2goScript string

func (r *terminalManager) planX2Go(c *proto.Terminal, p *place, prog *program) error {
	host, port := c.Address()
	s, err := p.ssh(c, host, port, c.User, c.Password)
	if err != nil {
		return err
	}
	script, err := p.file("x2go.sh", x2goScript)
	if err != nil {
		return err
	}
	prog.args = append([]string{"/bin/sh", script}, append(s.args, host)...)
	prog.env = append(append(prog.env, s.env...), x2goEnv(c)...)
	prog.sized = func(p *place) { prog.env = append(prog.env, fmt.Sprintf("GEOMETRY=%dx%d", p.w, p.h)) }
	prog.wm = true
	prog.connected = func(l string) bool { return l == "orch: connected" }
	prog.up = func() { r.reportKeys(c, s) }
	prog.patience = 2 * time.Minute
	prog.end = func(e ended) endResult { return endOfX2Go(s, e, c.Command) }
	return nil
}

// x2goEnv is what the script needs to know. X2Go's own scripts can't take a
// command with blanks.
func x2goEnv(c *proto.Terminal) []string {
	layout, variant := xkbLayout(c.Layout)
	if variant != "" {
		layout += "(" + variant + ")"
	}
	return []string{"COMMAND=" + c.Command, "LAYOUT=" + layout, "QUOTED='" + strings.NewReplacer(" ", "X2GO_SPACE_CHAR", "'", `'\''`).Replace(c.Command) + "'"}
}

func endOfX2Go(s *sshSetup, e ended, command string) endResult {
	if !e.connected && !e.says("orch: ") {
		if res := s.failed(e); res != nil {
			return *res
		}
	}
	switch {
	case e.says("orch: ended"):
		return endResult{}
	case e.says("orch: taken"):
		return endedFor("this session goes on at another computer")
	case e.says("orch: missing"):
		return endedFor("%s has no X2Go server. The package x2goserver has to be installed there", s.host)
	case e.says("orch: lost"), e.connected:
		return tryAgain("the connection to %s was lost", s.host)
	case e.late:
		return tryAgain("%s did not start the session in time", s.host)
	case strings.Contains(readFile(s.log), "administratively prohibited"):
		return endedFor("%s does not pass connections on. Its SSH server has to allow TCP forwarding", s.host)
	}
	return tryAgain("%s could not start %s", s.host, command)
}

// ---- web page ----

// webRules keep people on the page: no files of this client, no settings and
// nothing that stays on it.
const webRules = `{"URLBlocklist":["file://*","chrome://*","view-source:*"],"DeveloperToolsAvailability":2,"DownloadRestrictions":3,"PasswordManagerEnabled":false,"TranslateEnabled":false,
"BrowserSignin":0,"SyncDisabled":true,"AutofillAddressEnabled":false,"AutofillCreditCardEnabled":false,"MetricsReportingEnabled":false,"BackgroundModeEnabled":false,"PrintingEnabled":false,
"DefaultNotificationsSetting":2,"DefaultGeolocationSetting":2,"AllowFileSelectionDialogs":false,"ExtensionInstallBlocklist":["*"],"ComponentUpdatesEnabled":false}
`

const webRulesDir = "/etc/chromium/policies/managed"

func (r *terminalManager) planWeb(ctx context.Context, c *proto.Terminal, p *place, prog *program) error {
	u, err := url.Parse(c.URL)
	if err != nil {
		return final{err}
	}
	host, port := c.Address()
	key := ""
	// The page is only shown when its server answers, so nobody sees an error of the browser.
	conn, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if dns := (*net.DNSError)(nil); errors.As(err, &dns) && dns.IsNotFound {
		return fmt.Errorf("there is no computer with the name %s", host)
	} else if err != nil {
		return fmt.Errorf("%s can't be reached, or no web server runs there", host)
	}
	defer conn.Close()
	if u.Scheme == "https" {
		tc := r.trust(c, host, port)
		tc.ServerName = host
		t := tls.Client(conn, tc)
		conn.SetDeadline(time.Now().Add(15 * time.Second))
		if err := t.HandshakeContext(ctx); err != nil {
			if errors.As(err, new(final)) {
				return err
			}
			return fmt.Errorf("%s has no secure connection: %w", host, err)
		}
		if cs := t.ConnectionState(); !vouched(cs, host) {
			h := sha256.Sum256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo)
			key = base64.StdEncoding.EncodeToString(h[:])
		}
	}
	if err := os.MkdirAll(webRulesDir, 0o755); err != nil {
		return err
	}
	rules := filepath.Join(webRulesDir, "orchestration.json")
	if old, _ := os.ReadFile(rules); !bytes.Equal(old, []byte(webRules)) {
		if err := os.WriteFile(rules, []byte(webRules), 0o644); err != nil {
			return err
		}
	}
	prog.args = webArgs(c, p.home, key)
	prog.env = append(prog.env, "NO_AT_BRIDGE=1")
	prog.wm = true
	began := time.Now()
	prog.look = func(string) bool { return time.Since(began) > 3*time.Second }
	prog.end = func(e ended) endResult {
		if !e.connected {
			return tryAgain("the web browser could not start")
		}
		return endResult{again: true} // somebody closed it
	}
	return nil
}

func webArgs(c *proto.Terminal, home, key string) []string {
	a := []string{"/usr/lib/chromium/chromium", "--kiosk", "--ozone-platform=x11", "--user-data-dir=" + filepath.Join(home, "web"), "--no-first-run", "--no-default-browser-check", "--noerrdialogs",
		"--disable-gpu", "--disable-dev-shm-usage", "--password-store=basic", "--disable-breakpad", "--disable-session-crashed-bubble", "--autoplay-policy=no-user-gesture-required"}
	if c.Zoom != 0 && c.Zoom != 100 {
		a = append(a, fmt.Sprintf("--force-device-scale-factor=%.2f", float64(c.Zoom)/100))
	}
	if !c.Sound {
		a = append(a, "--mute-audio")
	}
	if key != "" {
		a = append(a, "--ignore-certificate-errors-spki-list="+key)
	}
	return append(a, c.URL)
}
