# Puts the settings of a template on this server. What is there already stays as
# it is, except for single values. The lines of the template are in ORCH_DATA.
Remove-TypeData System.Array -ErrorAction SilentlyContinue
$T = @(Get-Content -LiteralPath $env:ORCH_DATA -Encoding UTF8 | Where-Object { $_ } | ForEach-Object { ConvertFrom-Json $_ })
function Items($kind) { @($T | Where-Object { $_ -and $_.kind -eq $kind }) }
$dc = IsDC

# Accounts are names such as .\anna or CORP\anna, or a SID that every Windows has.
function Sid($a) {
  if ($a -match '^S-1-') { return New-Object Security.Principal.SecurityIdentifier $a }
  if ($a -like '.\*') { $a = "$env:COMPUTERNAME\" + $a.Substring(2) }
  try { (New-Object Security.Principal.NTAccount $a).Translate([Security.Principal.SecurityIdentifier]) } catch { throw "the account $a is not known here" }
}
function Account($a) { (Sid $a).Translate([Security.Principal.NTAccount]).Value }
function NewPassword { # nobody knows it. An administrator sets another one
  $b = New-Object byte[] 24; [Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($b)
  ConvertTo-SecureString ([Convert]::ToBase64String($b) + 'aA1!') -AsPlainText -Force
}
# Many makes one line of a long list, and one for each failure.
function Many($what, $list, [scriptblock]$do) {
  if (-not $list) { return }
  $new = 0; $old = 0
  foreach ($i in $list) {
    try { if ((& $do $i | Select-Object -Last 1) -eq 'old') { $old++ } else { $new++ } } catch { Report 'failed' "$what $($i.name)" $_.Exception.Message }
  }
  if ($new + $old) { Report $(if ($new) { 'changed' } else { 'ok' }) $what "$new created, $old were there already" }
}
# What a step could not do, although the rest of it worked.
$script:lacks = @()
function Lacks { $l = $script:lacks; $script:lacks = @(); if ($l) { '. But ' + ($l -join '; ') } }

# ---- Windows ----

foreach ($i in Items 'setting') {
  $v = $i.data.value
  switch -Wildcard ($i.name) {
    'timezone' { Step 'Time zone' { Set-TimeZone -Id $v; $v } }
    'remote-desktop' { Step 'Remote Desktop' { if ($v -eq 'on') { RemoteDesktopOn; 'On, with sign-in before the connection (NLA)' } else { Set-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Terminal Server' fDenyTSConnections 1 -Type DWord; 'Off' } } }
    'firewall-*' { $p = $i.name.Substring(9); Step "Firewall, $p" { Set-NetFirewallProfile -Name $p -Enabled $(if ($v -eq 'off') { 'False' } else { 'True' }); $v } }
  }
}

# ---- Active Directory ----

$ad = @($T | Where-Object { $_ -and $_.kind -in 'domain-passwords', 'ou', 'ad-group', 'ad-user', 'gpo' })
if ($ad -and -not $dc) { Report 'skipped' 'Active Directory' 'This server is not a domain controller' }
elseif ($ad) {
  $s = @{ Server = 'localhost' }; $root = (Get-ADDomain @s).DistinguishedName
  function Full($rel) { if ($rel) { "$rel,$root" } else { $root } }
  function There($dn) { try { [bool](Get-ADObject -Identity $dn @s) } catch { $false } }
  function LdapText($n) { $r = ''; foreach ($c in $n.ToCharArray()) { $r += if ('\*()'.Contains($c)) { '\{0:x2}' -f [int]$c } else { $c } }; $r }
  function Sam($n) { Get-ADObject -LDAPFilter "(sAMAccountName=$(LdapText $n))" -Properties member @s | Select-Object -First 1 }
  function Text($v) { if ($v) { $v } else { $null } }
  Items 'domain-passwords' | ForEach-Object { $p = $_.data; Step 'Rules for passwords' {
    $m = @{ Identity = $root; MinPasswordLength = $p.length; PasswordHistoryCount = $p.history; MaxPasswordAge = [TimeSpan]::FromDays($p.maxDays); MinPasswordAge = [TimeSpan]::FromDays($p.minDays); ComplexityEnabled = $p.complex; LockoutThreshold = $p.lockout }
    if ($p.lockout) { $m.LockoutDuration = [TimeSpan]::FromMinutes($p.lockedMinutes); $m.LockoutObservationWindow = [TimeSpan]::FromMinutes($p.observeMinutes) }
    Set-ADDefaultDomainPasswordPolicy @m @s
    "At least $($p.length) characters"
  } }
  Many 'Organizational units' (Items 'ou') { param($i)
    if (There (Full $i.name)) { return 'old' }
    if ($i.name -notmatch '^OU=((?:\\.|[^,\\])+)(?:,(.*))?$') { throw 'its name can''t be read' }
    $n = $Matches[1] -replace '\\(.)', '$1'; $up = $Matches[2]
    New-ADOrganizationalUnit -Name $n -Path (Full $up) -Description (Text $i.data.description) -ProtectedFromAccidentalDeletion $i.data.protected @s
  }
  Many 'Groups of the domain' (Items 'ad-group') { param($i)
    if (Sam $i.name) { return 'old' }
    $d = $i.data
    New-ADGroup -Name $d.title -SamAccountName $i.name -Path (Full $d.path) -GroupScope $d.scope -GroupCategory $d.category -Description (Text $d.description) @s
  }
  Many 'Users of the domain' (Items 'ad-user') { param($i)
    if (Sam $i.name) { return 'old' }
    $d = $i.data; $p = @{ Name = $d.title; SamAccountName = $i.name; Path = (Full $d.path); Enabled = $false; AccountPassword = (NewPassword); PasswordNeverExpires = $d.neverExpires; Description = (Text $d.description) }
    if ($d.upn) { $p.UserPrincipalName = $d.upn }
    $a = @{}; $d.attributes.PSObject.Properties | ForEach-Object { $a[$_.Name] = $_.Value }
    if ($a.Count) { $p.OtherAttributes = $a }
    New-ADUser @p @s
  }
  if (Items 'ad-user') { Report 'changed' 'New users are turned off' 'Set a password for each of them in Active Directory, and turn them on' }
  Many 'Members of the groups' (Items 'ad-group' | Where-Object { @($_.data.members).Count }) { param($i)
    $g = Sam $i.name; $add = @(); $lost = @()
    foreach ($m in $i.data.members) { $x = Sam $m; if (-not $x) { $lost += $m } elseif ($g.member -notcontains $x.DistinguishedName) { $add += $x.DistinguishedName } }
    if ($add) { Set-ADObject $g.DistinguishedName -Add @{ member = $add } @s }
    if ($lost) { throw "These accounts are not known here: $($lost -join ', ')" }
    if (-not $add) { 'old' }
  }
  if (Items 'gpo') { Add-Type -AssemblyName System.IO.Compression.FileSystem }
  foreach ($i in Items 'gpo') { Step "Group policy $($i.name)" {
    $d = $i.data
    if (Get-GPO -Name $i.name @s -ErrorAction SilentlyContinue) { return 'It was there already, and was not changed' }
    $dir = Join-Path $env:ORCH_DIR ('job-' + [Guid]::NewGuid().ToString('N'))
    try {
      [IO.File]::WriteAllBytes("$dir.zip", [Convert]::FromBase64String($d.backup))
      [IO.Compression.ZipFile]::ExtractToDirectory("$dir.zip", $dir)
      $g = Import-GPO -BackupGpoName $i.name -Path $dir -TargetName $i.name -CreateIfNeeded @s
    } finally { Remove-Item $dir, "$dir.zip" -Recurse -Force -ErrorAction SilentlyContinue }
    if ($d.status -and "$($g.GpoStatus)" -ne $d.status) { $g.GpoStatus = $d.status }
    foreach ($l in $d.links) {
      try { New-GPLink -Guid $g.Id -Target (Full $l.target) -LinkEnabled $(if ($l.enabled) { 'Yes' } else { 'No' }) -Enforced $(if ($l.enforced) { 'Yes' } else { 'No' }) @s | Out-Null }
      catch { $script:lacks += "it could not be applied to $(Full $l.target): $($_.Exception.Message)" }
    }
    'Created' + (Lacks)
  } }
}

# ---- accounts on this server ----

function Short($t) { $t = "$t"; $t.Substring(0, [Math]::Min(48, $t.Length)) } # the most that the commands take

if ($dc) { if ((Items 'user') -or (Items 'group')) { Report 'skipped' 'Accounts on this server' 'A domain controller has only those of the domain' } }
else {
  foreach ($i in Items 'user') { Step "User $($i.name)" {
    if (Get-LocalUser -Name $i.name -ErrorAction SilentlyContinue) { return 'It was there already, and was not changed' }
    New-LocalUser -Name $i.name -FullName $i.data.fullName -Description (Short $i.data.description) -Password (NewPassword) -PasswordNeverExpires:$i.data.neverExpires -Disabled | Out-Null
    'Created, but turned off. Set a password, and turn it on'
  } }
  foreach ($i in Items 'group') {
    $n = if ($i.data.builtin) { (Account $i.name).Split('\')[-1] } else { $i.name }
    Step "Group $n" {
      $r = 'It was there already'
      if (-not (Get-LocalGroup -Name $n -ErrorAction SilentlyContinue)) { New-LocalGroup -Name $n -Description (Short $i.data.description) | Out-Null; $r = 'Created' }
      foreach ($m in $i.data.members) {
        try { Add-LocalGroupMember -Group $n -Member (Sid $m).Value; $r = 'Members added' }
        catch { if ($_.FullyQualifiedErrorId -notlike 'MemberExists*') { $script:lacks += $_.Exception.Message } }
      }
      $r + (Lacks)
    }
  }
}

# ---- shared folders ----

foreach ($i in Items 'share') { Step "Share $($i.name)" {
  $d = $i.data
  if (Get-SmbShare -Name $i.name -ErrorAction SilentlyContinue) { return 'It was there already, and was not changed' }
  if (-not (Test-Path -LiteralPath ([IO.Path]::GetPathRoot($d.path)))) { throw "This server has no drive $($d.path.Substring(0, 2))" }
  $note = 'Its folder was there already, and kept its rights'
  if (-not (Test-Path -LiteralPath $d.path)) {
    [IO.Directory]::CreateDirectory($d.path) | Out-Null
    $acl = Get-Acl -LiteralPath $d.path
    $acl.SetAccessRuleProtection(-not $d.inherit, $false)
    $acl.GetAccessRules($true, $false, [Security.Principal.SecurityIdentifier]) | ForEach-Object { $acl.RemoveAccessRuleSpecific($_) }
    foreach ($r in $d.rights) {
      try { $acl.AddAccessRule((New-Object Security.AccessControl.FileSystemAccessRule((Sid $r.account), $r.rights, $r.applies, $r.spread, $(if ($r.deny) { 'Deny' } else { 'Allow' })))) }
      catch { $script:lacks += $_.Exception.Message }
    }
    # Nobody could manage a folder without this.
    $managed = @($d.rights | Where-Object { -not $_.deny -and $_.account -in 'S-1-5-18', 'S-1-5-32-544' -and "$($_.rights)" -like '*FullControl*' })
    if (-not $d.inherit -and -not $managed) { foreach ($a in 'S-1-5-18', 'S-1-5-32-544') { $acl.AddAccessRule((New-Object Security.AccessControl.FileSystemAccessRule((Sid $a), 'FullControl', 'ContainerInherit, ObjectInherit', 'None', 'Allow'))) } }
    Set-Acl -LiteralPath $d.path $acl
    $note = 'Created, without files'
  }
  $p = @{ Name = $i.name; Path = $d.path; Description = $d.description; EncryptData = $d.encrypt; FolderEnumerationMode = $(if ($d.accessBased) { 'AccessBased' } else { 'Unrestricted' }) }
  if ($d.caching) { $p.CachingMode = $d.caching }
  $who = @{ Full = @(); Change = @(); Read = @(); No = @() }
  foreach ($a in $d.access) { try { $n = Account $a.account; $who[$(if ($a.deny) { 'No' } else { $a.right })] += $n } catch { $script:lacks += $_.Exception.Message } }
  foreach ($k in 'Full', 'Change', 'Read', 'No') { if ($who[$k]) { $p["${k}Access"] = $who[$k] } }
  if (-not ($who.Full + $who.Change + $who.Read)) { $p.FullAccess = Account 'S-1-5-32-544' } # otherwise Windows lets everybody read
  New-SmbShare @p | Out-Null
  $d.path + '. ' + $note + (Lacks)
} }

# ---- DNS ----

foreach ($i in Items 'dns-server') { Step 'DNS forwarders' {
  $f = @($i.data.forwarders)
  if ($f) { Set-DnsServerForwarder -IPAddress $f -UseRootHint $i.data.rootHints; $f -join ', ' } else { Get-DnsServerForwarder | Where-Object IPAddress | ForEach-Object { Remove-DnsServerForwarder -IPAddress $_.IPAddress -Force }; 'None' }
} }
foreach ($i in Items 'zone') { Step "DNS zone $($i.name)" {
  $d = $i.data; $z = $i.name; $r = 'It was there already'; $inAD = $d.ad -and $dc
  if (-not (Get-DnsServerZone -Name $z -ErrorAction SilentlyContinue)) {
    $r = 'Created'
    $where = if ($inAD) { @{ ReplicationScope = 'Domain' } } else { @{ ZoneFile = "$z.dns" } }
    switch ($d.type) {
      'Primary' { Add-DnsServerPrimaryZone -Name $z -DynamicUpdate $(if ($d.update -eq 'Secure' -and -not $inAD) { 'None' } elseif ($d.update) { $d.update } else { 'None' }) @where }
      'Secondary' { Add-DnsServerSecondaryZone -Name $z -MasterServers $d.masters -ZoneFile "$z.dns" }
      'Stub' { Add-DnsServerStubZone -Name $z -MasterServers $d.masters @where }
      'Forwarder' { if ($inAD) { Add-DnsServerConditionalForwarderZone -Name $z -MasterServers $d.masters -ReplicationScope Domain } else { Add-DnsServerConditionalForwarderZone -Name $z -MasterServers $d.masters } }
    }
  }
  if ($d.type -ne 'Primary') { return $r }
  $have = @{}; $n = 0
  foreach ($x in Get-DnsServerResourceRecord -ZoneName $z) {
    $v = $x.RecordData
    $t = switch ($x.RecordType) { 'A' { $v.IPv4Address.IPAddressToString } 'AAAA' { $v.IPv6Address.IPAddressToString } 'CNAME' { $v.HostNameAlias } 'PTR' { $v.PtrDomainName } 'NS' { $v.NameServer } 'MX' { "$($v.Preference) $($v.MailExchange)" } 'SRV' { "$($v.Priority) $($v.Weight) $($v.Port) $($v.DomainName)" } 'TXT' { $v.DescriptiveText } }
    $have["$($x.HostName)|$($x.RecordType)|$t"] = 1
  }
  foreach ($x in $d.records) {
    if ($have["$($x.name)|$($x.type)|$($x.data)"]) { continue }
    $p = @{ ZoneName = $z; Name = $x.name; TimeToLive = [TimeSpan]::FromSeconds($x.ttl) }; $w = $x.data -split ' '
    try {
      switch ($x.type) {
        'A' { Add-DnsServerResourceRecord @p -A -IPv4Address $x.data }
        'AAAA' { Add-DnsServerResourceRecord @p -AAAA -IPv6Address $x.data }
        'CNAME' { Add-DnsServerResourceRecord @p -CName -HostNameAlias $x.data }
        'PTR' { Add-DnsServerResourceRecord @p -Ptr -PtrDomainName $x.data }
        'NS' { Add-DnsServerResourceRecord @p -NS -NameServer $x.data }
        'TXT' { Add-DnsServerResourceRecord @p -Txt -DescriptiveText $x.data }
        'MX' { Add-DnsServerResourceRecord @p -MX -Preference $w[0] -MailExchange $w[1] }
        'SRV' { Add-DnsServerResourceRecord @p -Srv -Priority $w[0] -Weight $w[1] -Port $w[2] -DomainName $w[3] }
      }
      $n++
    } catch { $script:lacks += "$($x.name) ($($x.type)) was not added: $($_.Exception.Message)" }
  }
  "$r. $n entries added" + (Lacks)
} }

# ---- DHCP ----

function SetOptions($list, $where) {
  foreach ($x in $list) {
    try { Set-DhcpServerv4OptionValue -OptionId $x.id -Value @($x.value) -Force @where } catch { $script:lacks += "option $($x.id) was not set: $($_.Exception.Message)" }
  }
}
$dhcp = @($T | Where-Object { $_ -and $_.kind -in 'dhcp-option', 'dhcp-server', 'scope' })
if ($dhcp) {
  # First of all, so that it never answers on the network of the orchestration server.
  $nic = $null; $quiet = $true
  if ($C.adapter) { DHCPAdapter $C.adapter $C.dhcpAddress; if ($nic) { $quiet = $false } }
  if ($quiet) {
    Step 'DHCP hands out nothing yet' { ServeOnly ''; 'No adapter was set for it. Choose one in the DHCP console, under Bindings' }
  }
  foreach ($i in Items 'dhcp-option') { Step "DHCP option $($i.name)" {
    if (Get-DhcpServerv4OptionDefinition -OptionId $i.name -ErrorAction SilentlyContinue) { return 'It was there already' }
    $p = @{ OptionId = $i.name; Name = $i.data.label; Type = $i.data.type }
    if ($i.data.multi) { $p.MultiValued = $true }; if ($i.data.description) { $p.Description = $i.data.description }
    Add-DhcpServerv4OptionDefinition @p
    $i.data.label
  } }
  foreach ($i in Items 'dhcp-server') { if (@($i.data.options)) { Step 'DHCP options for all ranges' { SetOptions $i.data.options @{}; 'Set' + (Lacks) } } }
  foreach ($i in Items 'scope') { Step "DHCP range $($i.name)" {
    $d = $i.data; $at = @{ ScopeId = $i.name }
    if (Get-DhcpServerv4Scope @at -ErrorAction SilentlyContinue) { return 'It was there already, and was not changed' }
    $lease = if ($d.lease) { [TimeSpan]::FromSeconds($d.lease) } else { [TimeSpan]::MaxValue }
    $p = @{ Name = $d.label; StartRange = $d.start; EndRange = $d.end; SubnetMask = $d.mask; LeaseDuration = $lease; State = $(if ($d.active) { 'Active' } else { 'InActive' }) }
    if ($d.description) { $p.Description = $d.description }
    Add-DhcpServerv4Scope @p
    foreach ($x in $d.excluded) { try { Add-DhcpServerv4ExclusionRange @at -StartRange $x[0] -EndRange $x[1] } catch { $script:lacks += "$($x[0]) was not left out: $($_.Exception.Message)" } }
    SetOptions $d.options $at
    foreach ($x in $d.reserved) {
      try {
        $p = @{ IPAddress = $x.ip; ClientId = $x.client; Name = $x.name; Type = $x.type }
        if ($x.description) { $p.Description = $x.description }
        Add-DhcpServerv4Reservation @at @p
        SetOptions $x.options @{ ReservedIP = $x.ip }
      } catch { $script:lacks += "$($x.ip) was not reserved: $($_.Exception.Message)" }
    }
    if ($d.super) { Add-DhcpServerv4Superscope -SuperscopeName $d.super -ScopeId $i.name }
    "$($d.start) to $($d.end), $(@($d.reserved | Where-Object { $_ }).Count) reserved" + (Lacks)
  } }
  $own = if ($C.dhcpAddress) { ($C.dhcpAddress -split '/')[0] } else { @(Find-NetRoute -RemoteIPAddress $C.server | Where-Object IPAddress)[0].IPAddress }
  AllowDHCP $own
}

# ---- websites ----

if ((Items 'pool') -or (Items 'site')) { Import-Module WebAdministration }
foreach ($i in Items 'pool') { Step "Application pool $($i.name)" {
  $d = $i.data; $at = "IIS:\AppPools\$($i.name)"; $r = 'Set'
  if (-not (Test-Path $at)) { New-WebAppPool $i.name | Out-Null; $r = 'Created' }
  Set-ItemProperty $at managedRuntimeVersion $d.runtime
  Set-ItemProperty $at managedPipelineMode $d.pipeline
  Set-ItemProperty $at enable32BitAppOnWin64 $d.bits32
  Set-ItemProperty $at autoStart $d.autoStart
  if ($d.start) { Set-ItemProperty $at startMode $d.start }
  Set-ItemProperty $at processModel.idleTimeout ([TimeSpan]::FromMinutes($d.idleMinutes))
  if ($d.identity -eq 'SpecificUser') { $script:lacks += "it should run as $($d.user). Enter that account and its password in IIS" }
  elseif ($d.identity) { Set-ItemProperty $at processModel.identityType $d.identity }
  $r + (Lacks)
} }
foreach ($i in Items 'site') { Step "Website $($i.name)" {
  $d = $i.data; $n = $i.name; $at = "IIS:\Sites\$n"; $r = 'Set'
  foreach ($f in @($d.path) + @($d.apps | ForEach-Object folder) + @($d.folders | ForEach-Object folder) | Where-Object { $_ -and $_ -notlike '\\*' }) {
    if (Test-Path -LiteralPath $f) { continue }
    if (-not (Test-Path -LiteralPath ([IO.Path]::GetPathRoot($f)))) { throw "This server has no drive $($f.Substring(0, 2))" }
    [IO.Directory]::CreateDirectory($f) | Out-Null
    icacls.exe $f /grant '*S-1-5-32-568:(OI)(CI)RX' | Out-Null # IIS_IUSRS
  }
  foreach ($p in @($d.pool) + @($d.apps | ForEach-Object pool) | Where-Object { $_ } | Select-Object -Unique) { if (-not (Test-Path "IIS:\AppPools\$p")) { New-WebAppPool $p | Out-Null } }
  if (-not (Test-Path $at)) {
    $id = 1 + [int64](@(Get-ChildItem IIS:\Sites | ForEach-Object id) | Measure-Object -Maximum).Maximum
    New-Item $at -id $id -physicalPath $d.path -bindings @($d.bindings | ForEach-Object { @{ protocol = $_.protocol; bindingInformation = $_.info; sslFlags = $_.ssl } }) | Out-Null
    $r = 'Created, without files'
  } else {
    Set-ItemProperty $at physicalPath $d.path
    $have = @((Get-Item $at).bindings.Collection | ForEach-Object { "$($_.protocol) $($_.bindingInformation)" })
    foreach ($b in $d.bindings) { if ($have -notcontains "$($b.protocol) $($b.info)") { New-ItemProperty $at -Name bindings -Value @{ protocol = $b.protocol; bindingInformation = $b.info; sslFlags = $b.ssl } | Out-Null } }
  }
  if ($d.pool) { Set-ItemProperty $at applicationPool $d.pool }
  Set-ItemProperty $at serverAutoStart $d.autoStart
  foreach ($a in $d.apps) { if (-not (Get-WebApplication -Site $n -Name $a.path.TrimStart('/'))) { New-WebApplication -Site $n -Name $a.path.TrimStart('/') -PhysicalPath $a.folder -ApplicationPool $a.pool | Out-Null } }
  foreach ($v in $d.folders) {
    $app = @($d.apps | Where-Object { $v.path -like "$($_.path)/*" } | Sort-Object { $_.path.Length } -Descending)[0].path
    $p = @{ Site = $n; Name = $v.path.Substring("$app".Length).TrimStart('/') }; if ($app) { $p.Application = $app.TrimStart('/') }
    if (-not (Get-WebVirtualDirectory @p)) { New-WebVirtualDirectory @p -PhysicalPath $v.folder | Out-Null }
  }
  foreach ($k in @('anonymous', 'anonymousAuthentication'), @('windows', 'windowsAuthentication')) {
    if ($null -eq $d.($k[0])) { continue }
    $w = @{ Filter = "/system.webServer/security/authentication/$($k[1])"; Name = 'enabled'; PSPath = 'MACHINE/WEBROOT/APPHOST'; Location = $n }
    try { if ([bool](Get-WebConfigurationProperty @w).Value -ne $d.($k[0])) { Set-WebConfigurationProperty @w -Value $d.($k[0]) } } catch { $script:lacks += $_.Exception.Message }
  }
  foreach ($b in $d.bindings) {
    $port = @($b.info -split ':')[-2]
    if ($b.protocol -in 'http', 'https') { OpenWebPort ([int]$port) $n }
    if ($b.protocol -ne 'https') { continue }
    $c = if ($b.subject) { Get-ChildItem Cert:\LocalMachine\My | Where-Object { $_.Subject -eq $b.subject -and $_.HasPrivateKey -and $_.NotAfter -gt (Get-Date) } | Sort-Object NotAfter -Descending | Select-Object -First 1 }
    if (-not $c) { $script:lacks += "https needs a certificate. Choose one in IIS for $($b.info)"; continue }
    try { (Get-WebBinding -Name $n -Protocol https | Where-Object bindingInformation -eq $b.info).AddSslCertificate($c.Thumbprint, 'My') } catch { $script:lacks += "the certificate was not set: $($_.Exception.Message)" }
  }
  try { if ($d.autoStart) { Start-Website $n } else { Stop-Website $n } } catch { $script:lacks += "it does not start: $($_.Exception.Message)" }
  $r + (Lacks)
} }

# ---- tasks and firewall ----

foreach ($i in Items 'task') { Step "Task $($i.name)" {
  $cut = $i.name.LastIndexOf('\'); $path = $i.name.Substring(0, $cut + 1); $n = $i.name.Substring($cut + 1)
  if (Get-ScheduledTask -TaskName $n -TaskPath $path -ErrorAction SilentlyContinue) { return 'It was there already, and was not changed' }
  $x = [xml]$i.data.xml; $r = 'Created'
  foreach ($node in $x.SelectNodes("//*[local-name()='UserId' or local-name()='GroupId']")) { $node.InnerText = (Sid $node.InnerText).Value }
  $l = $x.SelectSingleNode("//*[local-name()='Principal']/*[local-name()='LogonType']")
  if ($l -and $l.InnerText -in 'Password', 'InteractiveTokenOrPassword') {
    $l.InnerText = 'InteractiveToken'
    $e = $x.SelectSingleNode("/*/*[local-name()='Settings']/*[local-name()='Enabled']")
    if (-not $e) {
      $set = $x.SelectSingleNode("/*/*[local-name()='Settings']"); $e = $x.CreateElement('Enabled', $x.DocumentElement.NamespaceURI)
      if ($set) { $set.AppendChild($e) | Out-Null } else { throw 'its settings are missing' }
    }
    $e.InnerText = 'false'
    $r = 'Created, but turned off. Enter the password of its account in the Task Scheduler, and turn it on'
  }
  Register-ScheduledTask -TaskName $n -TaskPath $path -Xml $x.OuterXml | Out-Null
  $r
} }

Many 'Firewall rules' (Items 'rule') { param($i)
  $d = $i.data
  if (Get-NetFirewallRule -Name $i.name -ErrorAction SilentlyContinue) { return 'old' }
  $p = @{ Name = $i.name; DisplayName = $d.label; Direction = $(if ($d.in) { 'Inbound' } else { 'Outbound' }); Action = $(if ($d.allow) { 'Allow' } else { 'Block' }); Enabled = $(if ($d.enabled) { 'True' } else { 'False' }) }
  if ($d.description) { $p.Description = $d.description }
  if ($d.profile) { $p.Profile = $d.profile -split ', ' }
  if ($d.protocol) { $p.Protocol = $d.protocol }
  if ($d.edge -and $d.in) { $p.EdgeTraversalPolicy = $d.edge }
  foreach ($k in ('LocalPort', 'localPorts'), ('RemotePort', 'remotePorts'), ('IcmpType', 'icmp'), ('LocalAddress', 'localAddresses'), ('RemoteAddress', 'remoteAddresses'), ('Program', 'program'), ('Service', 'service'), ('InterfaceType', 'interface')) {
    $v = @($d.($k[1]) | Where-Object { $_ -and $_ -ne 'Any' })
    if ($v) { $p[$k[0]] = $v }
  }
  if ($p.Program) { $p.Program = $p.Program[0] }; if ($p.Service) { $p.Service = $p.Service[0] }
  New-NetFirewallRule @p | Out-Null
}
Finish
