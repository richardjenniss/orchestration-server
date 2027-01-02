// Package server is the orchestration server: web interface, API, client
// connections, and the configuration of DHCP, DNS, TFTP and storage.
package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io/fs"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/agent"
	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
	"github.com/richardjenniss/orchestration-server/internal/unattend"
	"github.com/richardjenniss/orchestration-server/internal/ups"
	"github.com/richardjenniss/orchestration-server/web"
)

// Version is set at build time.
var Version = "dev"

type Config struct {
	DataDir    string // the save area on the boot USB
	BootDir    string // vmlinuz, initrd.img and filesystem.squashfs for clients
	AddDir     string // what clients load only when they need it, see serveAddition
	TFTPDir    string
	StorageDir string
	HTTPAddr   string
	HTTPSAddr  string
	Socket     string // local control socket for the console
	Root       string // prefix for system configuration, development only
	Dev        bool
	WinAgent   string // the agent for PCs that run Windows
	LinuxAgent string // and for Linux that this server installed
	NFSen      string // archive with nfsen-ng, for the NetFlow server
	NodeRED    string // archive with Node-RED and its Node.js
	SignIn     string // orch-signin, for services that can't ask an LDAP server
}

type Server struct {
	cfg         Config
	ctx         context.Context
	store       *Store
	hub         *hub
	sys         *System
	storage     *storageManager
	events      *eventLog
	timeline    *timeline     // see timeline.go
	logs        logWatch      // see syslog.go
	maint       maintainState // see maintainwork.go
	readings    readings      // see readings.go
	power       upsState      // see ups.go
	probes      probeState
	started     time.Time
	incidents   incidentStore
	limitMu     sync.Mutex
	beyond      map[string]time.Time // when a value went past its limit, see limits.go
	cutMu       sync.Mutex
	cutting     bool      // machines shut down or start because of a power cut
	zabbix      zabbixHub // see zabbixsync.go
	auth        *sessions
	shares      smbShares
	terminals   terminalChecks // see terminalcheck.go
	paper       paperManager
	nettests    netTestStore
	labelling   labelState
	win         winHub
	leaving     sync.Map // of vmKey: restarts that wait for VMs, see power.go
	host        *hostMonitor
	puttingBack sync.Map  // versions of root images, see startPutBack
	install     *progress // an installation or an update of the server itself
	relMu       sync.Mutex
	latest      *release

	applyKick chan struct{}
	applyMu   sync.Mutex
	applyErr  string
	bootErr   string

	imgMu  sync.Mutex
	images map[string][]unattend.Image // editions found in ISOs

	winMu   sync.Mutex
	winFile map[bool]agentFile // true is the one for Linux

	linuxRuns linuxProgress
	linuxGet  linuxFetch
	virtioGet linuxFetch

	templateGet linuxFetch // a download, or a container that is being saved
	catalogs    templateCatalog
	ctExports   sync.Map // of containers, by the key in the client's address
	mountISO    func(iso, dir string) error

	glpi   glpiState
	svc    serviceHub
	boot   *bootState // see bootservices.go
	ldapUp ldapState

	visits     holds
	stopping   holds // canceled installations whose VM is being stopped
	sched      scheduler
	clam       definitions
	lvfs       lvfs
	checking   holds // machines that are being checked
	healthMu   sync.Mutex
	startMu    sync.Mutex
	startingVM map[int]int // VMs that are about to start, by client
	lends      lends
	lampState  lampState
	ctUsers    sync.Map       // who started a container, by ctRef
	startingCT map[string]int // the same for containers, by client and ID
	vmShareMu  sync.Mutex
	bulk       bulkState
	waits      bulkWaits
	shots      shots
	transfers  transfers
	net        netMap
	trials     netTrials // new addresses that clients try, see clientnet.go
	sw         switchMap
	online     reachState
	sense      sensorHub
	ntf        *notifyState

	usb      *usbManager
	usage    usageManager
	printers printerManager
	poolMu   sync.Mutex
	pools    map[string]poolLive
	exports  kernelExports

	driveMu sync.Mutex // one change to the server's drives at a time

	certMu sync.Mutex
	certPE string
	cert   *tls.Certificate
}

