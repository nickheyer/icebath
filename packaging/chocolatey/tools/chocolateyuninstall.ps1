$ErrorActionPreference = 'Stop'

$toolsDir = Split-Path -Parent $MyInvocation.MyCommand.Definition
$program = Join-Path $toolsDir 'icebath.exe'

$running = @(Get-Process -Name 'icebath' -ErrorAction SilentlyContinue | Where-Object { $_.Path -and $_.Path -ieq $program })
if ($running.Count -gt 0) {
  throw "icebath is currently running from this package (PID $($running.Id -join ', ')). Close all icebath terminals, stop the server, and retry."
}

Write-Host 'User data (settings, sessions, and keys) remains on disk. Run /uninstall inside icebath to remove it.'
