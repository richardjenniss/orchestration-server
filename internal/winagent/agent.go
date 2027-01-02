package winagent

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/diag"
	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// machine is what the agent needs from Windows.
type machine interface {
	hello() proto.WinHello
	status() proto.WinStatus // without the job
	// run starts a program and waits for it. Every line it prints goes to line.
	run(ctx context.Context, env []string, line func(string), name string, args ...string) (code int, err error)
	// runLine does the same with arguments exactly as somebody typed them,
	// because installers have their own rules about quotes.
	runLine(ctx context.Context, line func(string), name, args string) (code int, err error)
	build() int // of Windows, such as 26200
	power(ctx context.Context, restart bool, delay time.Duration, why string) error
	wingetPath() (exe string, path []string) // the newest winget, and folders with the libraries it needs
	userApps() map[string]bool               // programs installed only for the account that the agent runs as
	tempDir() string
	screen(ctx context.Context, width int) (*proto.ScreenPicture, error)
	noFastStartup() error
	// resolution changes the size of the desktop, such as to 1920x1080.
	resolution(ctx context.Context, size string) error
	// files opens a connection for one request about files, as whoever is signed in.
	files() (io.ReadWriteCloser, error)
	// record describes the system and its programs for an asset record.
	record(ctx context.Context) (proto.Windows, []string, error)
}

type Agent struct {
	dir  string // configuration and job, readable for administrators only
	exe  string
	cfg  proto.WinAgentConfig
	m    machine
	jobs *jobRunner
	http *http.Client
	desk desk
}

func newAgent(dir, exe string, m machine) (*Agent, error) {
	c, err := readConfig(configPath(dir))
	if err != nil {
		return nil, err
	}
	h, err := PinnedClient(c.Fingerprint)
	if err != nil {
		return nil, err
	}
	a := &Agent{dir: dir, exe: exe, cfg: *c, m: m, jobs: newJobRunner(dir, m), http: h}
	a.jobs.open, a.jobs.drivers, a.jobs.input, a.jobs.output = a.openFile, a.virtioDrivers, a.jobInput, a.jobOutput
	return a, nil
}

// PinnedClient talks to one server only. Its certificate is self-signed, and
// trusted because it is the exact one with this fingerprint.
func PinnedClient(fingerprint string) (*http.Client, error) {
	want, err := hex.DecodeString(fingerprint)
	if err != nil || len(want) != sha256.Size {
		return nil, errors.New("the configuration names no server")
	}
	tc := &tls.Config{InsecureSkipVerify: true, VerifyConnection: func(cs tls.ConnectionState) error {
		if h := sha256.Sum256(cs.PeerCertificates[0].Raw); string(h[:]) != string(want) {
			return errors.New("this is not the server that this agent belongs to")
		}
		return nil
	}}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: tc, Proxy: nil, DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext, ResponseHeaderTimeout: time.Minute}}, nil
}

// errUpdated ends the agent, and Windows then starts the new version.
var errUpdated = errors.New("the agent was updated")

