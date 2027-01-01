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

# Windows needs a while to read its list, so it is read as seldom as possible.
function ReadFeatures { $h = @{}; Get-WindowsFeature | ForEach-Object { $h[$_.Name] = $_ }; $h }
function Done($f) { $f.Installed -or "$($f.InstallState)" -eq 'InstallPending' }

$new = @()
if ($C.features) {
  $p = @{ IncludeManagementTools = [bool]$C.options.tools }
  $sxs = "$env:SystemRoot\Setup\orch-sxs" # Setup leaves the files for .NET 3.5 here
  if (Test-Path $sxs) { $p.Source = $sxs }
  # One call for all is much faster. If it fails, each one is tried, so that one does not stop the others.
  try {
    $r = Install-WindowsFeature -Name $C.features @p
    if ("$($r.RestartNeeded)" -eq 'Yes') { $script:Restart = $true }
    $new = @($r.FeatureResult | ForEach-Object { $_.Name })
  } catch { "All at once did not work: $($_.Exception.Message)" }
}
$have = ReadFeatures
$why = @{}
foreach ($n in $C.features) {
  if (-not $have[$n] -or (Done $have[$n])) { continue }
  try {
    $x = Install-WindowsFeature -Name $n @p
    if ("$($x.RestartNeeded)" -eq 'Yes') { $script:Restart = $true }
    $new += $n; $why[$n] = $x.ExitCode
  } catch { $why[$n] = $_.Exception.Message }
}
if ($why.Count) { $have = ReadFeatures }
foreach ($n in $C.features) {
  $f = $have[$n]
  if (-not $f) { Report 'skipped' $n 'This edition of Windows does not have it' }
  elseif ($f.Installed) { if ($new -contains $n) { Report 'changed' $f.DisplayName 'Installed' } else { Report 'ok' $f.DisplayName 'Already installed' } }
  elseif (Done $f) { $script:Restart = $true; Report 'changed' $f.DisplayName 'Installed with the restart' }
  else { Report 'failed' $f.DisplayName $(if ($why[$n]) { $why[$n] } else { 'Not installed' }) }
}
$gone = @($C.remove | Where-Object { $_ -and $have[$_] -and $have[$_].Installed })
foreach ($n in $C.remove) { if ($n -and $gone -notcontains $n) { Report 'skipped' $n 'Not installed' } }
foreach ($n in $gone) {
  try {
    $x = Uninstall-WindowsFeature -Name $n -IncludeManagementTools
    if ("$($x.RestartNeeded)" -eq 'Yes') { $script:Restart = $true }
    Report 'changed' $have[$n].DisplayName 'Removed'
  } catch { Report 'failed' $have[$n].DisplayName $_.Exception.Message }
}
if ($gone) { $have = ReadFeatures }
if (Test-Path "$env:SystemRoot\Setup\orch-sxs") { Remove-Item "$env:SystemRoot\Setup\orch-sxs" -Recurse -Force -ErrorAction SilentlyContinue }
'Installed: ' + (($have.Values | Where-Object Installed).Name -join ',')
Finish
