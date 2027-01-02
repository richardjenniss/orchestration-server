$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
$WarningPreference = 'SilentlyContinue'
$Secrets = if ($env:ORCH_SECRETS) { ConvertFrom-Json $env:ORCH_SECRETS }
$env:ORCH_SECRETS = $null
$script:Restart = $false

# The agent turns these lines into a list of results.
function Report($state, $name, $detail) { "[$state] $name | " + (("$detail" -replace '\s+', ' ').Trim()) }
function Step($name, [scriptblock]$do) {
  $script:lacks = @()
  try { $d = (& $do | Out-String).Trim(); Report $(if ($d -like 'It was there already*') { 'ok' } else { 'changed' }) $name $d } catch { Report 'failed' $name $_.Exception.Message }
}
function Secret($id) { ConvertTo-SecureString ([string]$Secrets.$id) -AsPlainText -Force }
function Login($user, $id) { New-Object Management.Automation.PSCredential($user, (Secret $id)) }
function MainInterface { # the adapter that reaches the orchestration server
  (Find-NetRoute -RemoteIPAddress $C.server | Where-Object InterfaceIndex | Select-Object -First 1).InterfaceIndex
}
function IsDC { (Get-CimInstance Win32_ComputerSystem).DomainRole -ge 4 }
function Finish { if ($script:Restart) { exit 3010 } else { exit 0 } }
