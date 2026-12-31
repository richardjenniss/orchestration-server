package unattend

// tweak is one on/off setting of the wizard with the commands behind it.
type tweak struct {
	ID    string `json:"id"`
	Group string `json:"group"` // desktop, taskbar, system, security or edge
	Name  string `json:"name"`
	Hint  string `json:"hint,omitempty"`

	system, defaultUser, userOnce, firstLogon string
	restartExplorer                           bool
	apply                                     func(*builder)
}

const (
	advanced = `HKU\DefaultUser\Software\Microsoft\Windows\CurrentVersion\Explorer\Advanced`
	policies = `HKLM\SOFTWARE\Policies\Microsoft`
)

func dword(key, name, value string) string {
	return `reg.exe add "` + key + `" /v "` + name + `" /t REG_DWORD /d ` + value + ` /f;`
}

func task(name, file string) func(*builder) {
	return func(b *builder) {
		p := b.file(file, data(file))
		b.system.add(`Register-ScheduledTask -TaskName '` + name + `' -Xml $( Get-Content -LiteralPath '` + p + `' -Raw );`)
	}
}

var tweaks = []tweak{
	{ID: "showExtensions", Group: "desktop", Name: "Always show file name extensions", defaultUser: dword(advanced, "HideFileExt", "0")},
	{ID: "classicMenu", Group: "desktop", Name: "Use the classic context menu", Hint: "Windows 11. Recent versions may ignore it.", restartExplorer: true,
		userOnce: `reg.exe add "HKCU\Software\Classes\CLSID\{86ca1aa0-34aa-4e8b-a509-50c905bae2a2}\InprocServer32" /ve /f;`},
	{ID: "thisPC", Group: "desktop", Name: "Open File Explorer to This PC",
		userOnce: `Set-ItemProperty -LiteralPath 'Registry::HKCU\Software\Microsoft\Windows\CurrentVersion\Explorer\Advanced' -Name 'LaunchTo' -Type 'DWord' -Value 1;`},
	{ID: "noInfoTips", Group: "desktop", Name: "Hide pop-up descriptions of files and folders", defaultUser: dword(advanced, "ShowInfoTip", "0")},
	{ID: "noEdgeIcon", Group: "desktop", Name: "Remove the Edge icon from the desktop",
		system:   `Remove-Item -LiteralPath 'C:\Users\Public\Desktop\Microsoft Edge.lnk' -ErrorAction 'SilentlyContinue' -Verbose;`,
		userOnce: `Remove-Item -LiteralPath "${env:USERPROFILE}\Desktop\Microsoft Edge.lnk" -ErrorAction 'SilentlyContinue' -Verbose;`},
	{ID: "noMouseAcceleration", Group: "desktop", Name: "Turn off enhanced pointer precision", defaultUser: `foreach( $name in 'MouseSpeed', 'MouseThreshold1', 'MouseThreshold2' ) {
  Set-ItemProperty -LiteralPath 'Registry::HKU\DefaultUser\Control Panel\Mouse' -Name $name -Type 'String' -Value 0 -Force;
}`},
	{ID: "noSounds", Group: "desktop", Name: "Turn off system sounds",
		system: dword(`HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Authentication\LogonUI\BootAnimation`, "DisableStartupSound", "1") + "\n" +
			dword(`HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\EditionOverrides`, "UserSetting_DisableStartupSound", "1"),
		userOnce: `Set-ItemProperty -LiteralPath 'Registry::HKCU\AppEvents\Schemes' -Name '(Default)' -Type 'String' -Value '.None';`,
		apply: func(b *builder) {
			b.defaultUser.run(b.file("TurnOffSystemSounds.ps1", data("TurnOffSystemSounds.ps1")))
		}},
	{ID: "noStickyKeys", Group: "desktop", Name: "Turn off the Sticky Keys shortcut",
		system:      `reg.exe add "HKU\.DEFAULT\Control Panel\Accessibility\StickyKeys" /v Flags /t REG_SZ /d 10 /f;`,
		defaultUser: `reg.exe add "HKU\DefaultUser\Control Panel\Accessibility\StickyKeys" /v Flags /t REG_SZ /d 10 /f;`},

	{ID: "leftTaskbar", Group: "taskbar", Name: "Align the taskbar to the left", Hint: "Windows 11.", defaultUser: dword(advanced, "TaskbarAl", "0")},
	{ID: "noWidgets", Group: "taskbar", Name: "Turn off widgets", system: dword(policies+`\Dsh`, "AllowNewsAndInterests", "0")},
	{ID: "noTaskView", Group: "taskbar", Name: "Hide the Task view button", defaultUser: dword(advanced, "ShowTaskViewButton", "0")},
	{ID: "endTask", Group: "taskbar", Name: "Show End task in the taskbar menu", Hint: "Windows 11.", defaultUser: dword(advanced+`\TaskbarDeveloperSettings`, "TaskbarEndTask", "1")},
	{ID: "allTrayIcons", Group: "taskbar", Name: "Always show all tray icons", apply: func(b *builder) {
		b.file("ShowAllTrayIcons.xml", data("ShowAllTrayIcons.xml"))
		b.defaultUser.add(data("ShowAllTrayIcons.ps1"))
	}},
	{ID: "noStartPins", Group: "taskbar", Name: "Remove all pinned apps from the Start menu", apply: func(b *builder) {
		b.system.run(b.file("SetStartPins.ps1", `$json = '{"pinnedList":[]}';`+"\n"+data("SetStartPins.ps1")))
		b.file(`C:\Users\Default\AppData\Local\Microsoft\Windows\Shell\LayoutModification.xml`, emptyTiles)
	}},
	{ID: "noBing", Group: "taskbar", Name: "No web results in the Start menu search", defaultUser: dword(`HKU\DefaultUser\Software\Policies\Microsoft\Windows\Explorer`, "DisableSearchBoxSuggestions", "1")},
	{ID: "noSuggestions", Group: "taskbar", Name: "No app suggestions, and no apps installed without asking",
		system: dword(policies+`\Windows\CloudContent`, "DisableWindowsConsumerFeatures", "1"),
		defaultUser: `foreach( $name in 'ContentDeliveryAllowed', 'FeatureManagementEnabled', 'OEMPreInstalledAppsEnabled', 'PreInstalledAppsEnabled',
  'PreInstalledAppsEverEnabled', 'SilentInstalledAppsEnabled', 'SoftLandingEnabled', 'SubscribedContentEnabled', 'SubscribedContent-310093Enabled',
  'SubscribedContent-338387Enabled', 'SubscribedContent-338388Enabled', 'SubscribedContent-338389Enabled', 'SubscribedContent-338393Enabled',
  'SubscribedContent-353694Enabled', 'SubscribedContent-353696Enabled', 'SubscribedContent-353698Enabled', 'SystemPaneSuggestionsEnabled' ) {
  reg.exe add "HKU\DefaultUser\Software\Microsoft\Windows\CurrentVersion\ContentDeliveryManager" /v $name /t REG_DWORD /d 0 /f;
}`},

	{ID: "remoteDesktop", Group: "system", Name: "Turn on Remote Desktop", system: `netsh.exe advfirewall firewall set rule group="@FirewallAPI.dll,-28752" new enable=Yes;
` + dword(`HKLM\SYSTEM\CurrentControlSet\Control\Terminal Server`, "fDenyTSConnections", "0")},
	{ID: "longPaths", Group: "system", Name: "Allow paths longer than 260 characters", system: dword(`HKLM\SYSTEM\CurrentControlSet\Control\FileSystem`, "LongPathsEnabled", "1")},
	{ID: "allowScripts", Group: "system", Name: "Allow PowerShell scripts", system: `Set-ExecutionPolicy -Scope 'LocalMachine' -ExecutionPolicy 'RemoteSigned' -Force;`},
	{ID: "noFastStartup", Group: "system", Name: "Turn off fast startup", Hint: "A shutdown then really shuts down. Useful when this server backs up the drive.",
		system: dword(`HKLM\SYSTEM\CurrentControlSet\Control\Session Manager\Power`, "HiberbootEnabled", "0")},
	{ID: "noRestorePoints", Group: "system", Name: "Turn off System Protection", firstLogon: `Disable-ComputerRestore -Drive 'C:\';`},
	{ID: "pauseUpdates", Group: "system", Name: "Keep Windows Update paused", Hint: "The computer gets no security updates.", apply: task("PauseWindowsUpdate", "PauseWindowsUpdate.xml")},
	{ID: "noUpdateRestart", Group: "system", Name: "Never restart by itself for updates",
		system: dword(policies+`\Windows\WindowsUpdate\AU`, "AUOptions", "4") + "\n" + dword(policies+`\Windows\WindowsUpdate\AU`, "NoAutoRebootWithLoggedOnUsers", "1"),
		apply:  task("MoveActiveHours", "MoveActiveHours.xml")},
	{ID: "noLastAccess", Group: "system", Name: "Don't record when files were last read", system: `fsutil.exe behavior set disableLastAccess 1;`},
	{ID: "noDeviceApps", Group: "system", Name: "Don't install apps that belong to devices", system: dword(`HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Device Metadata`, "PreventDeviceMetadataFromNetwork", "1") + "\n" +
		dword(`HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Device Installer`, "DisableCoInstallers", "1")},
	{ID: "noWpbt", Group: "system", Name: "Ignore programs that the firmware wants to install (WPBT)", system: dword(`HKLM\SYSTEM\CurrentControlSet\Control\Session Manager`, "DisableWpbtExecution", "1")},

	{ID: "noDeviceEncryption", Group: "security", Name: "Don't encrypt the drive automatically (BitLocker)", system: dword(`HKLM\SYSTEM\CurrentControlSet\Control\BitLocker`, "PreventDeviceEncryption", "1")},
	{ID: "noUac", Group: "security", Name: "Turn off User Account Control", Hint: "Lowers security.", system: dword(`HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System`, "EnableLUA", "0")},
	{ID: "noSmartAppControl", Group: "security", Name: "Turn off Smart App Control", Hint: "Lowers security. Older versions of Windows 11 can't turn it on again.", system: dword(`HKLM\SYSTEM\CurrentControlSet\Control\CI\Policy`, "VerifiedAndReputablePolicyState", "0")},
	{ID: "noSmartScreen", Group: "security", Name: "Turn off SmartScreen", Hint: "Lowers security.",
		system: `reg.exe add "HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Explorer" /v SmartScreenEnabled /t REG_SZ /d "Off" /f;
foreach( $name in 'ServiceEnabled', 'NotifyMalicious', 'NotifyPasswordReuse', 'NotifyUnsafeApp' ) {
  reg.exe add "HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\WTDS\Components" /v $name /t REG_DWORD /d 0 /f;
}
` + dword(policies+`\Windows Defender Security Center\Systray`, "HideSystray", "1"),
		defaultUser: `reg.exe add "HKU\DefaultUser\Software\Microsoft\Edge\SmartScreenEnabled" /ve /t REG_DWORD /d 0 /f;
reg.exe add "HKU\DefaultUser\Software\Microsoft\Edge\SmartScreenPuaEnabled" /ve /t REG_DWORD /d 0 /f;
` + dword(`HKU\DefaultUser\Software\Microsoft\Windows\CurrentVersion\AppHost`, "EnableWebContentEvaluation", "0")},
	{ID: "noCoreIsolation", Group: "security", Name: "Turn off core isolation", Hint: "Lowers security. Can make older computers faster.",
		system: dword(`HKLM\SYSTEM\CurrentControlSet\Control\DeviceGuard`, "EnableVirtualizationBasedSecurity", "0") + "\n" +
			dword(`HKLM\SYSTEM\CurrentControlSet\Control\DeviceGuard\Scenarios\HypervisorEnforcedCodeIntegrity`, "Enabled", "0")},
	{ID: "hardenDrive", Group: "security", Name: "Only administrators may write to C:\\", system: `icacls.exe C:\ /remove:g "*S-1-5-11";`},
	{ID: "auditProcesses", Group: "security", Name: "Record every started program in the event log",
		system: `auditpol.exe /set /subcategory:"{0CCE922B-69AE-11D9-BED3-505054503030}" /success:enable /failure:enable;
` + dword(`HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System\Audit`, "ProcessCreationIncludeCmdLine_Enabled", "1")},

	{ID: "edgeNoWelcome", Group: "edge", Name: "Skip Edge's welcome pages", system: dword(policies+`\Edge`, "HideFirstRunExperience", "1")},
	{ID: "edgeNoBoost", Group: "edge", Name: "Don't run Edge in the background", system: dword(policies+`\Edge\Recommended`, "BackgroundModeEnabled", "0") + "\n" + dword(policies+`\Edge\Recommended`, "StartupBoostEnabled", "0")},
	{ID: "edgeRemovable", Group: "edge", Name: "Allow Edge to be uninstalled", apply: func(b *builder) {
		b.system.run(b.file("MakeEdgeUninstallable.ps1", data("MakeEdgeUninstallable.ps1")))
	}},
}

const emptyTiles = `<LayoutModificationTemplate Version='1' xmlns='http://schemas.microsoft.com/Start/2014/LayoutModification'>
  <LayoutOptions StartTileGroupCellWidth='6' />
  <DefaultLayoutOverride>
    <StartLayoutCollection>
      <StartLayout GroupCellWidth='6' xmlns='http://schemas.microsoft.com/Start/2014/FullDefaultLayout' />
    </StartLayoutCollection>
  </DefaultLayoutOverride>
</LayoutModificationTemplate>`
