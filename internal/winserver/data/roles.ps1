$o = $C.options
$domain = (Get-CimInstance Win32_ComputerSystem).PartOfDomain
if (IsDC) {
  # A new domain controller needs a while after its first start.
  $up = $false
  foreach ($i in 1..120) {
    try { if ("$((Get-ADRootDSE -Server localhost).isSynchronized)" -eq 'TRUE') { Get-ADDomain -Server localhost | Out-Null; $up = $true; break } } catch { }
    Start-Sleep 10
  }
  if (-not $up) { Report 'failed' 'Active Directory' 'It did not start within 20 minutes' }
}
# For the steps that need an administrator of the domain.
$boss = $null
if ($o.ad) {
  if ($o.ad.mode -eq 'forest') { if ($Secrets.admin) { $boss = Login "$($o.ad.netbios)\Administrator" 'admin' } }
  else { $boss = Login $o.ad.user 'join' }
}
# AsBoss runs a command with a real sign-in of the administrator, because
# the system account of this server has no rights in the domain.
function AsBoss($text) {
  if (-not $boss) { Invoke-Expression $text; return }
  $id = 'orch-' + [Guid]::NewGuid().ToString('N'); $out = "$env:SystemRoot\Temp\$id.txt"
  $code = "`$ErrorActionPreference = 'Stop'; try { $text; 'ok' | Set-Content '$out' } catch { `$_.Exception.Message | Set-Content '$out' }"
  $a = New-ScheduledTaskAction -Execute powershell.exe -Argument ('-NoProfile -NonInteractive -EncodedCommand ' + [Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes($code)))
  Register-ScheduledTask -TaskName $id -Action $a -User $boss.UserName -Password $boss.GetNetworkCredential().Password -RunLevel Highest | Out-Null
  try {
    Start-ScheduledTask $id
    foreach ($i in 1..120) { Start-Sleep 2; if ((Test-Path $out) -and (Get-ScheduledTask $id).State -ne 'Running') { break } }
    $r = if (Test-Path $out) { (Get-Content $out -Raw).Trim() } else { 'the command did not finish' }
    if ($r -ne 'ok') { throw $r }
  } finally { Unregister-ScheduledTask $id -Confirm:$false; Remove-Item $out -Force -ErrorAction SilentlyContinue }
}
function AllowRight($right, $sid) {
  $f = "$env:SystemRoot\Temp\orch-rights.inf"
  secedit.exe /export /areas USER_RIGHTS /cfg $f | Out-Null
  $t = Get-Content $f
  $line = $t | Where-Object { $_ -like "$right =*" } | Select-Object -First 1
  if (-not $line) { $line = "$right = *S-1-5-32-544" }
  if ($line -notlike "*$sid*") {
    "[Unicode]", "Unicode=yes", "[Version]", "signature=`"`$CHICAGO`$`"", "Revision=1", "[Privilege Rights]", "$line,$sid" | Set-Content $f -Encoding Unicode
    secedit.exe /configure /db "$env:SystemRoot\Temp\orch-rights.sdb" /cfg $f /areas USER_RIGHTS | Out-Null
    if ($LASTEXITCODE) { throw 'The right could not be set' }
  }
  Remove-Item $f, "$env:SystemRoot\Temp\orch-rights.sdb" -Force -ErrorAction SilentlyContinue
}
function People($text, $nobody) { # a list such as CORP\Office, CORP\anna
  $l = @("$text" -split '[,;]' | ForEach-Object { $_.Trim() } | Where-Object { $_ })
  if (-not $l -and $nobody) { $l = @((New-Object Security.Principal.SecurityIdentifier $nobody).Translate([Security.Principal.NTAccount]).Value) }
  ,$l
}

if ($o.ad -and $o.ad.mode -ne 'join' -and (IsDC) -or $o.dns) {
  $forward = @($o.dns.forwarders | Where-Object { $_ })
  if (-not $forward) { $forward = @($C.server) }
  Step 'DNS forwarders' { Set-DnsServerForwarder -IPAddress $forward -UseRootHint $false; $forward -join ', ' }
}
foreach ($z in @($o.dns.zones | Where-Object { $_ })) {
  Step "DNS zone $z" {
    if (Get-DnsServerZone -Name $z -ErrorAction SilentlyContinue) { return 'It was there already' }
    if (IsDC) { Add-DnsServerPrimaryZone -Name $z -ReplicationScope Domain } else { Add-DnsServerPrimaryZone -Name $z -ZoneFile "$z.dns" }
    'Created'
  }
}

if ($o.ca) {
  Step "Certificate authority $($o.ca.name)" {
    if (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Services\CertSvc\Configuration' -Name Active -ErrorAction SilentlyContinue) { return 'It was set up already' }
    $p = @{ CAType = 'StandaloneRootCA'; CACommonName = $o.ca.name; KeyLength = $o.ca.keyBits; HashAlgorithmName = 'SHA256'; ValidityPeriod = 'Years'; ValidityPeriodUnits = $o.ca.years
      CryptoProviderName = 'RSA#Microsoft Software Key Storage Provider'; Force = $true }
    if ($o.ca.enterprise) { $p.CAType = 'EnterpriseRootCA'; if ($boss) { $p.Credential = $boss } }
    $r = Install-AdcsCertificationAuthority @p
    if ($r.ErrorId) { throw $r.ErrorString }
    "Valid for $($o.ca.years) years"
  }
  if ($o.ca.web) { Step 'Certificate web pages' {
    $p = @{ Force = $true }
    if ($o.ca.enterprise -and $boss) { $p.Credential = $boss }
    $r = Install-AdcsWebEnrollment @p
    if ($r.ErrorId) { throw $r.ErrorString }
    'https://this-server/certsrv, once the website has a certificate'
  } }
}

# A policy of the network policy server: members of the group may connect with MS-CHAP v2.
function NpsPolicy($name, $sid) {
  netsh nps delete np name="$name" 2>&1 | Out-Null
  $r = netsh nps add np name="$name" state="enable" processingorder="1" policysource="0" conditionid="0x1fb5" conditiondata="$sid" profileid="0x100f" profiledata="TRUE" profileid="0x1009" profiledata="0x4" profileid="0x7" profiledata="0x1" profileid="0x6" profiledata="0x2"
  if ($LASTEXITCODE) { throw ($r -join ' ') }
  'Made'
}

if ($o.nps) {
  foreach ($r in @($o.nps.clients | Where-Object { $_ })) {
    Step "RADIUS client $($r.name)" {
      if (Get-NpsRadiusClient | Where-Object Name -eq $r.name) { Remove-NpsRadiusClient -Name $r.name }
      New-NpsRadiusClient -Name $r.name -Address $r.address -SharedSecret ([string]$Secrets."radius:$($r.name)") | Out-Null
      $r.address
    }
  }
  if ($o.nps.register) { Step 'Network policy server in the domain' {
    $sid = (Get-ADDomain).DomainSID.Value + '-553' # RAS and IAS Servers
    $me = Get-ADComputer $env:COMPUTERNAME
    $p = @{ Identity = $sid; Members = $me }
    if ($boss -and -not (IsDC)) { $p.Credential = $boss }
    Add-ADGroupMember @p
    'May read the accounts'
  } }
  if ($o.nps.group) { Step "Network policy for $($o.nps.group)" {
    $sid = (New-Object Security.Principal.NTAccount $o.nps.group).Translate([Security.Principal.SecurityIdentifier]).Value
    NpsPolicy "Orchestration: $($o.nps.group)" $sid
  } }
}

if ($o.dhcp) {
  $d = $o.dhcp; $nic = $null
  Step 'Adapter for DHCP' {
    $mac = $C.adapter.ToUpper().Replace(':', '-')
    $script:nic = Get-NetAdapter | Where-Object MacAddress -eq $mac | Select-Object -First 1
    if (-not $nic) { throw "The adapter $($C.adapter) was not found" }
    if ($nic.InterfaceIndex -eq (MainInterface)) { $script:nic = $null; throw 'This adapter is on the network of the orchestration server, which has its own DHCP' }
    $ip, $len = $d.address -split '/'
    if (-not (Get-NetIPAddress -IPAddress $ip -ErrorAction SilentlyContinue)) {
      Set-NetIPInterface -InterfaceIndex $nic.InterfaceIndex -AddressFamily IPv4 -Dhcp Disabled
      Get-NetIPAddress -InterfaceIndex $nic.InterfaceIndex -AddressFamily IPv4 -ErrorAction SilentlyContinue | Remove-NetIPAddress -Confirm:$false
      New-NetIPAddress -InterfaceIndex $nic.InterfaceIndex -IPAddress $ip -PrefixLength $len | Out-Null
      Start-Sleep 5
    }
    "$($nic.Name): $($d.address)"
  }
  if ($nic) {
    Step 'DHCP only on that adapter' {
      foreach ($b in Get-DhcpServerv4Binding) { Set-DhcpServerv4Binding -InterfaceAlias $b.InterfaceAlias -BindingState ($b.InterfaceAlias -eq $nic.Name) }
      $on = @(Get-DhcpServerv4Binding | Where-Object BindingState)
      if ($on.Count -ne 1 -or $on[0].InterfaceAlias -ne $nic.Name) { Stop-Service DHCPServer; Set-Service DHCPServer -StartupType Disabled; throw 'The adapters could not be set, so the DHCP service is off' }
      $nic.Name
    }
    Step "DHCP range $($d.name)" {
      $id = $C.dhcpNetwork
      if (-not (Get-DhcpServerv4Scope -ScopeId $id -ErrorAction SilentlyContinue)) {
        Add-DhcpServerv4Scope -Name $d.name -StartRange $d.start -EndRange $d.end -SubnetMask $C.dhcpMask -LeaseDuration ([TimeSpan]::FromHours($d.hours)) -State Active
      }
      $p = @{ ScopeId = $id; Force = $true }
      if ($d.router) { $p.Router = $d.router }
      if ($d.dns) { $p.DnsServer = $d.dns }
      if ($d.domain) { $p.DnsDomain = $d.domain }
      if ($p.Count -gt 2) { Set-DhcpServerv4OptionValue @p }
      "$($d.start) to $($d.end)"
    }
    Step 'DHCP groups' { netsh.exe dhcp add securitygroups | Out-Null; Restart-Service DHCPServer; 'Created' }
    if ($domain) { Step 'DHCP allowed by the domain' {
      $fqdn = "$env:COMPUTERNAME.$((Get-CimInstance Win32_ComputerSystem).Domain)"
      AsBoss "if (-not (Get-DhcpServerInDC | Where-Object DnsName -eq '$fqdn')) { Add-DhcpServerInDC -DnsName '$fqdn' -IPAddress $(($d.address -split '/')[0]) }"
      $fqdn
    } }
    Set-ItemProperty 'HKLM:\SOFTWARE\Microsoft\ServerManager\Roles\12' ConfigurationState 2 -ErrorAction SilentlyContinue
  }
}

if ($o.files) {
  foreach ($s in @($o.files.shares | Where-Object { $_ })) {
    Step "Share $($s.name)" {
      if (Get-SmbShare -Name $s.name -ErrorAction SilentlyContinue) { return 'It was there already, and was not changed' }
      New-Item -ItemType Directory -Force $s.path | Out-Null
      $change = People $s.change $(if (-not $s.read) { 'S-1-5-11' }); $read = People $s.read
      # Inherited rights would let every user in, whatever the lists say.
      icacls.exe $s.path /inheritance:r /grant '*S-1-5-18:(OI)(CI)F' '*S-1-5-32-544:(OI)(CI)F' | Out-Null
      foreach ($w in $change) { icacls.exe $s.path /grant "${w}:(OI)(CI)M" | Out-Null; if ($LASTEXITCODE) { throw "$w is not known" } }
      foreach ($w in $read) { icacls.exe $s.path /grant "${w}:(OI)(CI)RX" | Out-Null; if ($LASTEXITCODE) { throw "$w is not known" } }
      $p = @{ Name = $s.name; Path = $s.path; EncryptData = [bool]$s.encrypt; FolderEnumerationMode = 'AccessBased'
        FullAccess = (New-Object Security.Principal.SecurityIdentifier 'S-1-5-32-544').Translate([Security.Principal.NTAccount]).Value }
      if ($change) { $p.ChangeAccess = $change }
      if ($read) { $p.ReadAccess = $read }
      New-SmbShare @p | Out-Null
      $s.path
    }
  }
  if ($o.files.dedup) { Step 'Data deduplication' {
    $v = @($o.files.shares | ForEach-Object { $_.path.Substring(0, 2).ToUpper() } | Sort-Object -Unique | Where-Object { $_ -ne $env:SystemDrive })
    if (-not $v) { return 'Installed. Windows does not allow it on the drive that Windows is on, so turn it on for another drive later' }
    foreach ($x in $v) { Enable-DedupVolume -Volume $x -UsageType Default | Out-Null }
    $v -join ', '
  } }
}

if ($o.iis -and $o.iis.name) {
  Step "Website $($o.iis.name)" {
    Import-Module WebAdministration
    $w = $o.iis
    New-Item -ItemType Directory -Force $w.path | Out-Null
    icacls.exe $w.path /grant '*S-1-5-32-568:(OI)(CI)RX' | Out-Null # IIS_IUSRS
    if (-not (Get-ChildItem $w.path -Force)) { Set-Content "$($w.path)\index.html" "<!DOCTYPE html><title>$([Net.WebUtility]::HtmlEncode($w.name))</title><h1>$([Net.WebUtility]::HtmlEncode($w.name))</h1>" -Encoding UTF8 }
    if ($w.stopDefault -and (Test-Path 'IIS:\Sites\Default Web Site')) { Stop-Website 'Default Web Site'; Set-ItemProperty 'IIS:\Sites\Default Web Site' serverAutoStart $false }
    if (-not (Test-Path "IIS:\Sites\$($w.name)")) {
      New-WebAppPool $w.name | Out-Null
      New-Website -Name $w.name -PhysicalPath $w.path -Port $w.port -HostHeader $w.host -ApplicationPool $w.name | Out-Null
    }
    Start-Website $w.name
    if ($w.port -notin 80, 443 -and -not (Get-NetFirewallRule -Name "orch-web-$($w.port)" -ErrorAction SilentlyContinue)) {
      New-NetFirewallRule -Name "orch-web-$($w.port)" -DisplayName "Website $($w.name)" -Direction Inbound -Protocol TCP -LocalPort $w.port -Action Allow | Out-Null
    }
    "$($w.path), port $($w.port)"
  }
}

foreach ($x in @($o.print.printers | Where-Object { $_ })) {
  Step "Printer $($x.name)" {
    if (Get-Printer -Name $x.name -ErrorAction SilentlyContinue) { return 'It was there already' }
    if (-not (Test-NetConnection $x.address -Port 631 -InformationLevel Quiet)) { throw "No printer with IPP answers at $($x.address). Add it in Windows when it is on" }
    Add-Printer -Name $x.name -IppURL "http://$($x.address):631/ipp/print"
    Set-Printer -Name $x.name -Shared $true -ShareName $x.name
    'Shared'
  }
}

if ($o.hyperv) {
  if ($o.hyperv.path) { Step 'Folder for virtual machines' {
    $disks = Join-Path $o.hyperv.path 'Virtual Hard Disks'
    New-Item -ItemType Directory -Force $o.hyperv.path, $disks | Out-Null
    Set-VMHost -VirtualMachinePath $o.hyperv.path -VirtualHardDiskPath $disks
    $o.hyperv.path
  } }
  if ($o.hyperv.switch) { Step "Virtual switch $($o.hyperv.switch)" {
    if (Get-VMSwitch -Name $o.hyperv.switch -ErrorAction SilentlyContinue) { return 'It was there already' }
    $a = Get-NetAdapter -InterfaceIndex (MainInterface)
    New-VMSwitch -Name $o.hyperv.switch -NetAdapterName $a.Name -AllowManagementOS $true | Out-Null
    "On $($a.InterfaceDescription)"
  } }
}

if ($o.wsus) {
  $ready = $false
  Step 'WSUS database and folder' {
    New-Item -ItemType Directory -Force $o.wsus.path | Out-Null
    $t = & "$env:ProgramFiles\Update Services\Tools\wsusutil.exe" postinstall "CONTENT_DIR=$($o.wsus.path)" 2>&1 | Out-String
    if ($LASTEXITCODE) { throw $t }
    Set-ItemProperty 'HKLM:\SOFTWARE\Microsoft\ServerManager\Roles\25' ConfigurationState 2 -ErrorAction SilentlyContinue
    $script:ready = $true
    $o.wsus.path
  }
  if ($ready) { Step 'WSUS settings' {
    $w = Get-WsusServer
    $s = $w.GetConfiguration()
    $s.SyncFromMicrosoftUpdate = $true; $s.AllUpdateLanguagesEnabled = $false; $s.SetEnabledUpdateLanguages([string[]]$o.wsus.languages); $s.OobeInitialized = $true
    $s.Save()
    $p = $w.GetSubscription()
    if ($o.wsus.at) { $p.SynchronizeAutomatically = $true; $p.SynchronizeAutomaticallyTimeOfDay = ([DateTime]::Today + [TimeSpan]::Parse($o.wsus.at)).ToUniversalTime().TimeOfDay; $p.NumberOfSynchronizationsPerDay = 1; $p.Save() }
    $p.StartSynchronizationForCategoryOnly()
    'Loading the list of products. Choose products in the WSUS console'
  } }
}

if ($o.rds) {
  Step 'Remote Desktop' {
    $k = 'HKLM:\SYSTEM\CurrentControlSet\Control\Terminal Server'
    Set-ItemProperty $k fDenyTSConnections 0 -Type DWord
    Set-ItemProperty "$k\WinStations\RDP-Tcp" UserAuthentication 1 -Type DWord
    Enable-NetFirewallRule -Group '@FirewallAPI.dll,-28752'
    'On, with sign-in before the connection (NLA)'
  }
  Step 'Remote Desktop licenses' {
    $k = 'HKLM:\SOFTWARE\Policies\Microsoft\Windows NT\Terminal Services'
    New-Item $k -Force | Out-Null
    Set-ItemProperty $k LicensingMode $(if ($o.rds.mode -eq 'user') { 4 } else { 2 }) -Type DWord
    Set-ItemProperty $k LicenseServers $env:COMPUTERNAME -Type String
    "Per $($o.rds.mode). Without licenses it works for 120 days"
  }
  $who = People $o.rds.users
  if ($who) { Step 'People for Remote Desktop' {
    $g = (New-Object Security.Principal.SecurityIdentifier 'S-1-5-32-555').Translate([Security.Principal.NTAccount]).Value.Split('\')[-1]
    foreach ($w in $who) {
      if (IsDC) {
        $sid = (New-Object Security.Principal.NTAccount $w).Translate([Security.Principal.SecurityIdentifier]).Value
        Add-ADGroupMember 'S-1-5-32-555' -Members $sid
      } elseif (-not (Get-LocalGroupMember $g -ErrorAction SilentlyContinue | Where-Object Name -eq $w)) { Add-LocalGroupMember $g $w }
    }
    $who -join ', '
  } }
  # A domain controller lets only administrators sign in this way, unless it is told otherwise.
  if ((IsDC) -and $who) { Step 'Remote sign-in on this domain controller' { AllowRight 'SeRemoteInteractiveLogonRight' '*S-1-5-32-555'; 'Allowed for these people' } }
}
Finish
