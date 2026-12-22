$ErrorActionPreference = 'Stop'

$toolsDir = Split-Path -Parent $MyInvocation.MyCommand.Definition
$program = Join-Path $toolsDir 'icebath.exe'

$built = @(@ARCHITECTURES@)

# Read native OS architecture to avoid WOW64 shell emulation.
try {
  $os = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString()
} catch {
  $os = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment').PROCESSOR_ARCHITECTURE
}
switch ($os) {
  'Arm64' { $arch = 'arm64' }
  'X64' { $arch = 'amd64' }
  'AMD64' { $arch = 'amd64' }
  default { throw "Unsupported Windows architecture: $os." }
}
if ($built -notcontains $arch) {
  if ($arch -eq 'arm64' -and $built -contains 'amd64') {
    Write-Warning 'No ARM64 build is available for this release; installing the x64 build under Windows emulation.'
    $arch = 'amd64'
  } else {
    throw "Unsupported Windows architecture: $os."
  }
}

# Windows locks a running program, so an icebath server that still runs from this package, as after a reinstall, stops before the
# program is replaced. A background service started by Windows starts the new program again on its own.
$running = @(Get-Process -Name 'icebath' -ErrorAction SilentlyContinue | Where-Object { $_.Path -and $_.Path -ieq $program })
if ($running.Count -gt 0) {
  $running | Stop-Process -Force -ErrorAction SilentlyContinue
  $running | Wait-Process -Timeout 30 -ErrorAction SilentlyContinue
  Write-Host "Stopped the icebath server that ran from this package (PID $($running.Id -join ', ')). If no background service starts it again, run icebath once the install finishes."
}

switch ($arch) {
@DOWNLOADS@
}
if (-not (Test-Path -LiteralPath $program -PathType Leaf)) {
  throw "Missing icebath.exe in $arch release archive."
}

# Write install metadata stamp for icebath self-update and uninstall tracking.
$completed = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
$stamp = "method=chocolatey`nversion=@TAG@`ncommit=@COMMIT@`ncompleted=$completed`n"
[System.IO.File]::WriteAllText((Join-Path $toolsDir '.icebath-install'), $stamp, (New-Object System.Text.UTF8Encoding $false))
