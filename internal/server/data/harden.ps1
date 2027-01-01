# The server puts three lines in front of this script: $Mode is check, apply or
# undo, $Set names the list, and $Table is the list with one setting per line:
#   reg|name|key|value|type|data|accepted data   (USER\... means every user)
#   reg?service|..., reg?msaccount|..., reg?onedrive|...   only on a condition
#   sec|name|policy|data|accepted data           passwords, lockout, accounts
#   right|name|user right|accounts|accounts that may stay
#   deny|name|user right|accounts that must be in it
#   audit|name|subcategory|1 success, 2 failure, 3 both
#   svc|name|service|keep                        keep: leave it if it is in use
#   skip|name|reason
# It answers with one line per setting: [changed] Name | detail
$ErrorActionPreference = 'Stop'
$dir = $env:ORCH_DIR
if (-not $dir) { $dir = Join-Path $env:ProgramData 'Orchestration hardening' }
[void][IO.Directory]::CreateDirectory($dir)
$undoFile = Join-Path $dir "hardening-$Set.json"
$tmp = Join-Path $dir ('hardening-' + [guid]::NewGuid().ToString('N'))
$system = Join-Path $env:SystemRoot 'System32'
$hklm = [Microsoft.Win32.RegistryKey]::OpenBaseKey('LocalMachine', 'Registry64')
$hku = [Microsoft.Win32.RegistryKey]::OpenBaseKey('Users', 'Registry64')
$loaded = @()

function Say($state, $name, $detail) {
  $detail = ("$detail" -replace '\s+', ' ').Trim()
  $l = "[$state] $name"
  if ($detail) { $l += " | $detail" }
  # A longer line would be wrapped on the way to the server.
  if ($l.Length -gt 190) { $l = $l.Substring(0, 187) + '...' }
  Write-Output $l
}

function Run($exe, [string[]]$params, [int]$fine = 0) {
  $ErrorActionPreference = 'Continue'
  $text = & (Join-Path $system $exe) @params 2>&1 | Out-String
  if ($LASTEXITCODE -ne 0 -and $LASTEXITCODE -ne $fine) { throw "$exe ended with code $LASTEXITCODE. $text" }
}

# Users: the signed-in ones have their settings loaded, the others are loaded
# here, and the default ones are what a new user starts with.
function Open-Users {
  $found = @{}
  $list = $hklm.OpenSubKey('SOFTWARE\Microsoft\Windows NT\CurrentVersion\ProfileList')
  foreach ($sid in $list.GetSubKeyNames()) {
    if ($sid -notmatch '^S-1-(5-21|12-1)-[\d-]+$') { continue }
    $p = $list.OpenSubKey($sid)
    $folder = [string]$p.GetValue('ProfileImagePath')
    $p.Close()
    $found[$sid] = Join-Path $folder 'NTUSER.DAT'
  }
  $found['default'] = Join-Path ([string]$list.GetValue('Default')) 'NTUSER.DAT'
  $list.Close()
  $open = @($hku.GetSubKeyNames())
  foreach ($who in @($found.Keys | Sort-Object)) {
    if ($open -contains $who) { [pscustomobject]@{ Who = $who; Root = $who }; continue }
    if (-not (Test-Path -LiteralPath $found[$who])) { continue }
    $root = "orchestration-$who"
    try {
      Run 'reg.exe' @('load', "HKU\$root", $found[$who])
      $script:loaded += $root
      [pscustomobject]@{ Who = $who; Root = $root }
    } catch {
      $script:unread += $who
    }
  }
}

function Close-Users {
  [gc]::Collect(); [gc]::WaitForPendingFinalizers()
  foreach ($root in $script:loaded) {
    for ($i = 0; $i -lt 5; $i++) {
      try { Run 'reg.exe' @('unload', "HKU\$root"); break } catch { Start-Sleep -Milliseconds 500; [gc]::Collect() }
    }
  }
  $script:loaded = @()
}

