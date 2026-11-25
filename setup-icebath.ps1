# Builds icebath.exe in this source checkout and publishes it: the checkout on the user PATH, so a terminal runs the program built here,
# and the stamp in the checkout that tells icebath, its updates and its uninstall that it is one. The publishing is scripts\install.ps1 of
# this checkout with -Checkout, so it puts the PATH entry where an install of a release would. Any other option goes on to install.ps1,
# such as -NoModifyPath.
[CmdletBinding(PositionalBinding = $false)]
param(
    # Build, publish nothing
    [switch]$BuildOnly,
    # full (the default), noextras or core
    [ValidateSet('full', 'noextras', 'core')]
    [string]$Tier = 'full',
    [Parameter(ValueFromRemainingArguments = $true)]
    [string[]]$Rest = @()
)

$ErrorActionPreference = 'Stop'
$root = $PSScriptRoot

$tags = @{ full = 'goolm'; noextras = 'goolm icebath_noextras'; core = 'goolm icebath_core' }[$Tier]
if (-not (Get-Command go -CommandType Application -ErrorAction SilentlyContinue)) {
    Write-Host 'x  Building icebath needs Go, the version go.mod names or newer: https://go.dev/dl' -ForegroundColor Red
    exit 1
}

Write-Host "-> Building icebath ($Tier) in $root" -ForegroundColor Cyan
$staged = Join-Path $root '.icebath.build.exe'
$program = Join-Path $root 'icebath.exe'
Push-Location $root
$env:CGO_ENABLED = '0'
try {
    & go build -tags $tags -trimpath -ldflags '-s -w' -o $staged ./cmd/icebath
    if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
    if (Test-Path -LiteralPath $program) {
        try {
            [IO.File]::Delete($program)
        } catch {
            # Windows keeps a running program's file: it goes aside as swap_windows.go names it, swept once nothing runs it
            [IO.File]::Move($program, "$program.old-$([DateTimeOffset]::UtcNow.ToUnixTimeMilliseconds() * 1000000)")
        }
    }
    [IO.File]::Move($staged, $program)
} finally {
    if (Test-Path -LiteralPath $staged) { Remove-Item -LiteralPath $staged -Force }
    Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue
    Pop-Location
}
Write-Host "ok Built $program" -ForegroundColor Green

if ($BuildOnly) { exit 0 }
& (Join-Path $root 'scripts\install.ps1') -Checkout $root @Rest
exit $LASTEXITCODE
