if( [System.Environment]::OSVersion.Version.Build -lt 20000 ) {
	return;
}
$key = 'Registry::HKLM\SOFTWARE\Microsoft\PolicyManager\current\device\Start';
New-Item -Path $key -ItemType 'Directory' -ErrorAction 'SilentlyContinue';
Set-ItemProperty -LiteralPath $key -Name 'ConfigureStartPins' -Value $json -Type 'String';

# Newer versions of Windows 11 ignore the value above and read this policy (24H2 and later have it).
$key = 'Registry::HKLM\SOFTWARE\Policies\Microsoft\Windows\Explorer';
New-Item -Path $key -ItemType 'Directory' -ErrorAction 'SilentlyContinue';
Set-ItemProperty -LiteralPath $key -Name 'ConfigureStartPins' -Value 1 -Type 'DWord';
Set-ItemProperty -LiteralPath $key -Name 'ConfigureStartPinsJSON' -Value $json -Type 'ExpandString';
