# Prepares Windows to start from a VirtIO drive. The server has added a small
# empty VirtIO drive to the VM, so that Windows uses the driver once. Windows
# only finds its own drive at the start if the storage driver loads that early.
$ErrorActionPreference = 'Stop'
pnputil.exe /add-driver "$env:ORCH_DRIVERS\*.inf" /subdirs /install
# A driver for something else may fail. The test drive shows whether the one that counts works.
if ($LASTEXITCODE -notin 0, 259, 3010) { "Not all drivers could be installed. The test shows if Windows can do without them." }

"Waiting for the test drive"
$drive = $null
foreach ($i in 1..90) {
  $drive = Get-CimInstance Win32_DiskDrive | Where-Object { $_.PNPDeviceID -like 'SCSI\DISK&VEN_RED_HAT&PROD_VIRTIO*' -and $_.Size -lt 100MB } | Select-Object -First 1
  if ($drive) { break }
  if ($i % 15 -eq 0) { pnputil.exe /scan-devices | Out-Null }
  Start-Sleep 2
}
if (-not $drive) {
  Get-CimInstance Win32_PnPEntity -Filter "DeviceID like 'PCI\\VEN_1AF4%'" | Format-Table Name, Service, Status, ConfigManagerErrorCode -AutoSize
  "Windows did not find the test drive, so it stays on SATA."; exit 1
}
$f = [IO.File]::Open($drive.DeviceID, 'Open', 'Read', 'ReadWrite')
try { $n = $f.Read((New-Object byte[] 4096), 0, 4096) } finally { $f.Close() }
if ($n -ne 4096) { "The test drive could not be read."; exit 1 }
"The test drive works: $($drive.Model)"

$key = 'HKLM:\SYSTEM\CurrentControlSet\Services\viostor'
Set-ItemProperty $key Start 0
Remove-Item "$key\StartOverride" -Recurse -ErrorAction SilentlyContinue
"Windows loads the driver at every start from now on."
exit 0
