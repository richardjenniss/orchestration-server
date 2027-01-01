package unattend

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Target is what differs from one installation to the next.
type Target struct {
	ClientName string // used as the computer name when the options say so
	Marker     string // written to the new Windows once everything is copied
	ReportURL  string // called at the first sign-in
	Agent      string // configuration of the Windows agent, which is on the same medium
	Drivers    bool   // drivers are on the same medium
	Pause      bool   // wait for the continue file before the drive is erased
	AskDisk    bool   // ask which drive to erase, instead of taking the only one

	copy bool // for a Windows that was installed before, see RenderCopy
}

const (
	scriptDir = `C:\Windows\Setup\Scripts\`
	peScript  = `X:\pe.cmd`
	// MarkerFile is where Target.Marker goes on the Windows partition.
	MarkerFile = proto.InstallMarker
)

// sequence collects PowerShell commands that run at the same time.
type sequence struct {
	log             string
	commands        []string
	restartExplorer bool
}

func (s *sequence) add(c string) {
	if c = strings.TrimSpace(c); c != "" {
		s.commands = append(s.commands, c)
	}
}
func (s *sequence) run(file string) { s.add("& '" + file + "';") }

func (s *sequence) script() string {
	l := s.commands
	if s.restartExplorer {
		l = append(slices.Clone(l), data("RestartExplorer.ps1"))
	}
	var b strings.Builder
	b.WriteString("$scripts = @(\n")
	for _, c := range l {
		b.WriteString("{\n" + strings.TrimSpace(c) + "\n};\n")
	}
	b.WriteString(`);
