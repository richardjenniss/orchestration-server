package server

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/svc"
	"github.com/richardjenniss/orchestration-server/internal/winread"
)

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func httpError(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		httpError(w, http.StatusBadRequest, fmt.Errorf("the request is not valid: %w", err))
		return false
	}
	return true
}

// ---- sign-in ----

const (
	sessionCookie = "orch_session"
	sessionLife   = 12 * time.Hour
	minPassword   = 8
)

type sessions struct {
	mu    sync.Mutex
	m     map[string]time.Time
	who   map[string]account
	view  map[string]bool // those that may only look, see ownscreen.go
	fails int
	until time.Time
}

func newSessions() *sessions {
	return &sessions{m: map[string]time.Time{}, view: map[string]bool{}, who: map[string]account{}}
}

func (a *sessions) create(who account) string {
	t := randomHex(32)
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for k, exp := range a.m {
		if now.After(exp) {
			delete(a.m, k)
			delete(a.view, k)
			delete(a.who, k)
		}
	}
	a.m[t], a.who[t] = now.Add(sessionLife), who
	return t
}

func (a *sessions) valid(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	exp, ok := a.m[c.Value]
	if !ok || time.Now().After(exp) || a.view[c.Value] && !viewOnly(r) {
		return false
	}
	a.m[c.Value] = time.Now().Add(sessionLife)
	return true
}

func (a *sessions) clear() {
	a.mu.Lock()
	a.m, a.view, a.who = map[string]time.Time{}, map[string]bool{}, map[string]account{}
	a.mu.Unlock()
}

// throttle slows password guessing: after five misses, one try per 5 seconds.
func (a *sessions) throttled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.fails >= 5 && time.Now().Before(a.until)
}

func (a *sessions) result(ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ok {
		a.fails = 0
		return
	}
	a.fails++
	a.until = time.Now().Add(5 * time.Second)
}

func checkPassword(p string) error {
	if len(p) < minPassword {
		return fmt.Errorf("the password needs at least %d characters", minPassword)
	}
	if len(p) > 72 {
		return errors.New("the password can have at most 72 characters")
	}
	return nil
}

type localKey struct{}

func isLocal(r *http.Request) bool { return r.Context().Value(localKey{}) != nil }

// localOnly marks requests from the root-only control socket.
func (s *Server) localOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(contextWithLocal(r)))
	})
}

func (s *Server) requireLogin(h http.Handler) http.Handler {
	open := map[string]bool{"/api/session": true, "/api/login": true, "/api/server/close-screen": true}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Browsers always name the origin of a cross-site write.
		if o := r.Header.Get("Origin"); r.Method != http.MethodGet && o != "" && o != "https://"+r.Host {
			httpError(w, http.StatusForbidden, errors.New("request from another site refused"))
			return
		}
		// Before the check, as a session that ends in between has no account any more
		// and would count as the first administrator.
		who := s.auth.account(r)
		if !open[r.URL.Path] && !s.auth.valid(r) {
			httpError(w, http.StatusUnauthorized, errors.New("please sign in"))
			return
		}
		if err := who.mayOnly(r); err != nil && !open[r.URL.Path] {
			httpError(w, http.StatusForbidden, err)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		User, Password string
		Local          bool // the first administrator account, although there is an LDAP server
	}
	if !readJSON(w, r, &in) {
		return
	}
	hash := s.store.Get().AdminHash
	if hash == "" {
		httpError(w, http.StatusForbidden, errors.New("set the administrator password on the server's own screen first"))
		return
	}
	if s.auth.throttled() {
		httpError(w, http.StatusTooManyRequests, errors.New("too many attempts. Wait a few seconds and try again"))
		return
	}
	who := account{}
	if s.store.Get().LDAPSignIn && !in.Local && !onServer(r) {
		var err error
		if who, err = s.ldapSignIn(r, in.User, in.Password); err != nil {
			code := http.StatusForbidden
			if errors.Is(err, svc.ErrDown) {
				code = http.StatusServiceUnavailable
			}
			httpError(w, code, err)
			return
		}
	} else {
		ok := bcrypt.CompareHashAndPassword([]byte(hash), []byte(in.Password)) == nil
		s.auth.result(ok)
		if !ok {
			s.events.add(by(r.Context(), userLocal), 0, "Sign-in", fmt.Errorf("wrong password, from %s", peer(r)))
			httpError(w, http.StatusForbidden, errors.New("wrong password"))
			return
		}
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: s.auth.create(who), Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
	writeJSON(w, map[string]bool{"ok": true})
}

// checkAdmin asks for the password again, for what a signed-in browser alone is not
// enough. The answer's code belongs to the error.
func (s *Server) checkAdmin(r *http.Request, password string) (int, error) {
	if isLocal(r) {
		return 0, nil
	}
	if s.auth.throttled() {
		return http.StatusTooManyRequests, errors.New("too many attempts. Wait a few seconds and try again")
	}
	ok := bcrypt.CompareHashAndPassword([]byte(s.store.Get().AdminHash), []byte(password)) == nil
	s.auth.result(ok)
	if !ok {
		return http.StatusForbidden, errors.New("the password is wrong")
	}
	return 0, nil
}

func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request) {
	var in struct{ Current, New string }
	if !readJSON(w, r, &in) {
		return
	}
	if code, err := s.checkAdmin(r, in.Current); err != nil {
		httpError(w, code, err)
		return
	}
	if err := checkPassword(in.New); err != nil {
		httpError(w, http.StatusBadRequest, err)
		return
	}
	h, err := bcrypt.GenerateFromPassword([]byte(in.New), bcrypt.DefaultCost)
	if err == nil {
		err = s.store.Update(func(st *State) error { st.AdminHash = string(h); return nil })
	}
	if err != nil {
		httpError(w, http.StatusInternalServerError, err)
		return
	}
	s.auth.clear()
	s.events.add(r.Context(), 0, "Administrator password changed", nil)
	s.changed()
	writeJSON(w, map[string]bool{"ok": true})
}

// ---- views ----

