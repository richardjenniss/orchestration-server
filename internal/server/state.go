package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// stateVersion 2 has all VMs of a client in one list, see migrate.go.
const stateVersion = 2

// Orchestrations a client can be assigned. Systems on its own drives are in boot.go.
const (
	OrchNone       = ""
	OrchHypervisor = "qemu-hypervisor"
	OrchStorage    = "iscsi-storage" // see san.go

	OrchDefault = OrchHypervisor // for new clients
)

var orchNames = map[string]string{OrchNone: "none", OrchHypervisor: "QEMU hypervisor", OrchStorage: "iSCSI storage"}

// State is everything that the server saves.
type State struct {
	Version   int        `json:"version"`
	AdminHash string     `json:"adminHash"`
	Secret    []byte     `json:"secret"` // signs ISO relay links
	TLSCert   string     `json:"tlsCert"`
	TLSKey    string     `json:"tlsKey"`
	Settings  Settings   `json:"settings"`
	Clients   []*Client  `json:"clients"`
	Storages  []*Storage `json:"storages"`
	// Domains are Windows domains that our DNS server forwards to their own.
	Domains  []domainServer `json:"domains,omitempty"`
	NextID   int            `json:"nextId"`
	Answers  []*Answer      `json:"answers,omitempty"` // for Windows Setup
	WinKey   string         `json:"winKey,omitempty"`  // lets the agent of a new Windows PC introduce itself
	Software *Software      `json:"software,omitempty"`
	// ServerTemplates are the settings of Windows Servers, see srvtemplates.go.
	ServerTemplates []*ServerTemplate `json:"serverTemplates,omitempty"`

	BitLocker []*BitLockerKey `json:"bitLocker,omitempty"`
	TPMKey    []byte          `json:"tpmKey,omitempty"` // encrypts the TPMs of the VMs, see tpm.go

	LinuxProfiles []*LinuxProfile `json:"linuxProfiles,omitempty"`
	LinuxSoftware *LinuxSoftware  `json:"linuxSoftware,omitempty"`

	// StartGUI opens the web interface on the server's own screen at each start.
	StartGUI bool `json:"startGui,omitempty"`

	// StartPicture is what clients show while they start, a JPEG picture.
	StartPicture []byte `json:"startPicture,omitempty"`

	GLPI       *GLPISettings  `json:"glpi,omitempty"`
	NetDevices []*NetDevice   `json:"netDevices,omitempty"` // to scan over SNMP
	NetLimits  *NetLimits     `json:"netLimits,omitempty"`
	Switches   []*SwitchLogin `json:"switches,omitempty"`  // whose ports this server may change, see switches.go
	PortVLANs  []*PortVLAN    `json:"portVlans,omitempty"` // that it has set on them

	Rooms    []*Room        `json:"rooms,omitempty"`
	Sensors  []*Sensor      `json:"sensors,omitempty"` // see sensors.go
	Members  []*Member      `json:"members,omitempty"` // people with a badge or tag, see presence.go
	Presence *PresenceRules `json:"presence,omitempty"`

	Equipment []*Equipment `json:"equipment,omitempty"` // that is maintained, see maintenance.go
	Routines  []*Routine   `json:"routines,omitempty"`
	Logbook   []*LogEntry  `json:"logbook,omitempty"` // only in a backup, see keepMaintenance
	LogTodo   []*logTodo   `json:"logTodo,omitempty"` // what GLPI has not heard of yet

	Reservations []*Reservation `json:"reservations,omitempty"` // addresses, see leases.go

	Mail      *MailSettings        `json:"mail,omitempty"`
	Alerts    map[string]time.Time `json:"alerts,omitempty"`    // problems that were reported and are not over
	Notify    *NotifySettings      `json:"notify,omitempty"`    // other ways than email, see notify.go
	Alarms    []*Alarm             `json:"alarms,omitempty"`    // oldest first
	TextsSent []time.Time          `json:"textsSent,omitempty"` // in the last 24 hours

	UPS      []*UPS           `json:"ups,omitempty"`      // see ups.go
	PowerCut *PowerCut        `json:"powerCut,omitempty"` // what has to start again, see powercut.go
	Probes   []*Probe         `json:"probes,omitempty"`   // values that are read over SNMP, see probes.go
	Measure  *MeasureSettings `json:"measure,omitempty"`
	Told     []string         `json:"told,omitempty"` // kinds of alerts that were turned on once by themselves, see tellAbout

	TimeServers []string `json:"timeServers,omitempty"` // empty for the usual ones, see clock.go
	TimeZone    string   `json:"timeZone,omitempty"`    // of schedules and emails, such as Europe/Berlin

	Schedules   []*Schedule   `json:"schedules,omitempty"`
	Runs        []*Run        `json:"runs,omitempty"`        // oldest first
	BackupTests []*BackupTest `json:"backupTests,omitempty"` // the last one of each drive, oldest first

	Host         *Client       `json:"host,omitempty"`         // for jobs and shares with this server's own drives, see hostdrives.go
	HostHealth   *HealthRecord `json:"hostHealth,omitempty"`   // this server's own machine
	HostFirmware *JobRecord    `json:"hostFirmware,omitempty"` // the last firmware that was installed on it

	Findings    []*FoundFile `json:"findings,omitempty"`    // of virus scans
	VirusAction string       `json:"virusAction,omitempty"` // what scans do by themselves, empty: report

	Groups []*Group   `json:"groups,omitempty"`
	VLANs  []VLANName `json:"vlans,omitempty"` // that have a name, by number

	TaskLimits *TaskLimits `json:"taskLimits,omitempty"` // of the task list, see tasks.go
	LampRules  *LampRules  `json:"lampRules,omitempty"`  // of the top bar, see lamps.go

	Profiles    []*Profile    `json:"profiles,omitempty"`    // VMs that many clients can have
	Connections []*Connection `json:"connections,omitempty"` // block storage for VMs
	Printers    []*Printer    `json:"printers,omitempty"`    // USB printers that everybody can use

	Desktops   []*Desktop   `json:"desktops,omitempty"`   // remote terminals for clients, see terminal.go
	Templates  []*Template  `json:"templates,omitempty"`  // for Linux containers
	CTProfiles []*CTProfile `json:"ctProfiles,omitempty"` // containers that many clients can have
	Pools      []*Pool      `json:"pools,omitempty"`      // thin storages
	Images     []*RootImage `json:"images,omitempty"`     // root images
	Copies     []*DiskCopy  `json:"copies,omitempty"`     // and the clients' copies of them
	// Services run in containers on this server, see services_state.go.
	Services   []*Service `json:"services,omitempty"`
	ServiceKey []byte     `json:"serviceKey,omitempty"` // encrypts their passwords
	ServiceCA  *serviceCA `json:"serviceCa,omitempty"`  // signs their certificates
	// LDAPSignIn makes this server ask its LDAP server who may sign in.
	LDAPSignIn bool `json:"ldapSignIn,omitempty"`
	// NewClients is the VM profile that every new client gets and starts.
	NewClients string `json:"newClients,omitempty"`

	ReportPrinters []*ReportPrinter `json:"reportPrinters,omitempty"` // that this server prints on, see paper.go
	Paper          *PaperRules      `json:"paper,omitempty"`
	Labels         *LabelSettings   `json:"labels,omitempty"` // see labels.go
}

