# Builds and installs icebath.exe from this source checkout
[CmdletBinding(PositionalBinding = $false)]
param(
    # Build only without installing
    [switch]$BuildOnly,
    [Parameter(ValueFromRemainingArguments = $true)]
    [string[]]$Rest = @()
)

$ErrorActionPreference = 'Stop'
$root = $PSScriptRoot

if (-not (Get-Command go -CommandType Application -ErrorAction SilentlyContinue)) {
    Write-Host 'x  Go v1.27 or later is required to build icebath: https://go.dev/dl' -ForegroundColor Red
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
            # Move locked running binary aside using the swap_windows.go naming convention for later cleanup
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
