if ($C.options.address) {
  Step 'Fixed address' {
    $a = $C.options.address; $i = MainInterface
    if (-not (Get-NetIPAddress -IPAddress $a -ErrorAction SilentlyContinue | Where-Object PrefixOrigin -eq Manual)) {
      Set-NetIPInterface -InterfaceIndex $i -AddressFamily IPv4 -Dhcp Disabled
      Get-NetIPAddress -InterfaceIndex $i -AddressFamily IPv4 -ErrorAction SilentlyContinue | Remove-NetIPAddress -Confirm:$false
      Get-NetRoute -InterfaceIndex $i -DestinationPrefix 0.0.0.0/0 -ErrorAction SilentlyContinue | Remove-NetRoute -Confirm:$false
      $p = @{ InterfaceIndex = $i; IPAddress = $a; PrefixLength = $C.prefix }
      if ($C.gateway) { $p.DefaultGateway = $C.gateway }
      New-NetIPAddress @p | Out-Null
      Set-DnsClientServerAddress -InterfaceIndex $i -ServerAddresses $C.dns
    }
    "$a/$($C.prefix)"
  }
}

$have = @{}; Get-WindowsFeature | ForEach-Object { $have[$_.Name] = $_ }
$want = @()
foreach ($n in $C.features) {
  if (-not $have[$n]) { Report 'skipped' $n 'This edition of Windows does not have it' }
  elseif ($have[$n].Installed) { Report 'ok' $have[$n].DisplayName 'Already installed' }
  else { $want += $n }
}
if ($want) {
  $p = @{ IncludeManagementTools = [bool]$C.options.tools }
  $sxs = "$env:SystemRoot\Setup\orch-sxs" # Setup leaves the files for .NET 3.5 here
  if (Test-Path $sxs) { $p.Source = $sxs }
  # One call for all is much faster. If it fails, each one is tried, so that one does not stop the others.
  $r = $null
  try { $r = Install-WindowsFeature -Name $want @p } catch { "All at once did not work: $($_.Exception.Message)" }
  if ($r -and "$($r.RestartNeeded)" -eq 'Yes') { $script:Restart = $true }
  foreach ($n in $want) {
    $why = ''
    if (-not (Get-WindowsFeature $n).Installed) {
      try {
        $x = Install-WindowsFeature -Name $n @p
        if ("$($x.RestartNeeded)" -eq 'Yes') { $script:Restart = $true }
        $why = $x.ExitCode
      } catch { $why = $_.Exception.Message }
    }
    $f = Get-WindowsFeature $n
    if ($f.Installed) { Report 'changed' $f.DisplayName 'Installed' }
    elseif ("$($f.InstallState)" -eq 'InstallPending') { $script:Restart = $true; Report 'changed' $f.DisplayName 'Installed with the restart' }
    else { Report 'failed' $f.DisplayName $(if ($why) { $why } else { 'Not installed' }) }
  }
}
if ($C.remove) {
  foreach ($n in $C.remove) {
    $f = $have[$n]
    if (-not $f -or -not $f.Installed) { Report 'skipped' $n 'Not installed'; continue }
    try {
      $x = Uninstall-WindowsFeature -Name $n -IncludeManagementTools
      if ("$($x.RestartNeeded)" -eq 'Yes') { $script:Restart = $true }
      Report 'changed' $f.DisplayName 'Removed'
    } catch { Report 'failed' $f.DisplayName $_.Exception.Message }
  }
}
if (Test-Path "$env:SystemRoot\Setup\orch-sxs") { Remove-Item "$env:SystemRoot\Setup\orch-sxs" -Recurse -Force -ErrorAction SilentlyContinue }
'Installed: ' + ((Get-WindowsFeature | Where-Object Installed).Name -join ',')
Finish
