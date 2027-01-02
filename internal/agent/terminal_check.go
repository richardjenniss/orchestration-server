package agent

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/des"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// The server asks here whether the other computer of a terminal is ready. Both
// ways talk the language of its service, because an open port says little.

// errNothingToCheck is for a terminal whose address the person at the client enters.
var errNothingToCheck = errors.New("the address is entered at the client")

// CheckTerminal tells whether the service answers. It never signs in, so it
// can't lock an account.
func CheckTerminal(ctx context.Context, t *proto.Terminal) error {
	if t.Type() != proto.TerminalWeb && t.Host == "" && t.Gateway == "" {
		return errNothingToCheck
	}
	host, port := t.Address()
	switch t.Type() {
	case proto.TerminalRDP:
		if t.Gateway != "" {
			host, port = proto.SplitHost(t.Gateway, 443)
			_, err := askWeb(ctx, t, "https://"+net.JoinHostPort(host, strconv.Itoa(port))+"/")
			return named(err, "the gateway")
		}
		_, err := rdpOffers(ctx, host, port)
		return err
	case proto.TerminalVNC:
		if t.SSH {
			return sshAnswers(ctx, t)
		}
		c, err := reach(ctx, host, port)
		if err != nil {
			return err
		}
		defer c.Close()
		_, err = vncVersion(c, host)
		return err
	case proto.TerminalSPICE:
		if t.VM != "" {
			_, err := askWeb(ctx, t, "https://"+net.JoinHostPort(host, strconv.Itoa(port))+"/")
			return err
		}
		c, err := reach(ctx, host, port)
		if err != nil {
			return err
		}
		defer c.Close()
		_, err = spiceLink(c, host)
		return err
	case proto.TerminalX11:
		if t.XDMCP {
			return xdmcpQuery(ctx, host, port)
		}
	case proto.TerminalWeb:
		_, err := askWeb(ctx, t, t.URL)
		return err
	}
	return sshAnswers(ctx, t)
}

func named(err error, what string) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", what, err)
}

// TestTerminal signs in once, without taking a session from anybody. note says
// what was seen, or why the sign-in itself can't be tested. system and pack are
// the files with the clients' system and with the programs for it.
func TestTerminal(ctx context.Context, t *proto.Terminal, system, pack string) (note string, err error) {
	if t.Type() != proto.TerminalWeb && t.Host == "" {
		return "", errNothingToCheck
	}
	host, port := t.Address()
	switch t.Type() {
	case proto.TerminalRDP:
		if t.Gateway == "" {
			nla, err := rdpOffers(ctx, host, port)
			if err != nil {
				return "", err
			}
			if !nla {
				return "It answers. It only asks for the account on its own login screen, so the sign-in can't be tested from here.", nil
			}
		}
		if err := rdpSignIn(ctx, t, system, pack); err != nil {
			return "", err
		}
		return "", nil
	case proto.TerminalVNC:
		if !t.SSH {
			c, err := reach(ctx, host, port)
			if err != nil {
				return "", err
			}
			defer c.Close()
			return vncSignIn(c, host, t.Password)
		}
		via, viaPort := host, 22
		if t.Gateway != "" {
			via, viaPort = proto.SplitHost(t.Gateway, 22)
		} else {
			host = "localhost"
		}
		s, err := sshSignIn(ctx, t, via, viaPort, t.GatewayUser, t.GatewayPassword)
		if err != nil {
			return "", fmt.Errorf("SSH: %w", err)
		}
		defer s.Close()
		c, err := s.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return "", fmt.Errorf("the sign-in to the SSH server %s works, but no VNC server answers behind it", via)
		}
		defer c.Close()
		stop := context.AfterFunc(ctx, func() { s.Close() }) // these connections have no deadline
		defer stop()
		return vncSignIn(c, t.Where(), t.Password)
	case proto.TerminalSPICE:
		if t.VM != "" {
			_, err := (&terminalManager{certs: make(chan terminalCerts, 1)}).proxmoxSPICE(ctx, t, host, port)
			return "", err
		}
		c, err := reach(ctx, host, port)
		if err != nil {
			return "", err
		}
		defer c.Close()
		return "", spiceSignIn(c, host, t.Password)
	case proto.TerminalWeb:
		return askWeb(ctx, t, t.URL)
	case proto.TerminalX11:
		if t.XDMCP {
			if err := xdmcpQuery(ctx, host, port); err != nil {
				return "", err
			}
			return "It offers its login screen. The sign-in happens there, so it can't be tested from here.", nil
		}
	}
	s, err := sshSignIn(ctx, t, host, port, t.User, t.Password)
	if err != nil {
		return "", err
	}
	defer s.Close()
	stop := context.AfterFunc(ctx, func() { s.Close() })
	defer stop()
	return "", sshHas(s, t, host)
}