type Settings struct {
	Interface    string   `json:"interface"` // MAC of the adapter on the client VLAN
	Address      string   `json:"address"`   // CIDR
	DHCPStart    string   `json:"dhcpStart"`
	DHCPEnd      string   `json:"dhcpEnd"`
	LeaseSeconds int      `json:"leaseSeconds"`
	DNS2         string   `json:"dnsSecondary"` // handed out after this server's own address, optional
	Domain       string   `json:"domain"`
	Router       string   `json:"router"`      // default gateway for clients, optional
	UpstreamDNS  []string `json:"upstreamDns"` // where BIND forwards outside names
	Uplink       Uplink   `json:"uplink"`
	// Bridge puts the address on a bridge that the services of this server share.
	Bridge bool `json:"bridge,omitempty"`
	// Subnets are other networks whose machines boot from here through a DHCP relay.
	Subnets []*Subnet `json:"subnets,omitempty"`
}

// Uplink is an optional second adapter that reaches another network, for
// example the one a NAS is on.
type Uplink struct {
	Interface string `json:"interface"` // MAC, empty when unused
	Mode      string `json:"mode"`      // "dhcp" or "static"
	Address   string `json:"address"`
	Gateway   string `json:"gateway"`
}

type Client struct {
	ID            int              `json:"id"`
	Name          string           `json:"name"`
	UUID          string           `json:"uuid"`
	MACs          []string         `json:"macs"`
	BootMAC       string           `json:"bootMac"`
	ByMAC         bool             `json:"byMac"` // boot file is named by MAC because the UUID is missing or shared
	Token         string           `json:"token"`
	Orchestration string           `json:"orchestration"`
	Inventory     *proto.Inventory `json:"inventory"`
	InventoryAt   time.Time        `json:"inventoryAt"`
	FirstSeen     time.Time        `json:"firstSeen"`
	LastIP        string           `json:"lastIp"`
	DNS           proto.DNS        `json:"dns"`
	Static        *proto.StaticNet `json:"static,omitempty"` // its address without DHCP, see clientnet.go
	VMs           []*ClientVM      `json:"vms,omitempty"`    // see profiles.go
	TPMBack       *tpmBack         `json:"tpmBack,omitempty"`
	Containers    []*ClientCT      `json:"containers,omitempty"`
	Menu          LocalMenu        `json:"menu"` // on its own monitor
	Deploy        *Deploy          `json:"deploy,omitempty"`
	Test          *JobRecord       `json:"test,omitempty"`        // the last hardware test
	Backup        *JobRecord       `json:"backup,omitempty"`      // the last drive backup
	Restore       *JobRecord       `json:"restore,omitempty"`     // the last drive restore
	BackupTest    *JobRecord       `json:"backupTest,omitempty"`  // the last test of a backup that ran here
	Scan          *JobRecord       `json:"scan,omitempty"`        // the last virus scan by ClamAV
	FirmwareJob   *JobRecord       `json:"firmwareJob,omitempty"` // the last installation of firmware
	Health        *HealthRecord    `json:"health,omitempty"`
	Copy          *JobRecord       `json:"copy,omitempty"` // the last copy of a VM's disk
	BackupPlan    *BackupPlan      `json:"backupPlan,omitempty"`
	Waiting       *WaitingJob      `json:"waiting,omitempty"` // a backup or restore, until the PC has left Windows
	Back          *WayBack         `json:"back,omitempty"`    // what it returns to after that
	Windows       *WinPC           `json:"windows,omitempty"` // on the PC itself, when our agent runs in it. Those in VMs are in ClientVM
	Console       proto.Console    `json:"console"`
	Own           proto.OwnScreen  `json:"own"`            // what its own monitor shows, see ownmonitor.go
	Next          *NextBoot        `json:"next,omitempty"` // overrides Orchestration for one start
	LastStart     *LastStart       `json:"lastStart,omitempty"`
	SAN           *SAN             `json:"san,omitempty"`
	StorageKey    string           `json:"storageKey"`            // what {id} stands for, see connections.go
	Uses          []DiskUse        `json:"uses,omitempty"`        // the disks of its running VM and containers
	MadeDisks     []string         `json:"madeDisks,omitempty"`   // disk files that were made for it, see made
	MainDrive     string           `json:"mainDrive,omitempty"`   // the boot choice for its own system, empty to find it
	Several       bool             `json:"several,omitempty"`     // several VMs may run at the same time
	Picked        *string          `json:"picked,omitempty"`      // VM that somebody chose at its monitor and that is shown there, until it restarts
	LastMonitor   string           `json:"lastMonitor,omitempty"` // best size of the monitor that was connected last
	Desktops      []DesktopRef     `json:"desktops,omitempty"`    // that it may use, see followDesktops
	Terminal      string           `json:"terminal,omitempty"`    // ID of the one that is displayed locally in place of a VM, see localdisplay.go
	Display       proto.Display    `json:"display"`               // for remote terminals

	// What is known about its drives, see shares.go and jobs.go.
	Backups map[string]LastBackup `json:"backups,omitempty"` // the last of each drive, by its path
	Shares  []*Share              `json:"shares,omitempty"`  // folders and drives that other computers can use

	NetFlow *ClientFlow `json:"netFlow,omitempty"` // see netflow.go

	// Only of the server itself, see hostvms.go. In MB.
	Keep    int `json:"keepMb,omitempty"`    // what the administrator keeps for the server, 0 for automatic
	Reserve int `json:"reserveMb,omitempty"` // what its VMs leave

	USB []proto.USBRef `json:"usb,omitempty"` // drives of other machines that its own Linux uses, see usbconnect.go
}

