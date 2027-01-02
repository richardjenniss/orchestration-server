# The Wazuh agent on Windows. The server puts the values in front:
# $Remove, $Url, $Sum, $Version, $Name. ORCH_SECRETS has the key to join with.
$ErrorActionPreference = 'Stop'
$token = $env:ORCH_SECRETS; $env:ORCH_SECRETS = $null
function Stop-Here($why) { Write-Output "FAILED $why"; exit 1 }
function Find-Agent {
  Get-ItemProperty 'HKLM:\SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall\*', 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\*' -ErrorAction SilentlyContinue |
    Where-Object { $_.PSObject.Properties['DisplayName'] -and $_.DisplayName -like 'Wazuh Agent*' -and $_.PSChildName -like '{*}' } | Select-Object -First 1
}
function Invoke-Msi($arguments) {
  $p = Start-Process msiexec.exe -ArgumentList $arguments -Wait -PassThru
  if ($p.ExitCode -notin 0, 3010, 1641) { Stop-Here "the Windows Installer ended with the code $($p.ExitCode)" }
}
$dir = Join-Path ${env:ProgramFiles(x86)} 'ossec-agent'
function Remove-Agent($a) {
  Invoke-Msi "/x $($a.PSChildName) /qn /norestart"
  if (Test-Path $dir) { Remove-Item $dir -Recurse -Force -ErrorAction SilentlyContinue }
}
$have = Find-Agent
if ($Remove) {
  if (-not $have) { 'The Wazuh agent is not installed.'; exit 0 }
  Remove-Agent $have
  'The Wazuh agent was removed.'; exit 0
}
if (-not [Environment]::Is64BitOperatingSystem) { Stop-Here 'the Wazuh agent from here is only for 64-bit Windows' }
try { [void][Net.Dns]::GetHostAddresses($Name) } catch { Stop-Here "this PC does not find $Name. It has to use the DNS server of the orchestration server" }
$file = Join-Path $env:ORCH_DIR 'wazuh-agent.msi'
try {
  $web = New-Object Net.WebClient; $web.Proxy = $null
  try { $web.DownloadFile($Url, $file) } catch { Stop-Here "the installer could not be loaded from the server: $($_.Exception.InnerException.Message)" }
  if ((Get-FileHash $file -Algorithm SHA256).Hash -ne $Sum) { Stop-Here 'the installer was damaged on its way' }
  # An agent that belongs to another Wazuh starts anew with this one.
  $conf = Join-Path $dir 'ossec.conf'
  if ($have -and -not ((Test-Path $conf) -and (Select-String -Path $conf -SimpleMatch $Name -Quiet))) {
    'The agent belonged to another Wazuh server. It is installed again.'
    Remove-Agent $have; $have = $null
  }
  # The installer ignores the key when it updates an agent. It works only once, and for a short time.
  Invoke-Msi "/i `"$file`" /qn /norestart WAZUH_ENROLLMENT_TOKEN=`"$token`""
} finally { Remove-Item $file -Force -ErrorAction SilentlyContinue }
$service = Get-Service -Name 'Wazuh*' | Select-Object -First 1
if (-not $service) { Stop-Here 'the service of the Wazuh agent is missing' }
Set-Service $service.Name -StartupType Automatic
Restart-Service $service.Name -Force
foreach ($i in 1..90) {
  $state = Get-ChildItem $dir -Filter '*agent*.state' -ErrorAction SilentlyContinue | Select-Object -First 1
  if ($state -and (Select-String -Path $state.FullName -Pattern "^status='connected'" -Quiet)) { "The Wazuh agent $Version is connected to $Name."; exit 0 }
  Start-Sleep 1
}
$log = Join-Path $dir 'ossec.log'
if (Test-Path $log) { Get-Content $log -Tail 15 }
Stop-Here "the Wazuh agent is installed, but did not connect to $Name"