type clientView struct {
	ID            int              `json:"id"`
	Name          string           `json:"name"`
	UUID          string           `json:"uuid"`
	MACs          []string         `json:"macs"`
	BootMAC       string           `json:"bootMac"`
	BootFiles     []string         `json:"bootFiles"`
	Orchestration string           `json:"orchestration"`
	Inventory     *proto.Inventory `json:"inventory"`
	InventoryAt   time.Time        `json:"inventoryAt"`
	DNS           proto.DNS        `json:"dns"`
	Static        *proto.StaticNet `json:"static"`
	NetTrial      *trialView       `json:"netTrial"` // of another address
	VM            *proto.VMConfig  `json:"vm"`       // the one that runs, or else the usual one, or nothing
	MaxMemoryMB   int              `json:"maxMemoryMb"`
	GoodMemoryMB  int              `json:"goodMemoryMb"` // the most that leaves enough for the client itself
	HasNVRAM      bool             `json:"hasNvram"`
	VMID          string           `json:"vmId"` // of VM, empty also without one
	VMs           []vmView         `json:"vms"`
	VMProblem     string           `json:"vmProblem,omitempty"` // why the server can't run VMs
	Several       bool             `json:"several"`     // VMs may run at the same time
	LocalVM       *string          `json:"localVm"`     // the one for its own monitor
	Picked        *string          `json:"picked"`      // the one that somebody chose there
	LastMonitor   string           `json:"lastMonitor"` // size
	Containers    []ctView         `json:"containers"`
	Menu          LocalMenu        `json:"menu"`
	Online        bool             `json:"online"`
	Mode          string           `json:"mode"`
	IP            string           `json:"ip"`
	Kernel        string           `json:"kernel"`
	Version       string           `json:"version"` // that it runs, while it is connected
	OldVersion    bool             `json:"oldVersion"`
	NeedsReboot   bool             `json:"needsReboot"` // it runs something other than its orchestration
	Status        *proto.Status    `json:"status"`
	Deploy        *Deploy          `json:"deploy"`
	Test          *JobRecord       `json:"test"`
	Backup        *JobRecord       `json:"backup"`
	Restore       *JobRecord       `json:"restore"`
	BackupTest    *JobRecord       `json:"backupTest"`
	Copy          *JobRecord       `json:"copy"`
	Health        *healthView      `json:"health"`
	VMDisks       []vmDiskView     `json:"vmDisks"` // that can be backed up, besides the drives
	Scan          *JobRecord       `json:"scan"`
	BackupPlan    *BackupPlan      `json:"backupPlan"`
	BackupTargets []BackupTarget   `json:"backupTargets"`
	Windows       *winView         `json:"windows"`
	Boot          bootView         `json:"boot"`
	Screen        string           `json:"screen"` // the kind of picture it has for the Screens page
	SAN           *SAN             `json:"san"`
	SANTargets    []sanTarget      `json:"sanTargets"`

	Desktops []DesktopRef  `json:"desktops"`
	Terminal string        `json:"terminal"` // ID of the one that is displayed locally in place of a VM
	Display  proto.Display `json:"display"`

	StorageKey string            `json:"storageKey"`
	DiskNames  map[string]string `json:"diskNames"` // of the VM, by the ID of the disk
	Uses       []DiskUse         `json:"uses"`

	BitLockerKeys []BitLockerKeyView `json:"bitLockerKeys"`
	Console       proto.Console      `json:"console"`
	Own           proto.OwnScreen    `json:"own"`
	WindowsKey    *windowsKeyView    `json:"windowsKey"` // built into the PC

	// Of its own drives.
	USB     []proto.USBRef        `json:"usb"` // drives of other machines that it uses itself
	NetFlow *ClientFlow           `json:"netFlow"`
	Shares  []shareView           `json:"shares"`
	Backups map[string]LastBackup `json:"backups"`
}

// windowsKeyView is what the web interface gets without asking for the key.
type windowsKeyView struct {
	Generic bool `json:"generic"`
}

// withoutKey is the inventory without the product key, and what may be shown of that.
func withoutKey(inv *proto.Inventory) (*proto.Inventory, *windowsKeyView) {
	if inv == nil || inv.WindowsKey == "" {
		return inv, nil
	}
	x := *inv
	x.WindowsKey = ""
	return &x, &windowsKeyView{Generic: winread.Generic(inv.WindowsKey)}
}

type storageView struct {
	Storage
	HasPassword bool        `json:"hasPassword"`
	Live        StorageLive `json:"live"`
}

type hostView struct {
	Version  string      `json:"version"`
	Hostname string      `json:"hostname"`
	Vendor   string      `json:"vendor"`
	Product  string      `json:"product"`
	CPU      string      `json:"cpu"`
	Threads  int         `json:"threads"`
	Load     float64     `json:"load"`
	MemTotal uint64      `json:"memTotal"`
	MemUsed  uint64      `json:"memUsed"`
	Uptime   int64       `json:"uptime"`
	Kernel   string      `json:"kernel"`
	NICs     []proto.NIC `json:"nics"`
	SaveSize uint64      `json:"saveSize"`
	SaveFree uint64      `json:"saveFree"`
	NoSave   bool        `json:"noSave"` // there is no save area, so a restart forgets everything
	Time     time.Time   `json:"time"`

	Status      proto.HostStatus `json:"status"`
	Drive       *SystemDrive     `json:"drive"` // that it runs from
	Services    []ServiceState   `json:"services"`
	Inventory   *proto.Inventory `json:"inventory"`
	InventoryAt time.Time        `json:"inventoryAt"`
	Own         clientView       `json:"own"`    // what it does with its own drives
	Drives      []ServerDrive    `json:"drives"` // and what they are used for
	Notices     []Notice         `json:"notices"`
	System      systemView       `json:"system"`
	StartGUI    bool             `json:"startGui"`
	VMs         hostVMs          `json:"vms"`
}

