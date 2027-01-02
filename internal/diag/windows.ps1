# Prints the state of a Windows PC for finding faults. It changes nothing.
# Programs are listed without their arguments, because those can hold passwords.
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
# first or last says which lines the short version keeps, and how many
function Sec($Keep, $Lines, $Name, [scriptblock]$Body) {
  ''
  "@@ $Keep $Lines $Name"
  try {
    $x = (& $Body | Out-String -Width 180).Trim("`r", "`n")
    if ($x.Trim()) { $x } else { 'None' }
  } catch { "Could not be read: $($_.Exception.Message)" }
}
function MB($n) { [math]::Round($n / 1MB) }
function GB($n) { [math]::Round($n / 1GB, 1) }
function Reg($Path, $Name) { (Get-ItemProperty -Path $Path -Name $Name -ErrorAction SilentlyContinue).$Name }
# The first line of an event says enough.
function Events($Filter, $Max) {
  try { $l = @(Get-WinEvent -FilterHashtable $Filter -MaxEvents $Max -ErrorAction Stop) }
  catch { if ($_.FullyQualifiedErrorId -like 'NoMatchingEventsFound*') { return } else { throw } }
  [array]::Reverse($l)
  foreach ($e in $l) {
    $m = ("$($e.Message)" -replace '\s+', ' ').Trim()
    if ($m.Length -gt 300) { $m = $m.Substring(0, 300) + '...' }
    '{0:yyyy-MM-dd HH:mm:ss}  {1} {2}: {3}' -f $e.TimeCreated, $e.ProviderName, $e.Id, $m
  }
}
$week = (Get-Date).AddDays(-7)
$nt = 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion'

