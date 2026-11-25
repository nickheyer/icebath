# Packs the Chocolatey package of a stable release into a folder: the nuspec and the install script filled from the tag, its commit, the
# copyright of its LICENSE and every Windows archive of the full tier its checksums list
param(
  [Parameter(Mandatory)][string]$Tag,
  [Parameter(Mandatory)][string]$Checksums,
  [Parameter(Mandatory)][string]$Commit,
  [Parameter(Mandatory)][string]$Out
)
$ErrorActionPreference = 'Stop'

if ($Tag -notmatch '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$') {
  throw "pack: $Tag is no stable release tag vX.Y.Z, and only stable releases go to Chocolatey."
}
if ($Commit -notmatch '^[0-9a-f]{40}$') {
  throw "pack: $Commit is no commit of 40 hex digits."
}
$version = $Tag.Substring(1)
$root = (Resolve-Path (Join-Path $PSScriptRoot '..\..')).Path
$copyright = Get-Content (Join-Path $root 'LICENSE') | Where-Object { $_ -like 'Copyright*' } | Select-Object -First 1
if (-not $copyright) { throw "pack: $root\LICENSE has no Copyright line." }

# Every Windows archive of the full tier the checksums list, as the lines of the table of the install script
$prefix = "icebath_${version}_windows_"
$lines = @()
$seen = @{}
foreach ($line in Get-Content $Checksums) {
  $fields = -split $line
  if ($fields.Count -ne 2) { continue }
  $name = $fields[1].TrimStart('*')
  if (-not ($name.StartsWith($prefix) -and $name.EndsWith('.zip'))) { continue }
  $arch = $name.Substring($prefix.Length, $name.Length - $prefix.Length - 4)
  if ($arch -notin @('amd64', 'arm64')) { throw "pack: $name is of the architecture $arch, which the install script does not pick." }
  if ($fields[0] -notmatch '^[0-9A-Fa-f]{64}$') { throw "pack: the digest of $name is no SHA-256." }
  if ($seen.ContainsKey($arch)) { throw "pack: $Checksums lists $name twice." }
  $seen[$arch] = $true
  $url = "https://github.com/nickheyer/icebath/releases/download/$Tag/$name"
  $lines += "  '$arch' = @{ Url = '$url'; Checksum = '$($fields[0].ToLowerInvariant())' }"
}
if ($lines.Count -eq 0) { throw "pack: $Checksums lists no Windows archive ${prefix}<arch>.zip." }

$work = Join-Path ([IO.Path]::GetTempPath()) "icebath-chocolatey-$version"
Remove-Item -Recurse -Force $work -ErrorAction SilentlyContinue
New-Item -ItemType Directory -Force -Path (Join-Path $work 'tools') | Out-Null
Copy-Item (Join-Path $PSScriptRoot 'icebath.nuspec') $work
Copy-Item (Join-Path $PSScriptRoot 'tools\*.ps1') (Join-Path $work 'tools')

$utf8 = New-Object System.Text.UTF8Encoding $false
foreach ($file in @((Join-Path $work 'icebath.nuspec'), (Join-Path $work 'tools\chocolateyinstall.ps1'), (Join-Path $work 'tools\chocolateyuninstall.ps1'))) {
  $text = [IO.File]::ReadAllText($file)
  $text = $text.Replace('@ARCHIVES@', ($lines -join "`n")).Replace('@VERSION@', $version).Replace('@TAG@', $Tag).Replace('@COMMIT@', $Commit)
  $text = $text.Replace('@COPYRIGHT@', [Security.SecurityElement]::Escape($copyright))
  if ($text -cmatch '@[A-Z0-9_]+@') { throw "pack: $file keeps the marker $($Matches[0])." }
  [IO.File]::WriteAllText($file, $text, $utf8)
}

New-Item -ItemType Directory -Force -Path $Out | Out-Null
choco pack (Join-Path $work 'icebath.nuspec') --outputdirectory $Out
if ($LASTEXITCODE -ne 0) { throw "pack: choco pack failed ($LASTEXITCODE)." }
Write-Host "pack: icebath $version with the archives $(($seen.Keys | Sort-Object) -join ', ') in $Out"
