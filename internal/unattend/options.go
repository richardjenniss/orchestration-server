// Package unattend builds autounattend.xml files for Windows 10 and 11.
//
// It follows the approach of https://github.com/cschneegans/unattend-generator
// and uses scripts and lists from it. See data/LICENSE-unattend-generator.txt.
package unattend

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/winserver"
)

//go:embed data
var dataFS embed.FS

func data(name string) string {
	b, err := dataFS.ReadFile("data/" + name)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// Options is what the administrator chooses in the wizard.
type Options struct {
	ISO      *proto.ISORef `json:"iso"`
	Image    Image         `json:"image"`    // the edition to install, as found in the ISO
	Language string        `json:"language"` // display language, one that the image has

	Locales  []Locale `json:"locales"` // the first one also sets the regional format
	Country  string   `json:"country"` // GeoId
	TimeZone string   `json:"timeZone"`

	KeyMode string `json:"keyMode"` // none, firmware or own
	Key     string `json:"key"`

	NameMode     string `json:"nameMode"` // client, random or custom
	ComputerName string `json:"computerName"`

	RecoveryMB   int  `json:"recoveryMb"` // 0 for no recovery partition
	Compact      bool `json:"compact"`
	NoDefender   bool `json:"noDefender"`
	SkipNetCheck bool `json:"skipNetCheck"`

	AccountMode   string    `json:"accountMode"` // local, askLocal or askMicrosoft
	Accounts      []Account `json:"accounts"`
	Logon         string    `json:"logon"` // first, administrator or none
	AdminPassword string    `json:"adminPassword"`
	PasswordDays  int       `json:"passwordDays"` // 0: never expires, -1: leave Windows' default
	LockoutMode   string    `json:"lockoutMode"`  // default, off or custom
	LockoutTries  int       `json:"lockoutTries"`
	LockoutMin    int       `json:"lockoutMinutes"`

	Privacy string `json:"privacy"` // off, on or ask
	Wifi    Wifi   `json:"wifi"`

	Hidden       string   `json:"hiddenFiles"` // hide, show or showSystem
	Search       string   `json:"search"`      // box, label, icon or hide
	Effects      string   `json:"effects"`     // default, appearance or performance
	Theme        Theme    `json:"theme"`
	Wallpaper    string   `json:"wallpaper"`    // #rrggbb, or empty for Windows' own
	DesktopIcons []string `json:"desktopIcons"` // nil leaves Windows' default
	StartFolders []string `json:"startFolders"` // nil leaves Windows' default
	NumLock      string   `json:"numLock"`      // default, on or off
	CapsLock     string   `json:"capsLock"`     // default or ignore

	VirtIO  bool        `json:"virtio"`          // add the VirtIO drivers, for running this Windows in a VM
	Pause   bool        `json:"pauseForDrivers"` // wait for the administrator before the drive is erased
	Drivers []DriverSet `json:"drivers"`

	Tweaks  []string `json:"tweaks"`
	Remove  []string `json:"remove"` // apps
	Scripts []Script `json:"scripts"`

	Software    string   `json:"software"`    // package list that the server installs in the end
	UpdateFiles []string `json:"updateFiles"` // packages with updates from a storage, installed first
	Updates     Updates  `json:"updates"`

	// Server is what a Windows Server gets on top. Nil for other editions.
	Server *winserver.Options `json:"server,omitempty"`
}

// Updates is what the server installs from Windows Update before the software.
type Updates struct {
	Install  bool `json:"install"`
	Optional bool `json:"optional"`
	Drivers  bool `json:"drivers"`
}

// DriverSet is an ISO with drivers and the folders to take from it.
type DriverSet struct {
	ISO     *proto.ISORef `json:"iso"`
	Folders []string      `json:"folders"` // none means all drivers on the ISO
}

// CheckDrivers checks a choice of drivers.
func CheckDrivers(l []DriverSet) error {
	if len(l) > 5 {
		return errors.New("at most five ISOs with drivers are supported")
	}
	for i := range l {
		d := &l[i]
		if d.ISO == nil || d.ISO.Storage == "" || !fs.ValidPath(d.ISO.Path) || d.ISO.Path == "." {
			return errors.New("choose the ISO with the drivers")
		}
		if d.Folders == nil {
			d.Folders = []string{}
		}
		for _, f := range d.Folders {
			if !fs.ValidPath(f) {
				return errors.New("a folder with drivers has an unusable name")
			}
		}
	}
	return nil
}

// Image is one edition inside an ISO.
type Image struct {
	Index     int      `json:"index"`
	Name      string   `json:"name"`
	Edition   string   `json:"edition"`
	Build     string   `json:"build"`
	Arch      string   `json:"arch"`
	Languages []string `json:"languages"`
	Bytes     uint64   `json:"bytes"`
	Core      bool     `json:"core,omitempty"` // a server without a desktop
}

type Locale struct {
	Locale   string `json:"locale"`
	Keyboard string `json:"keyboard"`
}

type Account struct {
	Name     string `json:"name"`
	Display  string `json:"display"`
	Password string `json:"password"`
	Admin    bool   `json:"admin"`
}

type Wifi struct {
	Mode     string `json:"mode"` // skip, ask or profile
	SSID     string `json:"ssid"`
	Hidden   bool   `json:"hidden"`
	Security string `json:"security"` // open, wpa2 or wpa3
	Password string `json:"password"`
}

type Theme struct {
	Custom        bool   `json:"custom"`
	SystemDark    bool   `json:"systemDark"`
	AppsDark      bool   `json:"appsDark"`
	Transparency  bool   `json:"transparency"`
	AccentStart   bool   `json:"accentStart"`
	AccentBorders bool   `json:"accentBorders"`
	Accent        string `json:"accent"`
}

type Script struct {
	Phase string `json:"phase"` // system, defaultUser, firstLogon or userOnce
	Type  string `json:"type"`  // ps1, cmd, reg or vbs
	Text  string `json:"text"`
}

// Defaults is where a new answer file starts.
func Defaults() Options {
	return Options{
		Language: "en-US", Locales: []Locale{{"en-US", "00000409"}}, Country: "244",
		KeyMode: "firmware", NameMode: "client", RecoveryMB: 1000, SkipNetCheck: true,
		AccountMode: "local", Accounts: []Account{{Name: "Admin", Admin: true}}, Logon: "first",
		LockoutMode: "default", LockoutTries: 10, LockoutMin: 10,
		Privacy: "off", Wifi: Wifi{Mode: "skip", Security: "wpa2"},
		Hidden: "hide", Search: "box", Effects: "default", Theme: Theme{Transparency: true, Accent: "#0078d4"},
		VirtIO: true, Drivers: []DriverSet{}, NumLock: "default", CapsLock: "default", Tweaks: []string{}, Remove: []string{}, Scripts: []Script{}, UpdateFiles: []string{},
	}
}

// ServerDefaults is where a new answer file for a Windows Server starts.
func ServerDefaults() Options {
	o := Defaults()
	o.KeyMode, o.SkipNetCheck = "none", false
	o.Accounts, o.Logon = []Account{}, "administrator"
	o.Server = &winserver.Options{Tools: true, Features: []string{}}
	return o
}

// ---- catalog ----

type named struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type app struct {
	named
	Packages     []string `json:"packages,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	Features     []string `json:"features,omitempty"`
}

type catalog struct {
	Languages []named `json:"languages"`
	Locales   []struct {
		named
		LCID     string `json:"lcid"`
		Keyboard string `json:"keyboard"`
		Geo      string `json:"geo"`
	} `json:"locales"`
	Keyboards []struct {
		named
		IME bool `json:"ime"`
	} `json:"keyboards"`
	Countries    []named `json:"countries"`
	TimeZones    []named `json:"timeZones"`
	DesktopIcons []struct {
		named
		GUID string `json:"guid"`
	} `json:"desktopIcons"`
	StartFolders []struct {
		named
		Bytes []byte `json:"bytes"`
	} `json:"startFolders"`
	Apps     []app   `json:"apps"`
	Tweaks   []tweak `json:"tweaks"`
	Defaults Options `json:"defaults"`

	ServerDefaults Options             `json:"serverDefaults"`
	ServerTweaks   []string            `json:"serverTweaks"`
	Features       []winserver.Feature `json:"features"`
}

var cat = func() *catalog {
	c := &catalog{}
	if err := json.Unmarshal([]byte(data("catalog.json")), c); err != nil {
		panic(err)
	}
	c.Tweaks, c.Defaults = tweaks, Defaults()
	c.ServerDefaults, c.ServerTweaks, c.Features = ServerDefaults(), serverTweaks, winserver.Features()
	return c
}()

// Catalog returns every list the wizard shows, as JSON.
func Catalog() []byte {
	b, err := json.Marshal(cat)
	if err != nil {
		panic(err)
	}
	return b
}

// ---- checks ----

var (
	keyRE      = regexp.MustCompile(`^([A-Z0-9]{5}-){4}[A-Z0-9]{5}$`)
	computerRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,13}[A-Za-z0-9])?$`)
	digitsRE   = regexp.MustCompile(`^[0-9]+$`)
	colorRE    = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
)