type stateView struct {
	SetupDone   bool             `json:"setupDone"`
	Settings    Settings         `json:"settings"`
	ServerIP    string           `json:"serverIp"`
	ApplyError  string           `json:"applyError"`
	Host        hostView         `json:"host"`
	Services    []serviceBrief   `json:"services"`
	Clients     []clientView     `json:"clients"`
	Storages    []storageView    `json:"storages"`
	Tasks       []taskView       `json:"tasks"` // the last ones
	TaskLimits  TaskLimits       `json:"taskLimits"`
	Lamps       map[string]Lamp  `json:"lamps"`
	LampRules   LampRules        `json:"lampRules"`
	Answers     []answerView     `json:"answers"`
	Software    Software         `json:"software"`
	WazuhAgent  *offeredAgent    `json:"wazuhAgent"` // when it can be installed
	Builtins    []BuiltinCommand `json:"builtinCommands"`
	GLPI        glpiView         `json:"glpi"`
	Linux       linuxView        `json:"linux"`
	VirtIO      VirtIOView       `json:"virtio"`
	Domains     []domainServer   `json:"domains"`
	Mail        *mailView        `json:"mail"`
	Notify      notifyView       `json:"notify"`
	TimeZone    string           `json:"timeZone"`
	Schedules   []scheduleView   `json:"schedules"`
	BackupTests []*BackupTest    `json:"backupTests"`
	Runs        []*Run           `json:"runs"`
	Findings    []*FoundFile     `json:"findings"`
	Health      *healthView      `json:"health"` // of this server
	LVFS        lvfsView         `json:"lvfs"`
	Virus       virusView        `json:"virus"`
	Groups      []*Group         `json:"groups"`
	VLANs       []VLANName       `json:"vlans"`
	Switches    switchesView     `json:"switches"`

	Connections []connectionView `json:"connections"`
	Profiles    []profileView    `json:"profiles"`
	Desktops    []desktopView    `json:"desktops"`
	Templates   templateView     `json:"templates"`
	CTProfiles  []ctProfileView  `json:"ctProfiles"`
	Pools       []poolView       `json:"pools"`
	Images      []*RootImage     `json:"images"`
	Copies      []*DiskCopy      `json:"copies"`
	NewClients  string           `json:"newClients"` // a VM profile
	Bulk        []*bulkRun       `json:"bulk"`
	USB         []usbView        `json:"usb"`
	USBNotes    []usbNote        `json:"usbNotes"`
	Printers    []printerView    `json:"printers"`
	Paper       paperView        `json:"paper"`
	Labels      labelView        `json:"labels"`
	Reach       reachView        `json:"reach"` // the internet and DNS
	Power       powerView        `json:"power"` // the UPSs, see ups.go
	Readings    []readingView    `json:"readings"`
	MeasureDays int              `json:"measureDays"`
	Probes      []probeView      `json:"probes"`
	Clock       clockView        `json:"clock"`

	// ServerTemplates are without their content, see srvtemplates.go.
	ServerTemplates []serverTemplateView `json:"serverTemplates"`
}

func memInfo() map[string]uint64 {
	out := map[string]uint64{}
	b, _ := os.ReadFile("/proc/meminfo")
	for _, l := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(l, ":")
		if f := strings.Fields(v); ok && len(f) > 0 {
			n, _ := strconv.ParseUint(f[0], 10, 64)
			out[k] = n * 1024
		}
	}
	return out
}

func cpuModel() string {
	b, _ := os.ReadFile("/proc/cpuinfo")
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(l, ":"); ok && strings.TrimSpace(k) == "model name" {
			return strings.TrimSpace(v)
		}
	}
	return "unknown"
}

func diskSpace(p string) (total, free uint64) {
	var fs syscall.Statfs_t
	if syscall.Statfs(p, &fs) != nil {
		return 0, 0
	}
	return fs.Blocks * uint64(fs.Bsize), fs.Bavail * uint64(fs.Bsize)
}

func (s *Server) hostInfo() hostView {
	mi := memInfo()
	h := hostView{Version: Version, CPU: cpuModel(), Threads: runtime.NumCPU(), MemTotal: mi["MemTotal"],
		MemUsed: mi["MemTotal"] - min(mi["MemTotal"], mi["MemAvailable"]), NICs: serverNICs(),
		Vendor: sysfs("/sys/class/dmi/id/sys_vendor"), Product: sysfs("/sys/class/dmi/id/product_name"),
		Kernel: sysfs("/proc/sys/kernel/osrelease"), Time: time.Now()}
	h.Hostname, _ = os.Hostname()
	var up float64
	fmt.Sscan(sysfs("/proc/uptime"), &up)
	h.Uptime = int64(up)
	fmt.Sscan(sysfs("/proc/loadavg"), &h.Load)
	h.SaveSize, h.SaveFree = diskSpace(s.cfg.DataDir)
	h.NoSave = sysfs("/run/orch-save") == "none" // written by orch-setup
	s.host.fill(&h)
	h.System, h.StartGUI = s.systemView(), s.store.Get().StartGUI
	h.Notices = s.notices(s.store.Get())
	h.VMs = s.hostVMView(s.store.Get())
	h.Own, h.Drives = s.hostClientView(s.store.Get()), s.hostDrives()
	return h
}

