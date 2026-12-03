# Builds icebath.exe in this source checkout and publishes it
[CmdletBinding(PositionalBinding = $false)]
param(
    # Build, publish nothing
    [switch]$BuildOnly,
    [Parameter(ValueFromRemainingArguments = $true)]
    [string[]]$Rest = @()
)

$ErrorActionPreference = 'Stop'
$root = $PSScriptRoot

if (-not (Get-Command go -CommandType Application -ErrorAction SilentlyContinue)) {
    Write-Host 'x  Building icebath needs Go, the version go.mod names or newer: https://go.dev/dl' -ForegroundColor Red
    exit 1
}

Write-Host "-> Building icebath in $root" -ForegroundColor Cyan
$staged = Join-Path $root '.icebath.build.exe'
$program = Join-Path $root 'icebath.exe'
Push-Location $root
$env:CGO_ENABLED = '0'
try {
    & go build -tags goolm -trimpath -ldflags '-s -w' -o $staged ./cmd/icebath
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
