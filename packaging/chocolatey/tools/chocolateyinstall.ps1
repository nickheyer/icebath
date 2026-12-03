$ErrorActionPreference = 'Stop'

$toolsDir = Split-Path -Parent $MyInvocation.MyCommand.Definition
$program = Join-Path $toolsDir 'icebath.exe'

# The architectures this release has a Windows archive for
$built = @(@ARCHITECTURES@)

# The architecture of Windows itself, which a shell run under emulation does not change
try {
  $os = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString()
} catch {
  $os = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment').PROCESSOR_ARCHITECTURE
}
switch ($os) {
  'Arm64' { $arch = 'arm64' }
  'X64' { $arch = 'amd64' }
  'AMD64' { $arch = 'amd64' }
  default { throw "icebath has no build for Windows on $os." }
}
if ($built -notcontains $arch) {
  if ($arch -eq 'arm64' -and $built -contains 'amd64') {
    Write-Warning 'This release of icebath has no build for ARM64, so the x64 build is installed and runs under the emulation of Windows.'
    $arch = 'amd64'
  } else {
    throw "This release of icebath has no build for Windows on $os."
  }
}

$running = @(Get-Process -Name 'icebath' -ErrorAction SilentlyContinue | Where-Object { $_.Path -and $_.Path -ieq $program })
if ($running.Count -gt 0) {
  throw "icebath runs from this package (process $($running.Id -join ', ')), and Windows keeps a running program from being replaced. Close every icebath terminal and stop its server, then try again."
}

switch ($arch) {
@DOWNLOADS@
}
if (-not (Test-Path -LiteralPath $program -PathType Leaf)) {
  throw "The archive of icebath for $arch holds no icebath.exe."
}

# The stamp icebath reads to know Chocolatey installed it, which version and when
$completed = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
$stamp = "method=chocolatey`nversion=@TAG@`ncommit=@COMMIT@`ncompleted=$completed`n"
[System.IO.File]::WriteAllText((Join-Path $toolsDir '.icebath-install'), $stamp, (New-Object System.Text.UTF8Encoding $false))
