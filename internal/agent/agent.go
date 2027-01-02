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
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/richardjenniss/orchestration-server/internal/netflow"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
	"github.com/richardjenniss/orchestration-server/internal/ups"
)

// Version is set at build time.
var Version = "dev"

// Boot is what the server's boot file passed on the kernel command line.
type Boot struct {
	Mode, Server, Fingerprint, UUID, MAC, Token string
	Once, Fallback, Hidden                      bool
	Static                                      *proto.StaticNet // nil to ask DHCP
}

func ParseCmdline(s string) Boot {
	v := map[string]string{}
	for _, f := range strings.Fields(s) {
		if k, x, ok := strings.Cut(f, "="); ok && strings.HasPrefix(k, "orch.") {
			v[strings.TrimPrefix(k, "orch.")] = x
		}
	}
	var static *proto.StaticNet
	if v["ip"] != "" {
		static = &proto.StaticNet{Address: v["ip"], Gateway: v["gw"]}
		if checkStatic(static) != nil {
			static = nil
		}
	}
	return Boot{Static: static, Mode: v["mode"], Server: v["server"], Fingerprint: v["fp"], UUID: strings.ToLower(v["uuid"]),
		MAC: strings.ToLower(v["mac"]), Token: v["token"], Once: v["once"] != "", Fallback: v["fallback"] != "", Hidden: v["quiet"] != ""}
}

type Agent struct {
	boot   Boot
	runDir string
	vm     *vmManager // the first VM, and installations
	vms    *vmSet
	ct     *ctManager
	stats  *statReader
	jobs   *jobManager
	nets   *netTests
	flows  *netflow.Watcher
	ups    *ups.Reader
	san    *sanManager
	shares *shareManager
	lends  *lendManager
	lent   lentUSB
	gate   sync.Mutex    // a VM and a job never start at the same moment
	rescan chan struct{} // hardware was plugged in or pulled
	http   *http.Client
	mon    *monitor
	picks  chan string // chosen in the menu, for the server
	local  *Local      // set when this is the server itself
	term   *terminalManager
	net    *ownNet
	sense  *Sensors
	life   context.Context // of this program, longer than a connection to the server
	watch  watch           // of the server

	graphicsOnce sync.Once
	graphicsDone chan struct{} // closed when the drivers are loaded
	simple       atomic.Bool   // the administrator doesn't want them
	searching    sync.Mutex    // for drivers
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
	if b.Token == "" {
		b.Token = readFile(filepath.Join(runDir, "token")) // a new client got it from the server
	}
	setOwnScreen(proto.OwnScreen{ShowStart: !b.Hidden})
	tr := &http.Transport{TLSClientConfig: tc, Proxy: nil}
	return newAgent(b, runDir, screen, &http.Client{Transport: tr}), nil
}

func newAgent(b Boot, runDir, screen string, client *http.Client) *Agent {
	vm := newVMManager(runDir, b.MAC, screen)
	vm.identity = strings.Trim(b.UUID+"-"+strings.ReplaceAll(b.MAC, ":", ""), "-")
	a := &Agent{boot: b, runDir: runDir, picks: make(chan string), vm: vm, stats: newStatReader(),
		jobs: &jobManager{changed: vm.notify}, nets: &netTests{changed: vm.notify}, san: newSAN(runDir, vm.notify), rescan: make(chan struct{}, 1), graphicsDone: make(chan struct{}),
		shares: newShares(filepath.Join(runDir, "share"), vm.notify), http: client}
	a.flows = netflow.New(a.flowSource)
	a.sense = NewSensors(vm.notify)
	a.ups = ups.New("/run/orch-ups")
	vm.monitorSize = func() string { a.awaitGraphics(); return monitorSize() }
	vm.cardMoved = func() {
		select { // the server learns whether the card still answers
		case a.rescan <- struct{}{}:
		default:
		}
	}
	a.net = newOwnNet(b, runDir, vm.notify)
	a.vms = newVMSet(vm)
	a.lends = newLends(runDir, vm)
	a.vms.lent = a.lends.disks
	a.ct = newCTManager(a.vms, screen)
	a.mon = &monitor{path: screen, pick: a.pick, vms: func() bool { return len(a.vms.running()) > 0 }}
	a.mon.idle = func() bool {
		if a.ct.onScreen() {
			return false
		}
		if a.mon.choosing() { // VMs, backups and the like can go on in the background
			return !a.vms.wantsScreen() && !a.vms.installing() && a.ctAllowed() == nil
		}
		return len(a.vms.running()) == 0 && a.jobs.busy() == nil
	}
	a.mon.working = func() bool {
		return a.vms.installing() || a.jobs.busy() != nil
	}
	a.mon.asked = func() bool {
		_, v := a.onMonitor()
		if v == nil {
			return false
		}
		v.mu.Lock()
		defer v.mu.Unlock()
		return v.onLocal == proto.ScreenStatus
	}
	a.term = &terminalManager{dir: terminalDir, tty: screen, mon: a.mon, load: a.fetchPack, changed: vm.notify, certs: make(chan terminalCerts), begin: a.beginTerminal}
	// VMs stay off the monitor while somebody uses a terminal there.
	front := a.vms.front
	a.vms.front = func() bool { return front() && !a.term.status().Busy() }
	// While the sign-in page of a terminal is there, or the terminal itself
	// is, containers run without the monitor. A VM comes first there too.
	a.ct.signing = a.mon.signing
	a.ct.hold = func() bool {
		return a.vms.handing.Load() || a.mon.counting() || a.mon.signing() && !a.vms.wantsScreen()
	}
	a.mon.arrange, a.vms.screens = a.ct.arrange, a.ct.arrange
	a.shares.free = func(drive string) error {
		for _, d := range a.vms.drives() {
			if sameDrive(d, drive) {
				return errors.New("a VM that runs now uses the drive")
			}
		}
		return nil
	}
	return a
}