func (s *Server) view() stateView {
	st := s.store.Get()
	v := stateView{SetupDone: st.AdminHash != "", Settings: st.Settings, ServerIP: st.Settings.IP(), Host: s.hostInfo(), Services: s.serviceBriefs(st),
		Clients: []clientView{}, Storages: []storageView{}, TaskLimits: st.taskLimits(), Lamps: s.lamps(), LampRules: st.lampRules(), Answers: []answerView{}, Domains: st.Domains, Linux: linuxView{linuxSystems, s.linuxGet.view(), st.linuxProfileViews(), st.LinuxSoftware.view()}, GLPI: s.glpiView(st), Software: st.Software.view(), WazuhAgent: s.offeredAgent(st), Builtins: builtins,
		ServerTemplates: st.serverTemplateViews(), Mail: st.Mail.view(), TimeZone: st.TimeZone, Schedules: st.schedulesView(), BackupTests: st.backupTestsView(), Runs: append([]*Run{}, st.Runs...), Findings: append([]*FoundFile{}, st.Findings...), Virus: virusView{st.virusAction(), s.definitionsView()}, Connections: st.connectionViews(), Profiles: st.profileViews(), Desktops: st.desktopViews(), Pools: s.poolViews(st), Images: append([]*RootImage{}, st.Images...), Copies: append([]*DiskCopy{}, st.Copies...), NewClients: st.NewClients, Groups: append([]*Group{}, st.Groups...), Bulk: s.bulk.view(), Templates: templateView{append([]*Template{}, st.Templates...), s.templateGet.view()}, CTProfiles: st.ctProfileViews()}
	recent, _ := s.events.find(taskQuery{Client: -1, Limit: taskPage})
	v.Tasks = s.taskViews(recent)
	v.USB, v.USBNotes = s.usbViews(st)
	v.Printers = s.printerViews(st)
	v.Paper = s.paperView(st)
	v.Labels = s.labelView(st)
	v.Reach = s.reachView(st.Settings)
	v.Clock = clockView{s.timeline.unsure(), append([]string{}, st.TimeServers...), usualTime}
	v.Power, v.Readings, v.Probes, v.MeasureDays = s.powerView(st), s.readingViews(st), s.probeViews(st), st.measure().Days
	v.Notify = s.notifyView(st)
	v.VLANs = append([]VLANName{}, st.VLANs...)
	v.Switches = s.switchesView(st)
	s.applyMu.Lock()
	v.ApplyError = s.applyErr
	if v.ApplyError == "" {
		v.ApplyError = s.bootErr
	}
	s.applyMu.Unlock()
	v.VirtIO.ISO, v.VirtIO.Version = s.virtio()
	v.VirtIO.Download = s.virtioGet.view()
	for _, c := range st.Clients {
		cv := clientView{ID: c.ID, Name: c.Name, UUID: c.UUID, MACs: c.MACs, BootMAC: c.BootMAC, BootFiles: bootFileNames(c),
			Orchestration: c.Orchestration, InventoryAt: c.InventoryAt, DNS: c.DNS, Static: c.Static, NetTrial: s.trials.view(c.ID, time.Now()),
			IP: c.LastIP, Test: c.Test, Backup: c.Backup, Restore: c.Restore, BackupTest: c.BackupTest, Copy: c.Copy, BackupPlan: c.BackupPlan,
			BackupTargets: s.backupTargets(st, c), Boot: c.bootView(s.hub.get(c.ID)), Screen: s.screenKind(st, c.ID), SAN: c.SAN, SANTargets: c.sanTargets(), BitLockerKeys: st.bitLockerKeys(c), Console: c.Console, Own: st.ownScreen(c), Windows: s.winView(pcOf(c.ID), c.Windows), Desktops: append([]DesktopRef{}, c.Desktops...), Terminal: strings.TrimPrefix(c.onMonitor(s.hub.get(c.ID)), choiceRDP), Display: c.Display, USB: c.USB, NetFlow: c.NetFlow, Shares: c.shareViews(), Backups: c.Backups}
		cv.StorageKey, cv.DiskNames, cv.Uses = c.StorageKey, map[string]string{}, shownUses(c.Uses)
		if shown := c.shownVM(s.hub.get(c.ID)); shown != nil {
			cv.VM, cv.VMID, cv.HasNVRAM, cv.DiskNames = &shown.Config, shown.ID, len(*shown.vars(shown.Config.SecureBoot)) > 0, st.diskLabels(c, &shown.Config)
		}
		if r := c.localVM(); r != nil {
			cv.LocalVM = &r.ID
		}
		cv.VMs, cv.Menu, cv.Containers = s.vmViews(st, c), c.Menu, st.ctViews(c)
		cv.Several, cv.Picked, cv.LastMonitor = c.Several, c.Picked, c.LastMonitor
		cv.Deploy = s.shownDeploy(c.ID, c.Deploy)
		cv.Inventory, cv.WindowsKey = withoutKey(c.Inventory)
		if c.Inventory != nil {
			cv.MaxMemoryMB, cv.GoodMemoryMB = c.maxMemory(), c.goodMemory()
		}
		if a := s.hub.get(c.ID); a != nil {
			cv.Online, cv.Mode, cv.Kernel, cv.Version, cv.OldVersion = true, a.mode, a.kernel, a.version, a.version != Version
			cv.NeedsReboot = clientMode(c) != a.mode && !a.once
			a.mu.Lock()
			cv.Status = c.shownStatus(a.status)
			a.mu.Unlock()
			if cv.Status != nil {
				cv.Copy, cv.BackupTest = c.Copy.live(cv.Status.Job), c.BackupTest.live(cv.Status.Job)
				cv.Test, cv.Backup, cv.Restore, cv.Scan = c.Test.live(cv.Status.Job), c.Backup.live(cv.Status.Job), c.Restore.live(cv.Status.Job), c.Scan.live(cv.Status.Job)
			}
		}
		cv.VMDisks = s.vmDiskViews(st, c)
		cv.Health = s.healthView(c.Health, c.ID)
		cv.Health.Job = c.FirmwareJob
		if cv.Status != nil {
			cv.Health.Job = c.FirmwareJob.live(cv.Status.Job)
		}
		v.Clients = append(v.Clients, cv)
	}
	v.Health, v.LVFS = s.healthView(st.HostHealth, 0), s.lvfs.view()
	v.Health.Job = st.HostFirmware
	for _, x := range st.Storages {
		sv := storageView{Storage: *x, HasPassword: x.Password != "", Live: s.storage.Live(x.ID)}
		sv.Password = ""
		v.Storages = append(v.Storages, sv)
	}
	for _, a := range st.Answers {
		v.Answers = append(v.Answers, answerView{ID: a.ID, Name: a.Name, Edition: a.Options.Image.Name, ISO: a.Options.ISO, KeyMode: a.Options.KeyMode, Server: a.Options.Server, Updated: a.Updated, Draft: a.Draft})
	}
	return v
}

// ---- routes ----

func (s *Server) pathClient(w http.ResponseWriter, r *http.Request) (int, bool) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || s.store.Get().client(id) == nil || id == hostID && !hostPatterns[r.Pattern] {
		httpError(w, http.StatusNotFound, errors.New("no such client"))
		return 0, false
	}
	return id, true
}

// pathSystem is pathClient for the system on a client, or the one in its VM with the ID in ?vm=.
func (s *Server) pathSystem(w http.ResponseWriter, r *http.Request) (sysID, bool) {
	id, found := s.pathClient(w, r)
	at := pcOf(id)
	if q := r.URL.Query(); q.Has("vm") {
		at.VM = q.Get("vm")
	}
	return at, found
}

// save runs a state change for a handler. It answers the request on failure.
func (s *Server) save(w http.ResponseWriter, fn func(*State) error) bool {
	if err := s.store.Update(fn); err != nil {
		httpError(w, http.StatusBadRequest, err)
		return false
	}
	s.changed()
	return true
}

