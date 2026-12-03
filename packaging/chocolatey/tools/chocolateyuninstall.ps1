$ErrorActionPreference = 'Stop'

$toolsDir = Split-Path -Parent $MyInvocation.MyCommand.Definition
$program = Join-Path $toolsDir 'icebath.exe'

$running = @(Get-Process -Name 'icebath' -ErrorAction SilentlyContinue | Where-Object { $_.Path -and $_.Path -ieq $program })
if ($running.Count -gt 0) {
  throw "icebath runs from this package (process $($running.Id -join ', ')), and Windows keeps a running program from being removed. Close every icebath terminal and stop its server, then try again."
}

Write-Host 'What icebath keeps (settings, sessions, keys) stays on this computer. /uninstall in icebath removes it too.'
