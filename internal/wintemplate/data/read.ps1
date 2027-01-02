# Reads the settings of this server and changes nothing. Each thing becomes a
# line of JSON in the file that ORCH_RESULT names.
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
$WarningPreference = 'SilentlyContinue'
Remove-TypeData System.Array -ErrorAction SilentlyContinue # Windows PowerShell may write arrays as objects otherwise
$out = New-Object IO.StreamWriter($env:ORCH_RESULT, $false, (New-Object Text.UTF8Encoding $false))
$script:n = 0

function Report($state, $name, $detail) { "[$state] $name | " + (("$detail" -replace '\s+', ' ').Trim()) }
function Line($kind, $name, $data) { $out.WriteLine((ConvertTo-Json ([ordered]@{ kind = $kind; name = "$name"; data = $data }) -Compress -Depth 10)) }
function Item($kind, $name, $data) { Line $kind $name $data; $script:n++ }
function Note($text) { Line 'note' $text $null }
# One part that can't be read doesn't stop the others.
function Part($name, [scriptblock]$do) {
  $script:n = 0
  try { & $do | Out-Null; Report 'ok' $name "$($script:n) found" }
  catch { Note "$name could not be read completely: $($_.Exception.Message)"; Report 'skipped' $name $_.Exception.Message }
}
function Has($command) { [bool](Get-Command $command -ErrorAction SilentlyContinue) }
function Strings($list) { , @($list | Where-Object { $null -ne $_ } | ForEach-Object { "$_" }) }

$cs = Get-CimInstance Win32_ComputerSystem
$dc = $cs.DomainRole -ge 4
$me = $env:COMPUTERNAME
$os = Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion'
$wmi = Get-CimInstance Win32_OperatingSystem
$netbios = if ($cs.PartOfDomain) { (Get-CimInstance Win32_NTDomain | Where-Object { $_.DnsForestName -and $_.DomainName } | Select-Object -First 1).DomainName }
$addresses = @(Get-NetIPAddress -AddressFamily IPv4 | Where-Object { $_.IPAddress -notlike '127.*' -and $_.IPAddress -notlike '169.254.*' } | ForEach-Object IPAddress)
$main = @(Find-NetRoute -RemoteIPAddress $Server -ErrorAction SilentlyContinue | Where-Object IPAddress)[0].IPAddress