func (a *Agent) Run(ctx context.Context) error {
	a.jobs.resume(ctx)
	for last := ""; ctx.Err() == nil; {
		for _, addr := range a.addresses() {
			err := a.session(ctx, addr)
			if errors.Is(err, errUpdated) {
				return err
			}
			if err != nil && ctx.Err() == nil && last != addr+err.Error() {
				last = addr + err.Error()
				log.Printf("%s: %v", addr, err)
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
	return nil
}

// addresses lists where the server may be. After its address was changed, the
// name still leads to it, and the certificate proves that it is the same one.
func (a *Agent) addresses() []string {
	l := []string{a.cfg.Server}
	if a.cfg.Domain != "" {
		name := "server." + a.cfg.Domain
		if _, port, err := net.SplitHostPort(a.cfg.Server); err == nil {
			name = net.JoinHostPort(name, port)
		}
		l = append(l, name)
	}
	return l
}

func (a *Agent) header() http.Header {
	h := http.Header{}
	key := a.cfg.Token
	if key == "" {
		key = a.cfg.EnrollKey
	}
	h.Set("Authorization", "Bearer "+key)
	return h
}

func (a *Agent) session(ctx context.Context, addr string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dctx, dc := context.WithTimeout(ctx, 20*time.Second)
	defer dc()
	ws, _, err := websocket.Dial(dctx, "wss://"+addr+"/winagent", &websocket.DialOptions{HTTPClient: a.http, HTTPHeader: a.header()})
	if err != nil {
		return err
	}
	defer ws.CloseNow()
	ws.SetReadLimit(8 << 20)

	hello := a.m.hello()
	hello.EnrollKey, hello.Version, hello.SHA256 = a.cfg.EnrollKey, Version, hashFile(a.exe)
	b, _ := json.Marshal(hello)
	if err := wsjson.Write(dctx, ws, proto.Message{Type: proto.MsgHello, Data: b}); err != nil {
		return err
	}
	var m proto.Message
	if err := wsjson.Read(dctx, ws, &m); err != nil {
		return err
	}
	if m.Err != "" {
		return errors.New(m.Err)
	}
	var w proto.WinWelcome
	if err := json.Unmarshal(m.Data, &w); err != nil {
		return err
	}
	next := a.cfg
	if ip := net.ParseIP(remoteHost(addr)); ip != nil {
		next.Server = addr
	}
	next.Domain = w.Domain
	if w.Token != "" {
		next.Token = w.Token
	}
	if next != a.cfg {
		if err := writeJSON(configPath(a.dir), next); err != nil {
			return err
		}
		a.cfg = next
	}
	log.Printf("connected to %s as client %d (%s)", addr, w.ClientID, w.Name)

	a.desk.set(&w, addr)
	defer a.desk.lost()

	sendTrace := func(t *proto.Trace) error {
		b, _ := json.Marshal(t)
		wctx, wc := context.WithTimeout(ctx, 15*time.Second)
		defer wc()
		return wsjson.Write(wctx, ws, proto.Message{Type: proto.MsgTrace, Data: b})
	}
	go a.jobs.trace.Run(ctx, sendTrace)

	if w.Screen != "" {
		go a.followScreen(ctx, w.Screen)
	}
	main := adapterTo(addr)
	update := make(chan error, 1)
	if w.SHA256 != "" && w.SHA256 != hello.SHA256 && a.exe != "" {
		go func() {
			err := a.selfUpdate(ctx, addr, w.SHA256)
			if err != nil && ctx.Err() == nil {
				log.Print("update of the agent: ", err)
			} else if err == nil {
				update <- errUpdated
				cancel()
			}
		}()
	}
	go func() {
		defer cancel()
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			a.jobs.trace.Flush(sendTrace) // before the server learns that a job is over
			st := a.m.status()
			st.Job = a.jobs.status()
			for i := range st.NICs {
				st.NICs[i].Main = main != "" && st.NICs[i].MAC == main
			}
			b, _ := json.Marshal(st)
			wctx, wc := context.WithTimeout(ctx, 15*time.Second)
			err := wsjson.Write(wctx, ws, proto.Message{Type: proto.MsgStatus, Data: b})
			if err == nil {
				err = ws.Ping(wctx) // notices a server that vanished without a word
			}
			wc()
			if err != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			case <-a.jobs.changed:
			}
		}
	}()
	for {
		var m proto.Message
		if err := wsjson.Read(ctx, ws, &m); err != nil {
			select {
			case err = <-update:
			default:
			}
			return err
		}
		if m.Type != proto.MsgCommand {
			continue
		}
		res := proto.Message{Type: proto.MsgResult, ID: m.ID}
		if m.Name == proto.CmdScreen {
			go a.sendScreen(ctx, ws, &m, res) // takes a moment, and may not hold up the rest
			continue
		}
		if m.Name == proto.CmdTransfer {
			go func(m proto.Message) {
				if err := a.openFiles(ctx, addr, &m); err != nil {
					res.Err = err.Error()
				}
				wctx, wc := context.WithTimeout(ctx, 15*time.Second)
				defer wc()
				wsjson.Write(wctx, ws, res)
			}(m)
			continue
		}
		if m.Name == proto.CmdSystemRecord {
			go a.sendRecord(ctx, ws, res)
			continue
		}
		if m.Name == proto.CmdDiagnose {
			go a.sendDiagnosis(ctx, ws, res)
			continue
		}
		if err := a.command(a.jobs.trace.With(ctx, "cmd:"+m.ID, nil), &m); err != nil {
			res.Err = err.Error()
		}
		a.jobs.trace.Flush(sendTrace) // before the answer, which ends the task
		wctx, wc := context.WithTimeout(ctx, 15*time.Second)
		err := wsjson.Write(wctx, ws, res)
		wc()
		if err != nil {
			return err
		}
	}
}

func (a *Agent) sendScreen(ctx context.Context, ws *websocket.Conn, m *proto.Message, res proto.Message) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var in proto.ScreenRequest
	err := json.Unmarshal(m.Data, &in)
	if err == nil {
		var p *proto.ScreenPicture
		if p, err = a.m.screen(ctx, in.Width); err == nil {
			res.Data, err = json.Marshal(p)
		}
	}
	if err != nil {
		res.Err = err.Error()
	}
	wsjson.Write(ctx, ws, res)
}

func (a *Agent) sendRecord(ctx context.Context, ws *websocket.Conn, res proto.Message) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	w, notes, err := a.m.record(ctx)
	if err == nil {
		res.Data, err = json.Marshal(proto.Record{Hardware: proto.Hardware{Ports: ports()}, Windows: []proto.Windows{w}, Notes: notes})
	}
	if err != nil {
		res.Err = err.Error()
	}
	wsjson.Write(ctx, ws, res)
}