Sec first 20 'System' {
  $o = Get-CimInstance Win32_OperatingSystem; $c = Get-CimInstance Win32_ComputerSystem; $b = Get-CimInstance Win32_BIOS; $p = @(Get-CimInstance Win32_Processor)
  "System:       $($o.Caption) $(Reg $nt DisplayVersion), build $($o.BuildNumber).$(Reg $nt UBR), installed $('{0:yyyy-MM-dd}' -f $o.InstallDate)"
  "Machine:      $($c.Manufacturer) $($c.Model), BIOS $($b.SMBIOSBIOSVersion)"
  "Processor:    $("$($p[0].Name)".Trim()), $($c.NumberOfLogicalProcessors) threads"
  "Clock:        $(Get-Date -Format 'yyyy-MM-dd HH:mm:ss zzz')"
  "Started:      $('{0:yyyy-MM-dd HH:mm:ss}' -f $o.LastBootUpTime)"
  "Fast Startup: $(if ((Reg 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Power' HiberbootEnabled) -eq 1) { 'on' } else { 'off' })"
  "Secure Boot:  $(try { if (Confirm-SecureBootUEFI) { 'on' } else { 'off' } } catch { 'not available' })"
  "TPM:          $(try { $t = Get-Tpm; "present $($t.TpmPresent), ready $($t.TpmReady)" } catch { 'could not be read' })"
  $wait = @('HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Component Based Servicing\RebootPending', 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\WindowsUpdate\Auto Update\RebootRequired') | Where-Object { Test-Path $_ }
  "Restart needed for updates: $(if ($wait) { 'yes' } else { 'no' })"
}

Sec first 10 'Memory' {
  $o = Get-CimInstance Win32_OperatingSystem; $m = Get-CimInstance Win32_PerfFormattedData_PerfOS_Memory
  "Total:          $([math]::Round($o.TotalVisibleMemorySize / 1KB)) MB"
  "Available:      $($m.AvailableMBytes) MB"
  "Committed:      $(MB $m.CommittedBytes) MB of $(MB $m.CommitLimit) MB"
  "Kernel, paged:  $(MB $m.PoolPagedBytes) MB, not paged $(MB $m.PoolNonpagedBytes) MB"
  Get-CimInstance Win32_PageFileUsage | ForEach-Object { "Page file:      $($_.CurrentUsage) MB of $($_.AllocatedBaseSize) MB in use" }
}

Sec first 13 'Memory by program' {
  '      MB  Number  Program'
  Get-Process | Group-Object ProcessName | ForEach-Object { [pscustomobject]@{ N = $_.Name; C = $_.Count; S = ($_.Group | Measure-Object WorkingSet64 -Sum).Sum } } |
    Sort-Object S -Descending | Select-Object -First 25 | ForEach-Object { '{0,8:0}  {1,6}  {2}' -f ($_.S / 1MB), $_.C, $_.N }
}

Sec first 8 'Processor time by program' {
  ' Seconds  Program'
  Get-Process | Where-Object { $_.CPU } | Group-Object ProcessName | ForEach-Object { [pscustomobject]@{ N = $_.Name; S = ($_.Group | Measure-Object CPU -Sum).Sum } } |
    Sort-Object S -Descending | Select-Object -First 12 | ForEach-Object { '{0,8:0}  {1}' -f $_.S, $_.N }
}

Sec first 12 'Drives' {
  Get-PhysicalDisk | Sort-Object DeviceId | ForEach-Object { "Drive $($_.DeviceId): $($_.FriendlyName), $(GB $_.Size) GB, $($_.BusType) $($_.MediaType), $($_.HealthStatus)" }
  Get-Volume | Where-Object { $_.Size } | Sort-Object DriveLetter | ForEach-Object { "$(if ($_.DriveLetter) { "$($_.DriveLetter):" } else { 'no letter' }) $($_.FileSystem), $(GB $_.SizeRemaining) GB free of $(GB $_.Size) GB, $($_.HealthStatus)" }
}

Sec first 6 'BitLocker' {
  if (-not (Get-Command Get-BitLockerVolume -ErrorAction SilentlyContinue)) { 'Not part of this Windows'; return }
  Get-BitLockerVolume | ForEach-Object { "$($_.MountPoint) $($_.VolumeStatus), protection $($_.ProtectionStatus), $($_.EncryptionPercentage)% encrypted" }
}

Sec first 15 'Devices with a problem' {
  Get-CimInstance Win32_PnPEntity -Filter 'ConfigManagerErrorCode <> 0' | ForEach-Object { "$(if ($_.Name) { $_.Name } else { 'Unknown device' }): code $($_.ConfigManagerErrorCode), $(@($_.HardwareID)[0])" }
}

Sec first 8 'Graphics' {
  Get-CimInstance Win32_VideoController | ForEach-Object { "$($_.Name), driver $($_.DriverVersion), $($_.CurrentHorizontalResolution) x $($_.CurrentVerticalResolution), $($_.Status)" }
}

Sec first 20 'Network' {
  Get-NetAdapter | Sort-Object Name | ForEach-Object { "$($_.Name): $($_.InterfaceDescription), $($_.Status), $($_.LinkSpeed), driver $($_.DriverVersion), $($_.MacAddress)" }
  Get-NetIPConfiguration | ForEach-Object { "$($_.InterfaceAlias): address $(@($_.IPv4Address.IPAddress) -join ' '), gateway $(@($_.IPv4DefaultGateway.NextHop) -join ' '), DNS $(@(($_.DNSServer | Where-Object AddressFamily -eq 2).ServerAddresses) -join ' ')" }
}

Sec last 10 'Updates' {
  Get-HotFix | Sort-Object { if ($_.InstalledOn) { $_.InstalledOn } else { [datetime]0 } } | Select-Object -Last 12 | ForEach-Object { "$($_.HotFixID) $($_.Description), $('{0:yyyy-MM-dd}' -f $_.InstalledOn)" }
}

Sec last 10 'Updates that failed' {
  Events @{ LogName = 'System'; ProviderName = 'Microsoft-Windows-WindowsUpdateClient'; Id = 20; StartTime = (Get-Date).AddDays(-30) } 20
}

Sec last 10 'Crashes and sudden restarts' {
  Events @{ LogName = 'System'; Id = 41, 1001, 6008; StartTime = (Get-Date).AddDays(-30) } 20
  Get-ChildItem "$env:SystemRoot\Minidump", "$env:SystemRoot\MEMORY.DMP" -ErrorAction SilentlyContinue | ForEach-Object { "File $($_.Name), {0:yyyy-MM-dd HH:mm}" -f $_.LastWriteTime }
}

Sec last 8 'Programs that crashed or hung' {
  Events @{ LogName = 'Application'; ProviderName = 'Application Error', 'Application Hang'; StartTime = $week } 20
}

Sec last 15 'Errors of Windows in the last week' {
  Events @{ LogName = 'System'; Level = 1, 2; StartTime = $week } 50
}

Sec last 10 'Errors of programs in the last week' {
  Events @{ LogName = 'Application'; Level = 1, 2; StartTime = $week } 40
}

Sec first 10 'Services that should run' {
  Get-CimInstance Win32_Service -Filter "StartMode = 'Auto' AND State <> 'Running'" | Where-Object { $_.ExitCode -ne 0 } | ForEach-Object { "$($_.Name): $($_.State), exit code $($_.ExitCode)" }
}

Sec last 20 'Our agent' {
  $d = "$env:ProgramData\Orchestration Agent\agent.log"
  Get-Service | Where-Object DisplayName -eq 'Orchestration Agent' | ForEach-Object { "Service: $($_.Status)" }
  if (Test-Path $d) { Get-Content $d -Tail 80 -Encoding UTF8 } else { 'It has no log here' }
}