var reservedUsers = []string{"administrator", "guest", "defaultaccount", "system", "network service", "local service", "none", "wdagutilityaccount"}

// ValidComputerName tells whether Windows accepts a name.
func ValidComputerName(n string) bool { return validComputerName(n) }

func validComputerName(n string) bool { return computerRE.MatchString(n) && !digitsRE.MatchString(n) }

// printable refuses characters that XML can't carry.
func printable(s string, lines bool) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool {
		return r == 0xFFFE || r == 0xFFFF || unicode.IsControl(r) && !(lines && (r == '\n' || r == '\r' || r == '\t'))
	})
}

func oneOf(what, v string, allowed ...string) error {
	if !slices.Contains(allowed, v) {
		return fmt.Errorf("%s has an unknown value", what)
	}
	return nil
}

func known[T any](what string, ids []string, l []T, id func(T) string) error {
	for _, x := range ids {
		if !slices.ContainsFunc(l, func(t T) bool { return id(t) == x }) {
			return fmt.Errorf("%s %q is not known", what, x)
		}
	}
	return nil
}

// Validate checks the options and tidies them up.
func (o *Options) Validate() error {
	if o.ISO == nil || o.ISO.Storage == "" || !fs.ValidPath(o.ISO.Path) || o.ISO.Path == "." {
		return errors.New("choose a Windows ISO")
	}
	if o.Image.Index < 1 || o.Image.Name == "" {
		return errors.New("choose the Windows edition to install")
	}
	if o.Image.Arch != "x64" {
		return errors.New("only 64-bit Windows for Intel and AMD processors can be installed")
	}
	if !slices.ContainsFunc(o.Image.Languages, func(l string) bool { return strings.EqualFold(l, o.Language) }) {
		return fmt.Errorf("this ISO does not contain the display language %s", o.Language)
	}
	if len(o.Locales) < 1 || len(o.Locales) > 3 {
		return errors.New("choose one to three regional formats")
	}
	for _, l := range o.Locales {
		if o.locale(l.Locale) == nil {
			return errors.New("choose a regional format")
		}
		if _, ok := keyboard(l.Keyboard); !ok {
			return errors.New("choose a keyboard")
		}
	}
	if o.IsServer() {
		if err := o.validateServer(); err != nil {
			return err
		}
	} else if o.Server != nil {
		return errors.New("this answer file is for a Windows Server. Choose an ISO with one, or make a new answer file")
	}
	byID := func(n named) string { return n.ID }
	if err := known("the country", []string{o.Country}, cat.Countries, byID); err != nil {
		return err
	}
	if o.TimeZone != "" {
		if err := known("the time zone", []string{o.TimeZone}, cat.TimeZones, byID); err != nil {
			return err
		}
	}
	o.Key = strings.ToUpper(strings.TrimSpace(o.Key))
	o.ComputerName = strings.TrimSpace(o.ComputerName)
	for _, e := range []error{
		oneOf("the product key choice", o.KeyMode, "none", "firmware", "own"),
		oneOf("the computer name choice", o.NameMode, "client", "random", "custom"),
		oneOf("the account choice", o.AccountMode, "local", "askLocal", "askMicrosoft"),
		oneOf("the sign-in choice", o.Logon, "first", "administrator", "none"),
		oneOf("the lockout choice", o.LockoutMode, "default", "off", "custom"),
		oneOf("the privacy choice", o.Privacy, "off", "on", "ask"),
		oneOf("the Wi-Fi choice", o.Wifi.Mode, "skip", "ask", "profile"),
		oneOf("hidden files", o.Hidden, "hide", "show", "showSystem"),
		oneOf("the taskbar search", o.Search, "box", "label", "icon", "hide"),
		oneOf("visual effects", o.Effects, "default", "appearance", "performance"),
		oneOf("Num Lock", o.NumLock, "default", "on", "off"),
		oneOf("Caps Lock", o.CapsLock, "default", "ignore"),
	} {
		if e != nil {
			return e
		}
	}
	if o.KeyMode == "own" && !keyRE.MatchString(o.Key) {
		return errors.New("a product key has five groups of five letters and digits")
	}
	if o.NameMode == "custom" && !validComputerName(o.ComputerName) {
		return errors.New("a computer name has up to 15 letters, digits and dashes, and not only digits")
	}
	if o.RecoveryMB != 0 && (o.RecoveryMB < 500 || o.RecoveryMB > 100000) {
		return errors.New("the recovery partition must have at least 500 MB")
	}
	if o.Drivers == nil {
		o.Drivers = []DriverSet{}
	}
	if err := CheckDrivers(o.Drivers); err != nil {
		return err
	}
	if err := o.validateAccounts(); err != nil {
		return err
	}
	if o.PasswordDays < -1 || o.PasswordDays > 999 {
		return errors.New("passwords can expire after 1 to 999 days")
	}
	if o.LockoutMode == "custom" && (o.LockoutTries < 1 || o.LockoutTries > 999 || o.LockoutMin < 1 || o.LockoutMin > 99999) {
		return errors.New("the account lockout needs 1 to 999 attempts and 1 to 99999 minutes")
	}
	if w := o.Wifi; w.Mode == "profile" {
		if err := oneOf("the Wi-Fi security", w.Security, "open", "wpa2", "wpa3"); err != nil {
			return err
		}
		if len(w.SSID) < 1 || len(w.SSID) > 32 || !printable(w.SSID, false) {
			return errors.New("a Wi-Fi name has 1 to 32 characters")
		}
		if w.Security != "open" && (len(w.Password) < 8 || len(w.Password) > 63 || !printable(w.Password, false)) {
			return errors.New("a Wi-Fi password has 8 to 63 characters")
		}
	}
	if o.Theme.Custom && !colorRE.MatchString(o.Theme.Accent) || o.Wallpaper != "" && !colorRE.MatchString(o.Wallpaper) {
		return errors.New("a color must look like #0078d4")
	}
	if err := known("the setting", o.Tweaks, cat.Tweaks, func(t tweak) string { return t.ID }); err != nil {
		return err
	}
	if err := known("the app", o.Remove, cat.Apps, func(a app) string { return a.ID }); err != nil {
		return err
	}
	if len(o.Scripts) > 20 {
		return errors.New("at most 20 scripts are supported")
	}
	for _, s := range o.Scripts {
		if err := oneOf("a script's time", s.Phase, "system", "defaultUser", "firstLogon", "userOnce"); err != nil {
			return err
		}
		if err := oneOf("a script's type", s.Type, "ps1", "cmd", "reg", "vbs"); err != nil {
			return err
		}
		if strings.TrimSpace(s.Text) == "" {
			return errors.New("a script is empty. Fill it in or remove it")
		}
		if !printable(s.Text, true) || len(s.Text) > 200000 {
			return errors.New("a script is too long or contains characters that are not text")
		}
	}
	if !o.Updates.Install {
		o.Updates = Updates{}
	}
	for _, l := range []*[]string{&o.Tweaks, &o.Remove, &o.UpdateFiles} {
		if *l == nil {
			*l = []string{}
		}
	}
	if o.Scripts == nil {
		o.Scripts = []Script{}
	}
	return nil
}