type Storage struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"` // usb, nfs or cifs
	FSUUID   string `json:"fsUuid,omitempty"`
	Server   string `json:"server,omitempty"`
	Share    string `json:"share,omitempty"`
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
	Domain   string `json:"domain,omitempty"`
	Version  string `json:"smbVersion,omitempty"`
	Relay    bool   `json:"relay"` // clients read ISOs through this server
	Use      string `json:"use"`   // UseFiles, UseBackups or empty for both
}

// What a storage is for.
const (
	UseFiles   = "files" // ISO files, packages and the like
	UseBackups = "backups"
)

func (st *Storage) forFiles() bool   { return st.Use != UseBackups }
func (st *Storage) forBackups() bool { return st.Use != UseFiles }

func defaultSettings() Settings {
	return Settings{
		Address: "10.77.0.1/24", DHCPStart: "10.77.0.100", DHCPEnd: "10.77.0.250",
		LeaseSeconds: 43200, Domain: "orch.lan", UpstreamDNS: []string{},
	}
}

func (s *State) client(id int) *Client {
	if id == hostID {
		return s.Host
	}
	for _, c := range s.Clients {
		if c.ID == id {
			return c
		}
	}
	return nil
}

func (s *State) storage(id string) *Storage {
	for _, st := range s.Storages {
		if st.ID == id {
			return st
		}
	}
	return nil
}