// sendDiagnosis reads the state of the system. It is no job, so that it works
// beside one that hangs.
func (a *Agent) sendDiagnosis(ctx context.Context, ws *websocket.Conn, res proto.Message) {
	ctx, cancel := context.WithTimeout(ctx, diag.Limit+10*time.Second)
	defer cancel()
	l, err := a.diagnose(ctx)
	if err == nil {
		res.Data, err = json.Marshal(l)
	}
	if err != nil {
		res.Err = err.Error()
	}
	wsjson.Write(ctx, ws, res)
}

func (a *Agent) diagnose(ctx context.Context) ([]diag.Section, error) {
	if a.m.build() == 0 {
		return diag.Linux(ctx)
	}
	tctx, cancel := context.WithTimeout(ctx, diag.Limit)
	defer cancel()
	var b strings.Builder
	_, err := a.jobs.powershell(tctx, nil, diag.WindowsScript, func(l string) { b.WriteString(l + "\n") })
	l := diag.Parse(b.String())
	if len(l) == 0 && err == nil {
		err = errors.New("PowerShell printed nothing. It may be blocked on this PC")
	}
	if len(l) > 0 && err != nil {
		l = append(l, diag.Section{Name: "Not complete", Text: "Reading the rest took too long, or failed: " + err.Error(), Keep: diag.KeepFirst, Lines: 1})
		err = nil
	}
	return l, err
}

// ports lists the network adapters that are on, with their addresses.
func ports() []proto.HWPort {
	out := []proto.HWPort{}
	l, _ := net.Interfaces()
	for _, i := range l {
		if i.Flags&net.FlagLoopback != 0 || i.Flags&net.FlagUp == 0 || len(i.HardwareAddr) != 6 {
			continue
		}
		p := proto.HWPort{Name: i.Name, MAC: i.HardwareAddr.String(), IPs: []string{}}
		as, _ := i.Addrs()
		for _, x := range as {
			if n, ok := x.(*net.IPNet); ok && n.IP.IsGlobalUnicast() {
				p.IPs = append(p.IPs, n.IP.String())
			}
		}
		out = append(out, p)
	}
	return out
}

// adapterTo finds the address of the network adapter that leads to the server.
func adapterTo(addr string) string {
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(addr, "443")
	}
	c, err := net.Dial("udp", addr) // sends nothing
	if err != nil {
		return ""
	}
	defer c.Close()
	me, _ := c.LocalAddr().(*net.UDPAddr)
	l, _ := net.Interfaces()
	for _, i := range l {
		as, _ := i.Addrs()
		for _, a := range as {
			if n, ok := a.(*net.IPNet); ok && me != nil && n.IP.Equal(me.IP) {
				return i.HardwareAddr.String()
			}
		}
	}
	return ""
}

func remoteHost(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}

// command only starts things, so that the answer comes right away.
func (a *Agent) command(ctx context.Context, m *proto.Message) error {
	switch m.Name {
	case proto.CmdWinJob:
		var j proto.WinJob
		if err := json.Unmarshal(m.Data, &j); err != nil {
			return err
		}
		return a.jobs.start(j)
	case proto.CmdWinCancel:
		var c proto.WinCancel
		if err := json.Unmarshal(m.Data, &c); err != nil {
			return err
		}
		return a.jobs.cancel(c.ID)
	case proto.CmdWinPower:
		var p proto.WinPower
		if err := json.Unmarshal(m.Data, &p); err != nil {
			return err
		}
		why := "The administrator turns this PC off from the orchestration server."
		if p.Restart {
			why = "The administrator restarts this PC from the orchestration server."
		}
		return a.m.power(ctx, p.Restart, time.Duration(p.Delay)*time.Second, why)
	}
	return fmt.Errorf("this agent does not know the command %q", m.Name)
}

// selfUpdate replaces the program with the server's version. A job is never
// interrupted for it.
func (a *Agent) selfUpdate(ctx context.Context, addr, want string) error {
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+addr+"/winagent/program?system="+runtime.GOOS, nil)
	if err != nil {
		return err
	}
	req.Header = a.header()
	r, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return fmt.Errorf("the server answered %s", r.Status)
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 100<<20))
	if err != nil {
		return err
	}
	if !strings.EqualFold(Hash(b), want) {
		return errors.New("the download is damaged")
	}
	if err := os.WriteFile(a.exe+".new", b, 0o755); err != nil {
		return err
	}
	if !a.jobs.retire(ctx) {
		return ctx.Err()
	}
	// A running program can't be overwritten in Windows, but it can be renamed.
	os.Remove(a.exe + ".old")
	if err := os.Rename(a.exe, a.exe+".old"); err != nil {
		a.jobs.unretire()
		return err
	}
	if err := os.Rename(a.exe+".new", a.exe); err != nil {
		os.Rename(a.exe+".old", a.exe)
		a.jobs.unretire()
		return err
	}
	return nil
}
