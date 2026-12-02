# Packs the Chocolatey package of a stable release into a folder: the nuspec and the install script filled from the tag, its commit, the
# commit this packaging is of, the copyright of its LICENSE and every Windows archive its checksums list
param(
  [Parameter(Mandatory)][string]$Tag,
  [Parameter(Mandatory)][string]$Checksums,
  [Parameter(Mandatory)][string]$Commit,
  [Parameter(Mandatory)][string]$Source,
  [Parameter(Mandatory)][string]$Out
)
$ErrorActionPreference = 'Stop'

if ($Tag -notmatch '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$') {
  throw "pack: $Tag is no stable release tag vX.Y.Z, and only stable releases go to Chocolatey."
}
foreach ($given in @($Commit, $Source)) {
  if ($given -notmatch '^[0-9a-f]{40}$') { throw "pack: $given is no commit of 40 hex digits." }
}
$version = $Tag.Substring(1)
$root = (Resolve-Path (Join-Path $PSScriptRoot '..\..')).Path
$copyright = Get-Content (Join-Path $root 'LICENSE') | Where-Object { $_ -like 'Copyright*' } | Select-Object -First 1
if (-not $copyright) { throw "pack: $root\LICENSE has no Copyright line." }

# Every Windows archive the checksums list
$prefix = "icebath_${version}_windows_"
$built = @()
$cases = @()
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
  $sum = $fields[0].ToLowerInvariant()
  $built += "'$arch'"
  $cases += "  '$arch' {"
  $cases += "    Install-ChocolateyZipPackage -PackageName `$env:ChocolateyPackageName -UnzipLocation `$toolsDir -Url '$url' -Checksum '$sum' -ChecksumType 'sha256' -Url64bit '$url' -Checksum64 '$sum' -ChecksumType64 'sha256'"
  $cases += "  }"
}
if ($cases.Count -eq 0) { throw "pack: $Checksums lists no Windows archive ${prefix}<arch>.zip." }

$work = Join-Path ([IO.Path]::GetTempPath()) "icebath-chocolatey-$version"
Remove-Item -Recurse -Force $work -ErrorAction SilentlyContinue
New-Item -ItemType Directory -Force -Path (Join-Path $work 'tools') | Out-Null
Copy-Item (Join-Path $PSScriptRoot 'icebath.nuspec') $work
Copy-Item (Join-Path $PSScriptRoot 'tools\*.ps1') (Join-Path $work 'tools')

$utf8 = New-Object System.Text.UTF8Encoding $false
foreach ($file in @((Join-Path $work 'icebath.nuspec'), (Join-Path $work 'tools\chocolateyinstall.ps1'), (Join-Path $work 'tools\chocolateyuninstall.ps1'))) {
  $text = [IO.File]::ReadAllText($file)
  $text = $text.Replace('@ARCHITECTURES@', ($built -join ', ')).Replace('@DOWNLOADS@', ($cases -join "`r`n"))
  $text = $text.Replace('@VERSION@', $version).Replace('@TAG@', $Tag).Replace('@COMMIT@', $Commit).Replace('@SOURCE@', $Source)
  $text = $text.Replace('@COPYRIGHT@', [Security.SecurityElement]::Escape($copyright))
  if ($text -cmatch '@[A-Z0-9_]+@') { throw "pack: $file keeps the marker $($Matches[0])." }
  [IO.File]::WriteAllText($file, $text, $utf8)
}

$download = 'Install-Chocolatey(Zip|Vsix)?Package|Install-ChocolateyPowershellCommand|Get-ChocolateyWebFile|Get-WebFile|Get-FtpFile'
$checked = "^\s*Install-ChocolateyZipPackage -PackageName \`$env:ChocolateyPackageName -UnzipLocation \`$toolsDir -Url 'https://\S+' -Checksum '[0-9a-f]{64}' -ChecksumType 'sha256' -Url64bit 'https://\S+' -Checksum64 '[0-9a-f]{64}' -ChecksumType64 'sha256'\s*`$"
foreach ($file in Get-ChildItem (Join-Path $work 'tools') -Filter '*.ps1') {
  foreach ($line in [IO.File]::ReadAllLines($file.FullName)) {
    if ($line -match $download -and $line -notmatch $checked) {
      throw "pack: $($file.Name) downloads in a form the validator of the community repository does not read as checked: $($line.Trim())"
    }
  }
}

New-Item -ItemType Directory -Force -Path $Out | Out-Null
choco pack (Join-Path $work 'icebath.nuspec') --outputdirectory $Out
if ($LASTEXITCODE -ne 0) { throw "pack: choco pack failed ($LASTEXITCODE)." }
Write-Host "pack: icebath $version with the archives $(($seen.Keys | Sort-Object) -join ', ') in $Out"