// beginTerminal runs f when the monitor is free for a terminal. What was on it
// may just be leaving.
func (a *Agent) beginTerminal(f func()) error {
	a.awaitGraphics()
	try := func() error {
		a.gate.Lock()
		defer a.gate.Unlock()
		if a.vms.wantsScreen() {
			return errors.New("a VM is on this client's monitor")
		}
		if a.vms.installing() {
			return errors.New("a system is being installed on this client")
		}
		if err := a.ctAllowed(); err != nil {
			return err
		}
		f()
		return nil
	}
	err := try()
	for range 10 {
		if err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
		err = try()
	}
	return err
}

func (a *Agent) startPicture(ctx context.Context, file string) error {
	return a.download(ctx, "/agent/start-picture", file)
}

// splashWanted is for the time in which the graphics driver is there and nothing
// else has the monitor or is about to get it.
func (a *Agent) splashWanted() bool {
	select {
	case <-a.graphicsDone:
	default:
		return false
	}
	return a.mon.splash() && !a.vms.wantsScreen() && !a.vms.handing.Load() && !a.ct.onScreen() && !a.term.status().Busy()
}

func (a *Agent) show(text string) {
	if a.mon.setText(text) {
		log.Print(strings.ReplaceAll(text, "\n", " | "))
	}
}

// pick hands a choice from the menu to the session with the server.
func (a *Agent) pick(id string) bool {
	select {
	case a.picks <- id:
		return true
	case <-time.After(2 * time.Second):
		return false
	}
}