// reach connects to a service. Nothing there may take longer than ctx.
func reach(ctx context.Context, host string, port int) (net.Conn, error) {
	c, err := (&net.Dialer{Timeout: 8 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	var dns *net.DNSError
	switch {
	case err == nil:
	case errors.As(err, &dns) && dns.IsNotFound:
		return nil, fmt.Errorf("there is no computer with the name %s", host)
	case strings.Contains(err.Error(), "refused"):
		return nil, fmt.Errorf("%s is on, but nothing answers on port %d", host, port)
	default:
		return nil, fmt.Errorf("%s can't be reached on port %d. It is off, or a firewall is in the way", host, port)
	}
	end, ok := ctx.Deadline()
	if !ok {
		end = time.Now().Add(20 * time.Second)
	}
	c.SetDeadline(end)
	return c, nil
}

func noService(host, what string) error {
	return fmt.Errorf("something else than %s answers on that port of %s", what, host)
}

// ---- RDP ----

// rdpOffers asks for the kinds of security. nla tells that the account is
// checked before there is a session.
func rdpOffers(ctx context.Context, host string, port int) (nla bool, err error) {
	c, err := reach(ctx, host, port)
	if err != nil {
		return false, err
	}
	defer c.Close()
	// A connection request with TLS, CredSSP and its later version.
	c.Write([]byte{3, 0, 0, 19, 14, 0xe0, 0, 0, 0, 0, 0, 1, 0, 8, 0, 0x0b, 0, 0, 0})
	b := make([]byte, 11)
	if _, err := io.ReadFull(c, b); err != nil || b[0] != 3 || b[5]&0xf0 != 0xd0 {
		return false, noService(host, "RDP")
	}
	more := make([]byte, 8)
	if _, err := io.ReadFull(c, more); err != nil || more[0] != 2 {
		return false, nil // an old one, or it refuses these and not others
	}
	return binary.LittleEndian.Uint32(more[4:])&^1 != 0, nil
}

// rdpRoom starts FreeRDP in the clients' system, which is where this server has
// it. The mounts are only there for this command and go with it.
const rdpRoom = `set -e
d=$1 system=$2 pack=$3
mkdir "$d/base" "$d/pack"
mount -t squashfs -o loop,ro "$system" "$d/base"
mount -t squashfs -o loop,ro "$pack" "$d/pack"
mount -t overlay -o "ro,lowerdir=$d/pack/usr:$d/base/usr" terminal "$d/base/usr"
mount --bind /dev "$d/base/dev"
mount -t proc proc "$d/base/proc"
mount --bind "$d/home" "$d/base/tmp"
for f in resolv.conf hosts; do
  [ ! -e "/etc/$f" ] || [ ! -f "$d/base/etc/$f" ] || mount --bind "$(realpath "/etc/$f")" "$d/base/etc/$f"
done
chown -R "$(chroot "$d/base" id -u orchrdp)" "$d/home"
exec chroot --userspec=orchrdp:orchrdp "$d/base" /usr/bin/env -i HOME=/tmp PATH=/usr/bin:/bin LANG=C.UTF-8 /usr/bin/xfreerdp3 /args-from:fd:3
`

func rdpSignIn(ctx context.Context, t *proto.Terminal, system, pack string) error {
	d, err := os.MkdirTemp("", "rdp-test-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(d)
	known := filepath.Join(d, "home/.config/freerdp/server")
	if err := os.MkdirAll(known, 0o700); err != nil {
		return err
	}
	for n, pem := range t.Certs {
		if certFileRE.MatchString(n) && strings.HasSuffix(n, ".pem") {
			if err := os.WriteFile(filepath.Join(known, n), []byte(pem), 0o600); err != nil {
				return err
			}
		}
	}
	x := *t // only the sign-in, nothing of the client
	x.Sound, x.Microphone, x.Monitors, x.Layout = false, false, false, ""
	args, err := rdpArgs(&x, "", nil)
	if err != nil {
		return err
	}
	args = slices.DeleteFunc(args, func(a string) bool {
		return strings.Contains(a, "auto-reconnect") || strings.HasPrefix(a, "/client-hostname:") || a == "/f"
	})
	args = append(args, "+auth-only")
	in, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer in.Close()
	cmd := trace.Plain(ctx, "unshare", "--mount", "--propagation", "private", "sh", "-c", rdpRoom, "sh", d, system, pack)
	cmd.ExtraFiles = []*os.File{in}
	cmd.WaitDelay = 2 * time.Second
	go func() {
		io.WriteString(w, strings.Join(args, "\n")+"\n")
		w.Close()
	}()
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return fmt.Errorf("%s did not answer in time", t.Host)
	}
	if err == nil {
		return nil
	}
	if !bytes.Contains(out, []byte("com.freerdp")) { // it never ran
		return fmt.Errorf("the program for the test could not be started: %s", lastWords(out))
	}
	res := endOf(cmd.ProcessState.ExitCode(), changedCert(string(out), t.Certs), false, t.Host)
	if res.err == nil { // it says so after a sign-in too
		return errors.New("the computer ended the connection")
	}
	return res.err
}

func lastWords(b []byte) string {
	l := strings.Split(strings.TrimSpace(string(b)), "\n")
	return l[len(l)-1]
}

// ---- VNC ----

func vncVersion(c net.Conn, host string) (minor int, err error) {
	b := make([]byte, 12)
	if _, err := io.ReadFull(c, b); err != nil || !bytes.HasPrefix(b, []byte("RFB ")) {
		return 0, noService(host, "VNC")
	}
	minor, _ = strconv.Atoi(strings.TrimSpace(string(b[8:])))
	if major, _ := strconv.Atoi(string(b[4:7])); major > 3 {
		minor = 8
	}
	return minor, nil
}

// vncReason is why it refuses.
func vncReason(c net.Conn, host string) error {
	var n uint32
	if binary.Read(c, binary.BigEndian, &n) != nil || n > 1000 {
		return fmt.Errorf("%s refused the connection", host)
	}
	b := make([]byte, n)
	io.ReadFull(c, b)
	if s := strings.ToLower(string(b)); strings.Contains(s, "too many") {
		return fmt.Errorf("%s accepts no connection from this server for a while, because there were several without a sign-in. Clients are not affected. Try again later", host)
	}
	return fmt.Errorf("%s refused the connection: %s", host, printable(b))
}

func printable(b []byte) string {
	return strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(string(b), "?"))
}

// Kinds of sign-in of VNC.
const (
	vncNone     = 1
	vncPassword = 2
)

// vncMore are others that the client's viewer knows too.
var vncMore = []byte{5, 6, 19, 113, 129, 130, 133}

// vncSignIn stops before the picture, so that nobody who uses the screen notices.
func vncSignIn(c net.Conn, host, password string) (string, error) {
	minor, err := vncVersion(c, host)
	if err != nil {
		return "", err
	}
	var kinds []byte
	if minor < 7 {
		minor = 3
		io.WriteString(c, "RFB 003.003\n")
		var k uint32
		if err := binary.Read(c, binary.BigEndian, &k); err != nil {
			return "", noService(host, "VNC")
		}
		if kinds = []byte{byte(k)}; k == 0 {
			kinds = nil
		}
	} else {
		minor = min(minor, 8)
		fmt.Fprintf(c, "RFB 003.00%d\n", minor)
		n := make([]byte, 1)
		if _, err := io.ReadFull(c, n); err != nil {
			return "", noService(host, "VNC")
		}
		kinds = make([]byte, n[0])
		if _, err := io.ReadFull(c, kinds); err != nil {
			return "", noService(host, "VNC")
		}
	}
	use := func(k byte) bool {
		if !slices.Contains(kinds, k) {
			return false
		}
		if minor > 3 {
			c.Write([]byte{k})
		}
		return true
	}
	switch {
	case len(kinds) == 0:
		return "", vncReason(c, host)
	case password != "" && use(vncPassword):
		b := make([]byte, 16)
		if _, err := io.ReadFull(c, b); err != nil {
			return "", fmt.Errorf("the connection to %s was lost", host)
		}
		vncEncrypt(b, password)
		c.Write(b)
	case use(vncNone):
		if password == "" {
			return "", nil
		}
		return "It needs no password.", nil
	case slices.Contains(kinds, vncPassword):
		return "", errors.New("it wants a password")
	case slices.ContainsFunc(kinds, func(k byte) bool { return slices.Contains(vncMore, k) }):
		return "It answers. It only accepts an encrypted sign-in, which can't be tested from here.", nil
	default:
		return "", fmt.Errorf("%s wants another kind of sign-in than a VNC password", host)
	}
	var res uint32
	if err := binary.Read(c, binary.BigEndian, &res); err != nil {
		return "", fmt.Errorf("the connection to %s was lost", host)
	}
	if res != 0 {
		return "", errors.New("the password is wrong")
	}
	return "", nil
}

// vncEncrypt answers the riddle of the server. VNC turns the bits of the key around.
func vncEncrypt(b []byte, password string) {
	key := make([]byte, 8)
	copy(key, password)
	for i, x := range key {
		var y byte
		for range 8 {
			y, x = y<<1|x&1, x>>1
		}
		key[i] = y
	}
	d, _ := des.NewCipher(key)
	d.Encrypt(b[:8], b[:8])
	d.Encrypt(b[8:], b[8:])
}

// ---- SPICE ----

// spiceLink begins a connection and returns the key for the password. It is the
// one for a picture, and not the main one, because that would push somebody out
// who uses the VM.
func spiceLink(c net.Conn, host string) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("REDQ")
	binary.Write(&b, binary.LittleEndian, []uint32{2, 2, 18, 0}) // version 2.2, 18 bytes follow, no connection yet
	b.Write([]byte{2, 0})
	binary.Write(&b, binary.LittleEndian, []uint32{0, 0, 18})
	c.Write(b.Bytes())
	head := make([]byte, 16)
	if _, err := io.ReadFull(c, head); err != nil || string(head[:4]) != "REDQ" {
		return nil, noService(host, "SPICE")
	}
	n := binary.LittleEndian.Uint32(head[12:])
	if n < 178 || n > 4096 {
		return nil, noService(host, "SPICE")
	}
	reply := make([]byte, n)
	if _, err := io.ReadFull(c, reply); err != nil {
		return nil, noService(host, "SPICE")
	}
	if e := binary.LittleEndian.Uint32(reply); e == 5 {
		return nil, fmt.Errorf("%s only allows encrypted connections on another port", host)
	} else if e != 0 {
		return nil, fmt.Errorf("%s refused the connection (%d)", host, e)
	}
	return reply[4:166], nil
}