func New(cfg Config) (*Server, error) {
	if cfg.BootDir == "" {
		cfg.BootDir = bootDir()
	}
	if !cfg.Dev {
		if err := settleSettings(cfg.DataDir, trying(), wentBack()); err != nil {
			return nil, err
		}
	}
	store, err := OpenStore(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	sys := &System{Root: cfg.Root, Dev: cfg.Dev}
	s := &Server{cfg: cfg, ctx: context.Background(), store: store, hub: newHub(), sys: sys, terminals: terminalChecks{do: agent.CheckTerminal},
		storage: newStorageManager(cfg.StorageDir, sys), events: newEventLog(filepath.Join(cfg.DataDir, "tasks")), timeline: newTimeline(filepath.Join(cfg.DataDir, "timeline")), readings: readings{dir: filepath.Join(cfg.DataDir, "readings")}, auth: newSessions(), started: time.Now(), power: upsState{kick: make(chan struct{}, 1), reader: ups.New(upsDir(cfg))}, shares: smbShares{open: map[shareKey]shareUse{}},
		applyKick: make(chan struct{}, 1), images: map[string][]unattend.Image{}, winFile: map[bool]agentFile{}, startingVM: map[int]int{}, lends: lends{waking: map[string]bool{}, apply: map[int]*sync.Mutex{}}, startingCT: map[string]int{}, mountISO: mountISO, waits: defaultBulkWaits,
		pools: map[string]poolLive{}, exports: kernelExports{root: "/sys/kernel/config", load: func(modules ...string) error {
			for _, m := range modules {
				if _, err := sys.run("modprobe", m); err != nil {
					return fmt.Errorf("the kernel has no %s: %w", m, err)
				}
			}
			return nil
		}}}
	s.nettests.load(filepath.Join(cfg.DataDir, "nettests"))
	s.incidents.load(filepath.Join(cfg.DataDir, "incidents"))
	err = store.Update(func(st *State) error {
		if st.TLSCert == "" {
			c, k, err := newCertificate()
			if err != nil {
				return err
			}
			st.TLSCert, st.TLSKey = c, k
		}
		if len(st.Secret) == 0 {
			st.Secret = make([]byte, 32)
			rand.Read(st.Secret)
		}
		if st.Host == nil {
			st.Host = newHost()
		}
		if st.WinKey == "" {
			st.WinKey = randomHex(16)
		}
		if st.Settings.Interface == "" {
			st.Settings.Interface = guessInterface()
		}
		return nil
	})
	s.svc = newServiceHub()
	s.boot = newBootState(sys)
	s.boot.moves.kea = s.keaInside
	s.loadUsage()
	s.win.m = map[sysID]*winConn{}
	s.online.kick, s.online.probes = make(chan struct{}, 1), realProbes
	s.usb, s.printers.m = newUSBManager(), map[string]*printerPort{}
	s.host, s.install = newHostMonitor(sys), &progress{log: s.events}
	s.host.found = s.updateHost
	s.initTasks()
	s.labelling.turn, s.labelling.open = make(chan struct{}, 1), s.openLabelPrinter
	s.initPaper()
	s.initNotify()
	s.initSensors()
	s.initMaintenance()
	return s, err
}

func guessInterface() string {
	nics := serverNICs()
	for _, n := range nics {
		if n.Carrier {
			return n.MAC
		}
	}
	if len(nics) > 0 {
		return nics[0].MAC
	}
	return ""
}

func newCertificate() (certPEM, keyPEM string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	t := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "Orchestration Server"},
		// The server may have no correct clock, so the range is wide.
		NotBefore: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), NotAfter: time.Date(2060, 1, 1, 0, 0, 0, 0, time.UTC),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{"server.orch.lan"}, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, t, t, &key.PublicKey, key)
	if err != nil {
		return "", "", err
	}
	kb, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb})), nil
}

// certificate follows the state, because a restored backup brings its own.
func (s *Server) certificate() (*tls.Certificate, error) {
	st := s.store.Get()
	s.certMu.Lock()
	defer s.certMu.Unlock()
	if s.cert == nil || s.certPE != st.TLSCert {
		c, err := tls.X509KeyPair([]byte(st.TLSCert), []byte(st.TLSKey))
		if err != nil {
			return nil, err
		}
		s.cert, s.certPE = &c, st.TLSCert
	}
	return s.cert, nil
}