func (a *Agent) Run(ctx context.Context) error {
	a.life = ctx
	switchOnNICs(ctx)
	allowWake(ctx)
	trace.Plain(ctx, "modprobe", "edd").Run() // knows how the BIOS numbered the drives
	a.clearTest(ctx)
	a.vms.recover()
	TakeBackUSB()
	go a.vms.loop(ctx)
	go a.san.loop()
	go a.flows.Run(ctx)
	go a.watch.run(ctx, 20*time.Second)
	if a.boot.Mode == proto.ModeHypervisor {
		a.ct.recover()
		go a.ct.loop(ctx)
		a.shares.clearOld()
		go a.shares.loop(ctx)
		go a.mon.run(ctx)
		if a.mon.path != "" {
			go (&splash{dir: a.runDir, tty: a.mon.path, want: a.splashWanted, fetch: a.startPicture}).run(ctx)
		}
	}
	go func() {
		if err := watchDevices(ctx, a.rescan); err != nil {
			log.Print("watching for new hardware: ", err)
		}
	}()
	first := true
	marker := filepath.Join(a.runDir, "connected")
	if _, err := os.Stat(marker); err == nil {
		first = false // the agent restarted, the client did not
	}
	if first {
		go a.net.fallBack(ctx, func() {
			a.show("The static address of this client did not reach the orchestration server at " + a.boot.Server + ".\nAsking DHCP for an address...")
		})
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
	defer a.net.session(cancel)()
	dctx, dc := context.WithTimeout(ctx, 15*time.Second)
	defer dc()
	ws, err := a.dial(dctx, "/agent")
	if err != nil {
		return false, err
	}
	a.net.reached.Store(true)
	defer ws.CloseNow()
	ws.SetReadLimit(8 << 20)

	inv := CollectInventory(a.boot.MAC)
	try, failed := a.net.trying()
	b, _ := json.Marshal(proto.Hello{NetTry: try, NetFailed: failed, UUID: a.boot.UUID, MAC: a.boot.MAC, Mode: a.boot.Mode, Version: Version,
		Kernel: readFile("/proc/sys/kernel/osrelease"), FirstBoot: first, Once: a.boot.Once, Fallback: a.boot.Fallback, Inventory: inv})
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
	if w.Token != "" {
		a.boot.Token = w.Token
		os.WriteFile(filepath.Join(a.runDir, "token"), []byte(w.Token), 0o600)
	}
	setOwnScreen(w.Own)
	a.net.welcome(w.KeepNet, failed)
	if err := a.net.setDNS(ctx, w.DNS, &w.Usual); err != nil {
		log.Print("dns: ", err)
	}
	if a.boot.Mode == proto.ModeHypervisor {
		a.simple.Store(w.Display.Simple)
		a.prepareGraphics(w.Display.Simple, w.Cards)
	}
	what := "Hardware inventory sent. This client has no orchestration, so it waits."
	if a.boot.Mode == proto.ModeStorage {
		what = "iSCSI storage. The drives of this client are managed from the web interface."
	}
	if a.boot.Mode == proto.ModeHypervisor {
		what = "QEMU hypervisor is ready. The VM is controlled from the web interface." +
			"\nWhile it runs, Ctrl+Alt+F12 switches between this screen and the VM or the desktop of a container."
		if !inv.KVM {
			what += "\nHardware virtualization is off. Turn on VT-x or AMD-V in the BIOS setup, or the VM will be very slow."
		}
	}
	if a.boot.Fallback {
		what = "The drive that was chosen for this client could not be started.\n" + what
	}
	a.show(fmt.Sprintf("Client %d (%s), connected to %s.\n\n%s", w.ClientID, w.Name, a.boot.Server, what))
	a.mon.setOnline(true)
	defer a.mon.setOnline(false)
	a.watch.seen(true)
	defer a.watch.seen(false)
	defer a.endUSB() // the server sets everything up again
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case id := <-a.picks:
				b, _ := json.Marshal(proto.MenuPick{ID: id})
				wctx, wc := context.WithTimeout(ctx, 15*time.Second)
				wsjson.Write(wctx, ws, proto.Message{Type: proto.MsgMenu, Data: b})
				wc()
			case l := <-a.term.certs:
				b, _ := json.Marshal(l.pem)
				wctx, wc := context.WithTimeout(ctx, 15*time.Second)
				wsjson.Write(wctx, ws, proto.Message{Type: proto.MsgTerminalCerts, Name: l.id, Data: b})
				wc()
			}
		}
	}()

	go func() {
		for {
			e, done, err := a.sense.Next(ctx)
			if err != nil {
				return
			}
			b, _ := json.Marshal(e)
			wctx, wc := context.WithTimeout(ctx, 15*time.Second)
			err = wsjson.Write(wctx, ws, proto.Message{Type: proto.MsgSensor, Data: b})
			wc()
			if done(err == nil); err != nil {
				return
			}
		}
	}()

	sendTrace := func(t *proto.Trace) error {
		b, _ := json.Marshal(t)
		wctx, wc := context.WithTimeout(ctx, 15*time.Second)
		defer wc()
		return wsjson.Write(wctx, ws, proto.Message{Type: proto.MsgTrace, Data: b})
	}
	go reports.Run(ctx, sendTrace)
	go a.sendUPS(ctx, ws)

	sendInventory := func(ctx context.Context) error {
		next := CollectInventory(a.boot.MAC)
		b, _ := json.Marshal(next)
		wctx, wc := context.WithTimeout(ctx, 15*time.Second)
		defer wc()
		return wsjson.Write(wctx, ws, proto.Message{Type: proto.MsgInventory, Data: b})
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-a.rescan:
			}
			// One drive causes many events. Wait until they are over.
			for quiet := false; !quiet; {
				select {
				case <-ctx.Done():
					return
				case <-a.rescan:
				case <-time.After(1500 * time.Millisecond):
					quiet = true
				}
			}
			switchOnNICs(ctx)
			allowWake(ctx)
			sendInventory(ctx)
		}
	}()

	for _, v := range a.vms.all() { // the last message of the old connection can be lost
		v.sendTPM()
	}
	go func() {
		defer cancel()
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			b, _ := json.Marshal(a.status())
			wctx, wc := context.WithTimeout(ctx, 15*time.Second)
			// Before the status, so that no VM counts as off while this is missing.
			var err error
			for _, v := range a.vms.all() {
				if err != nil {
					break
				}
				if x := v.takeStore(); x != nil {
					b, _ := json.Marshal(x)
					if err = wsjson.Write(wctx, ws, proto.Message{Type: proto.MsgVMStore, Data: b}); err != nil {
						v.returnStore(x)
					}
				}
			}
			if err == nil {
				err = wsjson.Write(wctx, ws, proto.Message{Type: proto.MsgStatus, Data: b})
			}
			for _, v := range a.vms.all() { // after the status, which says that it is off
				if err == nil && v.takeOff() {
					b, _ := json.Marshal(proto.VMOff{VM: v.vmID})
					err = wsjson.Write(wctx, ws, proto.Message{Type: proto.MsgVMOff, Data: b})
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
			ctx := ctx
			if !quietCmds[m.Name] {
				ctx = reports.With(ctx, "cmd:"+m.ID, nil)
			}
			res := proto.Message{Type: proto.MsgResult, ID: m.ID}
			var err error
			res.Data, err = a.answer(ctx, m)
			if m.Name == proto.CmdRefresh && err == nil {
				err = sendInventory(ctx)
			}
			if err != nil {
				res.Err = err.Error()
			}
			reports.Flush(sendTrace) // before the answer, which ends the task
			if strings.HasPrefix(m.Name, "vm.") || strings.HasPrefix(m.Name, "job.") || strings.HasPrefix(m.Name, "nettest.") || strings.HasPrefix(m.Name, "san.") || m.Name == proto.CmdShares || m.Name == proto.CmdLend || strings.HasPrefix(m.Name, "rdp.") || strings.HasPrefix(m.Name, "ct.") || m.Name == proto.CmdNetRenew {
				// The server must know the new state by the time it gets the answer.
				b, _ := json.Marshal(a.status())
				wsjson.Write(ctx, ws, proto.Message{Type: proto.MsgStatus, Data: b})
			}
			wsjson.Write(ctx, ws, res)
		}()
	}
}