# Values from the registry as plain data: numbers, texts or lists of texts.
function Read-Reg($base, $key, $value) {
  $k = $base.OpenSubKey($key)
  if (-not $k) { return $null }
  try {
    $v = $k.GetValue($value, $null, 'DoNotExpandEnvironmentNames')
    if ($null -eq $v) { return $null }
    $kind = [string]$k.GetValueKind($value)
    if ($kind -eq 'DWord') { $v = [int64]$v; if ($v -lt 0) { $v += 4294967296 } }
    return [pscustomobject]@{ kind = $kind; data = $v }
  } finally { $k.Close() }
}

function Write-Reg($base, $key, $value, $x) {
  if ($null -eq $x) {
    $k = $base.OpenSubKey($key, $true)
    if ($k) { try { $k.DeleteValue($value, $false) } finally { $k.Close() } }
    return
  }
  $v = $x.data
  switch ($x.kind) {
    'DWord' { $n = [int64]$v; if ($n -gt 2147483647) { $n -= 4294967296 }; $v = [int32]$n }
    'QWord' { $v = [int64]$v }
    'MultiString' { $v = [string[]]@($v | Where-Object { $null -ne $_ }) }
    'Binary' { $v = [byte[]]@($v | Where-Object { $null -ne $_ }) }
    'None' { $v = [byte[]]@($v | Where-Object { $null -ne $_ }) }
    default { $v = [string]$v }
  }
  $k = $base.CreateSubKey($key)
  try { $k.SetValue($value, $v, [Microsoft.Win32.RegistryValueKind]$x.kind) } finally { $k.Close() }
}

function Show($x) {
  if ($null -eq $x) { return 'not set' }
  $d = $x
  if ($x.PSObject.Properties['data']) { $d = $x.data }
  $s = (@($d) -join ', ')
  if ($s -eq '') { return 'empty' }
  if ($s.Length -gt 50) { $s = $s.Substring(0, 47) + '...' }
  $s
}

function Same($a, $b) {
  if ($null -eq $a -or $null -eq $b) { return ($null -eq $a) -and ($null -eq $b) }
  if ($a.PSObject.Properties['data']) {
    return ($a.kind -eq $b.kind) -and ((@($a.data) -join "`n") -eq (@($b.data) -join "`n"))
  }
  "$a" -eq "$b"
}

# accept is 1/2 (one of these), 1..5, >=5, or empty for exactly the data.
function Accepted($cur, $want, $accept) {
  if (-not $accept) { return ("$cur" -eq "$want") }
  if ("$cur" -notmatch '^-?\d+$') { return $false }
  $n = [int64]$cur
  if ($accept -match '^(\d+)\.\.(\d+)$') { return ($n -ge [int64]$Matches[1]) -and ($n -le [int64]$Matches[2]) }
  if ($accept -match '^>=(\d+)$') { return $n -ge [int64]$Matches[1] }
  if ($accept -match '^<=(\d+)$') { return $n -le [int64]$Matches[1] }
  @($accept -split '/') -contains "$n"
}

# Passwords, lockout and user rights, as Windows exports them.
function Read-Policy {
  $f = "$tmp.inf"
  try {
    Run 'secedit.exe' @('/export', '/cfg', $f, '/areas', 'SECURITYPOLICY', 'USER_RIGHTS', '/quiet')
    $all = @{}; $part = ''
    foreach ($l in [IO.File]::ReadAllLines($f)) {
      if ($l -match '^\[(.+)\]') { $part = $Matches[1]; continue }
      if ($part -ne 'System Access' -and $part -ne 'Privilege Rights') { continue }
      if ($l -match '^\s*(\w+)\s*=\s*(.*?)\s*$') { $all[$Matches[1]] = $Matches[2] }
    }
    $all
  } finally { Remove-Item -LiteralPath $f -Force -ErrorAction SilentlyContinue }
}