// IsServer says whether the chosen edition is a Windows Server.
func (o *Options) IsServer() bool { return strings.HasPrefix(o.Image.Edition, "Server") }

// serverTweaks are the settings that make sense on a server.
var serverTweaks = []string{"showExtensions", "remoteDesktop", "longPaths", "noUpdateRestart", "noWpbt", "noDeviceEncryption", "auditProcesses"}

// validateServer leaves out what only belongs to a PC for people.
func (o *Options) validateServer() error {
	d := ServerDefaults()
	if o.Server == nil {
		o.Server = d.Server
	}
	if o.KeyMode == "firmware" {
		o.KeyMode = "none"
	}
	o.AccountMode, o.Accounts, o.Logon, o.SkipNetCheck = "local", []Account{}, "administrator", false
	o.Privacy, o.Wifi, o.Hidden, o.Search, o.Effects, o.Theme, o.Wallpaper = d.Privacy, d.Wifi, d.Hidden, d.Search, d.Effects, d.Theme, ""
	o.DesktopIcons, o.StartFolders, o.NumLock, o.CapsLock, o.Remove = nil, nil, d.NumLock, d.CapsLock, []string{}
	for _, t := range o.Tweaks {
		if !slices.Contains(serverTweaks, t) {
			return fmt.Errorf("the setting %q is not for servers", t)
		}
	}
	if !winserver.StrongPassword(o.AdminPassword) {
		return errors.New("the Administrator password needs at least 8 characters, and three of these: capitals, small letters, digits, and other characters")
	}
	if err := o.Server.Validate(); err != nil {
		return err
	}
	if o.Image.Core && o.Server.RDS != nil {
		return errors.New("Server Core can't be a Remote Desktop host. Choose an edition with a desktop")
	}
	return nil
}