// answer carries out a command. Some have more to say than that it worked.
func (a *Agent) answer(ctx context.Context, m proto.Message) (data json.RawMessage, err error) {
	if m.Name == proto.CmdRecord {
		data, err = a.readRecord(ctx, m.Data)
	} else if m.Name == proto.CmdVMRecord {
		data, err = a.readVMRecord(ctx, m.Data)
	} else if m.Name == proto.CmdCTRecord {
		data, err = a.readCTRecord(ctx, m.Data)
	} else if m.Name == proto.CmdScanAct {
		data, err = a.actOnFinding(ctx, m.Data)
	} else if m.Name == proto.CmdHealth {
		var in proto.HealthRequest
		json.Unmarshal(m.Data, &in)
		hctx, cancel := context.WithTimeout(ctx, proto.HealthTimeout)
		data, err = json.Marshal(CheckHealth(hctx, in.Quick))
		cancel()
	} else if m.Name == proto.CmdBackups {
		data, err = a.listBackups(ctx, m.Data)
	} else if m.Name == proto.CmdFiles || m.Name == proto.CmdDiskTest {
		data, err = a.diskQuestion(ctx, m)
	} else if m.Name == proto.CmdTestPicture {
		data, err = a.testPicture(m.Data)
	} else if m.Name == proto.CmdScreen {
		data, err = a.screenPicture(m.Data)
	} else if m.Name == proto.CmdLayout {
		data, err = a.readLayout(ctx, m.Data)
	} else if m.Name == proto.CmdFolders {
		data, err = a.readFolders(ctx, m.Data)
	} else if m.Name == proto.CmdDiagnose {
		data, err = a.diagnose(ctx)
	} else if m.Name == proto.CmdDrivers {
		data, err = a.searchDrivers(ctx)
	} else if m.Name == proto.CmdGuard {
		err = a.watch.set(m.Data)
	} else if m.Name == proto.CmdUSBShare {
		data, err = a.shareUSB(ctx, m.Data)
	} else if m.Name == proto.CmdNetReach {
		data, err = reachServer(ctx, a.boot.Server, m.Data)
	} else {
		err = a.handle(ctx, m)
	}
	return data, err
}