func spiceSignIn(c net.Conn, host, password string) error {
	der, err := spiceLink(c, host)
	if err != nil {
		return err
	}
	k, err := x509.ParsePKIXPublicKey(der)
	key, ok := k.(*rsa.PublicKey)
	if err != nil || !ok {
		return noService(host, "SPICE")
	}
	secret, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, key, append([]byte(password), 0), nil)
	if err != nil {
		return err
	}
	c.Write(secret)
	var res uint32
	if err := binary.Read(c, binary.LittleEndian, &res); err != nil {
		return fmt.Errorf("the connection to %s was lost", host)
	}
	switch res {
	case 0, 8: // the password is right, but there is no main connection
		return nil
	case 7:
		return errors.New("the password is wrong")
	}
	return fmt.Errorf("%s refused the connection (%d)", host, res)
}

// ---- SSH ----

func sshAnswers(ctx context.Context, t *proto.Terminal) error {
	host, port := t.Address()
	if t.Type() == proto.TerminalVNC {
		if port = 22; t.Gateway != "" {
			host, port = proto.SplitHost(t.Gateway, 22)
		}
	}
	c, err := reach(ctx, host, port)
	if err != nil {
		return err
	}
	defer c.Close()
	r := bufio.NewReader(io.LimitReader(c, 8<<10))
	for range 20 { // it may say something else before
		l, err := r.ReadString('\n')
		if strings.HasPrefix(l, "SSH-") {
			return nil
		}
		if err != nil {
			break
		}
	}
	return noService(host, "SSH")
}