# Accounts are written by name, because a SID means nothing on another server.
# Those that every Windows has keep their SID, because their names depend on the language.
$names = @{}
function Name($sid) {
  $sid = "$sid"
  if ($sid -notmatch '^S-1-') { # a name already
    try { $sid = (New-Object Security.Principal.NTAccount $sid).Translate([Security.Principal.SecurityIdentifier]).Value } catch { return $sid }
  }
  if ($names.ContainsKey($sid)) { return $names[$sid] }
  $r = if ($sid -match '^S-1-(1-0|3-\d+|5-\d{1,2}|5-32-\d+)$') { $sid } else {
    try {
      $n = (New-Object Security.Principal.SecurityIdentifier $sid).Translate([Security.Principal.NTAccount]).Value
      if (-not $dc -and $n -like "$me\*") { '.\' + $n.Substring($me.Length + 1) } else { $n }
    } catch { $null } # the account was deleted
  }
  $names[$sid] = $r
  $r
}

Line 'source' '' ([ordered]@{ host = $me; os = ($wmi.Caption -replace '^Microsoft ', ''); build = "$($os.CurrentBuild).$($os.UBR)"; domain = $(if ($cs.PartOfDomain) { $cs.Domain } else { '' }); netbios = "$netbios"; dc = $dc
  address = "$main"; addresses = (Strings $addresses); read = [DateTime]::UtcNow.ToString('yyyy-MM-ddTHH:mm:ssZ') })

# For the inventory. Another server does not get any of it.
Part 'Hardware' {
  function Hw($name, $maker, $model, $serial, $version, $date, $size, $detail) {
    $d = [ordered]@{}
    $v = @{ maker = $maker; model = $model; serial = $serial; version = $version; date = $date; size = $size; detail = $detail }
    # Makers leave texts such as "To be filled by O.E.M." where they have nothing to say.
    foreach ($k in 'maker', 'model', 'serial', 'version', 'date', 'size', 'detail') {
      $t = ("$($v[$k])" -replace '[\x00-\x1f\s]+', ' ').Trim()
      $d[$k] = if ($t -match '^(to be filled by.*|default string|system (serial number|manufacturer|product name|version)|not (specified|available|applicable)|none|unknown|0+|x+)$') { '' } else { $t.Substring(0, [Math]::Min(200, $t.Length)) }
    }
    Item 'hardware' $name $d
  }
  function Day($d) { if ($d) { ([DateTime]$d).ToString('yyyy-MM-dd') } }
  function Size($bytes) { if ([double]$bytes -ge 1TB) { '{0:0.##} TB' -f ($bytes / 1TB) } elseif ([double]$bytes -gt 0) { '{0:0.#} GB' -f ($bytes / 1GB) } }
  # One kind of part that Windows has nothing about doesn't stop the others.
  function Parts($class, $space = 'root/cimv2') { @(Get-CimInstance -Namespace $space -ClassName $class -ErrorAction SilentlyContinue) }

  $product = Parts Win32_ComputerSystemProduct | Select-Object -First 1
  Hw 'Computer' $cs.Manufacturer $cs.Model $product.IdentifyingNumber $product.Version '' (Size $cs.TotalPhysicalMemory) "UUID $($product.UUID)"
  Parts Win32_BaseBoard | Select-Object -First 1 | ForEach-Object { Hw 'Mainboard' $_.Manufacturer $_.Product $_.SerialNumber $_.Version '' '' '' }
  Parts Win32_BIOS | Select-Object -First 1 | ForEach-Object { Hw 'Firmware' $_.Manufacturer '' '' $_.SMBIOSBIOSVersion (Day $_.ReleaseDate) '' '' }
  $n = 0
  Parts Win32_Processor | ForEach-Object { $n++; Hw "Processor $n" $_.Manufacturer $_.Name '' '' '' '' "$($_.NumberOfCores) cores, $($_.NumberOfLogicalProcessors) threads, $($_.MaxClockSpeed) MHz" }
  $n = 0
  Parts Win32_PhysicalMemory | ForEach-Object { $n++; Hw "Memory $n" $_.Manufacturer $_.PartNumber $_.SerialNumber '' '' (Size $_.Capacity) "$($_.DeviceLocator)$(if ($_.Speed) { ", $($_.Speed) MT/s" })" }
  $n = 0
  Parts MSFT_PhysicalDisk 'root/Microsoft/Windows/Storage' | Sort-Object { [int]$_.DeviceId } | ForEach-Object {
    $n++
    $media = @{ 3 = 'HDD'; 4 = 'SSD'; 5 = 'SCM' }[[int]$_.MediaType]
    $bus = @{ 1 = 'SCSI'; 3 = 'ATA'; 7 = 'USB'; 8 = 'RAID'; 9 = 'iSCSI'; 10 = 'SAS'; 11 = 'SATA'; 15 = 'virtual'; 17 = 'NVMe' }[[int]$_.BusType]
    Hw "Drive $n" $_.Manufacturer $_.FriendlyName $_.SerialNumber $_.FirmwareVersion '' (Size $_.Size) (@($media, $bus | Where-Object { $_ }) -join ', ')
  }
  $n = 0
  Parts Win32_VideoController | Where-Object { $_.PNPDeviceID -notlike 'ROOT\*' } | ForEach-Object { $n++; Hw "Graphics card $n" $_.AdapterCompatibility $_.Name '' $_.DriverVersion (Day $_.DriverDate) '' '' }
  $n = 0
  Parts Win32_NetworkAdapter | Where-Object { $_.PhysicalAdapter -and $_.MACAddress } | ForEach-Object { $n++; Hw "Network card $n" $_.Manufacturer $_.Name '' '' '' '' "MAC address $($_.MACAddress)" }
  $n = 0
  Parts Win32_Tpm 'root/cimv2/Security/MicrosoftTpm' | ForEach-Object { $n++; Hw "TPM $n" $_.ManufacturerIdTxt '' '' $_.ManufacturerVersion '' '' "Specification $(("$($_.SpecVersion)" -split ',')[0])" }
}

$features = @{}
Part 'Roles and features' {
  Get-WindowsFeature | Where-Object Installed | ForEach-Object { $features[$_.Name] = $true; Item 'feature' $_.Name @{} }
}

Part 'Windows' {
  Item 'setting' 'timezone' @{ value = [TimeZoneInfo]::Local.Id }
  $rdp = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Terminal Server').fDenyTSConnections -eq 0
  Item 'setting' 'remote-desktop' @{ value = $(if ($rdp) { 'on' } else { 'off' }) }
  Get-NetFirewallProfile -PolicyStore PersistentStore | ForEach-Object { Item 'setting' "firewall-$($_.Name)" @{ value = $(if ("$($_.Enabled)" -eq 'False') { 'off' } else { 'on' }) } }
}

if (-not $dc) { Part 'Accounts on this server' {
  Get-LocalUser | Where-Object { [int64]($_.SID.Value -split '-')[-1] -ge 1000 } | ForEach-Object {
    Item 'user' $_.Name ([ordered]@{ fullName = "$($_.FullName)"; description = "$($_.Description)"; enabled = [bool]$_.Enabled; neverExpires = ($null -eq $_.PasswordExpires) })
  }
  foreach ($g in Get-LocalGroup) {
    $sid = $g.SID.Value; $builtin = $sid -like 'S-1-5-32-*'
    # Get-LocalGroupMember fails when one of the members was deleted.
    $members = @(([ADSI]"WinNT://./$($g.Name),group").Invoke('Members') | ForEach-Object { (New-Object Security.Principal.SecurityIdentifier([byte[]]$_.GetType().InvokeMember('objectSid', 'GetProperty', $null, $_, $null), 0)).Value })
    # What Windows itself puts into its groups is the same everywhere.
    if ($builtin) { $members = @($members | Where-Object { $_ -match '^S-1-5-21-' -and $_ -notmatch '-(500|501|503|512|513|514)$' }) }
    $members = @($members | ForEach-Object { Name $_ } | Where-Object { $_ })
    if (-not $builtin -or $members) {
      Item 'group' $(if ($builtin) { $sid } else { $g.Name }) ([ordered]@{ description = $(if ($builtin) { '' } else { "$($g.Description)" }); builtin = $builtin; members = (Strings $members) })
    }
  }
} }

if ($dc -and (Has Get-ADDomain)) { Part 'Active Directory' {
  $d = Get-ADDomain -Server localhost; $root = $d.DistinguishedName; $s = @{ Server = 'localhost' }
  function Rel($dn) { if ("$dn" -eq $root) { '' } else { "$dn".Substring(0, "$dn".Length - $root.Length - 1) } }
  function Parent($dn) { $p = (Rel $dn) -replace '^(?:\\.|[^,\\])+,?', ''; $p }
  $p = Get-ADDefaultDomainPasswordPolicy @s
  Item 'domain-passwords' 'rules' ([ordered]@{ length = $p.MinPasswordLength; history = $p.PasswordHistoryCount; maxDays = [int]$p.MaxPasswordAge.TotalDays; minDays = [int]$p.MinPasswordAge.TotalDays; complex = [bool]$p.ComplexityEnabled
    lockout = $p.LockoutThreshold; lockedMinutes = [int]$p.LockoutDuration.TotalMinutes; observeMinutes = [int]$p.LockoutObservationWindow.TotalMinutes })
  # Parents come before what is in them.
  Get-ADOrganizationalUnit -Filter * -Properties Description, ProtectedFromAccidentalDeletion, isCriticalSystemObject @s | Where-Object { -not $_.isCriticalSystemObject } | Sort-Object { ([regex]::Matches($_.DistinguishedName, '(?<!\\),')).Count }, DistinguishedName | ForEach-Object {
    Item 'ou' (Rel $_.DistinguishedName) ([ordered]@{ description = "$($_.Description)"; protected = [bool]$_.ProtectedFromAccidentalDeletion })
  }
  $own = { [int64]($_.SID.Value -split '-')[-1] -ge 1000 -and -not $_.isCriticalSystemObject -and $_.SID.Value -notlike 'S-1-5-32-*' }
  $users = @(Get-ADUser -Filter * -ResultSetSize 5001 -Properties isCriticalSystemObject, Description, PasswordNeverExpires, givenName, sn, displayName, mail, telephoneNumber, title, department, company, physicalDeliveryOfficeName, homeDirectory, homeDrive, scriptPath, profilePath @s | Where-Object $own)
  $sam = @{}
  $users | ForEach-Object { $sam[$_.DistinguishedName] = $_.SamAccountName }
  $groups = @(Get-ADGroup -Filter * -Properties isCriticalSystemObject, Description, member @s)
  $groups | ForEach-Object { $sam[$_.DistinguishedName] = $_.SamAccountName }
  foreach ($g in $groups | Where-Object $own) {
    if ($g.SamAccountName -in 'DnsAdmins', 'DnsUpdateProxy') { continue }
    $lost = @($g.member | Where-Object { -not $sam[$_] })
    if ($lost) { Note "The group $($g.SamAccountName) has $($lost.Count) members that are not in the template, such as computers or accounts of other domains." }
    Item 'ad-group' $g.SamAccountName ([ordered]@{ title = $g.Name; path = (Parent $g.DistinguishedName); scope = "$($g.GroupScope)"; category = "$($g.GroupCategory)"; description = "$($g.Description)"; members = (Strings ($g.member | ForEach-Object { $sam[$_] })) })
  }
  foreach ($g in $groups | Where-Object { $_.SID.Value -match '-(512|518|519|520)$' -or $_.SID.Value -like 'S-1-5-32-*' }) {
    $more = @($g.member | ForEach-Object { $sam[$_] } | Where-Object { $_ -and $_ -in $users.SamAccountName })
    if ($more) { Note "Members of the group $($g.Name) are not put into it again on a new server: $($more -join ', ')." }
  }
  if ($users.Count -gt 5000) { Note 'There are more than 5000 users, so they are not in the template.' }
  if (@(Get-ADFineGrainedPasswordPolicy -Filter * -Server localhost)) { Note 'Rules for passwords that are only for some people (fine-grained) are not in the template.' }
  if (@(Get-ADReplicationSubnet -Filter * -Server localhost) -or @(Get-ADReplicationSite -Filter * -Server localhost).Count -gt 1) { Note 'The sites and subnets of Active Directory are not in the template.' }
  if (@(Get-ADTrust -Filter * -Server localhost)) { Note 'The trust with other domains is not in the template.' }
  else { foreach ($u in $users) {
    $a = [ordered]@{}
    foreach ($f in 'givenName', 'sn', 'displayName', 'mail', 'telephoneNumber', 'title', 'department', 'company', 'physicalDeliveryOfficeName', 'homeDirectory', 'homeDrive', 'scriptPath', 'profilePath') { if ($u.$f) { $a[$f] = "$($u.$f)" } }
    Item 'ad-user' $u.SamAccountName ([ordered]@{ title = $u.Name; path = (Parent $u.DistinguishedName); upn = "$($u.UserPrincipalName)"; enabled = [bool]$u.Enabled; neverExpires = [bool]$u.PasswordNeverExpires; attributes = $a; description = "$($u.Description)" })
  } }
}
Part 'Group policies' {
  if (-not (Has Get-GPO)) { return }
  Add-Type -AssemblyName System.IO.Compression.FileSystem
  $d = Get-ADDomain -Server localhost; $root = $d.DistinguishedName; $links = @{}
  foreach ($t in @($root) + @(Get-ADOrganizationalUnit -Filter * -Server localhost | ForEach-Object DistinguishedName)) {
    foreach ($l in (Get-GPInheritance -Target $t -Server localhost).GpoLinks) {
      $links["$($l.GpoId)"] += @([ordered]@{ target = $(if ($t -eq $root) { '' } else { $t.Substring(0, $t.Length - $root.Length - 1) }); enabled = [bool]$l.Enabled; enforced = [bool]$l.Enforced })
    }
  }
  foreach ($g in Get-GPO -All -Server localhost) {
    if ("$($g.Id)" -in '31b2f340-016d-11d2-945f-00c04fb984f9', '6ac1786c-016f-11d2-945f-00c04fb984f9') {
      if ($g.Computer.DSVersion -gt 3 -or $g.User.DSVersion -gt 0) { Note "The policy $($g.DisplayName) was changed by hand. Only the rules for passwords of the domain are in the template." }
      continue
    }
    $dir = Join-Path $env:ORCH_DIR ('job-' + [Guid]::NewGuid().ToString('N')); $zip = "$dir.zip"
    try {
      New-Item -ItemType Directory $dir | Out-Null
      Backup-GPO -Guid $g.Id -Path $dir -Server localhost | Out-Null
      # Old versions of Windows saved passwords in these files, and everybody can read them.
      if (Get-ChildItem $dir -Recurse -Filter *.xml | Select-String -Pattern 'cpassword="[^"]+"' -List) { Note "The group policy $($g.DisplayName) contains a saved password, so it is not in the template."; continue }
      [xml]$x = Get-GPOReport -Guid $g.Id -ReportType Xml -Server localhost
      $text = ($x.GPO.Computer.ExtensionData | ForEach-Object OuterXml) + '|' + ($x.GPO.User.ExtensionData | ForEach-Object OuterXml)
      $hash = [BitConverter]::ToString([Security.Cryptography.SHA256]::Create().ComputeHash([Text.Encoding]::UTF8.GetBytes($text))).Replace('-', '').ToLower()
      [IO.Compression.ZipFile]::CreateFromDirectory($dir, $zip)
      if ((Get-Item $zip).Length -gt 2MB) { Note "The group policy $($g.DisplayName) is too large for the template."; continue }
      if ($g.WmiFilter) { Note "The group policy $($g.DisplayName) has a WMI filter, which is not in the template." }
      Item 'gpo' $g.DisplayName ([ordered]@{ backup = [Convert]::ToBase64String([IO.File]::ReadAllBytes($zip)); hash = $hash; status = "$($g.GpoStatus)"; links = @($links["$($g.Id)"] | Where-Object { $_ }) })
    } finally { Remove-Item $dir, $zip -Recurse -Force -ErrorAction SilentlyContinue }
  }
  if (Get-ChildItem "$env:SystemRoot\SYSVOL\domain\scripts" -ErrorAction SilentlyContinue) { Note 'The files in the NETLOGON folder, such as sign-in scripts, are not in the template.' }
} }

Part 'Shared folders' {
  foreach ($s in Get-SmbShare | Where-Object { -not $_.Special -and "$($_.ShareType)" -eq 'FileSystemDirectory' -and $_.Name -notin 'NETLOGON', 'SYSVOL', 'print$' -and $_.ScopeName -eq '*' }) {
    $access = @(Get-SmbShareAccess -Name $s.Name | ForEach-Object {
      $n = Name $_.AccountName
      if ($n) { [ordered]@{ account = $n; right = "$($_.AccessRight)"; deny = ("$($_.AccessControlType)" -eq 'Deny') } } })
    $rights = @(); $inherit = $true
    if (Test-Path -LiteralPath $s.Path) {
      $acl = Get-Acl -LiteralPath $s.Path; $inherit = -not $acl.AreAccessRulesProtected
      $rights = @($acl.GetAccessRules($true, $false, [Security.Principal.SecurityIdentifier]) | ForEach-Object {
        $n = Name $_.IdentityReference.Value
        if ($n) { [ordered]@{ account = $n; rights = "$($_.FileSystemRights)"; applies = "$($_.InheritanceFlags)"; spread = "$($_.PropagationFlags)"; deny = ("$($_.AccessControlType)" -eq 'Deny') } } })
    } else { Note "The folder $($s.Path) of the share $($s.Name) does not exist." }
    Item 'share' $s.Name ([ordered]@{ path = $s.Path; description = "$($s.Description)"; access = $access; encrypt = [bool]$s.EncryptData; accessBased = ("$($s.FolderEnumerationMode)" -eq 'AccessBased'); caching = "$($s.CachingMode)"; inherit = $inherit; rights = $rights })
  }
  if ($script:n) { Note 'Only the folders of the shares themselves are in the template, with their rights. Files and the folders in them are not.' }
  if ((Has Get-FsrmQuota) -and @(Get-FsrmQuota -ErrorAction SilentlyContinue)) { Note 'Quotas of the File Server Resource Manager are not in the template.' }
}

if ($features['DNS'] -and (Has Get-DnsServerZone)) { Part 'DNS' {
  $f = Get-DnsServerForwarder
  Item 'dns-server' 'forwarders' ([ordered]@{ forwarders = (Strings ($f.IPAddress | ForEach-Object IPAddressToString)); rootHints = [bool]$f.UseRootHint })
  foreach ($z in Get-DnsServerZone | Where-Object { -not $_.IsAutoCreated -and $_.ZoneName -ne 'TrustAnchors' }) {
    if ($dc -and $z.ZoneName -eq "_msdcs.$($cs.Domain)") { continue } # Active Directory makes it
    $home1 = $dc -and $z.ZoneName -eq $cs.Domain; $records = @(); $odd = @{}
    if ("$($z.ZoneType)" -eq 'Primary') { foreach ($r in Get-DnsServerResourceRecord -ZoneName $z.ZoneName) {
      if ($r.Timestamp -or $r.RecordType -eq 'SOA' -or ($r.RecordType -eq 'NS' -and $r.HostName -eq '@')) { continue } # a client registered it, or each server has its own
      # Domain controllers enter these themselves.
      if ($home1 -and ($r.HostName -in '@', 'DomainDnsZones', 'ForestDnsZones', '_msdcs', $me -or $r.HostName -match '(^|\.)_(tcp|udp|sites|msdcs)($|\.)|\.(Domain|Forest)DnsZones$')) { continue }
      $d = $r.RecordData
      $v = switch ($r.RecordType) {
        'A' { $d.IPv4Address.IPAddressToString } 'AAAA' { $d.IPv6Address.IPAddressToString } 'CNAME' { $d.HostNameAlias } 'PTR' { $d.PtrDomainName } 'NS' { $d.NameServer }
        'MX' { "$($d.Preference) $($d.MailExchange)" } 'SRV' { "$($d.Priority) $($d.Weight) $($d.Port) $($d.DomainName)" } 'TXT' { $d.DescriptiveText }
      }
      if (-not $v) { $odd[$r.RecordType] = 1; continue }
      $records += [ordered]@{ name = $r.HostName; type = $r.RecordType; data = "$v"; ttl = [int]$r.TimeToLive.TotalSeconds }
    } }
    if ($odd.Count) { Note "The zone $($z.ZoneName) has entries of a kind that is not in the template: $(@($odd.Keys) -join ', ')." }
    Item 'zone' $z.ZoneName ([ordered]@{ type = "$($z.ZoneType)"; ad = [bool]$z.IsDsIntegrated; update = "$($z.DynamicUpdate)"; masters = (Strings ($z.MasterServers | ForEach-Object IPAddressToString)); records = $records })
  }
} }

if ($features['DHCP'] -and (Has Get-DhcpServerv4Scope)) { Part 'DHCP' {
  $std = @(1..76) + 81, 82, 119, 121, 249, 252
  function Options($l) { , @($l | Where-Object { $_ -and -not $_.VendorClass -and -not $_.UserClass -and -not $_.PolicyName } | ForEach-Object { [ordered]@{ id = [int]$_.OptionId; value = (Strings $_.Value) } }) }
  Get-DhcpServerv4OptionDefinition | Where-Object { -not $_.VendorClass -and $_.OptionId -notin $std } | ForEach-Object {
    Item 'dhcp-option' $_.OptionId ([ordered]@{ label = $_.Name; type = "$($_.Type)"; multi = [bool]$_.MultiValued; description = "$($_.Description)" })
  }
  Item 'dhcp-server' 'options' @{ options = (Options (Get-DhcpServerv4OptionValue -ErrorAction SilentlyContinue)) }
  $super = @{}
  Get-DhcpServerv4Superscope | Where-Object SuperscopeName | ForEach-Object { foreach ($i in $_.ScopeId) { $super["$i"] = $_.SuperscopeName } }
  foreach ($s in Get-DhcpServerv4Scope) {
    $id = "$($s.ScopeId)"
    # The ReservedIP of Get-DhcpServerv4OptionValue needs the same scope, so it is asked for each one.
    Item 'scope' $id ([ordered]@{ label = $s.Name; description = "$($s.Description)"; mask = "$($s.SubnetMask)"; start = "$($s.StartRange)"; end = "$($s.EndRange)"
      lease = $(if ($s.LeaseDuration.TotalDays -gt 9999) { 0 } else { [int64]$s.LeaseDuration.TotalSeconds }); active = ("$($s.State)" -eq 'Active'); super = "$($super[$id])"
      options = (Options (Get-DhcpServerv4OptionValue -ScopeId $id -ErrorAction SilentlyContinue))
      excluded = @(Get-DhcpServerv4ExclusionRange -ScopeId $id | ForEach-Object { , @("$($_.StartRange)", "$($_.EndRange)") })
      reserved = @(Get-DhcpServerv4Reservation -ScopeId $id | ForEach-Object { [ordered]@{ ip = "$($_.IPAddress)"; client = $_.ClientId; name = "$($_.Name)"; description = "$($_.Description)"; type = "$($_.Type)"
        options = (Options (Get-DhcpServerv4OptionValue -ReservedIP $_.IPAddress -ErrorAction SilentlyContinue)) } }) })
  }
  if (@(Get-DhcpServerv6Scope -ErrorAction SilentlyContinue)) { Note 'DHCP ranges for IPv6 are not in the template.' }
  if (@(Get-DhcpServerv4Policy -ErrorAction SilentlyContinue) -or @(Get-DhcpServerv4Scope | ForEach-Object { Get-DhcpServerv4Policy -ScopeId $_.ScopeId -ErrorAction SilentlyContinue })) { Note 'DHCP policies are not in the template.' }
  if (@(Get-DhcpServerv4Filter -ErrorAction SilentlyContinue)) { Note 'The DHCP lists of allowed and refused MAC addresses are not in the template.' }
  if (@(Get-DhcpServerv4Failover -ErrorAction SilentlyContinue)) { Note 'The DHCP failover with another server is not in the template.' }
} }

if ($features['Web-WebServer']) { Part 'Websites' {
  Import-Module WebAdministration
  foreach ($p in Get-ChildItem IIS:\AppPools) {
    Item 'pool' $p.Name ([ordered]@{ runtime = "$($p.managedRuntimeVersion)"; pipeline = "$($p.managedPipelineMode)"; identity = "$($p.processModel.identityType)"; user = $(if ("$($p.processModel.identityType)" -eq 'SpecificUser') { "$(Name $p.processModel.userName)" } else { '' })
      bits32 = [bool]$p.enable32BitAppOnWin64; start = "$($p.startMode)"; idleMinutes = [int]$p.processModel.idleTimeout.TotalMinutes; autoStart = [bool]$p.autoStart })
  }
  function Folder($p) { [Environment]::ExpandEnvironmentVariables("$p") }
  $auth = '/system.webServer/security/authentication/'
  foreach ($w in Get-ChildItem IIS:\Sites) {
    $x = Get-Item "IIS:\Sites\$($w.Name)"
    $apps = @(); $dirs = @()
    foreach ($a in Get-WebConfiguration "/system.applicationHost/sites/site[@name='$($w.Name)']/application") {
      $root = @($a.Collection | Where-Object path -eq '/')[0]
      if ($a.path -ne '/') { $apps += [ordered]@{ path = $a.path; folder = (Folder $root.physicalPath); pool = $a.applicationPool } }
      foreach ($v in $a.Collection | Where-Object path -ne '/') { $dirs += [ordered]@{ path = $a.path.TrimEnd('/') + $v.path; folder = (Folder $v.physicalPath); pool = '' } }
    }
    $signin = @{}
    foreach ($k in 'anonymousAuthentication', 'windowsAuthentication') { $signin[$k] = try { [bool](Get-WebConfigurationProperty -Filter "$auth$k" -Name enabled -PSPath 'MACHINE/WEBROOT/APPHOST' -Location $w.Name).Value } catch { $null } }
    Item 'site' $w.Name ([ordered]@{ path = (Folder $x.physicalPath); pool = $x.applicationPool; autoStart = [bool]$x.serverAutoStart
      bindings = @($x.bindings.Collection | ForEach-Object { [ordered]@{ protocol = $_.protocol; info = $_.bindingInformation; ssl = [int]$_.sslFlags; subject = $(if ($_.certificateHash) { $h = $_.certificateHash; "$((Get-ChildItem Cert:\LocalMachine -Recurse | Where-Object Thumbprint -eq $h | Select-Object -First 1).Subject)" } else { '' }) } })
      apps = $apps; folders = $dirs; anonymous = $signin.anonymousAuthentication; windows = $signin.windowsAuthentication })
  }
  Note 'The files of the websites are not in the template, and neither are settings of IIS other than the ones listed.'
} }

Part 'Scheduled tasks' {
  $skip = '^(MicrosoftEdge|User_Feed|OneDrive|GoogleUpdate|CreateExplorerShell|Optimize Start Menu|orch-)'
  foreach ($t in Get-ScheduledTask | Where-Object { $_.TaskPath -notlike '\Microsoft\*' -and $_.TaskName -notmatch $skip }) {
    $x = [xml](Export-ScheduledTask -TaskName $t.TaskName -TaskPath $t.TaskPath)
    foreach ($node in $x.SelectNodes("//*[local-name()='UserId' or local-name()='GroupId']")) { $n = Name $node.InnerText; if ($n) { $node.InnerText = $n } }
    Item 'task' ($t.TaskPath + $t.TaskName) @{ xml = $x.OuterXml }
  }
  if ($script:n) { Note 'Programs and scripts that the scheduled tasks run are not in the template.' }
}

Part 'Firewall rules' {
  # Asking for the details of each rule takes very long, so they are all read at once.
  $own = @(Get-NetFirewallRule -PolicyStore PersistentStore | Where-Object { -not $_.Group -and -not $_.Owner -and $_.Name -notlike 'orch-*' })
  if (-not $own) { return }
  $of = @{}
  foreach ($k in 'Port', 'Address', 'Application', 'Service', 'InterfaceType') { $h = @{}; & "Get-NetFirewall${k}Filter" -PolicyStore PersistentStore | ForEach-Object { $h[$_.InstanceID] = $_ }; $of[$k] = $h }
  foreach ($r in $own) {
    $p = $of.Port[$r.InstanceID]; $a = $of.Address[$r.InstanceID]
    Item 'rule' $r.Name ([ordered]@{ label = $r.DisplayName; description = "$($r.Description)"; in = ("$($r.Direction)" -eq 'Inbound'); allow = ("$($r.Action)" -eq 'Allow'); enabled = ("$($r.Enabled)" -eq 'True'); profile = "$($r.Profile)"
      protocol = "$($p.Protocol)"; localPorts = (Strings $p.LocalPort); remotePorts = (Strings $p.RemotePort); icmp = (Strings $p.IcmpType); localAddresses = (Strings $a.LocalAddress); remoteAddresses = (Strings $a.RemoteAddress)
      program = "$($of.Application[$r.InstanceID].Program)"; service = "$($of.Service[$r.InstanceID].Service)"; interface = "$($of.InterfaceType[$r.InstanceID].InterfaceType)"; edge = "$($r.EdgeTraversalPolicy)" })
  }
}

if ($features['Print-Server']) { Part 'Printers' {
  foreach ($p in Get-Printer | Where-Object Shared) {
    $at = (Get-PrinterPort -Name $p.PortName -ErrorAction SilentlyContinue).PrinterHostAddress
    if (-not $at -and $p.PortName -match '^https?://([^/:]+)') { $at = $Matches[1] }
    Item 'printer' $p.Name ([ordered]@{ address = "$at"; driver = "$($p.DriverName)"; share = "$($p.ShareName)" })
  }
} }

if ($features['NPAS'] -and (Has Get-NpsRadiusClient)) { Part 'RADIUS clients' {
  Get-NpsRadiusClient | ForEach-Object { Item 'radius' $_.Name @{ address = "$($_.Address)" } }
  Note 'The policies of the network policy server are not in the template. Export them in its console if you need them.'
} }

Part 'Programs' {
  $keys = 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\*', 'HKLM:\SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall\*'
  Get-ItemProperty $keys -ErrorAction SilentlyContinue | Where-Object { $_.DisplayName -and -not $_.SystemComponent -and -not $_.ParentKeyName -and $_.DisplayName -ne 'Orchestration Agent' } | Sort-Object DisplayName -Unique |
    ForEach-Object { Item 'program' $_.DisplayName ([ordered]@{ version = "$($_.DisplayVersion)"; publisher = "$($_.Publisher)" }) }
  if ($script:n) { Note 'Programs are only listed. A new server gets them from a package list.' }
}

foreach ($x in ('ADCS-Cert-Authority', 'The certificate authority'), ('UpdateServices', 'The settings of the update server (WSUS)'), ('Hyper-V', 'The virtual machines and switches of Hyper-V'), ('Failover-Clustering', 'The failover cluster'), ('FS-DFS-Namespace', 'The DFS namespaces'),
  ('FS-DFS-Replication', 'The DFS replication'), ('ADFS-Federation', 'The federation service'), ('RDS-Connection-Broker', 'The collections of Remote Desktop'), ('RDS-Licensing', 'The Remote Desktop licenses'), ('RemoteAccess', 'The settings for VPN and routing'), ('WDS', 'The settings of Windows Deployment Services'), ('FS-iSCSITarget-Server', 'The iSCSI targets')) {
  if ($features[$x[0]]) { Note "$($x[1]) can't be copied with a template. The new server only gets the role." }
}
Line 'end' '' $null
$out.Close()
