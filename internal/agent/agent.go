// Package agent runs on a client. It reports the client's hardware and
// status to the orchestration server and carries out its commands.
package agent

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Version is set at build time.
var Version = "dev"

// Boot is what the server's boot file passed on the kernel command line.
type Boot struct {
	Mode, Server, Fingerprint, UUID, MAC, Token string
}

func ParseCmdline(s string) Boot {
	v := map[string]string{}
	for _, f := range strings.Fields(s) {
		if k, x, ok := strings.Cut(f, "="); ok && strings.HasPrefix(k, "orch.") {
			v[strings.TrimPrefix(k, "orch.")] = x
		}
	}
	return Boot{Mode: v["mode"], Server: v["server"], Fingerprint: v["fp"], UUID: strings.ToLower(v["uuid"]),
		MAC: strings.ToLower(v["mac"]), Token: v["token"]}
}

type Agent struct {
	boot   Boot
	runDir string
	vm     *vmManager
	stats  *statReader
	http   *http.Client
	screen string
	log    string // last text shown on the client's own screen
}

func New(b Boot, runDir, screen string) (*Agent, error) {
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return nil, err
	}
	want, err := hex.DecodeString(b.Fingerprint)
	if err != nil || len(want) != sha256.Size {
		return nil, errors.New("the boot file has no valid server fingerprint")
	}
	// The server's certificate is self-signed. It is trusted because it is
	// the exact one named in the boot file.
	tc := &tls.Config{InsecureSkipVerify: true, VerifyConnection: func(cs tls.ConnectionState) error {
		if h := sha256.Sum256(cs.PeerCertificates[0].Raw); string(h[:]) != string(want) {
			return errors.New("this is not the server that started this client")
		}
		return nil
	}}
	return &Agent{boot: b, runDir: runDir, screen: screen, vm: newVMManager(runDir, b.MAC), stats: newStatReader(),
		http: &http.Client{Transport: &http.Transport{TLSClientConfig: tc, Proxy: nil}}}, nil
}

func (a *Agent) show(text string) {
	if text == a.log {
		return
	}
	a.log = text
	log.Print(strings.ReplaceAll(text, "\n", " | "))
	if a.screen != "" {
		if f, err := os.OpenFile(a.screen, os.O_WRONLY, 0); err == nil {
			fmt.Fprintf(f, "\033[H\033[2J\r\n  Orchestration client\r\n  --------------------\r\n\r\n  %s\r\n", strings.ReplaceAll(text, "\n", "\r\n  "))
			f.Close()
		}
	}
}

func (a *Agent) Run(ctx context.Context) error {
	for _, n := range physicalNICs() {
		// Only an adapter that is switched on can tell whether it has a cable.
		os.WriteFile("/proc/sys/net/ipv6/conf/"+n.Name+"/disable_ipv6", []byte("1"), 0o644)
		run(ctx, "ip", "link", "set", n.Name, "up")
	}
	a.vm.recover()
	go a.vm.loop(ctx)
	first := true
	marker := filepath.Join(a.runDir, "connected")
	if _, err := os.Stat(marker); err == nil {
		first = false // the agent restarted, the client did not
	}
	a.show("Connecting to the orchestration server at " + a.boot.Server + "...")
	for ctx.Err() == nil {
		ok, err := a.session(ctx, first)
		if ok {
			first = false
			os.WriteFile(marker, nil, 0o600)
		}
		if ctx.Err() != nil {
			break
		}
		a.show(fmt.Sprintf("No connection to the orchestration server at %s.\n%v\nTrying again...", a.boot.Server, err))
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
		}
	}
	return nil
}

func (a *Agent) dial(ctx context.Context, path string) (*websocket.Conn, error) {
	h := http.Header{}
	if a.boot.Token != "" {
		h.Set("Authorization", "Bearer "+a.boot.Token)
	}
	ws, _, err := websocket.Dial(ctx, "wss://"+a.boot.Server+path, &websocket.DialOptions{HTTPClient: a.http, HTTPHeader: h})
	return ws, err
}