func (s *Server) api() http.Handler {
	mux := http.NewServeMux()
	ok := map[string]bool{"ok": true}

	mux.HandleFunc("GET /api/session", func(w http.ResponseWriter, r *http.Request) {
		st, who := s.store.Get(), s.auth.account(r)
		v := map[string]any{"signedIn": isLocal(r) || s.auth.valid(r), "setupDone": st.AdminHash != "", "onServer": onServer(r), "ldap": st.LDAPSignIn && !onServer(r)}
		if v["signedIn"] == true {
			v["user"], v["name"], v["readOnly"], v["technician"] = cmp.Or(who.User, userLocal), who.Name, who.ReadOnly, who.Technician
		} else if v["ldap"] == true {
			v["ldapDown"] = s.ldapDown()
		}
		writeJSON(w, v)
	})
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("POST /api/server/close-screen", s.closeScreen)
	mux.HandleFunc("POST /api/logout", func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie(sessionCookie); err == nil {
			s.auth.mu.Lock()
			delete(s.auth.m, c.Value)
			delete(s.auth.view, c.Value)
			delete(s.auth.who, c.Value)
			s.auth.mu.Unlock()
		}
		http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true, Secure: true})
		writeJSON(w, ok)
	})
	mux.HandleFunc("POST /api/password", s.handlePassword)
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, s.view()) })

	mux.HandleFunc("PUT /api/settings", func(w http.ResponseWriter, r *http.Request) {
		var in Settings
		if !readJSON(w, r, &in) {
			return
		}
		in.Interface, in.Uplink.Interface = strings.ToLower(in.Interface), strings.ToLower(in.Uplink.Interface)
		in.Domain = strings.ToLower(strings.Trim(in.Domain, ". "))
		if in.UpstreamDNS == nil {
			in.UpstreamDNS = []string{}
		}
		in.Subnets = nil // they have a list of their own, see subnets.go
		err := in.validate()
		if err == nil && !s.cfg.Dev {
			for _, x := range []string{in.Interface, in.Uplink.Interface} {
				if x != "" && !slices.ContainsFunc(serverNICs(), func(n proto.NIC) bool { return n.MAC == x }) {
					err = errors.New("that network adapter is not in the server")
				}
			}
		}
		if err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		s.reachSaved()
		before := s.store.Get().Settings
		if s.save(w, func(st *State) error {
			in.Bridge, in.Subnets = st.Settings.Bridge, st.Settings.Subnets
			if err := in.validate(); err != nil {
				return err
			}
			st.Settings = in
			st.keepHost()
			return cmp.Or(st.uplinkFree(), st.servicesFit())
		}) {
			s.events.add(r.Context(), 0, "Network settings changed", nil)
			s.subnetsChanged(before)
			writeJSON(w, ok)
		} else {
			s.reachApplied()
		}
	})

	// ---- clients ----
	mux.HandleFunc("GET /api/clients/{id}/history", func(w http.ResponseWriter, r *http.Request) {
		if id, ok := s.pathClient(w, r); ok {
			if q := r.URL.Query(); q.Has("vm") {
				writeJSON(w, s.hub.vmHistory(id, q.Get("vm")))
				return
			}
			writeJSON(w, s.hub.historyOf(id))
		}
	})
	mux.HandleFunc("GET /api/clients/{id}/console", s.handleConsole)
	mux.HandleFunc("PATCH /api/clients/{id}", s.handlePatchClient)
	mux.HandleFunc("DELETE /api/clients/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		if err := s.store.Get().noGuests(id); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		if s.hub.get(id) != nil {
			// With a restart, the machine comes back as a new client that starts fresh.
			if r.URL.Query().Get("restart") != "" {
				if err := s.command(r.Context(), id, "Restart client", proto.CmdReboot, nil, 20*time.Second); err != nil {
					httpError(w, http.StatusConflict, err)
					return
				}
			} else if err := s.busy(id); err != nil {
				httpError(w, http.StatusConflict, err)
				return
			}
		}
		if s.save(w, func(st *State) error {
			if err := st.noGuests(id); err != nil {
				return err
			}
			st.dropBitLockerKeys(id)
			st.dropDomains(id)
			st.leaveGroups(id)
			st.dropExceptions(id)
			for _, k := range st.Copies { // their disks stay until somebody deletes them
				if k.Client == id {
					k.Client = 0
				}
			}
			st.Clients = slices.DeleteFunc(st.Clients, func(c *Client) bool { return c.ID == id })
			return nil
		}) {
			s.hub.forget(id)
			s.win.forgetAll(id)
			s.closeShare(id)
			s.syncVMShares()
			s.events.add(r.Context(), id, "Client deleted", nil)
			writeJSON(w, ok)
		}
	})
	mux.HandleFunc("POST /api/clients/{id}/action", s.handleAction)
	mux.HandleFunc("GET /api/clients/{id}/windows-key", func(w http.ResponseWriter, r *http.Request) {
		id, found := s.pathClient(w, r)
		if !found {
			return
		}
		inv := s.store.Get().client(id).Inventory
		if inv == nil || inv.WindowsKey == "" {
			httpError(w, http.StatusNotFound, errors.New("this PC has no built-in product key"))
			return
		}
		writeJSON(w, map[string]string{"key": inv.WindowsKey})
	})
	s.taskRoutes(mux)
	s.lampRoutes(mux)
	s.windowsRoutes(mux)
	s.softwareRoutes(mux)
	s.linuxRoutes(mux)
	s.glpiRoutes(mux)
	s.serviceRoutes(mux)
	s.directoryRoutes(mux)
	s.groupRoutes(mux)
	s.connectionRoutes(mux)
	s.diskRoutes(mux)
	s.profileRoutes(mux)
	s.severalRoutes(mux)
	s.awayRoutes(mux)
	s.desktopRoutes(mux)
	s.terminalCheckRoutes(mux)
	s.localDisplayRoutes(mux)
	s.templateRoutes(mux)
	s.containerRoutes(mux)
	s.printerRoutes(mux)
	s.usbRoutes(mux)
	s.usageRoutes(mux)
	s.paperRoutes(mux)
	s.labelRoutes(mux)
	s.pictureRoutes(mux)
	s.imageRoutes(mux)
	s.vlanRoutes(mux)
	s.switchRoutes(mux)
	s.poolRoutes(mux)
	s.bulkRoutes(mux)
	s.networkRoutes(mux)
	s.reachRoutes(mux)
	s.leaseRoutes(mux)
	s.subnetRoutes(mux)
	s.clientNetRoutes(mux)
	s.bootRoutes(mux)
	s.bitLockerRoutes(mux)
	s.consoleRoutes(mux)
	s.ownMonitorRoutes(mux)
	mux.HandleFunc("POST /api/clients/{id}/test", s.handleTest)
	s.backupRoutes(mux)
	s.shareRoutes(mux)
	s.hostDriveRoutes(mux)
	s.mailRoutes(mux)
	s.notifyRoutes(mux)
	s.scheduleRoutes(mux)
	s.backupTestRoutes(mux)
	s.scanRoutes(mux)
	s.healthRoutes(mux)
	s.netTestRoutes(mux)
	s.sensorRoutes(mux)
	s.maintenanceRoutes(mux)
	s.powerRoutes(mux)
	s.probeRoutes(mux)
	s.measureRoutes(mux)
	s.timelineRoutes(mux)
	s.incidentRoutes(mux)
	s.flowRoutes(mux)
	s.syslogRoutes(mux)
	s.mqttRoutes(mux)
	s.zabbixRoutes(mux)

	// ---- storage ----
	mux.HandleFunc("GET /api/usb-drives", func(w http.ResponseWriter, r *http.Request) {
		l, err := usbPartitions()
		if err != nil {
			httpError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, l)
	})
	putStorage := func(w http.ResponseWriter, r *http.Request) {
		var in Storage
		if !readJSON(w, r, &in) {
			return
		}
		in.ID = r.PathValue("id")
		if err := in.validate(); err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		if s.shareOpen(in.ID) || in.ID != "" && slices.ContainsFunc(s.store.Get().machines(), func(c *Client) bool {
			return slices.ContainsFunc(c.Uses, func(u DiskUse) bool { return u.Storage == in.ID })
		}) {
			httpError(w, http.StatusConflict, errWriting)
			return
		}
		if in.ID == "" {
			if err := s.addStorage(&in); err != nil {
				httpError(w, http.StatusBadRequest, err)
				return
			}
			s.events.add(r.Context(), 0, "Storage "+in.Name+" saved", nil)
			writeJSON(w, map[string]string{"id": in.ID})
			return
		}
		if !s.save(w, func(st *State) error {
			if err := st.freeName(&in); err != nil {
				return err
			}
			old := st.storage(in.ID)
			if old == nil {
				return errors.New("no such storage")
			}
			// An empty password means "keep it", but only for the same place.
			if in.Password == "" && in.User == old.User && in.Server == old.Server {
				in.Password = old.Password
			}
			*old = in
			return nil
		}) {
			return
		}
		s.sys.run("umount", "-l", s.cfg.StorageDir+"/"+in.ID) // mounted again with the new settings
		s.storage.Kick()
		s.events.add(r.Context(), 0, "Storage "+in.Name+" saved", nil)
		writeJSON(w, map[string]string{"id": in.ID})
	}
	mux.HandleFunc("POST /api/storages", putStorage)
	mux.HandleFunc("PUT /api/storages/{id}", putStorage)
	mux.HandleFunc("DELETE /api/storages/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if s.shareOpen(id) {
			httpError(w, http.StatusConflict, errWriting)
			return
		}
		if n := s.sharedFrom(s.store.Get(), id); n != "" {
			httpError(w, http.StatusConflict, fmt.Errorf("the folder %s on this storage is shared over the network. Stop sharing it first", n))
			return
		}
		if s.save(w, func(st *State) error {
			if err := st.placeFree(id); err != nil {
				return err
			}
			for _, c := range st.machines() {
				if c.usesFile(id, "") {
					return fmt.Errorf("a VM or container of %s still uses a file on this storage", c.who())
				}
				if c.Deploy.active() && c.Deploy.linux() && c.Deploy.Linux.ISO.Storage == id {
					return fmt.Errorf("Linux is being installed on %s from this storage", c.who())
				}
			}
			if v := st.serviceFile(id, ""); v != "" {
				return fmt.Errorf("the disk of %s is on this storage", v)
			}
			if t := st.templateOn(id, ""); t != "" {
				return fmt.Errorf("the container template %q is on this storage", t)
			}
			for _, x := range st.Schedules {
				if x.Storage == id {
					return fmt.Errorf("the schedule %q still uses this storage", x.Name)
				}
			}
			for _, a := range st.Answers {
				if !a.Draft && a.Options.ISO.Storage == id {
					return fmt.Errorf("the answer file %q still uses an ISO from this storage", a.Name)
				}
			}
			st.Storages = slices.DeleteFunc(st.Storages, func(x *Storage) bool { return x.ID == id })
			return nil
		}) {
			s.storage.Kick()
			s.events.add(r.Context(), 0, "Storage removed", nil)
			writeJSON(w, ok)
		}
	})
	s.fileRoutes(mux)
	s.driveRoutes(mux)
	s.hostRoutes(mux)
	s.hostVMRoutes(mux)
	s.installRoutes(mux)
	s.updateRoutes(mux)
	s.guiRoutes(mux)
	s.screenRoutes(mux)
	s.transferRoutes(mux)
	mux.HandleFunc("POST /api/storages/rescan", func(w http.ResponseWriter, r *http.Request) { s.storage.Kick(); writeJSON(w, ok) })

	// ---- backup and power ----
	mux.HandleFunc("GET /api/backup", func(w http.ResponseWriter, r *http.Request) { s.sendBackup(w, "") })
	mux.HandleFunc("POST /api/backup", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Password string `json:"password"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		if err := checkPassword(in.Password); err != nil {
			httpError(w, http.StatusBadRequest, err)
			return
		}
		s.sendBackup(w, in.Password)
	})
	mux.HandleFunc("POST /api/restore", s.handleRestore)
	mux.HandleFunc("POST /api/server/{action}", func(w http.ResponseWriter, r *http.Request) {
		a := r.PathValue("action")
		if a == "erase" && isLocal(r) { // only on the server's own screen
			if err := s.store.Erase(); err != nil {
				httpError(w, http.StatusInternalServerError, err)
				return
			}
			os.RemoveAll("/var/lib/kea/kea-leases4.csv")
			a = "reboot"
		}
		if a != "reboot" && a != "poweroff" {
			http.NotFound(w, r)
			return
		}
		if t := s.install.get(); t.State == "running" {
			httpError(w, http.StatusConflict, fmt.Errorf("the server is working on this: %s. Wait until it is done, or cancel it", t.What))
			return
		}
		if err := s.hostInstalls(); err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		ctx := apart(r.Context())
		s.events.add(r.Context(), 0, "Server "+a, nil)
		writeJSON(w, ok)
		go func() {
			time.Sleep(500 * time.Millisecond)
			s.hostVMsDown(ctx)
			if a == "poweroff" {
				s.leaveGuards()
			}
			if _, err := s.sys.run("systemctl", a); err != nil {
				s.closing.Store(false)
			}
		}()
	})
	return mux
}

func (s *Server) handlePatchClient(w http.ResponseWriter, r *http.Request) {
	id, found := s.pathClient(w, r)
	if !found {
		return
	}
	var in struct {
		Name          *string         `json:"name"`
		Orchestration *string         `json:"orchestration"`
		DNS           *proto.DNS      `json:"dns"`
		VM            *proto.VMConfig `json:"vm"`
		VMID          string          `json:"vmId"` // empty for the first one
		MainDrive     *string         `json:"mainDrive"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if id == hostID && (in.Name != nil || in.Orchestration != nil || in.DNS != nil || in.MainDrive != nil) {
		httpError(w, http.StatusNotFound, errors.New("the server has this setting under its own pages"))
		return
	}
	var what []string
	before := s.store.Get()
	if !s.save(w, func(st *State) error {
		c := st.client(id)
		if c == nil {
			return errors.New("no such client")
		}
		if in.Name != nil {
			n := strings.ToLower(strings.TrimSpace(*in.Name))
			if x := st.serviceNamed(n); x != nil {
				return fmt.Errorf("the name %s belongs to %s on this server", n, x.name())
			}
			if !nameRE.MatchString(n) || n == "server" {
				return errors.New("a name can use letters, digits and dashes, because it is also the client's DNS name")
			}
			for _, x := range st.Clients {
				if x.ID != id && x.Name == n {
					return errors.New("another client already has that name")
				}
			}
			c.Name = n
			what = append(what, "Name changed")
		}
		if in.Orchestration != nil {
			if err := c.checkChoice(*in.Orchestration); err != nil {
				return err
			}
			c.setEvery(*in.Orchestration)
			what = append(what, "Boot choice set to "+c.choiceName(c.Orchestration))
		}
		if in.MainDrive != nil {
			if err := c.setMainDrive(*in.MainDrive); err != nil {
				return err
			}
			what = append(what, "Main local drive changed")
		}
		if in.DNS != nil {
			in.DNS.Search = strings.ToLower(strings.Trim(in.DNS.Search, ". "))
			if in.DNS.Servers == nil {
				in.DNS.Servers = []string{}
			}
			if err := validateDNS(*in.DNS); err != nil {
				return err
			}
			c.DNS = *in.DNS
			what = append(what, "DNS changed")
		}
		if in.VM != nil {
			r := c.vm(in.VMID)
			if r == nil {
				return errors.New("that VM does not exist any more")
			}
			if r.Profile {
				return errProfileVM
			}
			if r.Home != nil {
				return errGuestVM
			}
			if err := validateVM(st, c, &r.Config, in.VM); err != nil {
				return err
			}
			for _, n := range in.VM.NICs {
				if err := st.macFree(id, in.VMID, n.MAC); err != nil {
					return err
				}
			}
			if in.VM.Firmware == "bios" {
				r.NVRAM, r.SecureNVRAM = nil, nil
			}
			if in.VM.AutoStart != r.Config.AutoStart {
				c.startWithPC(r, in.VM.AutoStart)
			}
			r.Config = *in.VM
			what = append(what, "VM hardware changed")
		}
		return nil
	}) {
		return
	}
	for _, x := range what {
		ctx := r.Context()
		if x == "VM hardware changed" {
			ctx = about(ctx, aboutVM(in.VMID))
		}
		s.events.add(ctx, id, x, nil)
	}
	if in.VM != nil {
		s.changeVLANs(r.Context(), before)
	}
	if in.DNS != nil && s.hub.get(id) != nil {
		go s.command(r.Context(), id, "Apply DNS on the client", proto.CmdSetDNS, *in.DNS, 20*time.Second)
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) handleAction(w http.ResponseWriter, r *http.Request) {
	id, found := s.pathClient(w, r)
	if !found {
		return
	}
	var in struct {
		Action string `json:"action"`
		Force  bool   `json:"force"`
		// VM is the one that is meant. Left out, it is the usual one for a start,
		// and otherwise the one that is shown.
		VM *string `json:"vm"`
		// Orderly waits until VMs have shut down, see power.go. Force then
		// only stops those that take too long.
		Orderly bool `json:"orderly"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if id == hostID && !hostAction(in.Action, in.Orderly) {
		httpError(w, http.StatusNotFound, errors.New("this is not possible for the server"))
		return
	}
	type cmd struct{ what, name string }
	cmds := map[string]cmd{
		"shutdown": {"Shut down VM", proto.CmdVMShutdown},
		"stop":     {"Stop VM", proto.CmdVMStop},
		"reset":    {"Reset VM", proto.CmdVMReset},
		"pause":    {"Pause VM", proto.CmdVMPause},
		"resume":   {"Resume VM", proto.CmdVMResume},
		"reboot":   {"Restart client", proto.CmdReboot},
		"poweroff": {"Power off client", proto.CmdPowerOff},
		"refresh":  {"Refresh hardware", proto.CmdRefresh},
		"cancel":   {"Cancel test, backup or restore", proto.CmdJobCancel},
		"unlock":   {"Type BitLocker key", proto.CmdUnlock},
		"rdp-end":  {"Disconnect remote terminal", proto.CmdTerminalEnd},
	}
	var err error
	if in.Orderly {
		var task string
		switch in.Action {
		case "restart":
			vm := s.pickVM(id, r)
			if in.VM != nil {
				vm = *in.VM
			}
			task, err = s.restartVM(r.Context(), id, vm)
		case "reboot", "poweroff":
			task, err = s.powerClient(r.Context(), id, in.Action == "reboot", in.Force)
		default:
			err = errors.New("unknown action")
		}
		if err != nil {
			httpError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]string{"task": task})
		return
	}
	if in.Action == "rdp-retry" {
		err = s.retryDesktop(r.Context(), id)
	} else if in.Action == "start" {
		if in.VM == nil {
			v := s.store.Get().client(id).usualVM()
			if v == nil {
				httpError(w, http.StatusConflict, errNoVM)
				return
			}
			in.VM = &v.ID
		}
		err = s.startVMAnyway(r.Context(), id, *in.VM, in.Force)
		if errors.As(err, new(memoryError)) { // the page asks whether to start it anyway
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]any{"error": err.Error(), "force": true})
			return
		}
	} else if (in.Action == "reboot" || in.Action == "poweroff") && s.hub.get(id) == nil && s.windowsOnline(id) {
		err = s.windowsPower(r.Context(), pcOf(id), in.Action == "reboot", in.Force)
	} else if in.Action == "system-restart" { // of Windows in the VM, while the client stays on
		at := pcOf(id)
		if in.VM != nil {
			at.VM = *in.VM
		}
		err = s.windowsPower(r.Context(), at, true, in.Force)
	} else if in.Action == "cancel" && s.cancelWaiting(id) {
		// It had not reached the client yet.
	} else if c, known := cmds[in.Action]; known {
		if (in.Action == "reboot" || in.Action == "poweroff") && !in.Force {
			if err := s.busy(id); err != nil {
				httpError(w, http.StatusConflict, err)
				return
			}
		}
		if !strings.HasPrefix(c.name, "vm.") && c.name != proto.CmdUnlock {
			err = s.command(r.Context(), id, c.what, c.name, nil, 30*time.Second)
		} else if in.VM != nil {
			err = s.vmCommand(r.Context(), id, *in.VM, c.what, c.name)
		} else {
			err = s.vmCommand(r.Context(), id, s.pickVM(id, r), c.what, c.name)
		}
	} else {
		err = errors.New("unknown action")
	}
	if err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<20))
	if err != nil {
		httpError(w, http.StatusBadRequest, err)
		return
	}
	var in *State
	b, err = openBackup(b)
	if errors.Is(err, errBackupPassword) {
		httpError(w, http.StatusForbidden, err)
		return
	}
	if err == nil {
		in, err = decodeState(b)
	}
	if err == nil {
		err = checkBackup(in)
	}
	if err != nil {
		httpError(w, http.StatusBadRequest, fmt.Errorf("this is not a usable backup: %w", err))
		return
	}
	if !s.save(w, func(st *State) error {
		// Whoever restores is signed in here, so this server's password stays.
		in.AdminHash = st.AdminHash
		if in.WinKey == "" {
			in.WinKey = st.WinKey
		}
		if in.Host == nil {
			in.Host = newHost()
		}
		if st.Host != nil {
			in.Host.Token = st.Host.Token // the running part of the server knows this one
		}
		restoreWindows(in)
		for _, c := range in.machines() { // what runs now, not what ran at the time of the backup
			if c.Uses = nil; st.client(c.ID) != nil {
				c.Uses = st.client(c.ID).Uses
			}
		}
		forgetWaiting(in, "the server's settings were restored from a backup in the meantime")
		nics := serverNICs()
		has := func(mac string) bool {
			return slices.ContainsFunc(nics, func(n proto.NIC) bool { return n.MAC == mac })
		}
		if !has(in.Settings.Interface) { // restored on other hardware
			in.Settings.Interface = st.Settings.Interface
		}
		if u := in.Settings.Uplink.Interface; u != "" && (!has(u) || u == in.Settings.Interface) {
			in.Settings.Uplink = Uplink{}
		}
		for _, c := range in.machines() {
			if c.Deploy.active() { // an old request must never erase a drive
				c.Deploy.fail(errors.New("the server's settings were restored from a backup in the meantime"))
			}
		}
		in.forgetRuns()
		in.keepBitLockerKeys(st)
		in.keepTPMs(st)
		in.keepBadges(st)
		in.keepDesktopPasswords(st)
		in.forgetServices(st)
		in.forgetAlarms(st)
		in.keepMaintenance(s.maint.log)
		in.Notify.restore(st.Notify)
		*st = *in
		return nil
	}) {
		return
	}
	s.hub.dropAll() // clients introduce themselves again
	s.win.dropAll()
	s.storage.Kick()
	s.events.add(r.Context(), 0, "Backup restored", nil)
	writeJSON(w, map[string]bool{"ok": true})
}

func checkBackup(s *State) error {
	if s.TLSCert == "" || len(s.Secret) == 0 {
		return errors.New("it is incomplete")
	}
	if _, err := x509Pair(s.TLSCert, s.TLSKey); err != nil {
		return err
	}
	if err := s.Settings.validate(); err != nil {
		return err
	}
	if err := checkWindows(s); err != nil {
		return err
	}
	ids := map[int]bool{}
	for _, c := range s.Clients {
		if c == nil || ids[c.ID] || c.ID >= s.NextID {
			return errors.New("its client list is damaged")
		}
		ids[c.ID] = true
		if !nameRE.MatchString(c.Name) || !tokenRE.MatchString(c.Token) {
			return errors.New("its client list is damaged")
		}
		if err := validateDNS(c.DNS); err != nil {
			return err
		}
		if c.Static != nil {
			if p, err := netip.ParsePrefix(c.Static.Address); err != nil || !p.Addr().Is4() {
				return errors.New("its client list is damaged")
			}
			if g, err := netip.ParseAddr(c.Static.Gateway); c.Static.Gateway != "" && (err != nil || !g.Is4()) {
				return errors.New("its client list is damaged")
			}
		}
		if d := c.Deploy; d != nil && (d.ESP != "" && !partUUIDRE.MatchString(d.ESP) || d.BIOSDrive != "" && !biosDriveRE.MatchString(d.BIOSDrive)) {
			return errors.New("its client list is damaged")
		}
	}
	for _, k := range s.BitLocker {
		if k == nil || len(k.KeyIDs) == 0 || slices.ContainsFunc(k.KeyIDs, func(id string) bool { return !keyIDRE.MatchString(id) }) {
			return errors.New("its list of BitLocker keys is damaged")
		}
		if _, err := parseRecoveryKey(k.Key); err != nil {
			return errors.New("its list of BitLocker keys is damaged")
		}
	}
	for _, a := range s.Answers {
		if a == nil || !answerIDRE.MatchString(a.ID) {
			return errors.New("its list of answer files is damaged")
		}
		if a.Draft {
			continue // the wizard checks it in the end
		}
		if err := a.Options.Validate(); err != nil {
			return err
		}
	}
	if err := s.checkGLPI(); err != nil {
		return err
	}
	if s.Mail != nil {
		if err := s.Mail.validate(); err != nil {
			return err
		}
	}
	if err := s.checkNotify(); err != nil {
		return err
	}
	if err := s.checkSchedules(); err != nil {
		return err
	}
	if err := s.checkConnections(); err != nil {
		return err
	}
	if err := s.checkVMs(); err != nil {
		return err
	}
	if err := s.checkDesktops(); err != nil {
		return err
	}
	if err := s.checkContainers(); err != nil {
		return err
	}
	if err := s.checkReportPrinters(); err != nil {
		return err
	}
	if err := s.checkPrinters(); err != nil {
		return err
	}
	if err := s.checkImages(); err != nil {
		return err
	}
	if err := s.checkServices(); err != nil {
		return err
	}
	if err := s.checkVLANs(); err != nil {
		return err
	}
	if err := s.checkSwitches(); err != nil {
		return err
	}
	if err := s.checkSensors(); err != nil {
		return err
	}
	if err := s.checkMaintenance(); err != nil {
		return err
	}
	if err := s.checkGroups(); err != nil {
		return err
	}
	if err := s.checkReservations(); err != nil {
		return err
	}
	if err := s.checkUPS(); err != nil {
		return err
	}
	if err := s.checkProbes(); err != nil {
		return err
	}
	if l, err := checkTimeServers(s.TimeServers); err != nil {
		return err
	} else {
		s.TimeServers = l
	}
	if err := s.checkMeasure(); err != nil {
		return err
	}
	for _, st := range s.Storages {
		if st == nil || !storageIDRE.MatchString(st.ID) {
			return errors.New("its storage list is damaged")
		}
		if err := st.validate(); err != nil {
			return err
		}
	}
	return nil
}

// noNulls turns the missing lists in what v points to into empty ones. Go
// writes a missing list as null, and the pages expect a list.
func noNulls(v any) { fillLists(reflect.ValueOf(v)) }

func fillLists(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			fillLists(v.Elem())
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				fillLists(v.Field(i))
			}
		}
	case reflect.Slice:
		if v.IsNil() && v.CanSet() {
			v.Set(reflect.MakeSlice(v.Type(), 0, 0))
		}
		for i := range v.Len() {
			fillLists(v.Index(i))
		}
	}
}
