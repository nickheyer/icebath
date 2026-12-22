$ErrorActionPreference = 'Stop'

$toolsDir = Split-Path -Parent $MyInvocation.MyCommand.Definition
$program = Join-Path $toolsDir 'icebath.exe'

# Windows locks a running program, so the icebath server that runs from this package stops before Chocolatey upgrades or removes it. A
# background service started by Windows starts the upgraded program again on its own.
$running = @(Get-Process -Name 'icebath' -ErrorAction SilentlyContinue | Where-Object { $_.Path -and $_.Path -ieq $program })
if ($running.Count -gt 0) {
  $running | Stop-Process -Force -ErrorAction SilentlyContinue
  $running | Wait-Process -Timeout 30 -ErrorAction SilentlyContinue
  Write-Host "Stopped the icebath server that ran from this package (PID $($running.Id -join ', ')). If no background service starts it again after an upgrade, run icebath once the upgrade finishes."
}