func sshSignIn(ctx context.Context, t *proto.Terminal, host string, port int, user, password string) (*ssh.Client, error) {
	c, err := reach(ctx, host, port)
	if err != nil {
		return nil, err
	}
	safe := ssh.SupportedAlgorithms()
	conf := &ssh.ClientConfig{User: user, Timeout: 15 * time.Second, HostKeyAlgorithms: safe.HostKeys}
	if t.OldSSH {
		old := ssh.InsecureAlgorithms()
		conf.HostKeyAlgorithms = append(conf.HostKeyAlgorithms, old.HostKeys...)
		conf.KeyExchanges, conf.Ciphers, conf.MACs = append(safe.KeyExchanges, old.KeyExchanges...), append(safe.Ciphers, old.Ciphers...), append(safe.MACs, old.MACs...)
	}
	asked := false
	conf.Auth = []ssh.AuthMethod{ssh.Password(password), ssh.KeyboardInteractive(func(_, _ string, questions []string, echos []bool) ([]string, error) {
		out := make([]string, len(questions))
		for i := range out {
			if !echos[i] {
				out[i], asked = password, true
			}
		}
		return out, nil
	})}
	known := t.Certs[host+"_"+strconv.Itoa(port)+".ssh"]
	if kind, _, _ := strings.Cut(known, " "); kind != "" { // it has several keys, and only this one is known
		conf.HostKeyAlgorithms = []string{kind}
		if kind == ssh.KeyAlgoRSA {
			conf.HostKeyAlgorithms = []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}
			if t.OldSSH {
				conf.HostKeyAlgorithms = append(conf.HostKeyAlgorithms, kind)
			}
		}
	}
	other := false
	conf.HostKeyCallback = func(_ string, _ net.Addr, k ssh.PublicKey) error {
		if got := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))); known != "" && got != known {
			other = true
			return errOther(host)
		}
		return nil
	}
	conn, chans, reqs, err := ssh.NewClientConn(c, net.JoinHostPort(host, strconv.Itoa(port)), conf)
	if err == nil {
		c.SetDeadline(time.Time{})
		return ssh.NewClient(conn, chans, reqs), nil
	}
	c.Close()
	var no *ssh.AlgorithmNegotiationError
	switch {
	case other:
		return nil, errOther(host)
	case errors.As(err, &no) && known != "" && slices.Equal(no.RequestedAlgorithms, conf.HostKeyAlgorithms):
		return nil, errOther(host)
	case errors.As(err, &no):
		return nil, fmt.Errorf("%s only knows old kinds of encryption. Allow them for this remote terminal", host)
	case strings.Contains(err.Error(), "unable to authenticate"):
		if !asked && !strings.Contains(err.Error(), "password") {
			return nil, fmt.Errorf("%s accepts no sign-in with a password", host)
		}
		return nil, errBadLogin
	}
	return nil, noService(host, "SSH")
}

