$ErrorActionPreference = 'Stop'

$toolsDir = Split-Path -Parent $MyInvocation.MyCommand.Definition
$program = Join-Path $toolsDir 'icebath.exe'

# The background service icebath writes for a settings folder runs <settings folder>\service\server.vbs, which starts the program its
# shell.Run line names. The scheduled tasks and Startup folder entries whose launcher starts this package's program go with the program, since they
# would start a program that no longer exists, and so do the profile launchers that start it.
function Test-Launcher([string]$Path) {
  if (-not $Path -or -not (Test-Path -LiteralPath $Path -PathType Leaf)) { return $false }
  $found = [regex]::Match([IO.File]::ReadAllText($Path), '(?m)^  code = shell\.Run\("""([^"\r\n]*)""", 0, True\)\r?$')
  return $found.Success -and ($found.Groups[1].Value -ieq $program)
}
$launchers = @()
try {
  foreach ($task in @(Get-ScheduledTask -ErrorAction SilentlyContinue | Where-Object { $_.TaskName -like 'icebath*' })) {
    foreach ($action in @($task.Actions)) {
      $named = [regex]::Match([string]$action.Arguments, '"([^"]+\\service\\server\.vbs)"')
      if ($named.Success -and (Test-Launcher $named.Groups[1].Value)) {
        Stop-ScheduledTask -TaskName $task.TaskName -TaskPath $task.TaskPath -ErrorAction SilentlyContinue
        Unregister-ScheduledTask -TaskName $task.TaskName -TaskPath $task.TaskPath -Confirm:$false -ErrorAction SilentlyContinue
        $launchers += $named.Groups[1].Value
        Write-Host "Deleted the scheduled task $($task.TaskName), which started this package's icebath program."
      }
    }
  }
} catch {
  Write-Warning "The scheduled tasks could not be read, so a task that starts icebath may remain: $($_.Exception.Message)"
}
$startup = [Environment]::GetFolderPath('Startup')
if ($startup -and (Test-Path -LiteralPath $startup)) {
  foreach ($entry in @(Get-ChildItem -LiteralPath $startup -Filter 'icebath*.vbs' -File -ErrorAction SilentlyContinue)) {
    try {
      $text = [IO.File]::ReadAllText($entry.FullName)
      $named = [regex]::Match($text, '(?m)^If Not files\.FileExists\("([^"\r\n]*)"\) Then WScript\.Quit 0\r?$')
      if ($text.StartsWith("' Written by icebath") -and $named.Success -and (Test-Launcher $named.Groups[1].Value)) {
        Remove-Item -LiteralPath $entry.FullName -Force -ErrorAction SilentlyContinue
        $launchers += $named.Groups[1].Value
        Write-Host "Removed the Startup folder entry $($entry.FullName), which started this package's icebath program."
      }
    } catch {
      Write-Warning "The Startup folder entry $($entry.FullName) could not be read, so it stays: $($_.Exception.Message)"
    }
  }
}

# Windows locks a running program, so the icebath server that still runs from this package stops before Chocolatey removes it.
$running = @(Get-Process -Name 'icebath' -ErrorAction SilentlyContinue | Where-Object { $_.Path -and $_.Path -ieq $program })
if ($running.Count -gt 0) {
  $running | Stop-Process -Force -ErrorAction SilentlyContinue
  $running | Wait-Process -Timeout 30 -ErrorAction SilentlyContinue
  Write-Host "Stopped the icebath server that ran from this package (PID $($running.Id -join ', '))."
}
foreach ($launcher in $launchers) { Remove-Item -LiteralPath $launcher -Force -ErrorAction SilentlyContinue }

$bin = Join-Path $env:USERPROFILE '.local\bin'
if (Test-Path -LiteralPath $bin) {
  foreach ($file in @(Get-ChildItem -LiteralPath $bin -Filter '*.bat' -File -ErrorAction SilentlyContinue)) {
    try {
      $text = [IO.File]::ReadAllText($file.FullName)
      if ($text -match '(?m)^rem icebath launcher ' -and $text.IndexOf('"' + $program + '"', [StringComparison]::OrdinalIgnoreCase) -ge 0) {
        Remove-Item -LiteralPath $file.FullName -Force -ErrorAction SilentlyContinue
        Write-Host "Removed the profile launcher $($file.FullName), which started this package's icebath program."
      }
    } catch {
      Write-Warning "The file $($file.FullName) could not be read, so it stays: $($_.Exception.Message)"
    }
  }
}

$settings = $env:ICEBATH_HOME
if (-not $settings) { $settings = Join-Path ([Environment]::GetFolderPath('ApplicationData')) 'icebath' }
Write-Host "Settings, sessions, and keys stay in $settings. Delete that folder to remove them too."