// IP is the server's address on the client VLAN.
func (s Settings) IP() string {
	p, err := netip.ParsePrefix(s.Address)
	if err != nil {
		return ""
	}
	return p.Addr().String()
}

var (
	domainRE = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
	nameRE   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	macRE    = regexp.MustCompile(`^([0-9a-f]{2}:){5}[0-9a-f]{2}$`)
)

func parseV4(what, s string) (netip.Addr, error) {
	a, err := netip.ParseAddr(s)
	if err != nil || !a.Is4() {
		return a, fmt.Errorf("%s is not a valid IPv4 address", what)
	}
	return a, nil
}

func validateDNS(d proto.DNS) error {
	if d.Search != "" && !domainRE.MatchString(d.Search) {
		return errors.New("the search domain is not valid")
	}
	if len(d.Servers) > 3 {
		return errors.New("at most three DNS servers are allowed")
	}
	for _, s := range d.Servers {
		if _, err := parseV4("DNS server "+s, s); err != nil {
			return err
		}
	}
	return nil
}

func (s *Settings) validate() error {
	if err := s.validateOwn(); err != nil {
		return err
	}
	return s.validateSubnets()
}

func (s *Settings) validateOwn() error {
	p, err := netip.ParsePrefix(s.Address)
	if err != nil || !p.Addr().Is4() || p.Bits() < 8 || p.Bits() > 29 {
		return errors.New("the server address must look like 10.77.0.1/24, with a prefix from /8 to /29")
	}
	if p.Addr() == p.Masked().Addr() || p.Addr() == lastAddr(p) {
		return errors.New("the server address can't be the network or broadcast address")
	}
	a, err := parseV4("the first DHCP address", s.DHCPStart)
	if err != nil {
		return err
	}
	b, err := parseV4("the last DHCP address", s.DHCPEnd)
	if err != nil {
		return err
	}
	if !p.Contains(a) || !p.Contains(b) || b.Less(a) {
		return errors.New("the DHCP range must be in order and inside the server's network")
	}
	if a == p.Masked().Addr() || b == lastAddr(p) {
		return errors.New("the DHCP range can't include the network or broadcast address")
	}
	if !p.Addr().Less(a) && !b.Less(p.Addr()) {
		return errors.New("the DHCP range can't include the server's own address")
	}
	if s.LeaseSeconds < 120 || s.LeaseSeconds > 31536000 {
		return errors.New("the lease time must be between 2 minutes and 1 year")
	}
	if !domainRE.MatchString(s.Domain) {
		return errors.New("the DNS domain is not valid")
	}
	if s.Router != "" {
		r, err := parseV4("the router", s.Router)
		if err != nil {
			return err
		}
		if !p.Contains(r) || r == p.Addr() {
			return errors.New("the router must be another address inside the server's network")
		}
		if !r.Less(a) && !b.Less(r) {
			return errors.New("the router can't be inside the DHCP range")
		}
	}
	if s.DNS2 != "" {
		d, err := parseV4("the secondary DNS server", s.DNS2)
		if err != nil {
			return err
		}
		if d == p.Addr() {
			return errors.New("the secondary DNS server must be another one than this server")
		}
	}
	for _, d := range s.UpstreamDNS {
		if _, err := parseV4("DNS server "+d, d); err != nil {
			return err
		}
	}
	u := &s.Uplink
	if u.Interface == "" {
		*u = Uplink{}
		return nil
	}
	if u.Interface == s.Interface {
		return errors.New("the second adapter must differ from the client network adapter")
	}
	switch u.Mode {
	case "dhcp":
		u.Address, u.Gateway = "", ""
	case "static":
		up, err := netip.ParsePrefix(u.Address)
		if err != nil || !up.Addr().Is4() {
			return errors.New("the second adapter's address must look like 192.168.1.5/24")
		}
		if up.Overlaps(p) {
			return errors.New("the second adapter must be on a different network from the clients")
		}
		if u.Gateway != "" {
			if _, err := parseV4("the second adapter's gateway", u.Gateway); err != nil {
				return err
			}
		}
	default:
		return errors.New("the second adapter needs DHCP or a static address")
	}
	return nil
}