// sshHas checks what the terminal needs after the sign-in.
func sshHas(c *ssh.Client, t *proto.Terminal, host string) error {
	if t.Type() == proto.TerminalSSH {
		return nil
	}
	s, err := c.NewSession()
	if err != nil {
		return fmt.Errorf("the sign-in works, but %s starts no programs for this account", host)
	}
	defer s.Close()
	need, missing := "x2gostartagent", "the sign-in works, but %s has no X2Go server. The package x2goserver has to be installed there"
	if t.Type() == proto.TerminalX11 {
		ok, _ := s.SendRequest("x11-req", true, ssh.Marshal(struct {
			Single        bool
			Method, Value string
			Screen        uint32
		}{false, "MIT-MAGIC-COOKIE-1", strings.Repeat("0", 32), 0}))
		if !ok {
			return fmt.Errorf("the sign-in works, but %s does not allow X11 over SSH. Its SSH server needs X11Forwarding and the program xauth", host)
		}
		if need = strings.Fields(t.Command + " -")[0]; strings.ContainsAny(need, "=$`;&|()<>\"'\\") {
			return nil // more than the name of a program
		}
		missing = "the sign-in works, but %s has no program " + strings.ReplaceAll(need, "%", "%%")
	}
	if err := s.Run("command -v '" + need + "'"); errors.As(err, new(*ssh.ExitError)) {
		return fmt.Errorf(missing, host)
	}
	return nil
}

