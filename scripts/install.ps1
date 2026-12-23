# Installs icebath on Windows: downloads and verifies the requested release (signature + SHA-256),
# installs icebath.exe, adds it to the user PATH, registers Apps & Features, and writes the install stamp.
# Usage: irm https://icebath.app | iex
# With options: & ([scriptblock]::Create((irm https://icebath.app))) -Channel main
# On Linux/macOS, delegates to install.sh with matching options.
# Keep stamp/layout/key behavior in sync with internal/install/*.go.
[CmdletBinding(PositionalBinding = $false)]
param(
    # Follow a release channel: stable (default), main, or an archive channel such as canary
    [string]$Channel = $env:ICEBATH_INSTALL_CHANNEL,
    # Install a specific release version (e.g., 1.4.2)
    [string]$Version = $env:ICEBATH_VERSION,
    # Install directory (default: %LOCALAPPDATA%\Programs\icebath)
    [string]$Dir = $env:ICEBATH_INSTALL_DIR,
    # GitHub repository URL for releases
    [string]$Repository = $env:ICEBATH_REPO_URL,
    # Install offline from a directory containing the archive, checksums.txt, and checksums.txt.sig
    [string]$From = $env:ICEBATH_INSTALL_FROM,
    # Install a binary built in a local source checkout (used by setup-icebath.ps1)
    [string]$Checkout = '',
    # Programs to leave out: the server removes them from the profile it starts on, once, after this install
    [string[]]$Without = @(),
    # Equivalent to -Without chromium
    [switch]$SkipBrowser,
    # Equivalent to -Without cua-driver
    [switch]$SkipComputerUse,
    # Add the install folder to the user PATH
    [switch]$ModifyPath,
    # Skip signature verification and verify by SHA-256 checksum only
    [switch]$InsecureSkipSignature,
    # HTTP/HTTPS proxy URL (e.g., http://proxy:3128), by default the system proxy
    [string]$Proxy = '',
    # Suppress non-error output
    [switch]$Quiet
)

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

# Default release repository, channel archive, site URL, and limits (in sync with internal/install)
$DefaultRepository = 'https://github.com/lotekrelay/icebath'
$ChannelArchive = 'https://raw.githubusercontent.com/lotekrelay/icebath/main/releases'
$Site = 'https://icebath.app'
$StampName = '.icebath-install'
# Registry key name under HKCU\...\Uninstall (referenced by stamp 'apps=' line)
$AppsName = 'icebath'
# Max allowed binary size inside a release archive (matches internal/install/release.go)
$ProgramLimit = 1GB