func (s *Server) fingerprint() string {
	c, err := s.certificate()
	if err != nil {
		return ""
	}
	h := sha256.Sum256(c.Certificate[0])
	return hex.EncodeToString(h[:])
}

// changed must be called after every state change. Boot files are written
// right away; services follow in the background, since that can take a while
// and may move the server to another address.
func (s *Server) changed() {
	s.applyMu.Lock()
	err := syncBootFiles(s.cfg.TFTPDir, bootFiles(s.store.Get(), s.fingerprint()))
	was := s.bootErr
	s.bootErr = errText(err)
	s.applyMu.Unlock()
	if err != nil && was != errText(err) {
		s.events.add(s.ctx, 0, "Write boot files", err)
	}
	s.usb.look()
	s.svc.look()
	s.boot.look()
	select {
	case s.applyKick <- struct{}{}:
	default:
	}
	s.sendDesktops()
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (s *Server) applyLoop() {
	retry := time.NewTicker(20 * time.Second)
	defer retry.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.applyKick:
			time.Sleep(200 * time.Millisecond) // let the HTTP answer leave first
		case <-retry.C:
			if s.applyError() == "" {
				continue
			}
		}
		var ran []proto.TaskCommand // most of the time there is nothing to do
		err := s.sys.with(trace.With(s.ctx, func(c proto.TaskCommand) { ran = append(ran, c) })).Apply(s.store.Get())
		s.applyMu.Lock()
		was := s.applyErr
		s.applyErr = errText(err)
		s.applyMu.Unlock()
		if was != errText(err) || err == nil && len(ran) > 0 {
			_, t := s.events.begin(s.ctx, 0, "Apply network services")
			for _, c := range ran {
				s.events.record(t.id, "", c)
			}
			t.end(err)
		}
		s.reachApplied()
	}
}

func (s *Server) applyError() string {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	return s.applyErr
}

func (s *Server) Run(ctx context.Context) error {
	s.ctx = ctx
	s.changed()
	go s.events.run(ctx)
	go s.watchTasks()
	go s.runPaper(ctx)
	go s.watchLamps()
	go s.applyLoop()
	go s.host.run(ctx)
	if !s.cfg.Dev {
		if err := s.startLocal(); err != nil {
			s.events.add(ctx, 0, "Prepare the server's own drives", err)
		}
	}
	go s.storage.Run(ctx, s.store.Get)
	go s.watchPools()
	go s.watchVMShares()
	go s.watchLends()
	go s.watchImages()
	s.watchWaiting()
	go s.watchLinux()
	go s.watchStorages()
	go s.watchAlarms()
	s.holdClients()
	go s.runSchedules()
	go s.keepDefinitions()
	go s.watchHealth()
	go s.watchNetwork()
	go s.watchSwitches()
	go s.watchReach()
	go s.watchUSB()
	go s.watchSensors()
	go s.watchMaintenance()
	go s.watchUsage()
	go s.watchServices()
	go s.watchBoot()
	s.timelineStart()
	go s.watchReadings()
	go s.watchUPS()
	go s.watchProbes()
	go s.watchZabbix()

	os.Remove(s.cfg.Socket)
	ul, err := net.Listen("unix", s.cfg.Socket)
	if err != nil {
		return err
	}
	if err := os.Chmod(s.cfg.Socket, 0o600); err != nil {
		return err
	}
	tl, err := net.Listen("tcp4", s.cfg.HTTPSAddr)
	if err != nil {
		return err
	}
	hl, err := net.Listen("tcp4", s.cfg.HTTPAddr)
	if err != nil {
		return err
	}
	quiet := log.New(os.Stderr, "http: ", 0)
	errc := make(chan error, 3)
	srv := func(h http.Handler) *http.Server {
		return &http.Server{Handler: h, ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 2 * time.Minute, ErrorLog: quiet}
	}
	local, web, plain := srv(s.localOnly(s.asUser(s.api()))), srv(s.webHandler()), srv(s.plainHandler())
	web.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return s.certificate() }}
	go func() { errc <- local.Serve(ul) }()
	go func() { errc <- web.ServeTLS(tl, "", "") }()
	go func() { errc <- plain.Serve(hl) }()
	go s.watchUpdate()
	log.Printf("orchestration server %s: web interface on %s, boot files on %s", Version, s.cfg.HTTPSAddr, s.cfg.HTTPAddr)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		for _, x := range []*http.Server{local, web, plain} {
			x.Close()
		}
		s.timelineStop()
		return nil
	}
}