// ---- X11 and web pages ----

// xdmcpQuery asks for the login screen.
func xdmcpQuery(ctx context.Context, host string, port int) error {
	c, err := (&net.Dialer{}).DialContext(ctx, "udp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("there is no computer with the name %s", host)
	}
	defer c.Close()
	b := make([]byte, 1500)
	for range 3 {
		c.Write([]byte{0, 1, 0, 2, 0, 1, 0})
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, err := c.Read(b)
		if err == nil && n >= 4 && b[1] == 1 {
			if b[3] == 5 {
				return nil
			}
			return fmt.Errorf("%s offers its login screen (XDMCP) only to other computers", host)
		}
		if ctx.Err() != nil {
			break
		}
	}
	return fmt.Errorf("%s doesn't offer a login screen (XDMCP), or a firewall is in the way", host)
}

// askWeb gets a page. Any answer of a web server is fine for a check, except
// that it is broken.
func askWeb(ctx context.Context, t *proto.Terminal, page string) (string, error) {
	q, err := http.NewRequestWithContext(ctx, "GET", page, nil)
	if err != nil {
		return "", err
	}
	host := q.URL.Hostname()
	port, _ := strconv.Atoi(cmp.Or(q.URL.Port(), map[string]string{"http": "80", "https": "443"}[q.URL.Scheme]))
	c, err := reach(ctx, host, port)
	if err != nil {
		return "", err
	}
	c.Close()
	known := maps.Clone(t.Certs)
	tr := &http.Transport{Proxy: nil, DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true, VerifyConnection: func(cs tls.ConnectionState) error {
		name := cmp.Or(cs.ServerName, host)
		old := known[certName(name, port)]
		if old != "" && !vouched(cs, name) && old != certText(cs) {
			return final{errOther(name)}
		}
		return nil
	}}}
	a, err := (&http.Client{Transport: tr}).Do(q)
	if err != nil {
		if f := (final{}); errors.As(err, &f) {
			return "", f
		}
		return "", noService(host, "a web server")
	}
	defer a.Body.Close()
	switch {
	case a.StatusCode == http.StatusUnauthorized:
		return "The page is there. It asks for a sign-in, which can't be tested from here.", nil
	case a.StatusCode >= 500 || a.StatusCode >= 400 && t.Type() == proto.TerminalWeb:
		return "", fmt.Errorf("%s answers with an error: %s", host, printable([]byte(a.Status)))
	}
	return "The page is there. If it asks for a sign-in, that can't be tested from here.", nil
}
