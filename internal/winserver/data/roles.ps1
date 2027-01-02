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

if ($o.ad -and $o.ad.mode -notin 'join', 'present' -and (IsDC) -or $o.dns) {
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
    if (-not (IsDC)) { $script:Restart = $true } # a computer learns of its groups when it starts
    'May read the accounts'
  } }
}

if ($o.dhcp) {
  $d = $o.dhcp
  DHCPAdapter $C.adapter $d.address
  if ($nic) {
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
    AllowDHCP (($d.address -split '/')[0])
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
    OpenWebPort $w.port $w.name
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
    RemoteDesktopOn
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
# It reads its devices and the addresses of this server only when it starts.
if ($o.nps) { Step 'Network policy server restarted' { Restart-Service IAS -Force; "$((Get-Service IAS).Status)" } }
Finish