// webHandler serves HTTPS: the interface, its API and the client agents.
func (s *Server) webHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /agent", s.handleAgent)
	mux.HandleFunc("GET /agent/tunnel", s.handleTunnel)
	mux.HandleFunc("GET /agent/drivers", s.handleInstallDrivers)
	mux.HandleFunc("PUT /agent/template/{key}", s.handleTemplateFiles)
	mux.HandleFunc("GET /m/{id}", s.openEquipment)
	mux.HandleFunc("GET /agent/clamav", s.serveDefinitions)
	mux.HandleFunc("GET /agent/firmware/{sha}", s.serveFirmware)
	mux.HandleFunc("GET /agent/clamav/{name}", s.serveDefinitions)
	mux.HandleFunc("GET /agent/remote-desktop", s.serveTerminalPack)
	mux.HandleFunc("GET /agent/web-page", s.serveTerminalPack)
	mux.HandleFunc("GET /agent/graphics/{pack}", s.serveGraphics)
	mux.HandleFunc("GET /agent/start-picture", s.serveStartPicture)
	mux.HandleFunc("GET /winagent", s.handleWinAgent)
	mux.HandleFunc("GET /winagent/virtio", s.handleWinVirtIO)
	mux.HandleFunc("GET /winagent/program", s.handleWinProgram)
	mux.HandleFunc("GET /winagent/data/{job}", s.handleJobData)
	mux.HandleFunc("POST /winagent/result/{job}", s.handleJobResult)
	mux.HandleFunc("POST /linux/report", s.handleLinuxReport)
	mux.HandleFunc("GET /winagent/files/{storage}/{path...}", s.handleWinFile)
	mux.Handle("/api/", s.requireLogin(s.asUser(s.api())))
	sub, err := fs.Sub(web.Static, "static")
	if err != nil {
		panic(err)
	}
	files := http.FileServerFS(sub)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-cache")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: blob:; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		files.ServeHTTP(w, r)
	})
	return mux
}

// plainHandler serves HTTP for iPXE and the early boot, which can't check our
// certificate. It gives out boot images and signed ISO links, and a new
// Windows reports here that it is ready.
func (s *Server) plainHandler() http.Handler {
	mux := http.NewServeMux()
	for _, f := range []string{"vmlinuz", "initrd.img", "filesystem.squashfs"} {
		mux.HandleFunc("GET /boot/"+f, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			http.ServeFile(w, r, filepath.Join(s.cfg.BootDir, f))
		})
	}
	mux.HandleFunc("GET /iso/{token}/{storage}/{path...}", s.storage.serveISO(func() []byte { return s.store.Get().Secret }))
	mux.HandleFunc("GET /start/{token}/{id}", s.handleStart)
	mux.HandleFunc("GET /linux/agent/{key}/"+proto.LinuxAgentFile, s.handleLinuxSetup)
	mux.HandleFunc("GET /wazuh/agent/{file}", s.handleWazuhAgent)
	mux.HandleFunc("GET /diagnostics/{file}", serveDiagScript)
	mux.HandleFunc("GET /linux/{token}/boot", s.handleLinuxBoot)
	mux.HandleFunc("GET /linux/{token}/{file}", s.handleLinuxFile)
	mux.HandleFunc("POST /windows/{token}/ready", s.handleWindowsReady)
	mux.HandleFunc("GET /windows/agent/{key}/"+proto.WinAgentFile, s.handleWinSetup)
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		_, port, _ := net.SplitHostPort(s.cfg.HTTPSAddr)
		if port != "443" && port != "" {
			host = net.JoinHostPort(host, port)
		}
		http.Redirect(w, r, "https://"+host+"/", http.StatusFound)
	})
	return mux
}