// session is one connection to the server. It reports whether the server
// accepted this client.
func (a *Agent) session(ctx context.Context, first bool) (bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dctx, dc := context.WithTimeout(ctx, 15*time.Second)
	defer dc()
	ws, err := a.dial(dctx, "/agent")
	if err != nil {
		return false, err
	}
	defer ws.CloseNow()
	ws.SetReadLimit(8 << 20)

	inv := CollectInventory(a.boot.MAC)
	b, _ := json.Marshal(proto.Hello{UUID: a.boot.UUID, MAC: a.boot.MAC, Mode: a.boot.Mode, Version: Version,
		Kernel: readFile("/proc/sys/kernel/osrelease"), FirstBoot: first, Inventory: inv})
	if err := wsjson.Write(dctx, ws, proto.Message{Type: proto.MsgHello, Data: b}); err != nil {
		return false, err
	}
	var m proto.Message
	if err := wsjson.Read(dctx, ws, &m); err != nil {
		return false, err
	}
	if m.Err != "" {
		return false, errors.New(m.Err)
	}
	var w proto.Welcome
	if err := json.Unmarshal(m.Data, &w); err != nil {
		return false, err
	}
	if len(w.DNS.Servers) > 0 || w.DNS.Search != "" {
		if err := setDNS(ctx, w.DNS); err != nil {
			log.Print("dns: ", err)
		}
	}
	what := "Hardware inventory sent. Waiting for the administrator to assign an orchestration."
	if a.boot.Mode == proto.ModeHypervisor {
		what = "QEMU hypervisor is ready. The VM is controlled from the web interface."
		if !inv.KVM {
			what += "\nHardware virtualization is off. Turn on VT-x or AMD-V in the BIOS setup, or the VM will be very slow."
		}
	}
	a.show(fmt.Sprintf("Client %d (%s), connected to %s.\n\n%s", w.ClientID, w.Name, a.boot.Server, what))

	go func() {
		defer cancel()
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			st := proto.Status{Host: a.stats.host(), VM: a.vm.status(), Install: a.vm.installStatus()}
			b, _ := json.Marshal(st)
			wctx, wc := context.WithTimeout(ctx, 15*time.Second)
			err := wsjson.Write(wctx, ws, proto.Message{Type: proto.MsgStatus, Data: b})
			if nv := a.vm.takeNVRAM(); err == nil && nv != nil {
				b, _ := json.Marshal(nv)
				if err = wsjson.Write(wctx, ws, proto.Message{Type: proto.MsgNVRAM, Data: b}); err != nil {
					a.vm.returnNVRAM()
				}
			}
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
			case <-a.vm.changed:
			}
		}
	}()

	for {
		var m proto.Message
		if err := wsjson.Read(ctx, ws, &m); err != nil {
			return true, err
		}
		if m.Type != proto.MsgCommand {
			continue
		}
		go func() {
			res := proto.Message{Type: proto.MsgResult, ID: m.ID}
			if err := a.handle(ctx, m); err != nil {
				res.Err = err.Error()
			}
			if strings.HasPrefix(m.Name, "vm.") {
				// The server must know the new state by the time it gets the answer.
				b, _ := json.Marshal(proto.Status{Host: a.stats.host(), VM: a.vm.status(), Install: a.vm.installStatus()})
				wsjson.Write(ctx, ws, proto.Message{Type: proto.MsgStatus, Data: b})
			}
			wsjson.Write(ctx, ws, res)
		}()
	}
}

func (a *Agent) handle(ctx context.Context, m proto.Message) error {
	if strings.HasPrefix(m.Name, "vm.") && a.boot.Mode != proto.ModeHypervisor {
		return errors.New("this client is not running the QEMU hypervisor. Assign it and restart the client")
	}
	switch m.Name {
	case proto.CmdVMStart:
		var in proto.StartVM
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return a.vm.start(&in)
	case proto.CmdVMShutdown:
		return a.vm.shutdown()
	case proto.CmdVMStop:
		return a.vm.stop()
	case proto.CmdVMReset:
		return a.vm.simple("system_reset")
	case proto.CmdVMPause:
		return a.vm.simple("stop")
	case proto.CmdVMResume:
		return a.vm.simple("cont")
	case proto.CmdVNCOpen:
		var in proto.VNCOpen
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return a.openVNC(in.Tunnel)
	case proto.CmdSetDNS:
		var in proto.DNS
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return setDNS(ctx, in)
	case proto.CmdReboot, proto.CmdPowerOff:
		verb := strings.TrimPrefix(m.Name, "host.")
		go func() {
			time.Sleep(500 * time.Millisecond) // let the answer out first
			exec.Command("systemctl", verb).Run()
		}()
		return nil
	}
	return fmt.Errorf("this client doesn't know the command %q. Restart it to load the current version", m.Name)
}

func (a *Agent) openVNC(tunnel string) error {
	vnc, err := net.DialTimeout("unix", a.vm.vncSocket(), 3*time.Second)
	if err != nil {
		return errors.New("the VM is not running")
	}
	go func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		dctx, dc := context.WithTimeout(ctx, 15*time.Second)
		defer dc()
		ws, err := a.dial(dctx, "/agent/tunnel?id="+url.QueryEscape(tunnel))
		if err != nil {
			vnc.Close()
			return
		}
		ws.SetReadLimit(-1)
		proto.Pipe(vnc, websocket.NetConn(ctx, ws, websocket.MessageBinary))
	}()
	return nil
}

func readFile(p string) string {
	b, _ := os.ReadFile(p)
	return strings.TrimSpace(string(b))
}

func run(ctx context.Context, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %v: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}
