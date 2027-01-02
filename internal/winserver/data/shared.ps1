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
  elseif ($o.ad.user) { $boss = Login $o.ad.user 'join' }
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
# DHCPAdapter gives the server its address on the network for DHCP, and lets the
# role serve only that one. It leaves the adapter in $nic, or nothing after a failure.
function DHCPAdapter($wanted, $address) {
  $script:nic = $null
  Step 'Adapter for DHCP' {
    $mac = $wanted.ToUpper().Replace(':', '-')
    $script:nic = Get-NetAdapter | Where-Object MacAddress -eq $mac | Select-Object -First 1
    if (-not $nic) { throw "The adapter $wanted was not found" }
    if ($nic.InterfaceIndex -eq (MainInterface)) { $script:nic = $null; throw 'This adapter is on the network of the orchestration server, which has its own DHCP' }
    $ip, $len = $address -split '/'
    if (-not (Get-NetIPAddress -IPAddress $ip -ErrorAction SilentlyContinue)) {
      Set-NetIPInterface -InterfaceIndex $nic.InterfaceIndex -AddressFamily IPv4 -Dhcp Disabled
      Get-NetIPAddress -InterfaceIndex $nic.InterfaceIndex -AddressFamily IPv4 -ErrorAction SilentlyContinue | Remove-NetIPAddress -Confirm:$false
      New-NetIPAddress -InterfaceIndex $nic.InterfaceIndex -IPAddress $ip -PrefixLength $len | Out-Null
      Start-Sleep 5
    }
    "$($nic.Name): $address"
  }
  if ($nic) { Step 'DHCP only on that adapter' { ServeOnly $nic.Name; $nic.Name } }
}
function ServeOnly($name) { # no name: on none
  foreach ($b in Get-DhcpServerv4Binding) { Set-DhcpServerv4Binding -InterfaceAlias $b.InterfaceAlias -BindingState ($b.InterfaceAlias -eq $name) }
  $on = @(Get-DhcpServerv4Binding | Where-Object BindingState | ForEach-Object InterfaceAlias)
  if (($on -join '|') -ne "$name") { Stop-Service DHCPServer; Set-Service DHCPServer -StartupType Disabled; throw 'The adapters could not be set, so the DHCP service is off' }
}
function AllowDHCP($ip) {
  Step 'DHCP groups' { netsh.exe dhcp add securitygroups | Out-Null; Restart-Service DHCPServer; 'Created' }
  if ($domain) { Step 'DHCP allowed by the domain' {
    $fqdn = "$env:COMPUTERNAME.$((Get-CimInstance Win32_ComputerSystem).Domain)"
    AsBoss "if (-not (Get-DhcpServerInDC | Where-Object DnsName -eq '$fqdn')) { Add-DhcpServerInDC -DnsName '$fqdn' -IPAddress $ip }"
    $fqdn
  } }
  Set-ItemProperty 'HKLM:\SOFTWARE\Microsoft\ServerManager\Roles\12' ConfigurationState 2 -ErrorAction SilentlyContinue
}
function RemoteDesktopOn {
  $k = 'HKLM:\SYSTEM\CurrentControlSet\Control\Terminal Server'
  Set-ItemProperty $k fDenyTSConnections 0 -Type DWord
  Set-ItemProperty "$k\WinStations\RDP-Tcp" UserAuthentication 1 -Type DWord
  Enable-NetFirewallRule -Group '@FirewallAPI.dll,-28752'
}
function OpenWebPort($port, $name) {
  if ($port -notin 80, 443 -and -not (Get-NetFirewallRule -Name "orch-web-$port" -ErrorAction SilentlyContinue)) {
    New-NetFirewallRule -Name "orch-web-$port" -DisplayName "Website $name" -Direction Inbound -Protocol TCP -LocalPort $port -Action Allow | Out-Null
  }
}