func (o *Options) validateAccounts() error {
	if o.AccountMode != "local" {
		o.Accounts, o.Logon, o.AdminPassword = []Account{}, "none", ""
		return nil
	}
	if o.Accounts == nil {
		o.Accounts = []Account{}
	}
	if len(o.Accounts) > 15 {
		return errors.New("at most 15 accounts are supported")
	}
	if o.Logon != "administrator" {
		o.AdminPassword = ""
	}
	seen, admin := map[string]bool{}, o.Logon == "administrator"
	for i := range o.Accounts {
		a := &o.Accounts[i]
		a.Name, a.Display = strings.TrimSpace(a.Name), strings.TrimSpace(a.Display)
		low := strings.ToLower(a.Name)
		if a.Name == "" || utf8.RuneCountInString(a.Name) > 20 || strings.ContainsAny(a.Name, `/\[]:;|=,+*?<>"%@`) ||
			strings.HasSuffix(a.Name, ".") || slices.Contains(reservedUsers, low) || !printable(a.Name, false) {
			return fmt.Errorf("%q can't be used as a user name", a.Name)
		}
		if seen[low] {
			return fmt.Errorf("the user name %q is used twice", a.Name)
		}
		if o.NameMode == "custom" && strings.EqualFold(a.Name, o.ComputerName) {
			return errors.New("a user can't have the same name as the computer")
		}
		if !printable(a.Display, false) || !printable(a.Password, false) || len(a.Display) > 256 || len(a.Password) > 127 {
			return fmt.Errorf("the full name or password of %q is not usable", a.Name)
		}
		seen[low], admin = true, admin || a.Admin
	}
	if !printable(o.AdminPassword, false) || len(o.AdminPassword) > 127 {
		return errors.New("the Administrator password is not usable")
	}
	if !admin {
		return errors.New("at least one account must be an administrator")
	}
	return nil
}

func (o *Options) locale(id string) *struct{ LCID, Geo string } {
	for _, l := range cat.Locales {
		if l.ID == id {
			return &struct{ LCID, Geo string }{l.LCID, l.Geo}
		}
	}
	return nil
}

func keyboard(id string) (ime, ok bool) {
	for _, k := range cat.Keyboards {
		if k.ID == id {
			return k.IME, true
		}
	}
	return false, false
}
