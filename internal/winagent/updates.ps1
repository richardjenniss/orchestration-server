$ErrorActionPreference = 'Stop'
function Say( $o ) { '@@' + ( $o | ConvertTo-Json -Compress ) }
function Fail( $e ) {
  $x = $e.Exception
  while( $x.InnerException ) { $x = $x.InnerException }
  # A script's own errors have codes that say nothing.
  $code = if( $x -is [Runtime.InteropServices.COMException] ) { $x.HResult } else { 0 }
  @{ code = $code; detail = $x.Message }
}
$restart = $false
try {
  $session = New-Object -ComObject 'Microsoft.Update.Session'
  $session.ClientApplicationID = 'Orchestration Agent'
  $found = @( $session.CreateUpdateSearcher().Search( $env:ORCH_CRITERIA ).Updates )
  foreach( $u in $found ) {
    Say @{ event = 'found'; id = $u.Identity.UpdateID; title = $u.Title; bytes = [uint64] $u.MaxDownloadSize }
  }
  if( $env:ORCH_CHECK ) { exit 0 }
  $wait = $false
  foreach( $u in $found ) {
    $id = $u.Identity.UpdateID
    if( $wait ) {
      Say @{ event = 'state'; id = $id; state = 'skipped'; detail = 'Waits until the PC has restarted' }
      continue
    }
    if( $u.InstallationBehavior.CanRequestUserInput ) {
      Say @{ event = 'state'; id = $id; state = 'skipped'; detail = 'Asks questions, so it can only be installed at the PC' }
      continue
    }
    # One at a time: some updates refuse to be installed together with others.
    try {
      $one = New-Object -ComObject 'Microsoft.Update.UpdateColl'
      if( -not $u.EulaAccepted ) { $u.AcceptEula() }
      [void] $one.Add( $u )
      if( -not $u.IsDownloaded ) {
        Say @{ event = 'state'; id = $id; state = 'running'; step = 'Downloading' }
        $get = $session.CreateUpdateDownloader()
        $get.Updates = $one
        $r = $get.Download()
        if( $r.ResultCode -ne 2 -and $r.ResultCode -ne 3 ) {
          Say @{ event = 'state'; id = $id; state = 'failed'; code = [int] $r.GetUpdateResult( 0 ).HResult }
          continue
        }
      }
      Say @{ event = 'state'; id = $id; state = 'running'; step = 'Installing' }
      $put = $session.CreateUpdateInstaller()
      if( $put.RebootRequiredBeforeInstallation ) {
        $wait = $restart = $true
        Say @{ event = 'state'; id = $id; state = 'skipped'; detail = 'Waits until the PC has restarted' }
        continue
      }
      $put.ForceQuiet = $true
      $put.Updates = $one
      $r = $put.Install()
      $x = $r.GetUpdateResult( 0 )
      if( $r.RebootRequired ) { $restart = $true }
      if( $x.ResultCode -eq 2 -or $x.ResultCode -eq 3 ) {
        Say @{ event = 'state'; id = $id; state = 'passed'; detail = $( if( $x.RebootRequired ) { 'Installed. The PC must restart to finish' } else { 'Installed' } ) }
      } else {
        Say @{ event = 'state'; id = $id; state = 'failed'; code = [int] $x.HResult }
      }
    } catch {
      Say ( @{ event = 'state'; id = $id; state = 'failed' } + ( Fail $_ ) )
    }
  }
} catch {
  Say ( @{ event = 'error' } + ( Fail $_ ) )
}
Say @{ event = 'restart'; restart = $restart }
exit 0