# Trusted release signing keys (must match internal/install/keys.go): Added/Retired dates (YYYY-MM-DD) and PKIX PEM
$TrustedKeys = @(
    @{ Added = '2026-12-02'; Retired = ''; Pem = @'
-----BEGIN PUBLIC KEY-----
MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEB0FbRI6v8AkU97VfEzjV9ZL0GzHO
Gu2U0jbZgXOTyoh08BHB7gOExFpQGHlt6LBF2fvVFASqJD/ROTqzFoXWAw==
-----END PUBLIC KEY-----
'@ }
)

# Only exit the process when invoked as a file, since iex runs in the caller's interactive session
$script:RunAsFile = [bool]$PSCommandPath
$script:OnWindows = ($PSVersionTable.PSVersion.Major -lt 6) -or $IsWindows
$script:Work = $null
$script:Token = ''
$script:Stay = $false
$script:WebProxy = $null

function Write-Step([string]$Text) { if (-not $Quiet) { Write-Host "-> $Text" -ForegroundColor Cyan } }
function Write-Good([string]$Text) { if (-not $Quiet) { Write-Host "ok $Text" -ForegroundColor Green } }
function Write-Note([string]$Text) { if (-not $Quiet) { Write-Host "   $Text" } }
function Write-Warn([string]$Text) { Write-Host "!  $Text" -ForegroundColor Yellow }

# Throw an exception caught by the top-level handler to abort installation
function Stop-Install([string]$Text) { throw [System.Exception]::new($Text) }

function Test-Shape([string]$Text, [string]$Shape) { return [bool]($Text -cmatch $Shape) }

# Delegate to install.sh on Linux/macOS (local file beside this script, or downloaded from $Site)
function Invoke-UnixInstall {
    $arguments = @()
    if ($Channel) { $arguments += @('--channel', $Channel) }
    if ($Version) { $arguments += @('--version', $Version) }
    if ($Dir) { $arguments += @('--dir', $Dir) }
    if ($Repository) { $arguments += @('--repository', $Repository) }
    if ($From) { $arguments += @('--from', $From) }
    if ($Checkout) { $arguments += @('--checkout', $Checkout) }
    foreach ($name in $Without) { $arguments += @('--without', $name) }
    if ($SkipBrowser) { $arguments += '--skip-browser' }
    if ($SkipComputerUse) { $arguments += '--skip-computer-use' }
    if ($ModifyPath) { $arguments += '--modify-path' }
    if ($InsecureSkipSignature) { $arguments += '--insecure-skip-signature' }
    if ($Quiet) { $arguments += '--quiet' }
    if ($Proxy) { $env:https_proxy = $Proxy; $env:http_proxy = $Proxy }
    $unix = $null
    if ($PSScriptRoot -and (Test-Path -LiteralPath (Join-Path $PSScriptRoot 'install.sh'))) {
        $unix = Join-Path $PSScriptRoot 'install.sh'
    } else {
        $script:Work = New-Work
        $unix = Join-Path $script:Work 'install.sh'
        $answer = Invoke-Http "$Site/install.sh" $unix
        if ($answer.Status -lt 200 -or $answer.Status -ge 300) { Stop-Install "Failed to download install.sh from $Site. $(Get-Unreached $answer)" }
    }
    & /bin/sh $unix @arguments
    return $LASTEXITCODE
}

# Create a temporary directory cleaned up on exit
function New-Work {
    $path = Join-Path ([IO.Path]::GetTempPath()) ('icebath-install-' + [Guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $path | Out-Null
    return $path
}

function Get-Unreached($Answer) {
    $why = ''
    if ($Answer.Error) { $why = " ($($Answer.Error))" }
    return "Host unreachable$why. Check your internet connection or pass -Proxy."
}

# Perform one HTTP request into $OutFile. Returns Status (0 on transport failure), Error, and Headers.
function Invoke-Http([string]$Url, [string]$OutFile, [switch]$Api, [long]$Offset = 0, [switch]$Bar) {
    $request = [Net.HttpWebRequest][Net.WebRequest]::Create($Url)
    $request.UserAgent = 'icebath-install'
    $request.AllowAutoRedirect = -not $script:Stay
    $request.Timeout = 60000
    $request.ReadWriteTimeout = 120000
    if ($script:WebProxy) { $request.Proxy = $script:WebProxy }
    if ($request.Proxy) { $request.Proxy.Credentials = [Net.CredentialCache]::DefaultCredentials }
    if ($Api) {
        $request.Accept = 'application/vnd.github+json'
        $request.Headers.Add('X-GitHub-Api-Version', '2022-11-28')
        if ($script:Token) { $request.Headers.Add('Authorization', "Bearer $($script:Token)") }
    }
    if ($Offset -gt 0) { $request.AddRange($Offset) }
    $response = $null
    try {
        $response = $request.GetResponse()
    } catch {
        $failure = $_.Exception
        while ($failure -and -not ($failure -is [Net.WebException])) { $failure = $failure.InnerException }
        if ($failure -and $failure.Response) {
            $response = $failure.Response
        } else {
            $message = $_.Exception.Message
            if ($failure) { $message = $failure.Message }
            return @{ Status = 0; Error = $message; Headers = $null }
        }
    }
    try {
        $status = [int]$response.StatusCode
        $headers = $response.Headers
        if ($status -ge 200 -and $status -lt 300) {
            $mode = [IO.FileMode]::Create
            if ($Offset -gt 0 -and $status -eq 206) { $mode = [IO.FileMode]::Append }
            $total = $response.ContentLength
            if ($total -gt 0 -and $mode -eq [IO.FileMode]::Append) { $total += $Offset }
            $stream = $response.GetResponseStream()
            $file = [IO.File]::Open($OutFile, $mode, [IO.FileAccess]::Write)
            try {
                $buffer = New-Object byte[] 262144
                $shown = [DateTime]::MinValue
                while (($read = $stream.Read($buffer, 0, $buffer.Length)) -gt 0) {
                    $file.Write($buffer, 0, $read)
                    if ($Bar -and -not $Quiet -and ([DateTime]::UtcNow - $shown).TotalMilliseconds -gt 250) {
                        $shown = [DateTime]::UtcNow
                        $have = $file.Length
                        if ($total -gt 0) {
                            $ProgressPreference = 'Continue'
                            Write-Progress -Activity 'Downloading icebath' -Status ('{0:N1} of {1:N1} MB' -f ($have / 1MB), ($total / 1MB)) -PercentComplete ([Math]::Min(100, [int](100 * $have / $total)))
                        }
                    }
                }
            } finally {
                $file.Dispose()
                $stream.Dispose()
                if ($Bar) { Write-Progress -Activity 'Downloading icebath' -Completed }
            }
        }
        return @{ Status = $status; Error = ''; Headers = $headers }
    } catch {
        return @{ Status = 0; Error = $_.Exception.Message; Headers = $null }
    } finally {
        $response.Dispose()
    }
}

# Download $Url to $OutFile with up to 5 attempts and range resume
function Receive-File([string]$Url, [string]$OutFile, [switch]$Bar) {
    if (Test-Path -LiteralPath $OutFile) { Remove-Item -LiteralPath $OutFile -Force }
    $answer = $null
    for ($attempt = 1; $attempt -le 5; $attempt++) {
        $offset = 0
        if ($attempt -gt 1 -and (Test-Path -LiteralPath $OutFile)) { $offset = (Get-Item -LiteralPath $OutFile).Length }
        $answer = Invoke-Http $Url $OutFile -Offset $offset -Bar:$Bar
        if ($answer.Status -ge 200 -and $answer.Status -lt 300) { return $answer }
        # Range not satisfiable (416): file is already complete
        if ($answer.Status -eq 416 -and $offset -gt 0) { $answer.Status = 200; return $answer }
        if ($answer.Status -eq 404 -or $answer.Status -eq 410) { return $answer }
        if ($attempt -lt 5) { Start-Sleep -Seconds $attempt }
    }
    return $answer
}

# Download a release asset or abort
function Receive-ReleaseFile([string]$Url, [string]$OutFile, [string]$What, [switch]$Bar) {
    $answer = Receive-File $Url $OutFile -Bar:$Bar
    if ($answer.Status -ge 200 -and $answer.Status -lt 300) { return }
    if ($answer.Status -eq 404 -or $answer.Status -eq 410) {
        Stop-Install "Release lists $What, but it returned 404/410 from $($script:RepoWeb). Installation aborted."
    }
    if ($answer.Status -eq 0) { Stop-Install "Failed to download $What. $(Get-Unreached $answer)" }
    Stop-Install "Failed to download $What (HTTP $($answer.Status)). Try again later."
}

# Query the GitHub API and parse JSON, dropping an invalid token on 401 and retrying transient errors up to 5 times
function Invoke-GitHub([string]$Url, [switch]$Missing, [switch]$Soft) {
    $out = Join-Path $script:Work 'answer.json'
    for ($attempt = 1; ; $attempt++) {
        if (Test-Path -LiteralPath $out) { Remove-Item -LiteralPath $out -Force }
        $answer = Invoke-Http $Url $out -Api
        $status = $answer.Status
        if ($status -ge 200 -and $status -lt 300) {
            return (Get-Content -LiteralPath $out -Raw -Encoding UTF8 | ConvertFrom-Json)
        }
        if ($status -eq 401 -and $script:Token) {
            Write-Warn 'GitHub rejected GITHUB_TOKEN (401). Retrying without it.'
            $script:Token = ''
            continue
        }
        if ($status -eq 403 -or $status -eq 429) {
            $remaining = $null
            if ($answer.Headers) { $remaining = $answer.Headers['X-RateLimit-Remaining'] }
            if ($status -eq 429 -or $remaining -eq '0') {
                if ($Soft) { return $null }
                $until = ''
                $reset = $null
                if ($answer.Headers) { $reset = $answer.Headers['X-RateLimit-Reset'] }
                if ($reset) { $until = ' until ' + [DateTimeOffset]::FromUnixTimeSeconds([long]$reset).LocalDateTime.ToString('HH:mm') }
                Stop-Install "GitHub API rate limit exceeded$until. Set GITHUB_TOKEN and try again."
            }
        }
        if ($status -eq 404) {
            if ($Missing -or $Soft) { return $null }
            Stop-Install "GitHub returned 404 for $Url."
        }
        if (($status -eq 0 -or $status -ge 500) -and $attempt -lt 5) {
            Start-Sleep -Seconds $attempt
            continue
        }
        if ($Soft) { return $null }
        if ($status -eq 0) { Stop-Install "Cannot reach GitHub. $(Get-Unreached $answer)" }
        Stop-Install "GitHub returned HTTP $status for $Url. Try again later."
    }
}

# Parse GitHub HTTPS or SSH repository URL into web and API endpoints (matches internal/update)
function Read-Repository([string]$Raw) {
    $Raw = $Raw.Trim()
    if ($Raw -match '^(?:ssh://)?git@([^:/]+)[:/]([^/]+)/([^/]+?)(?:\.git)?/?$') {
        $scheme, $hostname, $owner, $name = 'https', $Matches[1], $Matches[2], $Matches[3]
    } elseif ($Raw -match '^(https?)://([^/]+)/([^/]+)/([^/]+?)(?:\.git)?/?$') {
        $scheme, $hostname, $owner, $name = $Matches[1], $Matches[2], $Matches[3], $Matches[4]
    } else {
        Stop-Install "Invalid repository URL '$Raw'; expected e.g. $DefaultRepository."
    }
    if (-not (Test-Shape $owner '^[A-Za-z0-9._-]+$') -or -not (Test-Shape $name '^[A-Za-z0-9._-]+$')) {
        Stop-Install "Invalid repository URL '$Raw'; expected e.g. $DefaultRepository."
    }
    $api = "$scheme`://$hostname/api/v3/repos/$owner/$name"
    if ($hostname -ieq 'github.com') { $api = "https://api.github.com/repos/$owner/$name" }
    if ($scheme -eq 'http') { Write-Warn "$scheme`://$hostname/$owner/$name uses plain HTTP, so downloads are neither encrypted nor authenticated in transit." }
    return @{ Web = "$scheme`://$hostname/$owner/$name"; Api = $api; Owner = $owner; Name = $name; Scheme = $scheme }
}

# Compare two semver strings, each with an optional leading 'v', as internal/install Compare does
function Compare-Version([string]$A, [string]$B) {
    $x = Split-Version $A
    $y = Split-Version $B
    for ($i = 0; $i -lt 3; $i++) {
        if ($x.Core[$i] -lt $y.Core[$i]) { return -1 }
        if ($x.Core[$i] -gt $y.Core[$i]) { return 1 }
    }
    if (-not $x.Pre -and -not $y.Pre) { return 0 }
    if (-not $x.Pre) { return 1 }
    if (-not $y.Pre) { return -1 }
    $p = $x.Pre.Split('.')
    $q = $y.Pre.Split('.')
    for ($i = 0; $i -lt [Math]::Min($p.Count, $q.Count); $i++) {
        $pn = $p[$i] -match '^[0-9]+$'
        $qn = $q[$i] -match '^[0-9]+$'
        if ($pn -and $qn) {
            if ([decimal]$p[$i] -lt [decimal]$q[$i]) { return -1 }
            if ([decimal]$p[$i] -gt [decimal]$q[$i]) { return 1 }
        } elseif ($pn) { return -1 } elseif ($qn) { return 1 } else {
            $c = [string]::CompareOrdinal($p[$i], $q[$i])
            if ($c -ne 0) { return [Math]::Sign($c) }
        }
    }
    return [Math]::Sign($p.Count - $q.Count)
}

function Split-Version([string]$Text) {
    $Text = ($Text -replace '^v', '') -replace '\+.*$', ''
    $core, $pre = $Text, ''
    $at = $Text.IndexOf('-')
    if ($at -ge 0) { $core = $Text.Substring(0, $at); $pre = $Text.Substring($at + 1) }
    $numbers = @(0, 0, 0)
    $parts = $core.Split('.')
    for ($i = 0; $i -lt [Math]::Min(3, $parts.Count); $i++) { $numbers[$i] = [decimal]$parts[$i] }
    return @{ Core = $numbers; Pre = $pre }
}

# Detect native Windows architecture even under emulation
function Get-Architecture {
    $native = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment' -ErrorAction SilentlyContinue).PROCESSOR_ARCHITECTURE
    if (-not $native) { $native = $env:PROCESSOR_ARCHITECTURE }
    switch ($native) {
        'AMD64' { return 'amd64' }
        'ARM64' { return 'arm64' }
    }
    Stop-Install "Unsupported Windows processor architecture: $native (supported: x64 and ARM64)."
}

# Release archive filename for a version and architecture
function Get-ArchiveName([string]$Tag, [string]$Arch) {
    return "icebath_{0}_windows_{1}.zip" -f ($Tag -replace '^v', ''), $Arch
}

# Fetch and verify a file from the channel archive (checksum and signature), returning $null on 404/410
function Read-ArchiveFile([string]$Key, [string]$Digest) {
    if (-not (Test-Shape $Key '^[A-Za-z0-9._/-]+$') -or $Key.Contains('..')) { Stop-Install "Invalid channel archive path: $Key" }
    $out = Join-Path $script:Work ('archive-' + ($Key -replace '[/]', '-'))
    $script:Stay = $true
    try {
        $answer = Receive-File "$ChannelArchive/$Key" $out
        if ($answer.Status -eq 404 -or $answer.Status -eq 410) { return $null }
        if ($answer.Status -eq 0) { Stop-Install "Cannot reach channel archive. $(Get-Unreached $answer)" }
        if ($answer.Status -lt 200 -or $answer.Status -ge 300) { Stop-Install "Channel archive returned HTTP $($answer.Status) for $Key." }
        if ($Digest -and (Get-FileHash -LiteralPath $out -Algorithm SHA256).Hash.ToLowerInvariant() -ne $Digest) {
            Stop-Install "Checksum mismatch for channel archive file $Key. Installation aborted."
        }
        if ($TrustedKeys.Count -gt 0 -and -not $InsecureSkipSignature) {
            $answer = Receive-File "$ChannelArchive/$Key.sig" "$out.sig"
            if ($answer.Status -lt 200 -or $answer.Status -ge 300) { Stop-Install "Channel archive file $Key is missing a .sig signature. Installation aborted." }
            Assert-Signature $out "$out.sig" $null "channel archive file $Key"
        }
    } finally {
        $script:Stay = $false
    }
    return (Get-Content -LiteralPath $out -Raw -Encoding UTF8 | ConvertFrom-Json)
}

# Fetch and validate a channel record (matches internal/update/archive.go)
function Read-ChannelRecord([string]$Name) {
    $record = Read-ArchiveFile "channels/$Name.json" ''
    if (-not $record) { Stop-Install "Unknown channel '$Name'. Available channels: stable, main, or those in $ChannelArchive/channels." }
    if ($record.schema -ne 1) { Stop-Install "Channel '$Name' uses an unsupported schema version. Update via the stable channel first." }
    if ($record.name -cne $Name) { Stop-Install "Channel record for '$Name' belongs to another channel. Installation aborted." }
    if ($record.repository -ine "$($script:Repo.Owner)/$($script:Repo.Name)") { Stop-Install "Channel '$Name' belongs to a different repository than $($script:RepoWeb)." }
    if ($record.state -cne 'active' -and $record.state -cne 'retired') { Stop-Install "Channel '$Name' has an invalid state." }
    if ($record.policy -ceq 'branch') {
        $branch = [string]$record.branch
        if (-not $branch -or $branch.Contains('..') -or $branch.StartsWith('-') -or -not (Test-Shape $branch '^[A-Za-z0-9._/-]+$')) {
            Stop-Install "Channel '$Name' references an invalid branch name."
        }
    } elseif ($record.policy -cne 'release') {
        Stop-Install "Channel '$Name' has an unsupported delivery policy."
    }
    foreach ($head in @($record.head, $(if ($record.retired) { $record.retired.head } else { $null }))) {
        if ($head -and -not (Test-Head $head)) { Stop-Install "Channel '$Name' has an invalid head reference." }
    }
    return $record
}

# Validate channel head object (sequence, manifest path, sha256)
function Test-Head($Head) {
    return ($Head -and [long]$Head.sequence -gt 0 -and (Test-Shape ([string]$Head.manifest) '^channel-builds/[0-9a-f]{32}/build\.json$') -and
        (Test-Shape ([string]$Head.sha256) '^[0-9a-f]{64}$'))
}

# Find the newest published release targeting $Branch (including prereleases)
function Find-Branched([string]$Branch) {
    $best = $null
    for ($page = 1; $page -le 10; $page++) {
        $releases = @(Invoke-GitHub "$($script:Repo.Api)/releases?per_page=100&page=$page")
        foreach ($release in $releases) {
            if ($release.draft -or $release.target_commitish -cne $Branch) { continue }
            if (-not $best -or [DateTimeOffset]$release.published_at -gt [DateTimeOffset]$best.published_at) { $best = $release }
        }
        if ($releases.Count -lt 100) { break }
    }
    if (-not $best) { Stop-Install "No published release found for branch '$Branch' in $($script:RepoWeb)." }
    return $best.tag_name
}

# Resolve release tag for an archive channel, following retired channel redirects
function Resolve-ArchiveChannel([string]$Asked) {
    $record = Read-ChannelRecord $Asked
    $terminal, $head, $minimum, $target = $record, $record.head, '', $Asked
    if ($record.state -ceq 'retired') {
        $destination = [string]$record.retired.destination
        $minimum = [string]$record.retired.minimum
        if (-not (Test-Shape $destination '^[a-z0-9]+(-[a-z0-9]+)*$') -or -not $minimum -or -not (Test-Head $record.retired.head)) {
            Stop-Install "Retired channel '$Asked' is missing a valid destination."
        }
        if ($destination -ceq $Asked) { Stop-Install "Retired channel '$Asked' points to itself." }
        Write-Note "Channel '$Asked' is retired, so the installer follows '$destination' instead."
        $script:ChannelName = $destination
        if ($destination -ceq 'stable' -or $destination -ceq 'main') { return (Resolve-Tag $destination) }
        $terminal = Read-ChannelRecord $destination
        if ($terminal.state -cne 'active' -or $terminal.policy -cne 'release' -or -not (Test-Head $terminal.head)) {
            Stop-Install "Channel '$Asked' redirects to '$destination', which does not publish releases."
        }
        if ([long]$record.retired.head.sequence -gt [long]$terminal.head.sequence) { Stop-Install "Channel '$Asked' references a build sequence newer than '$destination' has published." }
        $head, $target = $record.retired.head, $destination
    }
    if ($terminal.policy -ceq 'branch') { return (Find-Branched ([string]$terminal.branch)) }
    if (-not (Test-Head $head)) { Stop-Install "Channel '$target' has not published any builds yet." }
    $manifest = Read-ArchiveFile ([string]$head.manifest) ([string]$head.sha256)
    if (-not $manifest) { Stop-Install "Build manifest for channel '$target' is missing from the channel archive." }
    if ($manifest.schema -ne 1 -or $manifest.channel -cne $target -or [long]$manifest.sequence -ne [long]$head.sequence -or
        $manifest.repository -ine "$($script:Repo.Owner)/$($script:Repo.Name)") {
        Stop-Install "Build manifest for channel '$target' failed validation. Installation aborted."
    }
    $tag, $built = [string]$manifest.tag, [string]$manifest.version
    if (-not (Test-Shape ([string]$manifest.commit) '^[0-9a-f]{40}$') -or -not $tag -or
        -not (Test-Shape ($built -replace '^v', '') '^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$') -or ($tag -replace '^v', '') -cne ($built -replace '^v', '')) {
        Stop-Install "Build manifest for channel '$target' has inconsistent commit, tag, or version."
    }
    if ($minimum -and (Compare-Version $built $minimum) -lt 0) { Stop-Install "Retired channel '$Asked' redirected to $target $built, which is older than minimum version $minimum." }
    $script:Commit = [string]$manifest.commit
    return $tag
}

# Resolve release tag from explicit -Version or channel name
function Resolve-Tag([string]$Name) {
    if ($Version) { return "v$Version" }
    switch -CaseSensitive ($Name) {
        'stable' {
            $latest = Invoke-GitHub "$($script:Repo.Api)/releases/latest" -Missing
            if (-not $latest) { Stop-Install "No stable release published yet in $($script:RepoWeb). Pass -Channel main for the latest build." }
            if ($latest.draft -or $latest.prerelease -or -not (Test-Shape ([string]$latest.tag_name) '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$')) {
                Stop-Install "Latest release $($latest.tag_name) in $($script:RepoWeb) is not a valid stable release."
            }
            return [string]$latest.tag_name
        }
        'main' { return (Find-Branched 'main') }
    }
    return (Resolve-ArchiveChannel $Name)
}

# Decode PEM block to DER bytes
function ConvertFrom-Pem([string]$Pem) {
    $body = ($Pem -split "`r?`n" | Where-Object { $_ -and $_ -notmatch '^-----' }) -join ''
    return [Convert]::FromBase64String($body)
}

# Convert ASN.1 DER ECDSA P-256 signature to 64-byte raw (r||s) for .NET verification
function ConvertFrom-DerSignature([byte[]]$Der) {
    if ($Der.Length -lt 8 -or $Der[0] -ne 0x30) { return $null }
    $at = 2
    if ($Der[1] -eq 0x81) { $at = 3 }
    $out = New-Object byte[] 64
    for ($part = 0; $part -lt 2; $part++) {
        if ($at + 2 -gt $Der.Length -or $Der[$at] -ne 0x02) { return $null }
        $length = $Der[$at + 1]
        $at += 2
        if ($at + $length -gt $Der.Length) { return $null }
        $value = $Der[$at..($at + $length - 1)]
        $skip = 0
        while ($skip -lt $value.Count - 1 -and $value[$skip] -eq 0) { $skip++ }
        $value = $value[$skip..($value.Count - 1)]
        if ($value.Count -gt 32) { return $null }
        [Array]::Copy([byte[]]$value, 0, $out, $part * 32 + (32 - $value.Count), $value.Count)
        $at += $length
    }
    return $out
}

# Verify ECDSA P-256 signature using ImportSubjectPublicKeyInfo when available, else Windows CNG ECCPUBLICBLOB
function Test-Ecdsa([byte[]]$Data, [byte[]]$Der, [string]$Pem) {
    $signature = ConvertFrom-DerSignature $Der
    if (-not $signature) { return $false }
    $info = ConvertFrom-Pem $Pem
    $ecdsa = [Security.Cryptography.ECDsa]::Create()
    if ($ecdsa | Get-Member -Name ImportSubjectPublicKeyInfo) {
        $read = 0
        try { $ecdsa.ImportSubjectPublicKeyInfo($info, [ref]$read) | Out-Null } catch { return $false }
    } else {
        $prefix = [byte[]](0x30, 0x59, 0x30, 0x13, 0x06, 0x07, 0x2a, 0x86, 0x48, 0xce, 0x3d, 0x02, 0x01, 0x06, 0x08, 0x2a, 0x86, 0x48, 0xce,
            0x3d, 0x03, 0x01, 0x07, 0x03, 0x42, 0x00, 0x04)
        if ($info.Length -ne 91) { return $false }
        for ($i = 0; $i -lt $prefix.Length; $i++) { if ($info[$i] -ne $prefix[$i]) { return $false } }
        $blob = [byte[]]([byte[]](0x45, 0x43, 0x53, 0x31, 0x20, 0x00, 0x00, 0x00) + [byte[]]$info[27..90])
        $key = [Security.Cryptography.CngKey]::Import($blob, [Security.Cryptography.CngKeyBlobFormat]::EccPublicBlob)
        $ecdsa = New-Object Security.Cryptography.ECDsaCng($key)
    }
    try { return $ecdsa.VerifyData($Data, $signature, [Security.Cryptography.HashAlgorithmName]::SHA256) } catch { return $false }
}

# Verify Ed25519 signature via openssl on PATH (.NET has no built-in Ed25519 support)
function Test-Ed25519([string]$File, [string]$SignatureFile, [string]$Pem) {
    $openssl = Get-Command openssl -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
    if (-not $openssl) { return $null }
    $keyFile = Join-Path $script:Work 'key.pem'
    [IO.File]::WriteAllText($keyFile, $Pem)
    $ErrorActionPreference = 'Continue'
    & $openssl.Path pkeyutl -verify -pubin -inkey $keyFile -rawin -in $File -sigfile $SignatureFile *> $null
    return ($LASTEXITCODE -eq 0)
}

# Verify base64 signature against $TrustedKeys, rejecting keys retired before $Published
function Assert-Signature([string]$File, [string]$SignatureFile, $Published, [string]$What) {
    $text = ([IO.File]::ReadAllText($SignatureFile)) -replace '\s', ''
    try { $der = [Convert]::FromBase64String($text) } catch { $der = $null }
    if (-not $der -or $der.Length -eq 0) { Stop-Install "Signature for $What is not valid base64. Installation aborted." }
    $derFile = Join-Path $script:Work 'signature.der'
    [IO.File]::WriteAllBytes($derFile, $der)
    $data = [IO.File]::ReadAllBytes($File)
    $retiredOnly = $false
    $unchecked = $false
    foreach ($key in $TrustedKeys) {
        $info = ConvertFrom-Pem $key.Pem
        # Ed25519 SubjectPublicKeyInfo OID 1.3.101.112 (2b 65 70)
        $isEd25519 = $info.Length -eq 44 -and $info[6] -eq 0x2b -and $info[7] -eq 0x65 -and $info[8] -eq 0x70
        if ($isEd25519) {
            $made = Test-Ed25519 $File $derFile $key.Pem
            if ($null -eq $made) { $unchecked = $true; continue }
        } else {
            $made = Test-Ecdsa $data $der $key.Pem
        }
        if (-not $made) { continue }
        if ($key.Retired -and $Published -and [DateTimeOffset]$Published -gt [DateTimeOffset]::Parse("$($key.Retired)T00:00:00Z")) {
            $retiredOnly = $true
            continue
        }
        return
    }
    if ($retiredOnly) { Stop-Install "Signature for $What used a key retired before publication. Installation aborted." }
    if ($unchecked) {
        Stop-Install "Signature for $What uses Ed25519, which requires openssl on PATH (e.g., from Git for Windows), or pass -InsecureSkipSignature to verify by checksum only."
    }
    Stop-Install "Signature for $What did not match any trusted key. Installation aborted."
}

# Extract only icebath.exe from the zip archive (root or single top-level directory)
function Expand-Program([string]$Archive, [string]$Destination) {
    Add-Type -AssemblyName System.IO.Compression -ErrorAction SilentlyContinue
    Add-Type -AssemblyName System.IO.Compression.FileSystem -ErrorAction SilentlyContinue
    $zip = [IO.Compression.ZipFile]::OpenRead($Archive)
    try {
        $entry = $null
        foreach ($candidate in $zip.Entries) {
            $name = $candidate.FullName -replace '\\', '/'
            $name = $name -replace '^\./', ''
            $parts = $name.Split('/')
            if ($name.StartsWith('/') -or $parts -contains '..' -or $parts.Count -gt 2) { continue }
            if ($parts[$parts.Count - 1] -ceq 'icebath.exe') { $entry = $candidate; break }
        }
        if (-not $entry) { Stop-Install "$(Split-Path -Leaf $Archive) does not contain icebath.exe. Installation aborted." }
        if ($entry.Length -gt $ProgramLimit) { Stop-Install "icebath.exe in $(Split-Path -Leaf $Archive) exceeds the size limit. Installation aborted." }
        $in = $entry.Open()
        $out = [IO.File]::Open($Destination, [IO.FileMode]::Create, [IO.FileAccess]::Write)
        try { $in.CopyTo($out) } finally { $out.Dispose(); $in.Dispose() }
    } finally {
        $zip.Dispose()
    }
}

# Compare directory paths case-insensitively ignoring trailing separators
function Test-SamePath([string]$A, [string]$B) {
    return $A.TrimEnd('\', '/') -ieq $B.TrimEnd('\', '/')
}

# Broadcast WM_SETTINGCHANGE so new shells pick up the updated user PATH
function Send-EnvironmentChange {
    if (-not ('IcebathInstall.Environment' -as [type])) {
        Add-Type -Namespace IcebathInstall -Name Environment -MemberDefinition @'
[DllImport("user32.dll", SetLastError = true, CharSet = CharSet.Unicode)]
public static extern IntPtr SendMessageTimeout(IntPtr hWnd, uint Msg, UIntPtr wParam, string lParam, uint fuFlags, uint uTimeout, out UIntPtr lpdwResult);
'@
    }
    $result = [UIntPtr]::Zero
    [IcebathInstall.Environment]::SendMessageTimeout([IntPtr]0xffff, 0x1a, [UIntPtr]::Zero, 'Environment', 2, 5000, [ref]$result) | Out-Null
}

# Prepend $Folder to HKCU\Environment\Path if not already present
function Add-UserPath([string]$Folder) {
    $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
    try {
        $current = $key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
        $kind = [Microsoft.Win32.RegistryValueKind]::ExpandString
        if ($key.GetValueNames() -contains 'Path') { $kind = $key.GetValueKind('Path') }
        $entries = @($current -split ';' | Where-Object { $_.Trim() })
        foreach ($entry in $entries) {
            if ((Test-SamePath $entry $Folder) -or (Test-SamePath ([Environment]::ExpandEnvironmentVariables($entry)) $Folder)) { return $false }
        }
        $key.SetValue('Path', (@($Folder) + $entries) -join ';', $kind)
    } finally {
        $key.Dispose()
    }
    Send-EnvironmentChange
    return $true
}

# Return whether $Folder is in HKCU\Environment\Path
function Test-UserPath([string]$Folder) {
    $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment')
    if (-not $key) { return $false }
    try {
        $current = $key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
    } finally {
        $key.Dispose()
    }
    foreach ($entry in @($current -split ';' | Where-Object { $_.Trim() })) {
        if ((Test-SamePath $entry $Folder) -or (Test-SamePath ([Environment]::ExpandEnvironmentVariables($entry)) $Folder)) { return $true }
    }
    return $false
}

# Register Apps & Features entry under HKCU Uninstall key (matches env_windows.go). The program takes no arguments and only starts a
# server, so the entry's uninstall command removes the program itself by Windows' own means, as WinGet and Chocolatey do. It deletes
# the scheduled tasks and Startup folder entries whose launcher starts this program, with their launchers, stops the processes that run
# a program of the install folder, removes the profile launchers that start this program, the folder, the user PATH entries the stamp
# records and the entry itself, and keeps the settings folder.
function Register-Apps([string]$Tree, [string]$Shown) {
    $program = Join-Path $Tree 'icebath.exe'
    $powershell = Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
    $template = @'
$tree = '@TREE@'
$program = Join-Path $tree 'icebath.exe'
$entries = @()
$stamp = Join-Path $tree '@STAMP@'
if (Test-Path -LiteralPath $stamp) {
    foreach ($line in [IO.File]::ReadAllLines($stamp)) {
        $at = $line.IndexOf('=')
        if ($at -gt 0 -and $line.Substring(0, $at).Trim() -ceq 'userpath') { $entries += $line.Substring($at + 1).Trim().TrimEnd('\') }
    }
}
$launchers = @()
function Test-Launcher([string]$Path) {
    if (-not $Path -or -not (Test-Path -LiteralPath $Path -PathType Leaf)) { return $false }
    $found = [regex]::Match([IO.File]::ReadAllText($Path), '(?m)^  code = shell\.Run\("""([^"\r\n]*)""", 0, True\)\r?$')
    return $found.Success -and ($found.Groups[1].Value -ieq $program)
}
foreach ($task in @(Get-ScheduledTask -ErrorAction SilentlyContinue | Where-Object { $_.TaskName -like 'icebath*' })) {
    foreach ($action in @($task.Actions)) {
        $named = [regex]::Match([string]$action.Arguments, '"([^"]+\\service\\server\.vbs)"')
        if ($named.Success -and (Test-Launcher $named.Groups[1].Value)) {
            Stop-ScheduledTask -TaskName $task.TaskName -TaskPath $task.TaskPath -ErrorAction SilentlyContinue
            Unregister-ScheduledTask -TaskName $task.TaskName -TaskPath $task.TaskPath -Confirm:$false -ErrorAction SilentlyContinue
            $launchers += $named.Groups[1].Value
        }
    }
}
$startup = [Environment]::GetFolderPath('Startup')
if ($startup -and (Test-Path -LiteralPath $startup)) {
    foreach ($entry in @(Get-ChildItem -LiteralPath $startup -Filter 'icebath*.vbs' -File -ErrorAction SilentlyContinue)) {
        $text = [IO.File]::ReadAllText($entry.FullName)
        $named = [regex]::Match($text, '(?m)^If Not files\.FileExists\("([^"\r\n]*)"\) Then WScript\.Quit 0\r?$')
        if ($text.StartsWith("' Written by icebath") -and $named.Success -and (Test-Launcher $named.Groups[1].Value)) {
            Remove-Item -LiteralPath $entry.FullName -Force -ErrorAction SilentlyContinue
            $launchers += $named.Groups[1].Value
        }
    }
}
Get-Process | Where-Object { $_.Path -and $_.Path.StartsWith($tree.TrimEnd('\') + '\', [StringComparison]::OrdinalIgnoreCase) } |
    Stop-Process -Force -ErrorAction SilentlyContinue
Start-Sleep -Seconds 2
foreach ($launcher in $launchers) { Remove-Item -LiteralPath $launcher -Force -ErrorAction SilentlyContinue }
$bin = Join-Path $env:USERPROFILE '.local\bin'
if (Test-Path -LiteralPath $bin) {
    foreach ($file in @(Get-ChildItem -LiteralPath $bin -Filter '*.bat' -File -ErrorAction SilentlyContinue)) {
        $text = [IO.File]::ReadAllText($file.FullName)
        if ($text -match '(?m)^rem icebath launcher ' -and $text.IndexOf('"' + $program + '"', [StringComparison]::OrdinalIgnoreCase) -ge 0) {
            Remove-Item -LiteralPath $file.FullName -Force -ErrorAction SilentlyContinue
        }
    }
}
Remove-Item -LiteralPath $tree -Recurse -Force -ErrorAction SilentlyContinue
$key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
if ($key) {
    try {
        if ($key.GetValueNames() -contains 'Path') {
            $kind = $key.GetValueKind('Path')
            $current = $key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
            $kept = @($current -split ';' | Where-Object { $_.Trim() -and ($entries -notcontains $_.Trim().TrimEnd('\')) })
            $key.SetValue('Path', ($kept -join ';'), $kind)
        }
    } finally {
        $key.Dispose()
    }
}
Add-Type -Namespace IcebathUninstall -Name Environment -MemberDefinition '[DllImport("user32.dll", SetLastError = true, CharSet = CharSet.Unicode)] public static extern IntPtr SendMessageTimeout(IntPtr hWnd, uint Msg, UIntPtr wParam, string lParam, uint fuFlags, uint uTimeout, out UIntPtr lpdwResult);'
$result = [UIntPtr]::Zero
[IcebathUninstall.Environment]::SendMessageTimeout([IntPtr]0xffff, 0x1a, [UIntPtr]::Zero, 'Environment', 2, 5000, [ref]$result) | Out-Null
Remove-Item -LiteralPath 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall\@APPS@' -Recurse -Force -ErrorAction SilentlyContinue
$settings = $env:ICEBATH_HOME
if (-not $settings) { $settings = Join-Path $env:APPDATA 'icebath' }
$said = 'Removed the icebath program.'
if ($launchers.Count -gt 0) { $said = 'Removed the icebath program and the background service that started it.' }
Write-Host "$said Settings, sessions and keys stay in $settings. Delete that folder to remove them too."
Start-Sleep -Seconds 8
'@
    $command = $template.Replace('@TREE@', ($Tree -replace "'", "''")).Replace('@STAMP@', $StampName).Replace('@APPS@', $AppsName)
    $encoded = [Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes($command))
    $key = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey("Software\Microsoft\Windows\CurrentVersion\Uninstall\$AppsName")
    try {
        $size = [int]([Math]::Ceiling((Get-Item -LiteralPath $program).Length / 1KB))
        foreach ($pair in @(
                @('DisplayName', 'icebath'), @('DisplayVersion', $Shown), @('Publisher', 'Nicholas W. Heyer'), @('InstallLocation', $Tree),
                @('DisplayIcon', $program), @('UninstallString', "`"$powershell`" -NoProfile -ExecutionPolicy Bypass -EncodedCommand $encoded"),
                @('URLInfoAbout', $Site), @('HelpLink', $script:RepoWeb), @('InstallDate', (Get-Date -Format 'yyyyMMdd')))) {
            $key.SetValue($pair[0], $pair[1], [Microsoft.Win32.RegistryValueKind]::String)
        }
        foreach ($pair in @(@('NoModify', 1), @('NoRepair', 1), @('EstimatedSize', $size))) {
            $key.SetValue($pair[0], $pair[1], [Microsoft.Win32.RegistryValueKind]::DWord)
        }
    } finally {
        $key.Dispose()
    }
}

# Read key=value pairs from .icebath-install stamp
function Read-Stamp([string]$Tree) {
    $path = Join-Path $Tree $StampName
    $lines = @()
    if (Test-Path -LiteralPath $path) {
        foreach ($line in [IO.File]::ReadAllLines($path)) {
            $at = $line.IndexOf('=')
            if ($at -gt 0 -and -not $line.TrimStart().StartsWith('#')) { $lines += , @($line.Substring(0, $at).Trim(), $line.Substring($at + 1).Trim()) }
        }
    }
    return , $lines
}

# Find directory containing .icebath-install (binary dir or parent)
function Find-StampedTree([string]$Program) {
    $folder = Split-Path -Parent $Program
    foreach ($candidate in @($folder, (Split-Path -Parent $folder))) {
        if ($candidate -and (Test-Path -LiteralPath (Join-Path $candidate $StampName))) { return $candidate }
    }
    return $null
}

# Identify the package manager owning $Program, or return $null when none does
function Get-Steward([string]$Program) {
    $lower = $Program.ToLowerInvariant()
    foreach ($layout in @(@('\scoop\apps\', 'Scoop'), @('\scoop\shims\', 'Scoop'), @('\microsoft\winget\packages\', 'WinGet'),
            @('\microsoft\winget\links\', 'WinGet'), @('\chocolatey\lib\', 'Chocolatey'), @('\chocolatey\bin\', 'Chocolatey'),
            @('\pipx\venvs\', 'pipx'), @('\site-packages\', 'pipx'))) {
        if ($lower.Contains($layout[0])) { return $layout[1] }
    }
    return $null
}

# Install staged binary, renaming any locked running binary aside per swap_windows.go
function Install-Program([string]$Staged, [string]$Program) {
    if (-not (Test-Path -LiteralPath $Program)) {
        [IO.File]::Move($Staged, $Program)
        return
    }
    try {
        [IO.File]::Delete($Program)
        [IO.File]::Move($Staged, $Program)
        return
    } catch {
        $aside = "$Program.old-$([DateTimeOffset]::UtcNow.ToUnixTimeMilliseconds() * 1000000)"
        [IO.File]::Move($Program, $aside)
        try {
            [IO.File]::Move($Staged, $Program)
        } catch {
            [IO.File]::Move($aside, $Program)
            throw
        }
        Write-Note "icebath is running from this folder, so the installer moved the running program aside to $(Split-Path -Leaf $aside). Restart the server to run the new version. The next start removes the old program."
    }
}

function Install-Icebath {
    if ($Channel -and (-not (Test-Shape $Channel '^[a-z0-9]+(-[a-z0-9]+)*$') -or $Channel.Length -gt 32)) {
        Stop-Install "Invalid channel name '$Channel': use up to 32 lowercase alphanumeric characters and hyphens (e.g., stable, main, canary)."
    }
    if ($Version) {
        # Used by Resolve-Tag
        $Version = $Version -replace '^v', ''
        if (-not (Test-Shape $Version '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$')) {
            Stop-Install "Invalid version '$Version' (expected e.g. 1.4.2 or 1.5.0-main.4)."
        }
    }
    if ($Checkout -and ($From -or $Version -or $Channel)) {
        Stop-Install '-Checkout installs a local checkout build. Omit -From, -Version, and -Channel.'
    }
    $names = @($Without)
    if ($SkipBrowser) { $names += 'chromium' }
    if ($SkipComputerUse) { $names += 'cua-driver' }
    $leftOut = @()
    foreach ($name in $names) {
        if (-not (Test-Shape $name '^[a-z0-9][a-z0-9._-]{0,63}$')) { Stop-Install "Invalid component name '$name' (expected lowercase identifier such as chromium or cua-driver)." }
        if ($leftOut -cnotcontains $name) { $leftOut += $name }
    }
    if (-not $Repository) { $Repository = $DefaultRepository }
    $script:Repo = Read-Repository $Repository
    $script:RepoWeb = $script:Repo.Web
    $script:ChannelName = $Channel
    $script:Commit = ''
    $token = $env:ICEBATH_GITHUB_TOKEN
    if (-not $token) { $token = $env:GITHUB_TOKEN }
    if ($token -and -not (Test-Shape $token '^[A-Za-z0-9_.-]+$')) {
        Write-Warn 'GITHUB_TOKEN contains invalid characters, so the installer ignores it.'
        $token = ''
    }
    $script:Token = $token
    $proxyAddress = $Proxy
    if (-not $proxyAddress -and $PSVersionTable.PSVersion.Major -lt 6) { $proxyAddress = $env:HTTPS_PROXY }
    if ($proxyAddress) { $script:WebProxy = New-Object Net.WebProxy($proxyAddress, $true) }
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

    $arch = Get-Architecture
    # Target directory: -Checkout, -Dir, existing script install on PATH, or %LOCALAPPDATA%\Programs\icebath
    $existing = Get-Command icebath -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
    $existingTree, $existingMethod = $null, ''
    if ($existing) {
        $existingTree = Find-StampedTree $existing.Path
        if ($existingTree) {
            foreach ($pair in (Read-Stamp $existingTree)) { if ($pair[0] -ceq 'method') { $existingMethod = $pair[1]; break } }
        }
    }
    if ($Checkout) {
        $tree = $Checkout
    } elseif ($Dir) {
        $tree = $Dir
    } elseif ($existingMethod -ceq 'script' -and (Test-SamePath (Split-Path -Parent $existing.Path) $existingTree)) {
        $tree = $existingTree
    } else {
        $local = $env:LOCALAPPDATA
        if (-not $local) { $local = [Environment]::GetFolderPath('LocalApplicationData') }
        $tree = Join-Path $local 'Programs\icebath'
    }
    $tree = [IO.Path]::GetFullPath($tree).TrimEnd('\')
    $program = Join-Path $tree 'icebath.exe'
    if ($ModifyPath -and $existing -and -not (Test-SamePath $existing.Path $program)) {
        $steward = Get-Steward $existing.Path
        if ($existingMethod -ceq 'checkout') {
            Write-Note "icebath currently points to the checkout at $existingTree. New shells will use this install. Run setup-icebath.ps1 there to publish the checkout again."
        } elseif ($existingMethod -ceq 'script') {
            Write-Note "Another icebath installation exists at $existingTree. New shells will use this install. To remove the other one, start its server with $existingTree\icebath.exe and send /uninstall program from your icebath client."
        } elseif ($steward) {
            Write-Note "Another icebath installation managed by $steward exists at $($existing.Path). New shells will use this install first on PATH. Uninstall the other one with $steward if you do not want it."
        } else {
            Write-Note "Another icebath installation exists at $($existing.Path). New shells will use this install first on PATH."
        }
    } elseif (Test-Path -LiteralPath $program) {
        Write-Note "Replacing existing icebath installation in $tree."
    }

    $tag = ''
    if (-not $Checkout) {
        $script:Work = New-Work
        $published = $null
        $digest = ''
        if ($From) {
            if (-not (Test-Path -LiteralPath $From -PathType Container)) { Stop-Install "$From is not a directory. Pass -From with a directory containing the release archive, checksums.txt, and checksums.txt.sig." }
            if ($Version) {
                $tag = "v$Version"
                $archive = Get-ArchiveName $tag $arch
            } else {
                $prefix = 'icebath'
                $found = @(Get-ChildItem -LiteralPath $From -File | Where-Object { $_.Name -clike "$($prefix)_*_windows_$arch.zip" })
                if ($found.Count -eq 0) { Stop-Install "No windows/$arch release archive found in $From (expected e.g. $(Get-ArchiveName 'v1.0.0' $arch))." }
                if ($found.Count -gt 1) { Stop-Install "Multiple release archives found in $From. Pass -Version to select one." }
                $archive = $found[0].Name
                $tag = 'v' + ($archive.Substring($prefix.Length + 1) -split '_')[0]
            }
            foreach ($file in @($archive, 'checksums.txt')) {
                if (-not (Test-Path -LiteralPath (Join-Path $From $file))) { Stop-Install "Missing $file for release $($tag -replace '^v', '') in $From." }
                Copy-Item -LiteralPath (Join-Path $From $file) -Destination (Join-Path $script:Work $file)
            }
            if (Test-Path -LiteralPath (Join-Path $From 'checksums.txt.sig')) {
                Copy-Item -LiteralPath (Join-Path $From 'checksums.txt.sig') -Destination (Join-Path $script:Work 'checksums.txt.sig')
            }
            Write-Step "Installing icebath $($tag -replace '^v', '') for windows/$arch from $From"
        } else {
            $name = $script:ChannelName
            if (-not $name) { $name = 'stable' }
            $tag = Resolve-Tag $name
            if (-not (Test-Shape $tag '^v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$')) { Stop-Install "Invalid release tag format: $tag." }
            $release = Invoke-GitHub "$($script:Repo.Api)/releases/tags/$tag" -Missing
            if (-not $release) { Stop-Install "Release $tag not found in $($script:RepoWeb) (see $($script:RepoWeb)/releases)." }
            if ($release.draft) { Stop-Install "Release $tag in $($script:RepoWeb) is a draft and cannot be installed." }
            $published = $release.published_at
            $archive = Get-ArchiveName $tag $arch
            $assets = @{}
            foreach ($asset in $release.assets) { $assets[[string]$asset.name] = $asset }
            if (-not $assets.ContainsKey($archive)) { Stop-Install "Release $tag has no windows/$arch asset ($archive). See $($script:RepoWeb)/releases/tag/$tag." }
            if (-not $assets.ContainsKey('checksums.txt')) { Stop-Install "Release $tag is missing checksums.txt. Installation aborted." }
            foreach ($asset in @($assets[$archive], $assets['checksums.txt'], $assets['checksums.txt.sig'])) {
                if (-not $asset) { continue }
                $url = [string]$asset.browser_download_url
                if (-not ($url.StartsWith('https://') -or ($url.StartsWith('http://') -and $script:Repo.Scheme -eq 'http'))) {
                    Stop-Install "Release $tag asset URL uses an untrusted scheme. Installation aborted."
                }
            }
            $digest = ([string]$assets[$archive].digest) -replace '^sha256:', ''
            if (-not $script:Commit) {
                $named = Invoke-GitHub "$($script:Repo.Api)/commits/$tag" -Soft
                if ($named -and (Test-Shape ([string]$named.sha) '^[0-9a-f]{40}$')) { $script:Commit = [string]$named.sha }
            }
            Write-Step "Downloading icebath $($tag -replace '^v', '') for windows/$arch"
            Receive-ReleaseFile $assets['checksums.txt'].browser_download_url (Join-Path $script:Work 'checksums.txt') 'checksums.txt'
            if ($assets.ContainsKey('checksums.txt.sig')) {
                Receive-ReleaseFile $assets['checksums.txt.sig'].browser_download_url (Join-Path $script:Work 'checksums.txt.sig') 'checksums.txt.sig'
            }
            Receive-ReleaseFile $assets[$archive].browser_download_url (Join-Path $script:Work $archive) $archive -Bar
        }

        # Verify checksums.txt signature, then verify archive SHA-256 against checksums.txt and GitHub asset digest
        $sums = Join-Path $script:Work 'checksums.txt'
        if ($TrustedKeys.Count -eq 0) {
            Write-Note 'No trusted signing keys are configured, so the installer verifies the release by SHA-256 checksum only.'
        } elseif ($InsecureSkipSignature) {
            Write-Warn 'Skipping signature verification as -InsecureSkipSignature asks. The installer verifies by SHA-256 checksum only.'
        } elseif (-not (Test-Path -LiteralPath "$sums.sig")) {
            Stop-Install "Release $($tag -replace '^v', '') is unsigned. Pass -InsecureSkipSignature to verify it by checksum only."
        } else {
            Assert-Signature $sums "$sums.sig" $published "release $($tag -replace '^v', '')"
            Write-Good "Verified signature on checksums for $($tag -replace '^v', '')"
        }
        $want = $null
        foreach ($line in [IO.File]::ReadAllLines($sums)) {
            if ($line.Trim() -match '^([0-9a-fA-F]{64})\s+\*?(\S.*)$' -and $Matches[2].Trim() -ceq $archive) { $want = $Matches[1].ToLowerInvariant(); break }
        }
        if (-not $want) { Stop-Install "$archive not listed in checksums.txt for $($tag -replace '^v', ''). Installation aborted." }
        $got = (Get-FileHash -LiteralPath (Join-Path $script:Work $archive) -Algorithm SHA256).Hash.ToLowerInvariant()
        if ($got -ne $want) { Stop-Install "SHA-256 mismatch for $archive. The download may be corrupted. Try again." }
        if ($digest -and (Test-Shape $digest '^[0-9a-fA-F]{64}$') -and $digest.ToLowerInvariant() -ne $want) {
            Stop-Install "Checksum in checksums.txt disagrees with GitHub asset digest for $archive. Installation aborted."
        }
        Write-Good "Verified SHA-256 checksum for $archive"

        New-Item -ItemType Directory -Force -Path $tree | Out-Null
        $staged = Join-Path $tree ".icebath.install.$PID.exe"
        try {
            Expand-Program (Join-Path $script:Work $archive) $staged
            Install-Program $staged $program
        } finally {
            if (Test-Path -LiteralPath $staged) { Remove-Item -LiteralPath $staged -Force }
        }
        Write-Good "Installed icebath $($tag -replace '^v', '') to $tree"
    } elseif (-not (Test-Path -LiteralPath $program)) {
        Stop-Install "$program not found. Build it first with setup-icebath.ps1."
    }

    # Update user PATH, current session PATH, and Apps & Features registration
    $userPath = @()
    if ($ModifyPath) {
        if (Add-UserPath $tree) { Write-Good "Added $tree to user PATH" }
        $userPath += $tree
        if (-not (($env:Path -split ';') | Where-Object { Test-SamePath $_ $tree })) { $env:Path = "$tree;$env:Path" }
    }
    $apps = ''
    if (-not $Checkout) {
        Register-Apps $tree ($tag -replace '^v', '')
        $apps = $AppsName
    }

    # Write .icebath-install stamp (matching internal/install WriteStamp field order)
    $old = Read-Stamp $tree
    $method = 'script'
    $repositoryWeb = $script:RepoWeb
    if ($Checkout) {
        $method = 'checkout'
        $tag = ''
        $script:Commit = ''
        $git = Get-Command git -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
        if ($git) {
            # Prevent stderr output from git from terminating under ErrorActionPreference = Stop
            $ErrorActionPreference = 'Continue'
            $head = [string](& $git.Path -C $Checkout rev-parse HEAD 2>$null | Select-Object -First 1)
            if ($head -and (Test-Shape $head '^[0-9a-f]{40}$')) { $script:Commit = $head }
            $origin = [string](& $git.Path -C $Checkout remote get-url origin 2>$null | Select-Object -First 1)
            $ErrorActionPreference = 'Stop'
            if ($origin -and $Repository -eq $DefaultRepository) {
                try { $repositoryWeb = (Read-Repository $origin).Web } catch { $repositoryWeb = $script:RepoWeb }
            }
        }
    }
    $lines = New-Object System.Collections.Generic.List[string]
    $lines.Add("method=$method")
    if ($tag) { $lines.Add("version=$tag") }
    if ($script:Commit) { $lines.Add("commit=$($script:Commit)") }
    $lines.Add("repository=$repositoryWeb")
    if ($Channel -and $script:ChannelName) { $lines.Add("channel=$($script:ChannelName)") }
    foreach ($pair in $old) {
        if ($pair[0] -ceq 'userpath' -and $userPath -notcontains $pair[1] -and (Test-UserPath $pair[1])) { $userPath += $pair[1] }
    }
    foreach ($entry in $userPath) { $lines.Add("userpath=$entry") }
    foreach ($name in $leftOut) { $lines.Add("without=$name") }
    if ($apps) { $lines.Add("apps=$apps") }
    $lines.Add('completed=' + [DateTime]::UtcNow.ToString('yyyy-MM-ddTHH:mm:ssZ'))
    $stamp = Join-Path $tree $StampName
    $stagedStamp = "$stamp.$PID"
    [IO.File]::WriteAllText($stagedStamp, (($lines -join "`n") + "`n"), (New-Object Text.UTF8Encoding($false)))
    Move-Item -LiteralPath $stagedStamp -Destination $stamp -Force

    if ($Checkout) { Write-Good "icebath command now points to checkout at $Checkout" } else { Write-Good "icebath $($tag -replace '^v', '') installed" }
    if (-not $ModifyPath -and -not (Test-UserPath $tree)) {
        Write-Output $program
        Write-Host "`n   Run '$program' to start the icebath server.`n"
        Write-Note 'To put icebath on PATH, send /path setup --yes from your icebath client once the server runs.'
    } elseif ($script:RunAsFile -and $ModifyPath) {
        Write-Host "`n   Open a new shell and run 'icebath' to start the icebath server.`n"
    } else {
        Write-Host "`n   Run 'icebath' to start the icebath server.`n"
    }
    $settings = $env:ICEBATH_HOME
    if (-not $settings) { $settings = Join-Path ([Environment]::GetFolderPath('ApplicationData')) 'icebath' }
    Write-Note "icebath takes no arguments. Its server serves the settings folder $settings, listens on 127.0.0.1:7433 unless the server.address setting gives another address, and prints its address when it starts."
    Write-Note 'Connect your icebath client to it. /server shows the password and the link a client on another computer connects with.'
    Write-Note 'With no client on this computer, choose the server password yourself: set $env:ICEBATH_SERVER_TOKEN to it before you start icebath, and clients on other computers connect with that password.'
    Write-Note 'To keep the server running in the background, send /service install --start from a client on this computer.'
    if ($Checkout) {
        Write-Note 'To uninstall icebath, send /uninstall program from your icebath client. It lists what it removes and the word that confirms it.'
    } else {
        Write-Note 'To uninstall icebath, use Apps and Features, or send /uninstall program from your icebath client.'
    }
}

$code = 0
try {
    if ($script:OnWindows) { Install-Icebath } else { $code = Invoke-UnixInstall }
} catch {
    Write-Host "x  $($_.Exception.Message)" -ForegroundColor Red
    $code = 1
} finally {
    if ($script:Work -and (Test-Path -LiteralPath $script:Work)) { Remove-Item -LiteralPath $script:Work -Recurse -Force -ErrorAction SilentlyContinue }
}
if ($script:RunAsFile) { exit $code }
$global:LASTEXITCODE = $code
