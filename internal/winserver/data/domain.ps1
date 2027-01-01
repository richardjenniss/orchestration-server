$ad = $C.options.ad
switch ($ad.mode) {
  'forest' {
    if (IsDC) { Report 'ok' "Domain $($ad.domain)" 'This server is a domain controller already'; break }
    Step "New domain $($ad.domain)" {
      $r = Install-ADDSForest -DomainName $ad.domain -DomainNetbiosName $ad.netbios -SafeModeAdministratorPassword (Secret 'dsrm') -InstallDns -NoRebootOnCompletion -Force
      if ("$($r.Status)" -notin 'Success', '0') { throw $r.Message }
      $script:Restart = $true
      'Created. The server becomes its first domain controller with the restart'
    }
  }
  'replica' {
    if (IsDC) { Report 'ok' "Domain $($ad.domain)" 'This server is a domain controller already'; break }
    Step "Domain controller for $($ad.domain)" {
      Resolve-DnsName -Type SRV -Name "_ldap._tcp.dc._msdcs.$($ad.domain)" -DnsOnly | Out-Null
      $r = Install-ADDSDomainController -DomainName $ad.domain -Credential (Login $ad.user 'join') -SafeModeAdministratorPassword (Secret 'dsrm') -InstallDns -NoRebootOnCompletion -Force
      if ("$($r.Status)" -notin 'Success', '0') { throw $r.Message }
      $script:Restart = $true
      'Added with the restart'
    }
  }
  'join' {
    $cs = Get-CimInstance Win32_ComputerSystem
    if ($cs.PartOfDomain -and $cs.Domain -eq $ad.domain) { Report 'ok' "Domain $($ad.domain)" 'Already a member'; break }
    Step "Member of $($ad.domain)" {
      $p = @{ DomainName = $ad.domain; Credential = (Login $ad.user 'join'); Force = $true }
      if ($ad.ou) { $p.OUPath = $ad.ou }
      Add-Computer @p
      $script:Restart = $true
      'Joined with the restart'
    }
  }
}
Finish