// quietCmds are asked all the time, or carry what somebody types.
var quietCmds = map[string]bool{proto.CmdLayout: true, proto.CmdScreen: true, proto.CmdType: true, proto.CmdTypeCancel: true, proto.CmdUnlock: true, proto.CmdVNCOpen: true, proto.CmdCTOpen: true, proto.CmdTransfer: true, proto.CmdMenu: true, proto.CmdConsole: true, proto.CmdNetDone: true, proto.CmdNetFlow: true, proto.CmdSensors: true, proto.CmdUPS: true}

func (a *Agent) status() proto.Status {
	st := proto.Status{Host: a.stats.host(), Job: a.jobs.status(), Install: a.vm.installStatus(), SAN: a.san.status(), Shares: a.shares.status(), Lends: a.lends.status(), Terminal: a.term.status(), NetTest: a.nets.status(), NetFlow: a.flows.Status(), Sensors: a.sense.Status(), Containers: a.ct.status(), Net: a.net.status()}
	a.vms.fill(&st)
	return st
}

// ctAllowed refuses containers while a test or a restore needs the hardware for
// itself. Backups and scans don't mind them.
func (a *Agent) ctAllowed() error {
	if s := a.jobs.status(); s != nil && a.jobs.busy() != nil && len(s.Drives) == 0 && (s.Kind == proto.JobTest || s.Kind == proto.JobRestore || s.Kind == proto.JobFirmware) {
		return a.jobs.busy()
	}
	return nil
}

// startJob starts a test, a scan or a backup. With st.Drives it needs only those
// drives for itself, otherwise the whole client.
func (a *Agent) startJob(st proto.JobStatus, f func(context.Context, *job) error) error {
	a.gate.Lock()
	defer a.gate.Unlock()
	if err := a.jobs.busy(); err != nil {
		return err
	}
	if err := a.drivesOff(st.Drives); err != nil {
		return err
	}
	if err := a.san.busy(); err != nil {
		return err
	}
	// A scan takes nothing away from somebody who uses a remote terminal.
	if err := a.term.busy(); err != nil && st.Kind != proto.JobBackup && st.Kind != proto.JobScan && len(st.Drives) == 0 {
		return err
	}
	if (st.Kind == proto.JobTest || st.Kind == proto.JobRestore || st.Kind == proto.JobFirmware) && len(st.Drives) == 0 && a.ct.running() > 0 {
		return errors.New("containers are running. Stop them first")
	}
	back := func() {}
	if st.Kind != proto.JobFirmware && !onlyParts(st) {
		var err error
		if back, err = a.shares.hold(reports.With(context.Background(), "job:"+st.ID, nil), st.Drives); err != nil {
			return err
		}
	}
	err := a.jobs.start(st, func(ctx context.Context, j *job) error {
		defer back()
		return f(ctx, j)
	})
	if err != nil {
		back()
	}
	return err
}

