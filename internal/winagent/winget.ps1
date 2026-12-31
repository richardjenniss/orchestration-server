# Installs the current winget for the whole PC. Its own way, "for me", does not
# exist for the system account that this runs as.
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
$from = 'https://github.com/microsoft/winget-cli/releases/latest/download/'
$dir = Join-Path $PSScriptRoot 'winget'
New-Item -ItemType Directory -Path $dir -Force | Out-Null
try {
  $web = New-Object Net.WebClient
  $bundle = Join-Path $dir 'winget.msixbundle'
  $zip = Join-Path $dir 'needs.zip'
  $web.DownloadFile($from + 'Microsoft.DesktopAppInstaller_8wekyb3d8bbwe.msixbundle', $bundle)
  $web.DownloadFile($from + 'DesktopAppInstaller_Dependencies.zip', $zip)
  Expand-Archive -LiteralPath $zip -DestinationPath (Join-Path $dir 'needs') -Force
  $needs = @(Get-ChildItem -Path (Join-Path $dir 'needs\x64') -Filter '*.appx' | ForEach-Object { $_.FullName })
  Add-AppxProvisionedPackage -Online -PackagePath $bundle -DependencyPackagePath $needs -SkipLicense | Out-Null
} catch {
  $_.Exception.Message
  exit 1
}