func lastAddr(p netip.Prefix) netip.Addr { return proto.LastAddr(p) }

// Store keeps the state in memory and on disk. Readers get an immutable
// snapshot; writers go through Update.
type Store struct {
	path string
	mu   sync.Mutex
	cur  atomic.Pointer[State]

	closed error // why nothing is saved any more
	failed error // why the last save didn't work
}

func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{path: filepath.Join(dir, "state.json")}
	st := &State{Version: stateVersion, Settings: defaultSettings(), NextID: 100}
	b, err := os.ReadFile(s.path)
	switch {
	case err == nil:
		if st, err = decodeState(b); err != nil {
			return nil, fmt.Errorf("%s: %w", s.path, err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	s.cur.Store(st)
	return s, nil
}

func decodeState(b []byte) (*State, error) {
	var st State
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, err
	}
	if st.Version != 1 && st.Version != stateVersion {
		return nil, fmt.Errorf("saved data has version %d, this server understands %d", st.Version, stateVersion)
	}
	migrateBoot(&st)
	if st.Version == 1 {
		if err := migrateVMs(&st, b); err != nil {
			return nil, err
		}
	}
	for _, c := range st.Clients {
		if c == nil {
			continue
		}
		c.setStorageKey()
	}
	st.followDesktops()
	return &st, nil
}

func (s *Store) Get() *State { return s.cur.Load() }

// Erase removes the saved state. Nothing is saved any more until the restart
// that must follow.
func (s *Store) Erase() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(s.path); err != nil {
		return err
	}
	s.closed = errors.New("the settings were erased and the server is about to restart")
	return nil
}

func (s *State) clone() (*State, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	next := &State{}
	return next, json.Unmarshal(b, next)
}

// Update applies fn to a copy of the state, saves it and makes it current.
// When fn or the save fails, nothing changes.
func (s *Store) Update(fn func(*State) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed != nil {
		return s.closed
	}
	next, err := s.cur.Load().clone()
	if err != nil {
		return err
	}
	if err := fn(next); err != nil {
		return err
	}
	next.followDesktops()
	next.followGuests()
	next.keepHost()
	b, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if s.failed = writeAtomic(s.path, b, 0o600); s.failed != nil {
		err := s.failed
		return fmt.Errorf("could not save the settings: %w", err)
	}
	s.cur.Store(next)
	return nil
}

// writeAtomic survives a power cut: the old or the new file is there, never
// half of one.
func writeAtomic(path string, b []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		d.Sync()
		d.Close()
	}
	return nil
}