function Write-Policy($changes) {
  $f = "$tmp.inf"; $db = "$tmp.sdb"
  $sec = @(); $rights = @()
  foreach ($c in $changes) {
    if ($c.key -like 'Se*Privilege' -or $c.key -like 'Se*Right') { $rights += "$($c.key) = $($c.data)" } else { $sec += "$($c.key) = $($c.data)" }
  }
  $inf = @('[Unicode]', 'Unicode=yes', '[Version]', 'signature="$CHICAGO$"', 'Revision=1')
  $areas = @()
  if ($sec) { $inf += '[System Access]'; $inf += $sec; $areas += 'SECURITYPOLICY' }
  if ($rights) { $inf += '[Privilege Rights]'; $inf += $rights; $areas += 'USER_RIGHTS' }
  try {
    [IO.File]::WriteAllLines($f, [string[]]$inf, [Text.Encoding]::Unicode)
    Run 'secedit.exe' (@('/configure', '/db', $db, '/cfg', $f, '/areas') + $areas + @('/log', "$tmp.log", '/quiet')) 3 # 3: done with warnings
  } finally { Get-Item -Path "$tmp.*" -ErrorAction SilentlyContinue | Remove-Item -Force -ErrorAction SilentlyContinue }
}

function Sids($s) {
  foreach ($a in @("$s" -split ',')) {
    $a = $a.Trim()
    if (-not $a) { continue }
    if ($a.StartsWith('*')) { $a.Substring(1); continue }
    try { ([Security.Principal.NTAccount]$a).Translate([Security.Principal.SecurityIdentifier]).Value } catch { $a }
  }
}

function Names($s) {
  $n = foreach ($a in @(Sids $s)) {
    try { ([Security.Principal.SecurityIdentifier]$a).Translate([Security.Principal.NTAccount]).Value } catch { $a }
  }
  if ($n) { @($n) -join ', ' } else { 'nobody' }
}

function Read-Audit {
  $f = "$tmp.csv"; $all = @{}
  try {
    Run 'auditpol.exe' @('/backup', "/file:$f")
    foreach ($l in [IO.File]::ReadAllLines($f)) {
      if ($l -match '(\{[0-9A-Fa-f-]{36}\}).*,(\d+)\s*$') { $all[$Matches[1].ToLowerInvariant()] = [int]$Matches[2] }
    }
    $all
  } finally { Remove-Item -LiteralPath $f -Force -ErrorAction SilentlyContinue }
}

function Write-Audit($id, $v) {
  $on = @{ $true = 'enable'; $false = 'disable' }
  Run 'auditpol.exe' @('/set', "/subcategory:$id", "/success:$($on[[bool]($v -band 1)])", "/failure:$($on[[bool]($v -band 2)])")
}

$logs = @('nothing', 'success', 'failure', 'success and failure')
function Show-Part($p, $v) {
  switch ($p.type) {
    'policy' {
      if ($p.key -like 'Se*') { return (Names $v) }
      if ($null -eq $v) { return 'not set' }
      return "$v"
    }
    'audit' { return $logs[[int]$v -band 3] }
    default { return (Show $v) }
  }
}