& {
  $n = 0;
  foreach( $script in $scripts ) {
    Write-Progress -Id 0 -Activity 'Setting up Windows. Do not close this window.' -PercentComplete ( 100 * $n++ / $scripts.Count );
    "*** $( [datetime]::Now.ToString('s') ) " + ( $script.ToString().Trim() -replace '\s+', ' ' -replace '^(.{99}).+$', '$1...' );
    & $script;
  }
} *>&1 | Out-String -Width 1KB -Stream >> "` + s.log + `";
`)
	return b.String()
}

type builder struct {
	o     *Options
	files []struct{ path, text string }

	system, defaultUser, userOnce, firstLogon sequence
}

// file embeds a file that is written to the new Windows, and returns its path.
func (b *builder) file(name, text string) string {
	if !strings.Contains(name, `\`) {
		name = scriptDir + name
	}
	b.files = append(b.files, struct{ path, text string }{name, strings.TrimSpace(text)})
	return name
}

func powershell(file string) string {
	return `powershell.exe -WindowStyle "Normal" -ExecutionPolicy "Unrestricted" -NoProfile -File "` + file + `"`
}

// psQuote makes a PowerShell string literal. PowerShell takes curly quotes
// for straight ones, so all of them are doubled.
func psQuote(s string) string {
	for _, q := range []string{"'", "\u2018", "\u2019", "\u201a", "\u201b"} {
		s = strings.ReplaceAll(s, q, q+q)
	}
	return "'" + s + "'"
}

// esc writes text for XML. Setup is picky about encodings, so everything
// outside ASCII becomes a character reference.
func esc(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '&':
			b.WriteString("&amp;")
		case r == '<':
			b.WriteString("&lt;")
		case r == '>':
			b.WriteString("&gt;")
		case r == '"':
			b.WriteString("&quot;")
		case r == '\r':
		case r > 126:
			fmt.Fprintf(&b, "&#x%X;", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func el(name, text string) string { return "<" + name + ">" + esc(text) + "</" + name + ">\n" }

// password hides it from a casual look, in the form that Windows expects.
// This is not encryption.
func password(element, pw string) string {
	u := utf16.Encode([]rune(pw + element))
	b := make([]byte, 2*len(u))
	for i, x := range u {
		binary.LittleEndian.PutUint16(b[2*i:], x)
	}
	return "<" + element + ">\n" + el("Value", base64.StdEncoding.EncodeToString(b)) + el("PlainText", "false") + "</" + element + ">\n"
}

func component(name, body string) string {
	if body == "" {
		return ""
	}
	return `<component name="` + name + `" processorArchitecture="amd64" publicKeyToken="31bf3856ad364e35" language="neutral" versionScope="nonSxS">` + "\n" + body + "</component>\n"
}

func pass(name, body string) string {
	return `<settings pass="` + name + `">` + "\n" + body + "</settings>\n"
}

func runSynchronous(commands []string) string {
	var b strings.Builder
	b.WriteString("<RunSynchronous>\n")
	for i, c := range commands {
		b.WriteString(`<RunSynchronousCommand wcm:action="add">` + "\n" + el("Order", fmt.Sprint(i+1)) + el("Path", c) + "</RunSynchronousCommand>\n")
	}
	b.WriteString("</RunSynchronous>\n")
	return b.String()
}

const extractCommand = `powershell.exe -WindowStyle "Normal" -NoProfile -Command "$xml = [xml]::new(); $xml.Load('C:\Windows\Panther\unattend.xml'); $sb = [scriptblock]::Create( $xml.unattend.Extensions.ExtractScript ); Invoke-Command -ScriptBlock $sb -ArgumentList $xml;"`

// publicKeys are the ones that Microsoft publishes for Windows Server 2025 in
// companies with their own activation server. They activate nothing by
// themselves, but without a key a server stops and asks for one.
// https://learn.microsoft.com/en-us/windows-server/get-started/kms-client-activation-keys
var publicKeys = map[string]string{
	"ServerStandard":   "TVRH6-WHNXV-R9WG3-9XRFY-MY832",
	"ServerDatacenter": "D764K-2NDRG-47T6Q-P8T8W-YP6DF",
}

// maxCommand is how long Setup allows a command to be.
const maxCommand = 259

// Render builds the answer file. The options must be valid.
func Render(o *Options, t Target) ([]byte, error) {
	b := &builder{o: o,
		system: sequence{log: scriptDir + "Specialize.log"}, defaultUser: sequence{log: scriptDir + "DefaultUser.log"},
		userOnce: sequence{log: `$env:TEMP\UserOnce.log`}, firstLogon: sequence{log: scriptDir + "FirstLogon.log"}}
	if err := b.collect(t); err != nil {
		return nil, err
	}

	// The new user's own script is started by an entry in the default user's
	// registry, so it has to be known before that script is written.
	if len(b.userOnce.commands) > 0 {
		p := b.file("UserOnce.ps1", b.userOnce.script())
		b.defaultUser.add(`reg.exe add "HKU\DefaultUser\Software\Microsoft\Windows\CurrentVersion\RunOnce" /v "UnattendedSetup" /t REG_SZ /d "` +
			strings.ReplaceAll(powershell(p), `"`, `\""`) + `" /f;`)
	}
	special := []string{extractCommand}
	if len(b.system.commands) > 0 {
		special = append(special, powershell(b.file("Specialize.ps1", b.system.script())))
	}
	if len(b.defaultUser.commands) > 0 {
		special = append(special, `reg.exe load "HKU\DefaultUser" "C:\Users\Default\NTUSER.DAT"`,
			powershell(b.file("DefaultUser.ps1", b.defaultUser.script())), `reg.exe unload "HKU\DefaultUser"`)
	}
	first := powershell(b.file("FirstLogon.ps1", b.firstLogon.script()))

	pe, err := writeInPE(peScript, b.peLines(t))
	if err != nil {
		return nil, err
	}
	pe = append(pe, `cmd.exe /c "`+peScript+`"`)
	for _, c := range slices.Concat(pe, special) {
		if len(c) > maxCommand {
			return nil, fmt.Errorf("a command is too long for Windows Setup: %.60s...", c)
		}
	}

	shell := ""
	switch n := t.ClientName; {
	case t.copy:
		shell += el("ComputerName", n)
	case o.NameMode == "custom":
		shell += el("ComputerName", o.ComputerName)
	case o.NameMode == "client" && n != "":
		if len(n) > 15 {
			n = n[:15]
		}
		if n = strings.Trim(n, "-"); validComputerName(n) && !b.isUser(n) {
			shell += el("ComputerName", strings.ToUpper(n))
		}
	}
	if o.KeyMode == "own" {
		shell += el("ProductKey", o.Key)
	} else if k := publicKeys[o.Image.Edition]; k != "" && strings.HasPrefix(o.Image.Build, "26100") {
		shell += el("ProductKey", k)
	}
	if o.TimeZone != "" {
		shell += el("TimeZone", o.TimeZone)
	}

	var x strings.Builder
	x.WriteString(`<?xml version="1.0" encoding="utf-8"?>
<!-- Made by the orchestration server, with scripts from https://github.com/cschneegans/unattend-generator (MIT License) -->
<unattend xmlns="urn:schemas-microsoft-com:unattend" xmlns:wcm="http://schemas.microsoft.com/WMIConfig/2002/State">
`)
	if !t.copy {
		x.WriteString(pass("windowsPE", component("Microsoft-Windows-Setup", runSynchronous(pe))))
	}
	x.WriteString(pass("specialize", component("Microsoft-Windows-Deployment", runSynchronous(special))+component("Microsoft-Windows-Shell-Setup", shell)))
	x.WriteString(pass("oobeSystem", component("Microsoft-Windows-International-Core", b.international())+component("Microsoft-Windows-Shell-Setup", b.oobe(first))))
	x.WriteString(`<Extensions xmlns="https://schneegans.de/windows/unattend-generator/">` + "\n" + el("ExtractScript", data("ExtractScripts.ps1")))
	for _, f := range b.files {
		x.WriteString(`<File path="` + esc(f.path) + `">` + "\n" + esc(f.text) + "\n</File>\n")
	}
	x.WriteString("</Extensions>\n</unattend>\n")
	return []byte(strings.ReplaceAll(x.String(), "\n", "\r\n")), nil
}

