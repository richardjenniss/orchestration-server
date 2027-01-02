package agent

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/richardjenniss/orchestration-server/internal/keyboard"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// ---- FreeRDP ----

// layoutIDs are Windows' numbers of the keyboard layouts.
var layoutIDs = map[string]string{"us": "0x409", "gb": "0x809", "de": "0x407", "ch": "0x807", "chfr": "0x100c", "fr": "0x40c", "be": "0x813", "es": "0x40a",
	"latam": "0x80a", "it": "0x410", "pt": "0x816", "br": "0x416", "dk": "0x406", "no": "0x414", "se": "0x41d", "pl": "0x415"}

const postScriptDriver = "MS Publisher Imagesetter" // part of Windows

// rdpArgs are handed over on a pipe, one in each line, because they contain the password.
func rdpArgs(c *proto.Terminal, usb string, printers []string) ([]string, error) {
	args := []string{"/v:" + c.Host, "/u:" + c.User, "/p:" + c.Password, "/cert:tofu", "/f", "/kbd:layout:" + layoutIDs[cmp.Or(c.Layout, keyboard.Default)],
		"/client-hostname:" + c.Client, "/network:auto", "-toggle-fullscreen", "-clipboard", "+auto-reconnect", "/auto-reconnect-max-retries:10", "/log-level:INFO"}
	if c.Monitors {
		args = append(args, "/multimon")
	}
	if c.Gateway != "" {
		g := "/gateway:g:" + c.Gateway
		if c.GatewayUser != "" {
			g += ",u:" + c.GatewayUser + ",p:" + c.GatewayPassword
		}
		args = append(args, g)
	}
	if c.Sound {
		args = append(args, "/sound:sys:alsa")
	} else {
		args = append(args, "/audio-mode:2") // not at the remote computer either
	}
	if c.Microphone {
		args = append(args, "/microphone:sys:alsa")
	}
	if usb != "" {
		args = append(args, "/drive:USB,"+usb)
	}
	for _, p := range printers {
		args = append(args, "/printer:"+p+","+cmp.Or(c.PrinterDriver, postScriptDriver))
	}
	for _, a := range args {
		if strings.ContainsAny(a, "\r\n\x00") {
			return nil, errors.New("the connection has a character that can't be used")
		}
	}
	return args, nil
}

var errBadLogin = errors.New("the user name or password is wrong")

var hostKeyRE = regexp.MustCompile(`host key for (\S+):(\d+)`)

// changedCert tells whether FreeRDP complains about a certificate that was
// known. Its words don't tell, because it says the same about new ones.
func changedCert(out string, known map[string]string) bool {
	return slices.ContainsFunc(hostKeyRE.FindAllStringSubmatch(out, -1), func(m []string) bool { return known[m[1]+"_"+m[2]+".pem"] != "" })
}

// endOf explains the exit code of FreeRDP.
func endOf(code int, changed, connected bool, host string) endResult {
	no, again := endedFor, tryAgain
	if changed {
		return endResult{err: errOther(host)}
	}
	switch code {
	case 0, 1, 2, 11, 12:
		return endResult{}
	case 3:
		return no("the session ended because nobody used it")
	case 4:
		return no("the time limit of the session is over")
	case 5:
		return no("somebody else connected to this session from another computer")
	case 7, 9, 144, 155, 156, 158:
		return no("this account may not sign in to %s over remote desktop", host)
	case 132, 134, 154, 159:
		return endResult{err: errBadLogin}
	case 135:
		return no("this account is locked. Try again later, or ask the administrator")
	case 148, 149, 152:
		return no("the password has expired. Change it on another computer first")
	case 151, 153, 157:
		return no("this account is disabled or has expired")
	case 139, 140:
		return again("there is no computer with the name %s", host)
	case 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26:
		return no("%s has no license for another remote desktop", host)
	}
	if connected {
		return again("the connection to %s was lost", host)
	}
	if code == 130 || code == 131 || code == 133 || code == 137 || code == 141 || code == 142 || code == 143 || code == 147 || code == 150 {
		return again("%s can't be reached, or remote desktop is off there", host)
	}
	return no("the remote desktop ended unexpectedly (%d)", code)
}

func (r *terminalManager) planRDP(ctx context.Context, c *proto.Terminal, p *place, prog *program) error {
	for _, d := range []string{".config", ".config/freerdp", ".config/freerdp/server"} {
		dir := filepath.Join(p.home, d)
		if err := errors.Join(os.Mkdir(dir, 0o700), os.Chown(dir, int(p.cred.Uid), int(p.cred.Gid))); err != nil {
			return err
		}
	}
	certs := filepath.Join(p.home, ".config/freerdp/server")
	for n, pem := range c.Certs {
		if certFileRE.MatchString(n) && strings.HasSuffix(n, ".pem") {
			if _, err := p.file(filepath.Join(".config/freerdp/server", n), pem); err != nil {
				return err
			}
		}
	}
	usb := ""
	if c.USBDrives {
		usb = filepath.Join(r.dir, "usb")
		prog.stop = append(prog.stop, shareUSB(usb, p.cred))
	}
	var printers []string
	if c.Printers {
		names, socket, stop := r.startCUPS(ctx)
		prog.stop = append(prog.stop, stop)
		printers, prog.env = names, append(prog.env, "CUPS_SERVER="+socket)
	}
	args, err := rdpArgs(c, usb, printers)
	if err != nil {
		return final{err}
	}
	// Line by line, because what it writes tells when it is connected.
	prog.args = []string{"/usr/bin/stdbuf", "-oL", "/usr/bin/xfreerdp3", "/args-from:fd:3"}
	prog.input, prog.fd3 = strings.Join(args, "\n")+"\n", true
	prog.connected = func(l string) bool { return strings.Contains(l, "Local framebuffer format") }
	prog.up = func() {
		found := map[string]string{}
		l, _ := os.ReadDir(certs)
		for _, e := range l {
			if b, err := os.ReadFile(filepath.Join(certs, e.Name())); err == nil {
				found[e.Name()] = string(b)
			}
		}
		r.report(c, found)
	}
	prog.end = func(e ended) endResult {
		return endOf(e.code, changedCert(strings.Join(e.lines, "\n"), c.Certs), e.connected, c.Host)
	}
	return nil
}