function Base($p) {
  if ($p.who) { return @($hku, ((@($users | Where-Object { $_.Who -eq $p.who })[0].Root) + '\' + $p.key)) }
  @($hklm, $p.key)
}

function Read-Part($p) {
  switch ($p.type) {
    'policy' { return $policy[$p.key] }
    'audit' { if ($audit.ContainsKey($p.key)) { return $audit[$p.key] } else { return 0 } }
    default { $b = Base $p; return (Read-Reg $b[0] $b[1] $p.value) }
  }
}

# Write sets the parts to their field $field, and returns what went wrong.
function Write-Parts($parts, $field) {
  $wrong = @{}
  $pol = @($parts | Where-Object { $_.type -eq 'policy' })
  # Windows has no length of a lockout while there is no lockout.
  $list = @(foreach ($p in $pol) {
    $v = $p.$field
    if ($null -eq $v -and $p.key -notlike 'Se*') { continue }
    [pscustomobject]@{ key = $p.key; data = "$v" }
  })
  if ($list) { try { Write-Policy $list } catch { foreach ($p in $pol) { $wrong[$p.id] = "$_" } } }
  foreach ($p in $parts) {
    if ($p.type -eq 'policy') { continue }
    try {
      if ($p.type -eq 'audit') { Write-Audit $p.key ([int]$p.$field) }
      else { $b = Base $p; Write-Reg $b[0] $b[1] $p.value $p.$field }
    } catch { $wrong[$p.id] = $_.Exception.Message }
  }
  $wrong
}

function Load-Undo {
  if (-not (Test-Path -LiteralPath $undoFile)) { return @() }
  @((ConvertFrom-Json ([IO.File]::ReadAllText($undoFile))).items)
}

function Save-Undo($items) {
  $json = ConvertTo-Json -Depth 6 -Compress ([pscustomobject]@{ version = 1; items = @($items) })
  [IO.File]::WriteAllText("$undoFile.new", $json)
  if (Test-Path -LiteralPath $undoFile) { [IO.File]::Replace("$undoFile.new", $undoFile, [NullString]::Value) } else { [IO.File]::Move("$undoFile.new", $undoFile) }
}

function Reg-Data($type, $data) {
  switch ($type) {
    'D' { [pscustomobject]@{ kind = 'DWord'; data = [int64]$data } }
    'S' { [pscustomobject]@{ kind = 'String'; data = $data } }
    'M' { [pscustomobject]@{ kind = 'MultiString'; data = [string[]]@($data -split ';' | Where-Object { $_ }) } }
  }
}

function New-Part($name, $type, $key, $value, $who) {
  [pscustomobject]@{ id = "$type|$who|$key|$value"; name = $name; type = $type; key = $key; value = $value; who = $who; cur = $null; new = $null; ok = $false; want = '' }
}

function Skip-Reason($cond) {
  switch ($cond) {
    'msaccount' {
      foreach ($u in @(Get-CimInstance Win32_UserProfile -Filter 'Special=FALSE')) {
        if ($u.SID -like 'S-1-12-1-*') { return 'Somebody uses a Microsoft account on this PC' }
      }
      foreach ($u in @(Get-LocalUser -ErrorAction SilentlyContinue)) {
        if ("$($u.PrincipalSource)" -eq 'MicrosoftAccount') { return 'Somebody uses a Microsoft account on this PC' }
      }
    }
    'onedrive' {
      foreach ($u in $users) {
        $k = $hku.OpenSubKey("$($u.Root)\Software\Microsoft\OneDrive\Accounts")
        if (-not $k) { continue }
        try {
          foreach ($n in $k.GetSubKeyNames()) {
            $a = $k.OpenSubKey($n)
            try { if ($a.GetValue('UserFolder')) { return 'Somebody uses OneDrive on this PC' } } finally { $a.Close() }
          }
        } finally { $k.Close() }
      }
    }
  }
}

function Undo {
  $items = @(Load-Undo)
  if (-not $items) { Write-Output 'There is nothing to undo on this PC.'; return }
  # Users that came after the hardening got the settings of the default user.
  $seen = @{}
  foreach ($i in $items) { $seen[$i.id] = $true }
  foreach ($i in @($items | Where-Object { $_.who -eq 'default' })) {
    foreach ($u in $users) {
      $id = "$($i.type)|$($u.Who)|$($i.key)|$($i.value)"
      if ($seen[$id]) { continue }
      $c = $i.PSObject.Copy(); $c.id = $id; $c.who = $u.Who
      $items += $c
    }
  }
  $todo = @(); $said = @{}
  foreach ($i in $items) {
    if ($i.who -and -not @($users | Where-Object { $_.Who -eq $i.who })) { continue }
    $i | Add-Member -Force cur (Read-Part $i)
    if (Same-Part $i $i.cur $i.old) { $said[$i.name] += @('ok') }
    elseif (Same-Part $i $i.cur $i.new) { $said[$i.name] += @('changed'); $todo += $i }
    else { $said[$i.name] += @('skipped') }
  }
  $wrong = Write-Parts $todo 'old'
  if (@($todo | Where-Object { $_.type -eq 'policy' })) { $script:policy = Read-Policy }
  $left = @()
  foreach ($i in $todo) {
    if (-not $wrong[$i.id] -and $i.type -eq 'policy' -and $null -ne $i.old -and -not (Same-Part $i $policy[$i.key] $i.old)) { $wrong[$i.id] = 'Windows did not take the old value back' }
    if ($wrong[$i.id]) { $left += $i }
  }
  if ($left) { Save-Undo @($left | Select-Object id, name, type, key, value, who, old, new) }
  else { Remove-Item -LiteralPath $undoFile -Force }
  foreach ($name in @($items | ForEach-Object { $_.name } | Select-Object -Unique)) {
    $mine = @($items | Where-Object { $_.name -eq $name })
    $bad = @($mine | Where-Object { $wrong[$_.id] })
    if ($bad) { Say 'failed' $name $wrong[$bad[0].id] }
    elseif ($said[$name] -contains 'changed') {
      $f = @($mine | Where-Object { $todo -contains $_ })[0]
      Say 'changed' $name ('Back to: ' + (Show-Part $f $f.old))
    }
    elseif ($said[$name] -contains 'skipped') { Say 'skipped' $name 'Somebody changed it after the hardening, so it stays' }
    elseif ($said[$name]) { Say 'ok' $name '' }
  }
}

# User rights are the same if they name the same accounts.
function Same-Part($p, $a, $b) {
  if ($p.type -eq 'policy' -and $p.key -like 'Se*') { return ((@(Sids $a | Sort-Object) -join ',') -eq (@(Sids $b | Sort-Object) -join ',')) }
  Same $a $b
}

function Harden {
  $order = New-Object Collections.ArrayList
  $parts = @(); $skipped = @{}; $asked = @{}
  foreach ($l in @($Table -split "`r?`n")) {
    if (-not $l -or $l.StartsWith('#')) { continue }
    $f = @($l -split '\|') + @('', '', '', '', '', '')
    $kind, $cond = ($f[0] + '?') -split '\?', 2
    $cond = $cond.TrimEnd('?')
    $name = $f[1]
    if (-not $order.Contains($name)) { [void]$order.Add($name) }
    if ($kind -eq 'skip') { $skipped[$name] = $f[2]; continue }
    if ($cond -eq 'msaccount' -or $cond -eq 'onedrive') {
      if (-not $asked.ContainsKey($cond)) { $asked[$cond] = Skip-Reason $cond }
      if ($asked[$cond]) { $skipped[$name] = $asked[$cond]; continue }
    }
    switch ($kind) {
      'reg' {
        $key = $f[2]; $whos = @('')
        if ($key.StartsWith('USER\')) { $whos = @($users | ForEach-Object { $_.Who }) }
        $key = $key.Substring($key.IndexOf('\') + 1)
        if ($cond -eq 'service') {
          $k = $hklm.OpenSubKey($key)
          if (-not $k) { $skipped[$name] = 'Not installed on this PC'; continue }
          $k.Close()
        }
        foreach ($who in $whos) {
          $p = New-Part $name 'reg' $key $f[3] $who
          $p.cur = Read-Part $p
          $p.new = Reg-Data $f[4] $f[5]
          if ($f[4] -eq 'M') {
            $have = @(); if ($p.cur) { $have = @($p.cur.data | Where-Object { $_ }) }
            $p.ok = ((@($have | Sort-Object) -join "`n") -eq (@($p.new.data | Sort-Object) -join "`n"))
          } else { $p.ok = ($null -ne $p.cur) -and (Accepted $p.cur.data $f[5] $f[6]) }
          $parts += $p
        }
      }
      'svc' {
        $key = "SYSTEM\CurrentControlSet\Services\$($f[2])"
        $k = $hklm.OpenSubKey($key)
        if (-not $k) { $skipped[$name] = 'Not installed on this PC'; continue }
        $k.Close()
        $p = New-Part $name 'reg' $key 'Start' ''
        $p.cur = Read-Part $p
        $p.new = Reg-Data 'D' 4
        $p.ok = ($null -ne $p.cur) -and ($p.cur.data -eq 4)
        if (-not $p.ok -and $f[3] -eq 'keep') {
          $s = Get-Service -Name $f[2] -ErrorAction SilentlyContinue
          if ($s -and "$($s.Status)" -eq 'Running') { $skipped[$name] = 'It is in use on this PC'; continue }
        }
        $parts += $p
      }
      'sec' {
        $p = New-Part $name 'policy' $f[2] '' ''
        $p.cur = $policy[$f[2]]; $p.new = $f[3]
        $p.ok = ($null -ne $p.cur) -and (Accepted $p.cur $f[3] $f[4])
        $parts += $p
      }
      'right' {
        $p = New-Part $name 'policy' $f[2] '' ''
        $p.cur = $policy[$f[2]]
        $want = @($f[3] -split ',' | Where-Object { $_ }); $may = @($f[4] -split ',' | Where-Object { $_ })
        $have = @(Sids $p.cur)
        $p.new = (@($want + @($have | Where-Object { $may -contains $_ })) | ForEach-Object { "*$_" }) -join ','
        $p.ok = Same-Part $p $p.cur $p.new
        $parts += $p
      }
      'deny' {
        $p = New-Part $name 'policy' $f[2] '' ''
        $p.cur = $policy[$f[2]]
        $have = @(Sids $p.cur); $more = @($f[3] -split ',' | Where-Object { $have -notcontains $_ })
        $p.ok = ($more.Count -eq 0)
        $p.new = (@($have + $more) | ForEach-Object { if ($_ -like 'S-1-*') { "*$_" } else { $_ } }) -join ','
        $parts += $p
      }
      'audit' {
        $p = New-Part $name 'audit' $f[2] '' ''
        $p.cur = Read-Part $p
        $p.ok = (($p.cur -band [int]$f[3]) -eq [int]$f[3])
        $p.new = ($p.cur -bor [int]$f[3])
        $parts += $p
      }
    }
  }

  $todo = @($parts | Where-Object { -not $_.ok })
  $wrong = @{}
  if ($Mode -eq 'apply' -and $todo) {
    # The first value from before the hardening is the one to go back to.
    $saved = @(Load-Undo); $seen = @{}
    foreach ($i in $saved) { $seen[$i.id] = $i }
    foreach ($p in $todo) {
      if ($seen[$p.id]) { $seen[$p.id].new = $p.new; continue }
      $saved += [pscustomobject]@{ id = $p.id; name = $p.name; type = $p.type; key = $p.key; value = $p.value; who = $p.who; old = $p.cur; new = $p.new }
    }
    Save-Undo $saved
    $wrong = Write-Parts $todo 'new'
    if (@($todo | Where-Object { $_.type -eq 'policy' })) {
      $script:policy = Read-Policy
      foreach ($p in $todo) {
        if ($p.type -eq 'policy' -and -not $wrong[$p.id] -and -not (Same-Part $p $policy[$p.key] $p.new)) { $wrong[$p.id] = 'Windows did not take the new value' }
      }
    }
  }
  foreach ($name in $order) {
    if ($skipped.ContainsKey($name)) { Say 'skipped' $name $skipped[$name]; continue }
    $mine = @($parts | Where-Object { $_.name -eq $name })
    $off = @($mine | Where-Object { -not $_.ok })
    $bad = @($off | Where-Object { $wrong[$_.id] })
    if (-not $off) { Say 'ok' $name '' }
    elseif ($bad) { Say 'failed' $name $wrong[$bad[0].id] }
    else {
      $p = $off[0]
      if ($Mode -eq 'apply') { Say 'changed' $name "Before: $(Show-Part $p $p.cur). Now: $(Show-Part $p $p.new)" }
      else { Say 'differs' $name "Is: $(Show-Part $p $p.cur). Should be: $(Show-Part $p $p.new)" }
    }
  }
}

$unread = @()
$code = 0
try {
  if ([int](Get-CimInstance Win32_OperatingSystem).ProductType -ne 1) { throw 'This is made for Windows 10 and 11, not for Windows Server.' }
  if ((Get-CimInstance Win32_ComputerSystem).PartOfDomain) { Write-Output 'This PC is in a domain. The policies of the domain win over these settings.' }
  $users = @(Open-Users)
  foreach ($w in $unread) { Write-Output "The settings of the user $w can't be read, so they are left out." }
  $policy = Read-Policy
  $audit = Read-Audit
  if ($Mode -eq 'undo') { Undo } else { Harden }
  if ($Mode -ne 'check') { Write-Output 'Some settings take effect after the next restart.' }
} catch {
  Write-Output $_.Exception.Message
  $code = 1
} finally { Close-Users }
exit $code