// RenderCopy makes the answer file for a Windows that was copied after sysprep.
// It has to be in C:\Windows\Panther before the first start. Without options,
// Windows gets only its name and asks for the rest.
func RenderCopy(o *Options, computer string) ([]byte, error) {
	if !validComputerName(computer) {
		return nil, fmt.Errorf("%q is not a possible computer name", computer)
	}
	if o != nil {
		return Render(o, Target{ClientName: computer, copy: true})
	}
	return []byte(strings.ReplaceAll(`<?xml version="1.0" encoding="utf-8"?>
<unattend xmlns="urn:schemas-microsoft-com:unattend" xmlns:wcm="http://schemas.microsoft.com/WMIConfig/2002/State">
`+pass("specialize", component("Microsoft-Windows-Shell-Setup", el("ComputerName", computer)))+"</unattend>\n", "\n", "\r\n")), nil
}

func (b *builder) isUser(name string) bool {
	return slices.ContainsFunc(b.o.Accounts, func(a Account) bool { return strings.EqualFold(a.Name, name) })
}

func (b *builder) international() string {
	var keys []string
	for _, l := range b.o.Locales {
		if ime, _ := keyboard(l.Keyboard); ime {
			keys = append(keys, l.Keyboard)
			continue
		}
		lcid := b.o.locale(l.Locale).LCID
		if lcid == "1000" { // a language without a number of its own: use the display language's
			if d := b.o.locale(b.o.Language); d != nil {
				lcid = d.LCID
			}
		}
		keys = append(keys, lcid+":"+l.Keyboard)
	}
	loc := b.o.Locales[0].Locale
	return el("InputLocale", strings.Join(keys, ";")) + el("SystemLocale", loc) + el("UILanguage", b.o.Language) + el("UserLocale", loc)
}

func (b *builder) oobe(firstLogon string) string {
	o, s := b.o, ""
	if o.AccountMode == "local" {
		s += "<UserAccounts>\n"
		if o.Logon == "administrator" {
			s += password("AdministratorPassword", o.AdminPassword)
		}
		if len(o.Accounts) > 0 {
			s += "<LocalAccounts>\n"
			for _, a := range o.Accounts {
				group := "Users"
				if a.Admin {
					group = "Administrators"
				}
				s += `<LocalAccount wcm:action="add">` + "\n" + el("Name", a.Name)
				if a.Display != "" {
					s += el("DisplayName", a.Display)
				}
				s += el("Group", group) + password("Password", a.Password) + "</LocalAccount>\n"
			}
			s += "</LocalAccounts>\n"
		}
		s += "</UserAccounts>\n"
		user, pw := "Administrator", o.AdminPassword
		if o.Logon == "first" {
			a := o.Accounts[slices.IndexFunc(o.Accounts, func(a Account) bool { return a.Admin })]
			user, pw = a.Name, a.Password
		}
		if o.Logon != "none" {
			s += "<AutoLogon>\n" + el("Username", user) + el("Enabled", "true") + el("LogonCount", "1") + password("Password", pw) + "</AutoLogon>\n"
		}
	}
	s += "<OOBE>\n"
	if o.Privacy != "ask" {
		s += el("ProtectYourPC", map[string]string{"on": "1", "off": "3"}[o.Privacy])
	}
	s += el("HideEULAPage", "true")
	if o.Wifi.Mode != "profile" {
		s += el("HideWirelessSetupInOOBE", fmt.Sprint(o.Wifi.Mode == "skip"))
	}
	s += el("HideOnlineAccountScreens", fmt.Sprint(o.AccountMode != "askMicrosoft")) + "</OOBE>\n"
	return s + `<FirstLogonCommands>
<SynchronousCommand wcm:action="add">
` + el("Order", "1") + el("CommandLine", firstLogon) + "</SynchronousCommand>\n</FirstLogonCommands>\n"
}