func nonEmpty(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

// onlyParts tells that a test is not about a drive.
func onlyParts(st proto.JobStatus) bool {
	return st.Kind == proto.JobTest && !slices.ContainsFunc(st.Tests, func(t proto.TestResult) bool { return strings.HasPrefix(t.ID, "disk:") })
}

// drivesOff makes sure that no running VM has one of the drives. Without drives,
// no VM may run at all.
func (a *Agent) drivesOff(drives []string) error {
	if len(drives) == 0 {
		if len(a.vms.lentDisks()) > 0 {
			return errLending
		}
		return a.vms.off()
	}
	for _, x := range a.vms.drives() {
		for _, d := range drives {
			if sameDrive(x, d) {
				return fmt.Errorf("a VM that runs now uses the drive %s. Shut it down first", filepath.Base(wholeDrive(d)))
			}
		}
	}
	return nil
}

// vmFree says why a VM can't have its drives now: a job or a share has them.
func (a *Agent) vmFree(c *proto.VMConfig) error {
	st := a.jobs.status()
	for _, d := range c.Disks {
		if d.Path == "" {
			continue
		}
		if err := a.shares.uses(d.Path); err != nil {
			return err
		}
		if st.Running() && slices.ContainsFunc(st.Drives, func(x string) bool { return sameDrive(x, d.Path) }) {
			return a.jobs.busy()
		}
	}
	if st.Running() && len(st.Drives) == 0 {
		return a.jobs.busy()
	}
	return nil
}

func (a *Agent) handle(ctx context.Context, m proto.Message) error {
	if (strings.HasPrefix(m.Name, "vm.") || strings.HasPrefix(m.Name, "ct.")) && a.boot.Mode != proto.ModeHypervisor {
		return errors.New("this client is not running the QEMU hypervisor. Assign it and restart the client")
	}
	switch m.Name {
	case proto.CmdVMStart:
		var in proto.StartVM
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		a.gate.Lock()
		defer a.gate.Unlock()
		if err := a.vmFree(&in.Config); err != nil {
			return err
		}
		if in.Config.GPU != nil || in.Install != nil { // it needs the keyboard, or shows what it does
			if err := a.term.busy(); err != nil {
				return err
			}
		}
		if in.Install != nil && in.Install.WinAgent {
			if err := a.fetchWinAgent(); err != nil {
				return fmt.Errorf("the Windows agent could not be loaded from the server: %w", err)
			}
		}
		if in.Install != nil && in.Install.Drivers {
			if err := a.fetchDrivers("id=" + in.Install.ID); err != nil {
				return err
			}
		}
		return a.vms.start(ctx, &in)
	case proto.CmdCTStart:
		var in proto.StartCT
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		if err := a.ctAllowed(); err != nil {
			return err
		}
		return a.ct.start(context.WithoutCancel(ctx), in)
	case proto.CmdCTExport:
		var in proto.CTExport
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return a.exportCT(ctx, &in)
	case proto.CmdCTOpen:
		var in proto.CTOpen
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return a.openCT(&in)
	case proto.CmdCTStop, proto.CmdCTFront, proto.CmdCTSetup:
		var in proto.CTAction
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		switch m.Name {
		case proto.CmdCTFront:
			return a.ct.choose(in.ID)
		case proto.CmdCTSetup:
			return a.ct.again(in.ID)
		}
		return a.ct.stop(ctx, in.ID, in.Kill)
	case proto.CmdInstallContinue:
		var in proto.InstallContinue
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		if in.Drivers {
			if err := a.fetchDrivers("more=1&id=" + in.ID); err != nil {
				return err
			}
		}
		return a.vm.continueInstall(ctx, &in)
	case proto.CmdMenu:
		var in proto.Menu
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		a.mon.setMenu(in, time.Now())
		return nil
	case proto.CmdTerminalHome:
		var in *proto.Terminal
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		if in != nil {
			a.simple.Store(in.Display.Simple)
		}
		a.term.setHome(in)
		return nil
	case proto.CmdTerminalStart:
		var in proto.Terminal
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return a.term.start(&in)
	case proto.CmdTerminalEnd:
		return a.term.end()
	case proto.CmdVMShutdown, proto.CmdVMStop, proto.CmdVMReset, proto.CmdVMPause, proto.CmdVMResume, proto.CmdUnlock, proto.CmdTypeCancel:
		var in proto.VMAction
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		v, err := a.vms.get(in.VM)
		if err != nil {
			return err
		}
		switch m.Name {
		case proto.CmdVMShutdown:
			return v.shutdown(ctx)
		case proto.CmdVMStop:
			return v.stop(ctx)
		case proto.CmdVMReset:
			return v.simple(ctx, "system_reset")
		case proto.CmdVMPause:
			return v.simple(ctx, "stop")
		case proto.CmdVMResume:
			return v.simple(ctx, "cont")
		case proto.CmdUnlock:
			return v.unlockNow()
		}
		return v.stopTyping()
	case proto.CmdVMTestDrive:
		var in proto.VMTestDrive
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		v, err := a.vms.get(in.VM)
		if err != nil {
			return err
		}
		return v.testDrive(ctx, in.On)
	case proto.CmdVMNet, proto.CmdCTNet:
		var in proto.NetChange
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		if m.Name == proto.CmdCTNet {
			return a.ct.changeNet(ctx, in.ID, in.VLANs)
		}
		v, err := a.vms.get(in.ID)
		if err != nil {
			return err
		}
		return v.changeNet(ctx, in.VLANs)
	case proto.CmdVNCOpen:
		var in proto.VNCOpen
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		if in.Own {
			return a.openOwn(in.Tunnel)
		}
		v, err := a.vms.get(in.VM)
		if err != nil {
			return err
		}
		return a.openVNC(v, in.Tunnel)
	case proto.CmdTransfer:
		var in proto.FilesOpen
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return a.openFiles(&in)
	case proto.CmdFilesDrive:
		var in proto.FilesDrive
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		v, err := a.vms.get(in.VM)
		if err != nil {
			return err
		}
		return v.filesDrive(ctx, &in)
	case proto.CmdRefresh:
		rescan(ctx)
		return nil
	case proto.CmdTest:
		var in proto.StartTest
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		checks, err := a.checks(&in)
		if err != nil {
			return err
		}
		st := proto.JobStatus{ID: in.ID, Kind: proto.JobTest}
		for _, c := range checks {
			st.Tests = append(st.Tests, proto.TestResult{ID: c.id, Name: c.name, State: proto.JobWaiting})
		}
		if in.Beside {
			for _, c := range checks {
				if p, ok := strings.CutPrefix(c.id, "disk:"); ok {
					st.Drives = append(st.Drives, p)
				}
			}
			if len(st.Drives) != len(checks) {
				return errors.New("only tests of drives can run beside VMs")
			}
		}
		return a.startJob(st, func(ctx context.Context, j *job) error { return a.runTests(ctx, j, checks) })
	case proto.CmdBackup:
		var in proto.StartBackup
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		start, st := a.startJob, proto.JobStatus{ID: in.ID, Kind: proto.JobBackup}
		if in.VMDisk != nil { // of the VM, which can go on, or of a container
			start = a.startDiskJob
		} else {
			st.Drives = append([]string{in.Source}, nonEmpty(in.Device)...)
		}
		return start(st,
			func(ctx context.Context, j *job) error { return a.backup(ctx, j, &in) })
	case proto.CmdScan:
		var in proto.StartScan
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return a.startJob(proto.JobStatus{ID: in.ID, Kind: proto.JobScan, Drives: in.Drives},
			func(ctx context.Context, j *job) error { return a.scan(ctx, j, &in) })
	case proto.CmdFirmware:
		var in proto.InstallFirmware
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return a.startJob(proto.JobStatus{ID: in.ID, Kind: proto.JobFirmware},
			func(ctx context.Context, j *job) error { return a.installFirmware(ctx, j, &in) })
	case proto.CmdShares:
		if a.boot.Mode != proto.ModeHypervisor {
			return errors.New("this client is not running the QEMU hypervisor, which shares its drives")
		}
		var in []proto.Share
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		a.gate.Lock()
		defer a.gate.Unlock()
		return a.shares.apply(ctx, in)
	case proto.CmdLend:
		if a.boot.Mode != proto.ModeHypervisor {
			return errors.New("this client is not running the QEMU hypervisor, which lends its drives")
		}
		var in []proto.Lend
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		a.gate.Lock()
		defer a.gate.Unlock()
		return a.lends.apply(ctx, in, a.lendFree)
	case proto.CmdSAN:
		if a.boot.Mode != proto.ModeStorage {
			return errors.New("this client was not started as iSCSI storage")
		}
		var in proto.SANConfig
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		a.gate.Lock()
		defer a.gate.Unlock()
		if err := a.jobs.busy(); err != nil {
			return err
		}
		return a.san.apply(ctx, &in)
	case proto.CmdRestore:
		var in proto.StartRestore
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		start, st := a.startJob, proto.JobStatus{ID: in.ID, Kind: proto.JobRestore}
		if in.VMDisk != nil { // other VMs can go on
			start = a.startDiskJob
		} else {
			st.Drives = append([]string{in.Target}, nonEmpty(in.Device)...)
		}
		return start(st,
			func(ctx context.Context, j *job) error { return a.restore(ctx, j, &in) })
	case proto.CmdBackupTest:
		var in proto.StartBackupTest
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		if a.boot.Mode != proto.ModeHypervisor {
			return errors.New("this client is not running the QEMU hypervisor, which a test of a backup needs")
		}
		// VMs can go on and start. It only needs the device that shows the restored drive.
		st := proto.JobStatus{ID: in.ID, Kind: proto.JobBackupTest, Drives: append([]string{proto.VMDiskDevice}, nonEmpty(in.Device)...), Tests: backupChecks(&in)}
		return a.startDiskJob(st, func(ctx context.Context, j *job) error { return a.testBackup(ctx, j, &in) })
	case proto.CmdDiskCopy:
		var in proto.CopyDisk
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return a.startJob(proto.JobStatus{ID: in.ID, Kind: proto.JobCopy},
			func(ctx context.Context, j *job) error { return a.copyDisk(ctx, j, &in) })
	case proto.CmdBitLockerTest:
		var in proto.BitLockerTest
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		if err := testBitLocker(ctx, in.Path, in.Key); err != nil {
			return err
		}
		for _, v := range a.vms.running() { // one may be waiting for it right now
			v.learnKey(in.Path, in.Key)
		}
		return nil
	case proto.CmdType:
		var in proto.TypeText
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		v, err := a.vms.get(in.VM)
		if err != nil {
			return err
		}
		return v.typeText(&in)
	case proto.CmdUSB:
		var in proto.USBAction
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		if name := a.ct.usbHolder(in.ID); in.Attach && name != "" {
			return fmt.Errorf("the container %s has this device", name)
		}
		v, err := a.vms.get(in.VM)
		if err != nil {
			return err
		}
		if in.Attach && a.vms.hasUSB(in.ID) {
			return errors.New("a VM has this device already")
		}
		if err := usbFree(usbDir(in.ID), nil, a.takenDrives()); err != nil && in.Attach {
			return err
		}
		return v.usb(ctx, in.ID, in.Attach)
	case proto.CmdCTUSB:
		var in proto.CTUSB
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return a.ownUSB(ctx, &in)
	case proto.CmdUSBUse:
		var in proto.USBUse
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return a.useUSB(ctx, &in)
	case proto.CmdUSBIdle:
		var in proto.USBUse
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return a.borrowedIdle(ctx, in.Link)
	case proto.CmdPrint:
		var in proto.USBPrint
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return a.print(ctx, &in)
	case proto.CmdConsole:
		var in proto.Console
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		setOwnScreen(in.Own)
		return a.vms.setConsole(in)
	case proto.CmdMedia:
		var in proto.ChangeMedia
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		v, err := a.vms.get(in.VM)
		if err != nil {
			return err
		}
		return v.media(ctx, &in)
	case proto.CmdDiskMake:
		var in proto.LocalFile
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return a.makeLocalDisk(ctx, &in)
	case proto.CmdNetTest, proto.CmdNetAnswer, proto.CmdNetStop, proto.CmdNetDone:
		return a.nets.do(ctx, m)
	case proto.CmdNetFlow:
		var in proto.NetFlow
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		if err := in.Check(); err != nil {
			return err
		}
		a.flows.Set(in)
		return nil
	case proto.CmdChime:
		return playChime(ctx)
	case proto.CmdSensors:
		var in []proto.USBSensor
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return a.sense.Set(in)
	case proto.CmdUPS:
		var in []proto.UPSConfig
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		for i := range in {
			if err := in[i].Check(); err != nil {
				return err
			}
		}
		a.ups.Set(a.life, in)
		return nil
	case proto.CmdUPSDo:
		var in proto.UPSDo
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return a.ups.Do(ctx, in)
	case proto.CmdNetFlowTry:
		var bad []string
		for _, t := range a.flows.Try() {
			if t.Error != "" {
				bad = append(bad, t.Address+" "+t.Error)
			}
		}
		if len(bad) > 0 {
			return errors.New(strings.Join(bad, "\n"))
		}
		return nil
	case proto.CmdJobCancel:
		return a.jobs.stop()
	case proto.CmdSetDNS:
		var in proto.DNS
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return a.net.setDNS(ctx, in, nil)
	case proto.CmdNetTry:
		var in proto.NetTry
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return a.net.try(&in)
	case proto.CmdNetRenew:
		return a.net.renew(ctx)
	case proto.CmdWake:
		var in proto.WakeUp
		if err := json.Unmarshal(m.Data, &in); err != nil {
			return err
		}
		return a.net.wake(in.MACs)
	case proto.CmdReboot, proto.CmdPowerOff:
		verb := strings.TrimPrefix(m.Name, "host.")
		trace.Note(ctx, "systemctl "+verb, "", nil) // afterwards it is too late
		go func() {
			time.Sleep(500 * time.Millisecond) // let the answer out first
			a.ct.stopAll()
			exec.Command("systemctl", verb).Run()
		}()
		return nil
	}
	return fmt.Errorf("this client doesn't know the command %q. Restart it to load the current version", m.Name)
}

func (a *Agent) openVNC(v *vmManager, tunnel string) error {
	vnc, err := net.DialTimeout("unix", v.vncSocket(), 3*time.Second)
	if err != nil {
		return errors.New("the VM is not running")
	}
	go func() {
		c, err := a.tunnel(tunnel)
		if err != nil {
			vnc.Close()
			return
		}
		proto.Pipe(vnc, c)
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
	out, err := trace.Command(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %v: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}