func flag(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// collect turns the options into the commands of each stage.
func (b *builder) collect(t Target) error {
	o := b.o
	if o.SkipNetCheck {
		b.system.add(dword(`HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\OOBE`, "BypassNRO", "1"))
	}
	switch {
	case o.PasswordDays == 0:
		b.system.add(`net.exe accounts /maxpwage:UNLIMITED;`)
	case o.PasswordDays > 0:
		b.system.add(fmt.Sprintf(`net.exe accounts /maxpwage:%d;`, o.PasswordDays))
	}
	switch o.LockoutMode {
	case "off":
		b.system.add(`net.exe accounts /lockoutthreshold:0;`)
	case "custom":
		b.system.add(fmt.Sprintf(`net.exe accounts /lockoutthreshold:%d /lockoutduration:%d /lockoutwindow:%d;`, o.LockoutTries, o.LockoutMin, o.LockoutMin))
	}
	if o.Wifi.Mode == "profile" {
		b.system.add(waitForWifi)
		b.system.add(`netsh.exe wlan add profile filename="` + b.file("Wifi.xml", wifiProfile(o.Wifi)) + `" user=all;`)
		b.system.add(`netsh.exe wlan connect ` + psQuote("name="+o.Wifi.SSID) + ` ` + psQuote("ssid="+o.Wifi.SSID) + `;`)
	}

	if o.Hidden != "hide" {
		b.defaultUser.add(dword(advanced, "Hidden", "1"))
	}
	if o.Hidden == "showSystem" {
		b.defaultUser.add(dword(advanced, "ShowSuperHidden", "1"))
	}
	if n, ok := map[string]int{"hide": 0, "icon": 1, "label": 3}[o.Search]; ok {
		b.userOnce.add(fmt.Sprintf(`Set-ItemProperty -LiteralPath 'Registry::HKCU\Software\Microsoft\Windows\CurrentVersion\Search' -Name 'SearchboxTaskbarMode' -Type 'DWord' -Value %d;`, n))
		b.userOnce.restartExplorer = true
	}
	if o.Effects != "default" {
		on, setting := "1", 1
		if o.Effects == "performance" {
			on, setting = "0", 2
		}
		b.system.add(`foreach( $name in 'ControlAnimations', 'AnimateMinMax', 'TaskbarAnimations', 'DWMAeroPeekEnabled', 'MenuAnimation', 'TooltipAnimation',
  'SelectionFade', 'DWMSaveThumbnailEnabled', 'CursorShadow', 'ListviewShadow', 'ThumbnailsOrIcon', 'ListviewAlphaSelect', 'DragFullWindows',
  'ComboBoxAnimation', 'FontSmoothing', 'ListBoxSmoothScrolling', 'DropShadow' ) {
  Set-ItemProperty -LiteralPath "Registry::HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Explorer\VisualEffects\$name" -Name 'DefaultValue' -Value ` + on + ` -Type 'DWord' -Force;
}`)
		b.userOnce.add(fmt.Sprintf(`Set-ItemProperty -LiteralPath 'Registry::HKCU\Software\Microsoft\Windows\CurrentVersion\Explorer\VisualEffects' -Name 'VisualFXSetting' -Type 'DWord' -Value %d -Force;`, setting))
	}
	if o.DesktopIcons != nil {
		s := `foreach( $key in 'ClassicStartMenu', 'NewStartPanel' ) {
  $path = "Registry::HKCU\Software\Microsoft\Windows\CurrentVersion\Explorer\HideDesktopIcons\$key";
  New-Item -Path $path -Force;
`
		for _, i := range cat.DesktopIcons {
			s += `  Set-ItemProperty -Path $path -Name '` + i.GUID + `' -Value ` + flag(!slices.Contains(o.DesktopIcons, i.ID)) + " -Type 'DWord';\n"
		}
		b.userOnce.add(s + "}")
		b.userOnce.restartExplorer = true
	}
	if o.StartFolders != nil {
		var l []byte
		for _, f := range cat.StartFolders {
			if slices.Contains(o.StartFolders, f.ID) {
				l = append(l, f.Bytes...)
			}
		}
		b.userOnce.add(`Set-ItemProperty -Path 'Registry::HKCU\Software\Microsoft\Windows\CurrentVersion\Start' -Name 'VisiblePlaces' -Value $( [convert]::FromBase64String('` +
			base64.StdEncoding.EncodeToString(l) + `') ) -Type 'Binary';`)
	}
	if o.NumLock != "default" {
		v := "0"
		if o.NumLock == "on" {
			v = "2"
		}
		b.defaultUser.add(`foreach( $root in 'Registry::HKU\.DEFAULT', 'Registry::HKU\DefaultUser' ) {
  Set-ItemProperty -LiteralPath "$root\Control Panel\Keyboard" -Name 'InitialKeyboardIndicators' -Type 'String' -Value ` + v + ` -Force;
}`)
	}
	if o.CapsLock == "ignore" {
		m := []byte{0, 0, 0, 0, 0, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0x3A, 0, 0, 0, 0, 0}
		b.system.add(`Set-ItemProperty -LiteralPath 'Registry::HKLM\SYSTEM\CurrentControlSet\Control\Keyboard Layout' -Name 'Scancode Map' -Type 'Binary' -Value ( [convert]::FromBase64String('` +
			base64.StdEncoding.EncodeToString(m) + `') );`)
	}
	if h := o.Theme; h.Custom {
		b.defaultUser.add(dword(`HKU\DefaultUser\Software\Microsoft\Windows\DWM`, "ColorPrevalence", flag(h.AccentBorders)))
		b.userOnce.run(b.file("SetColorTheme.ps1", "$lightThemeSystem = "+flag(!h.SystemDark)+";\n$lightThemeApps = "+flag(!h.AppsDark)+
			";\n$accentColorOnStart = "+flag(h.AccentStart)+";\n$enableTransparency = "+flag(h.Transparency)+";\n$htmlAccentColor = '"+h.Accent+"';\n"+data("SetColorTheme.ps1")))
		b.userOnce.restartExplorer = true
	}
	if o.Wallpaper != "" {
		b.userOnce.run(b.file("SetWallpaper.ps1", data("SetWallpaper.ps1")+"\nSet-WallpaperColor -HtmlColor '"+o.Wallpaper+"';"))
	}

	for _, x := range tweaks {
		if !slices.Contains(o.Tweaks, x.ID) {
			continue
		}
		b.system.add(x.system)
		b.defaultUser.add(x.defaultUser)
		b.userOnce.add(x.userOnce)
		b.firstLogon.add(x.firstLogon)
		b.userOnce.restartExplorer = b.userOnce.restartExplorer || x.restartExplorer
		if x.apply != nil {
			x.apply(b)
		}
	}
	b.removeApps()
	if t.Agent != "" {
		// The service starts with the next start of Windows, still before anybody signs in.
		b.system.add(`$agent = '` + scriptDir + proto.WinAgentFile + `';
$config = '` + b.file("agent.json", t.Agent) + `';
if( Test-Path -LiteralPath $agent ) { & $agent install -later -config $config; }
Remove-Item -LiteralPath $agent, $config -Force -ErrorAction 'SilentlyContinue';`)
	}
	for i, s := range o.Scripts {
		b.ownScript(i, s)
	}

	if o.KeyMode == "firmware" {
		b.firstLogon.add(`$key = ( Get-CimInstance -ClassName 'SoftwareLicensingService' ).OA3xOriginalProductKey;
if( $key ) {
  cscript.exe //Nologo C:\Windows\System32\slmgr.vbs /ipk $key;
} else {
  'The firmware of this computer has no product key.';
}`)
	}
	if o.Logon != "none" {
		b.firstLogon.add(`Set-ItemProperty -LiteralPath 'Registry::HKLM\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon' -Name 'AutoLogonCount' -Type 'DWord' -Force -Value 0;`)
	}
	// The answer file holds the passwords, so it must not stay behind.
	b.firstLogon.add(`Remove-Item -LiteralPath @(
  'C:\Windows\Panther\unattend.xml';
  'C:\Windows\Panther\unattend-original.xml';
  'C:\Windows\Panther\Unattend\unattend.xml';
  'C:\Windows\Setup\Scripts\Wifi.xml';
) -Force -ErrorAction 'SilentlyContinue' -Verbose;`)
	if t.ReportURL != "" {
		b.firstLogon.add(`foreach( $try in 1..20 ) {
  try {
    Invoke-WebRequest -UseBasicParsing -Method 'Post' -TimeoutSec 5 -Uri ` + psQuote(t.ReportURL) + ` | Out-Null;
    'Told the orchestration server that Windows is ready.';
    break;
  } catch {
    Start-Sleep -Seconds 5;
  }
}`)
	}
	return nil
}

func (b *builder) ownScript(i int, s Script) {
	seq := map[string]*sequence{"system": &b.system, "defaultUser": &b.defaultUser, "userOnce": &b.userOnce, "firstLogon": &b.firstLogon}[s.Phase]
	text := strings.TrimSpace(s.Text)
	const regHeader = "Windows Registry Editor Version 5.00"
	if s.Type == "reg" && !strings.HasPrefix(text, regHeader) {
		text = regHeader + "\n\n" + text
	}
	p := b.file(fmt.Sprintf("own-%02d.%s", i+1, s.Type), text)
	switch s.Type {
	case "ps1":
		seq.run(p)
	case "cmd":
		seq.add(p + ";")
	case "reg":
		seq.add(`reg.exe import "` + p + `";`)
	case "vbs":
		seq.add(`cscript.exe //E:vbscript "` + p + `";`)
	}
}

func (b *builder) removeApps() {
	var packages, capabilities, features []string
	for _, a := range cat.Apps {
		if !slices.Contains(b.o.Remove, a.ID) {
			continue
		}
		packages, capabilities, features = append(packages, a.Packages...), append(capabilities, a.Capabilities...), append(features, a.Features...)
		switch a.ID {
		case "OneDrive":
			b.system.add(`Remove-Item -LiteralPath 'C:\Users\Default\AppData\Roaming\Microsoft\Windows\Start Menu\Programs\OneDrive.lnk',
  'C:\Windows\System32\OneDriveSetup.exe', 'C:\Windows\SysWOW64\OneDriveSetup.exe' -Verbose -ErrorAction 'SilentlyContinue';`)
			b.defaultUser.add(`Remove-ItemProperty -LiteralPath 'Registry::HKU\DefaultUser\Software\Microsoft\Windows\CurrentVersion\Run' -Name 'OneDriveSetup' -Force -ErrorAction 'SilentlyContinue';`)
		case "Teams":
			b.system.add(dword(`HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Communications`, "ConfigureChatAutoInstall", "0"))
		case "Outlook":
			b.system.add(`Remove-Item -LiteralPath 'Registry::HKLM\Software\Microsoft\WindowsUpdate\Orchestrator\UScheduler_Oobe\OutlookUpdate' -Force -ErrorAction 'SilentlyContinue';`)
		case "DevHome":
			b.system.add(`Remove-Item -LiteralPath 'Registry::HKLM\Software\Microsoft\WindowsUpdate\Orchestrator\UScheduler_Oobe\DevHomeUpdate' -Force -ErrorAction 'SilentlyContinue';`)
		case "Copilot":
			b.userOnce.add(`Get-AppxPackage -Name 'Microsoft.Windows.Ai.Copilot.Provider' | Remove-AppxPackage;`)
			b.defaultUser.add(dword(`HKU\DefaultUser\Software\Policies\Microsoft\Windows\WindowsCopilot`, "TurnOffWindowsCopilot", "1"))
		case "XboxApps":
			b.defaultUser.add(dword(`HKU\DefaultUser\Software\Microsoft\Windows\CurrentVersion\GameDVR`, "AppCaptureEnabled", "0"))
		case "Notepad":
			b.system.add(`reg.exe add "HKCR\.txt\ShellNew" /v ItemName /t REG_EXPAND_SZ /d "@C:\Windows\system32\notepad.exe,-470" /f;
reg.exe add "HKCR\.txt\ShellNew" /v NullFile /t REG_SZ /f;
reg.exe add "HKCR\txtfilelegacy" /v FriendlyTypeName /t REG_EXPAND_SZ /d "@C:\Windows\system32\notepad.exe,-469" /f;
reg.exe add "HKCR\txtfilelegacy" /ve /t REG_SZ /d "Text Document" /f;`)
			b.defaultUser.add(dword(`HKU\DefaultUser\Software\Microsoft\Notepad`, "ShowStoreBanner", "0"))
		case "InternetExplorer":
			b.defaultUser.add(`reg.exe add "HKU\DefaultUser\Software\Microsoft\Internet Explorer\LowRegistry\Audio\PolicyConfig\PropertyStore" /f;`)
		}
	}
	remove := func(kind string, l []string, get, filter, cmd string) {
		if len(l) == 0 {
			return
		}
		b.system.run(b.file("Remove"+kind+".ps1", "$selectors = @(\n  '"+strings.Join(l, "';\n  '")+"';\n);\n$getCommand = { "+get+" };\n$filterCommand = { "+filter+" };\n"+
			"$removeCommand = {\n  [CmdletBinding()]\n  param( [Parameter( Mandatory, ValueFromPipeline )] $InputObject );\n  process { $InputObject | "+cmd+" -ErrorAction 'Continue'; }\n};\n"+
			"$type = '"+kind+"';\n"+data("RemoveBloatware.ps1")))
	}
	remove("Package", packages, `Get-AppxProvisionedPackage -Online;`, `$_.DisplayName -eq $selector;`, `Remove-AppxProvisionedPackage -AllUsers -Online`)
	remove("Capability", capabilities, `Get-WindowsCapability -Online | Where-Object -Property 'State' -NotIn -Value @( 'NotPresent'; 'Removed'; );`,
		`($_.Name -split '~')[0] -eq $selector;`, `Remove-WindowsCapability -Online`)
	remove("Feature", features, `Get-WindowsOptionalFeature -Online | Where-Object -Property 'State' -NotIn -Value @( 'Disabled'; 'DisabledWithPayloadRemoved'; );`,
		`$_.FeatureName -eq $selector;`, `Disable-WindowsOptionalFeature -Online -Remove -NoRestart`)
}

const waitForWifi = `foreach( $try in 1..12 ) {
  if( ( Get-Service -Name 'WlanSvc' -ErrorAction 'SilentlyContinue' ).Status -eq 'Running' ) { break; }
  Start-Sleep -Seconds 5;
}`

func wifiProfile(w Wifi) string {
	hidden, key, auth := "", "", "<authentication>open</authentication><encryption>none</encryption><useOneX>false</useOneX>"
	if w.Hidden {
		hidden = "<nonBroadcast>true</nonBroadcast>"
	}
	if w.Security != "open" {
		auth = "<authentication>WPA2PSK</authentication><encryption>AES</encryption><useOneX>false</useOneX>"
		if w.Security == "wpa3" {
			auth = `<authentication>WPA3SAE</authentication><encryption>AES</encryption><useOneX>false</useOneX><transitionMode xmlns="http://www.microsoft.com/networking/WLAN/profile/v4">true</transitionMode>`
		}
		key = "<sharedKey><keyType>passPhrase</keyType><protected>false</protected>" + strings.TrimSpace(el("keyMaterial", w.Password)) + "</sharedKey>"
	}
	return `<WLANProfile xmlns="http://www.microsoft.com/networking/WLAN/profile/v1">
` + el("name", w.SSID) + "<SSIDConfig><SSID><hex>" + strings.ToUpper(hex.EncodeToString([]byte(w.SSID))) + "</hex>" + strings.TrimSpace(el("name", w.SSID)) + "</SSID>" + hidden + `</SSIDConfig>
<connectionType>ESS</connectionType>
<connectionMode>auto</connectionMode>
<MSM><security><authEncryption>` + auth + "</authEncryption>" + key + "</security></MSM>\n</WLANProfile>"
}

// ---- Windows PE ----

// echoes turns lines into commands that write them. Quotes and the other
// characters that cmd.exe acts on are escaped.
func echoes(lines []string, escape bool) []string {
	var out []string
	for _, l := range lines {
		if l = strings.TrimSpace(l); l == "" {
			continue
		}
		if escape {
			var b strings.Builder
			for _, r := range l {
				if strings.ContainsRune(`^&<>|%)"`, r) {
					b.WriteByte('^')
				}
				b.WriteRune(r)
			}
			l = b.String()
		}
		out = append(out, "echo:"+l)
	}
	return out
}

// writeInPE returns the commands that create a file in Windows PE, packed
// into as few as the length limit allows.
func writeInPE(path string, lines []string) ([]string, error) {
	const limit = 255
	var out []string
	pre, cur := `cmd.exe /c >>`+path+` (`, ""
	for _, e := range echoes(lines, true) {
		if len(pre)+len(e)+1 > limit {
			return nil, errors.New("a line of the setup script is too long")
		}
		if cur != "" && len(pre)+len(cur)+1+len(e)+1 > limit {
			out = append(out, pre+cur+")")
			cur = ""
		}
		if cur != "" {
			cur += "&"
		}
		cur += e
	}
	return append(out, pre+cur+")"), nil
}

func (b *builder) diskpart(gpt bool, disk string) []string {
	l := []string{"SELECT DISK=" + disk, "CLEAN"}
	if gpt {
		l = append(l, "CONVERT GPT", "CREATE PARTITION EFI SIZE=300", `FORMAT QUICK FS=FAT32 LABEL="System"`, "ASSIGN LETTER=S", "CREATE PARTITION MSR SIZE=16")
	} else {
		l = append(l, "CREATE PARTITION PRIMARY SIZE=300", `FORMAT QUICK FS=NTFS LABEL="System"`, "ASSIGN LETTER=S", "ACTIVE")
	}
	l = append(l, "CREATE PARTITION PRIMARY")
	if b.o.RecoveryMB > 0 {
		l = append(l, fmt.Sprintf("SHRINK MINIMUM=%d", b.o.RecoveryMB))
	}
	l = append(l, `FORMAT QUICK FS=NTFS LABEL="Windows"`, "ASSIGN LETTER=W")
	if b.o.RecoveryMB > 0 {
		l = append(l, "CREATE PARTITION PRIMARY", `FORMAT QUICK FS=NTFS LABEL="Recovery"`, "ASSIGN LETTER=R")
		if gpt {
			l = append(l, `SET ID="de94bba4-06d1-4d40-a16a-bfd50179d6ac"`, "GPT ATTRIBUTES=0x8000000000000001")
		} else {
			l = append(l, "SET ID=27")
		}
	}
	return l
}

// peLines is the script that runs instead of Setup's own first part. It
// prepares the drive, copies Windows to it and restarts.
func (b *builder) peLines(t Target) []string {
	o := b.o
	var l []string
	add := func(s string) { l = append(l, strings.Split(strings.TrimSpace(s), "\n")...) }
	add(`@echo off
for %%d in (C D E F G H I J K L M N O P Q T U V Y Z) do (
if exist %%d:\sources\install.wim set "IMAGE_FILE=%%d:\sources\install.wim"
if exist %%d:\sources\install.esd set "IMAGE_FILE=%%d:\sources\install.esd"
if exist %%d:\sources\install.swm set "IMAGE_FILE=%%d:\sources\install.swm" & set "SWM_PARAM=/SWMFile:%%d:\sources\install*.swm"
if exist %%d:\autounattend.xml set "XML_FILE=%%d:\autounattend.xml"
)
for /f "tokens=3" %%t in ('reg.exe query HKLM\System\Setup /v UnattendFile 2^>nul') do ( if exist %%t set "XML_FILE=%%t" )
if not defined IMAGE_FILE call :fail "The Windows image was not found on the installation medium."
if not defined XML_FILE call :fail "autounattend.xml was not found."
set "TARGET_DISK=0"`)
	if t.AskDisk {
		add(`echo list disk | diskpart.exe
echo:
:choice
set "TARGET_DISK="
set /p "TARGET_DISK=Number of the disk to ERASE and install Windows on: " || goto :choice`)
	}
	if t.Pause {
		add(`call :print "Setup is paused. Nothing has been erased yet."
echo:Choose drivers in the web interface of the orchestration server,
echo:on the Windows page of this client, and press Continue there.
echo:
echo:Shift+F10 opens a command prompt.
:wait
ping.exe -n 4 127.0.0.1 >nul
set "GO="
for %%d in (C D E F G H I J K L M N O P Q T U V Y Z) do if exist %%d:\` + proto.ContinueFile + ` set "GO=1"
if not defined GO goto :wait`)
	}
	for _, gpt := range []bool{true, false} {
		name := map[bool]string{true: "GPT", false: "MBR"}[gpt]
		l = append(l, `>X:\`+name+`.txt (`)
		l = append(l, echoes(b.diskpart(gpt, "%TARGET_DISK%"), false)...)
		l = append(l, ")")
	}
	add(`wpeutil.exe UpdateBootInfo
set "LAYOUT=MBR"
for /f "tokens=3" %%t in ('reg.exe query HKLM\System\CurrentControlSet\Control /v PEFirmwareType') do if %%t == 0x2 set "LAYOUT=GPT"
call :print "Preparing the drive"
diskpart.exe /s X:\%LAYOUT%.txt || call :fail "The drive could not be prepared."
call :print "Copying Windows to the drive"`)
	compact := ""
	if o.Compact {
		compact = " /Compact"
	}
	add(fmt.Sprintf(`dism.exe /Apply-Image /ImageFile:%%IMAGE_FILE%% %%SWM_PARAM%% /Index:%d /ApplyDir:W:\%s /CheckIntegrity /Verify || call :fail "Windows could not be copied."`, o.Image.Index, compact))
	add(`call :print "Making the drive bootable"
bcdboot.exe W:\Windows /s S: || call :fail "The drive could not be made bootable."`)
	if o.RecoveryMB == 0 {
		add(`del W:\Windows\System32\Recovery\winre.wim`)
	}
	if t.Drivers || t.Pause {
		// A driver that Windows refuses is reported, and doesn't stop the installation.
		add(`mkdir W:\Windows\Panther
mkdir W:\orch-tmp
set "DRIVERS="
for %%d in (C D E F G H I J K L M N O P Q T U V Y Z) do if exist %%d:\` + proto.DriverDir + ` set "DRIVERS=%%d:\` + proto.DriverDir + `"
if not defined DRIVERS goto :nodrivers
call :print "Adding drivers"
set "LOG=W:\` + strings.ReplaceAll(proto.DriverLog, "/", `\`) + `"
dism.exe /English /Image:W:\ /ScratchDir:W:\orch-tmp /Add-Driver /Driver:%DRIVERS% /Recurse >%LOG%
type %LOG%
:nodrivers
rmdir /s /q W:\orch-tmp`)
	}
	if o.Server != nil && slices.Contains(o.Server.Features, "NET-Framework-Core") {
		// Windows doesn't bring these files along, and would look for them on the internet.
		add(`for %%d in (C D E F G H I J K L M N O P Q T U V Y Z) do if exist %%d:\sources\sxs\*.cab robocopy %%d:\sources\sxs W:\Windows\Setup\orch-sxs *netfx3*.cab >nul`)
	}
	add(`mkdir W:\Windows\Panther
copy %XML_FILE% W:\Windows\Panther\unattend.xml || call :fail "The answer file could not be copied."`)
	if t.Agent != "" {
		add(`mkdir W:\Windows\Setup\Scripts
for %%d in (C D E F G H I J K L M N O P Q T U V Y Z) do if exist %%d:\` + proto.WinAgentFile + ` copy %%d:\` + proto.WinAgentFile + ` W:\Windows\Setup\Scripts\`)
	}
	if o.TimeZone != "" {
		add(`dism.exe /Image:W:\ /Set-TimeZone:"` + o.TimeZone + `"`)
	}
	if o.NoDefender {
		add(`reg.exe LOAD HKLM\mount W:\Windows\System32\config\SYSTEM
for %%s in (Sense WdBoot WdFilter WdNisDrv WdNisSvc WinDefend) do reg.exe ADD HKLM\mount\ControlSet001\Services\%%s /v Start /t REG_DWORD /d 4 /f
reg.exe UNLOAD HKLM\mount`)
	}
	add(`reg.exe LOAD HKLM\mount W:\Windows\System32\config\SOFTWARE
reg.exe ADD "HKLM\mount\Microsoft\Windows\CurrentVersion\Control Panel\DeviceRegion" /v DeviceRegion /t REG_DWORD /d ` + o.Country + ` /f
reg.exe UNLOAD HKLM\mount`)
	if t.Marker != "" {
		add(`>W:\` + strings.ReplaceAll(MarkerFile, "/", `\`) + ` echo:` + t.Marker + `
if not exist W:\` + strings.ReplaceAll(MarkerFile, "/", `\`) + ` call :fail "The drive can not be written."`)
	}
	if t.Marker != "" {
		// This is the temporary VM on the client. It must end here. If it
		// started again from the ISO, it would erase the drive again.
		add(`call :print "Done."
wpeutil.exe shutdown`)
	} else {
		add(`call :print "Done. The computer restarts now."
wpeutil.exe reboot`)
	}
	add(`goto :eof
:fail
echo:
echo:Windows was not installed: %~1
echo:
pause
exit 1
:print
echo:
echo:*** %~1 ***
echo:
goto :eof`)
	return l
}
