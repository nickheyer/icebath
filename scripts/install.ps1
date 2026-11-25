# Installs icebath on Windows: the release of the channel asked for, checked by the signature of its checksums and by its checksum, its
# program put in a folder of its own on the user PATH, the Apps and Features entry, and the stamp the program, its updates and its
# uninstall read. Run it as: irm https://icebath.app | iex
# With options: & ([scriptblock]::Create((irm https://icebath.app))) -Channel main
# On Linux and macOS it runs install.sh, the install of those systems, with the same options. What it writes is defined once in
# internal/install of icebath (layout.go, env_windows.go, install.go, release.go, keys.go): a change there is made here too.
[CmdletBinding(PositionalBinding = $false)]
param(
    # Install the newest build of a channel and follow it: stable (the default), main, or a channel of the archive such as canary
    [string]$Channel = $env:ICEBATH_INSTALL_CHANNEL,
    # Install this release, such as 1.4.2
    [string]$Version = $env:ICEBATH_VERSION,
    # full (the default), noextras or core
    [string]$Tier = $env:ICEBATH_INSTALL_TIER,
    # Folder of the program, %LOCALAPPDATA%\Programs\icebath when none is given
    [string]$Dir = $env:ICEBATH_INSTALL_DIR,
    # GitHub repository of the releases
    [string]$Repository = $env:ICEBATH_REPO_URL,
    # Install from the release files of a folder, with no network: the archive, checksums.txt and checksums.txt.sig
    [string]$From = $env:ICEBATH_INSTALL_FROM,
    # Publish the program built in a source checkout of icebath, as setup-icebath.ps1 there does
    [string]$Checkout = '',
    # Programs icebath leaves out of those it installs the first time it starts, such as chromium
    [string[]]$Without = @(),
    [switch]$SkipBrowser,
    [switch]$SkipComputerUse,
    # Change neither the user PATH nor a shell startup file
    [switch]$NoModifyPath,
    # Install a release whose signature can't be checked here, by its checksum alone
    [switch]$InsecureSkipSignature,
    # Proxy the downloads go through, such as http://proxy:3128; the system's proxy when none is given
    [string]$Proxy = '',
    # Say only what went wrong and how it ended
    [switch]$Quiet
)

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

# Repository of the releases, the channel archive and the site the scripts are served from
$DefaultRepository = 'https://github.com/nickheyer/icebath'
$ChannelArchive = 'https://raw.githubusercontent.com/nickheyer/icebath/main/releases'
$Site = 'https://icebath.app'
$StampName = '.icebath-install'
# Key of the Apps and Features entry under the user's Uninstall key, as the stamp's apps line names it
$AppsName = 'icebath'
# Most bytes the program in a release archive may have, as internal/install/release.go allows
$ProgramLimit = 1GB

# Keys the releases of icebath are signed with, the same list as internal/install/keys.go: the day each was added, the day after which a
# release signed by it alone is refused (empty while it is in use), and its PKIX PEM as cosign public-key prints it
$TrustedKeys = @()

# Only a script run from its file owns its process and may exit; text run by iex runs in the caller's session, whose window stays open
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

# Stops the install with the words of what went wrong; the entry below says them and ends the run
function Stop-Install([string]$Text) { throw [System.Exception]::new($Text) }

# Whether the text matches the shape
function Test-Shape([string]$Text, [string]$Shape) { return [bool]($Text -cmatch $Shape) }

# Runs install.sh, the install of Linux and macOS, with the options given here: the one beside this script, else the one of the site
function Invoke-UnixInstall {
    $arguments = @()
    if ($Channel) { $arguments += @('--channel', $Channel) }
    if ($Version) { $arguments += @('--version', $Version) }
    if ($Tier) { $arguments += @('--tier', $Tier) }
    if ($Dir) { $arguments += @('--dir', $Dir) }
    if ($Repository) { $arguments += @('--repository', $Repository) }
    if ($From) { $arguments += @('--from', $From) }
    if ($Checkout) { $arguments += @('--checkout', $Checkout) }
    foreach ($name in $Without) { $arguments += @('--without', $name) }
    if ($SkipBrowser) { $arguments += '--skip-browser' }
    if ($SkipComputerUse) { $arguments += '--skip-computer-use' }
    if ($NoModifyPath) { $arguments += '--no-modify-path' }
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
        if ($answer.Status -lt 200 -or $answer.Status -ge 300) { Stop-Install "install.sh could not be downloaded from $Site. $(Get-Unreached $answer)" }
    }
    & /bin/sh $unix @arguments
    return $LASTEXITCODE
}

# The private folder of the downloads, removed when the run ends
function New-Work {
    $path = Join-Path ([IO.Path]::GetTempPath()) ('icebath-install-' + [Guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $path | Out-Null
    return $path
}

# Words of why nothing answered
function Get-Unreached($Answer) {
    $why = ''
    if ($Answer.Error) { $why = " ($($Answer.Error))" }
    return "It can't be reached$why. Check the network of this computer, or pass -Proxy with the proxy it goes through."
}

# One request into the file: the status of the answer, 0 when nothing answered, its headers, and the error; the rest of a file asked for
# from the byte given, the token sent to GitHub's API alone, no redirect followed while the script stays on one site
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

# Fetches a file whole, five tries with a growing pause, a partial file resumed on the next try: the last answer
function Receive-File([string]$Url, [string]$OutFile, [switch]$Bar) {
    if (Test-Path -LiteralPath $OutFile) { Remove-Item -LiteralPath $OutFile -Force }
    $answer = $null
    for ($attempt = 1; $attempt -le 5; $attempt++) {
        $offset = 0
        if ($attempt -gt 1 -and (Test-Path -LiteralPath $OutFile)) { $offset = (Get-Item -LiteralPath $OutFile).Length }
        $answer = Invoke-Http $Url $OutFile -Offset $offset -Bar:$Bar
        if ($answer.Status -ge 200 -and $answer.Status -lt 300) { return $answer }
        # Asked to resume a file that is whole already
        if ($answer.Status -eq 416 -and $offset -gt 0) { $answer.Status = 200; return $answer }
        if ($answer.Status -eq 404 -or $answer.Status -eq 410) { return $answer }
        if ($attempt -lt 5) { Start-Sleep -Seconds $attempt }
    }
    return $answer
}

# Fetches a file of a release whole, or stops with the words of why it did not come
function Receive-ReleaseFile([string]$Url, [string]$OutFile, [string]$What, [switch]$Bar) {
    $answer = Receive-File $Url $OutFile -Bar:$Bar
    if ($answer.Status -ge 200 -and $answer.Status -lt 300) { return }
    if ($answer.Status -eq 404 -or $answer.Status -eq 410) {
        Stop-Install "The release lists $What, and $($script:RepoWeb) has nothing at its address, so nothing was installed."
    }
    if ($answer.Status -eq 0) { Stop-Install "$What could not be downloaded. $(Get-Unreached $answer)" }
    Stop-Install "$What could not be downloaded: the answer was $($answer.Status). Run the script again in a while."
}

# Reads GitHub's API: the JSON it answered, $null for nothing there when Missing is given and for any failure when Soft is; a refused token
# is left out from then on, and a network that fails is tried five times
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
            Write-Warn 'GitHub refused the token of GITHUB_TOKEN, so the script asks without it.'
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
                Stop-Install "GitHub refuses more requests from this computer$until. Set GITHUB_TOKEN to a token of your GitHub account, which GitHub allows far more, and run the script again."
            }
        }
        if ($status -eq 404) {
            if ($Missing -or $Soft) { return $null }
            Stop-Install "GitHub has nothing at $Url."
        }
        if (($status -eq 0 -or $status -ge 500) -and $attempt -lt 5) {
            Start-Sleep -Seconds $attempt
            continue
        }
        if ($Soft) { return $null }
        if ($status -eq 0) { Stop-Install "GitHub can't be reached. $(Get-Unreached $answer)" }
        Stop-Install "GitHub answered $status for $Url, so the release could not be read. Run the script again in a while."
    }
}

# The web page and API of the repository an address names, in https form or as ssh gives it, as internal/update reads them
function Read-Repository([string]$Raw) {
    $Raw = $Raw.Trim()
    if ($Raw -match '^(?:ssh://)?git@([^:/]+)[:/]([^/]+)/([^/]+?)(?:\.git)?/?$') {
        $scheme, $hostname, $owner, $name = 'https', $Matches[1], $Matches[2], $Matches[3]
    } elseif ($Raw -match '^(https?)://([^/]+)/([^/]+)/([^/]+?)(?:\.git)?/?$') {
        $scheme, $hostname, $owner, $name = $Matches[1], $Matches[2], $Matches[3], $Matches[4]
    } else {
        Stop-Install "$Raw names no repository: give the address of one, such as $DefaultRepository."
    }
    if (-not (Test-Shape $owner '^[A-Za-z0-9._-]+$') -or -not (Test-Shape $name '^[A-Za-z0-9._-]+$')) {
        Stop-Install "$Raw names no repository: give the address of one, such as $DefaultRepository."
    }
    $api = "$scheme`://$hostname/api/v3/repos/$owner/$name"
    if ($hostname -ieq 'github.com') { $api = "https://api.github.com/repos/$owner/$name" }
    if ($scheme -eq 'http') { Write-Warn "$scheme`://$hostname/$owner/$name is reached over plain http, where anyone on the way can change what is downloaded." }
    return @{ Web = "$scheme`://$hostname/$owner/$name"; Api = $api; Owner = $owner; Name = $name; Scheme = $scheme }
}

# Order of two versions by the precedence of semantic versioning, a leading v optional, as Compare of internal/install reads it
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

# The architecture of this Windows as releases name it, the native one even under emulation
function Get-Architecture {
    $native = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment' -ErrorAction SilentlyContinue).PROCESSOR_ARCHITECTURE
    if (-not $native) { $native = $env:PROCESSOR_ARCHITECTURE }
    switch ($native) {
        'AMD64' { return 'amd64' }
        'ARM64' { return 'arm64' }
    }
    Stop-Install "icebath has no build for the $native processor of this computer. Its builds are for 64 bit Windows on x64 and ARM64."
}

# Name of the release archive of a version for the tier, as Archive of internal/install names it
function Get-ArchiveName([string]$Tag, [string]$Arch) {
    $name = 'icebath'
    if ($Tier -ne 'full') { $name = "icebath-$Tier" }
    return "{0}_{1}_windows_{2}.zip" -f $name, ($Tag -replace '^v', ''), $Arch
}

# Reads and checks a file of the channel archive: pinned by the digest its channel gives, its signature beside it checked when the script
# carries keys; $null when the archive has no such file
function Read-ArchiveFile([string]$Key, [string]$Digest) {
    if (-not (Test-Shape $Key '^[A-Za-z0-9._/-]+$') -or $Key.Contains('..')) { Stop-Install "$Key is no file of the channel archive." }
    $out = Join-Path $script:Work ('archive-' + ($Key -replace '[/]', '-'))
    $script:Stay = $true
    try {
        $answer = Receive-File "$ChannelArchive/$Key" $out
        if ($answer.Status -eq 404 -or $answer.Status -eq 410) { return $null }
        if ($answer.Status -eq 0) { Stop-Install "The channel archive can't be read. $(Get-Unreached $answer)" }
        if ($answer.Status -lt 200 -or $answer.Status -ge 300) { Stop-Install "The channel archive answered $($answer.Status) for $Key." }
        if ($Digest -and (Get-FileHash -LiteralPath $out -Algorithm SHA256).Hash.ToLowerInvariant() -ne $Digest) {
            Stop-Install "The file $Key of the channel archive is not the one its channel names, so it was not trusted."
        }
        if ($TrustedKeys.Count -gt 0 -and -not $InsecureSkipSignature) {
            $answer = Receive-File "$ChannelArchive/$Key.sig" "$out.sig"
            if ($answer.Status -lt 200 -or $answer.Status -ge 300) { Stop-Install "The file $Key of the channel archive carries no signature, so it was not trusted." }
            Assert-Signature $out "$out.sig" $null "the file $Key of the channel archive"
        }
    } finally {
        $script:Stay = $false
    }
    return (Get-Content -LiteralPath $out -Raw -Encoding UTF8 | ConvertFrom-Json)
}

# Reads and checks the record of a channel of the archive, as internal/update/archive.go does
function Read-ChannelRecord([string]$Name) {
    $record = Read-ArchiveFile "channels/$Name.json" ''
    if (-not $record) { Stop-Install "There is no channel $Name. The channels are stable, main and those of $ChannelArchive/channels." }
    if ($record.schema -ne 1) { Stop-Install "The record of the channel $Name is of a kind this script can't read. Install the stable channel first." }
    if ($record.name -cne $Name) { Stop-Install "The record of the channel $Name names another channel, so it was not trusted." }
    if ($record.repository -ine "$($script:Repo.Owner)/$($script:Repo.Name)") { Stop-Install "The channel $Name is of another repository than $($script:RepoWeb)." }
    if ($record.state -cne 'active' -and $record.state -cne 'retired') { Stop-Install "The record of the channel $Name says it is in no state a channel can be." }
    if ($record.policy -ceq 'branch') {
        $branch = [string]$record.branch
        if (-not $branch -or $branch.Contains('..') -or $branch.StartsWith('-') -or -not (Test-Shape $branch '^[A-Za-z0-9._/-]+$')) {
            Stop-Install "The channel $Name follows no branch a release can be built from."
        }
    } elseif ($record.policy -cne 'release') {
        Stop-Install "The record of the channel $Name says it delivers something this script can't follow."
    }
    foreach ($head in @($record.head, $(if ($record.retired) { $record.retired.head } else { $null }))) {
        if ($head -and -not (Test-Head $head)) { Stop-Install "The head of the channel $Name does not read." }
    }
    return $record
}

# Whether a head names a manifest of the archive by its digest
function Test-Head($Head) {
    return ($Head -and [long]$Head.sequence -gt 0 -and (Test-Shape ([string]$Head.manifest) '^channel-builds/[0-9a-f]{32}/build\.json$') -and
        (Test-Shape ([string]$Head.sha256) '^[0-9a-f]{64}$'))
}

# The newest published release built from the branch, prereleases among them, as internal/update reads them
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
    if (-not $best) { Stop-Install "$($script:RepoWeb) has published no release built from the branch $Branch." }
    return $best.tag_name
}

# The tag a channel of the archive comes to, a retired one followed to where it sends its followers; the commit its manifest names set
function Resolve-ArchiveChannel([string]$Asked) {
    $record = Read-ChannelRecord $Asked
    $terminal, $head, $minimum, $target = $record, $record.head, '', $Asked
    if ($record.state -ceq 'retired') {
        $destination = [string]$record.retired.destination
        $minimum = [string]$record.retired.minimum
        if (-not (Test-Shape $destination '^[a-z0-9]+(-[a-z0-9]+)*$') -or -not $minimum -or -not (Test-Head $record.retired.head)) {
            Stop-Install "The channel $Asked is retired without saying where its followers go."
        }
        if ($destination -ceq $Asked) { Stop-Install "The channel $Asked is retired into itself." }
        Write-Note "The channel $Asked is retired; its followers go to $destination."
        $script:ChannelName = $destination
        if ($destination -ceq 'stable' -or $destination -ceq 'main') { return (Resolve-Tag $destination) }
        $terminal = Read-ChannelRecord $destination
        if ($terminal.state -cne 'active' -or $terminal.policy -cne 'release' -or -not (Test-Head $terminal.head)) {
            Stop-Install "The channel $Asked is retired into $destination, which delivers no release."
        }
        if ([long]$record.retired.head.sequence -gt [long]$terminal.head.sequence) { Stop-Install "The channel $Asked is retired into a build $destination never published." }
        $head, $target = $record.retired.head, $destination
    }
    if ($terminal.policy -ceq 'branch') { return (Find-Branched ([string]$terminal.branch)) }
    if (-not (Test-Head $head)) { Stop-Install "The channel $target has published no build yet." }
    $manifest = Read-ArchiveFile ([string]$head.manifest) ([string]$head.sha256)
    if (-not $manifest) { Stop-Install "The build the channel $target names is not in the channel archive." }
    if ($manifest.schema -ne 1 -or $manifest.channel -cne $target -or [long]$manifest.sequence -ne [long]$head.sequence -or
        $manifest.repository -ine "$($script:Repo.Owner)/$($script:Repo.Name)") {
        Stop-Install "The build the channel $target names is not of that channel, so it was not trusted."
    }
    $tag, $built = [string]$manifest.tag, [string]$manifest.version
    if (-not (Test-Shape ([string]$manifest.commit) '^[0-9a-f]{40}$') -or -not $tag -or
        -not (Test-Shape ($built -replace '^v', '') '^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$') -or ($tag -replace '^v', '') -cne ($built -replace '^v', '')) {
        Stop-Install "The build of the channel $target names no commit, tag and version that agree."
    }
    if ($minimum -and (Compare-Version $built $minimum) -lt 0) { Stop-Install "The channel $Asked is retired into $target $built, older than the $minimum it asks for." }
    $script:Commit = [string]$manifest.commit
    return $tag
}

# The tag the channel or the version asked for comes to
function Resolve-Tag([string]$Name) {
    if ($Version) { return "v$Version" }
    switch -CaseSensitive ($Name) {
        'stable' {
            $latest = Invoke-GitHub "$($script:Repo.Api)/releases/latest" -Missing
            if (-not $latest) { Stop-Install "$($script:RepoWeb) has published no stable release yet. Pass -Channel main for its newest build." }
            if ($latest.draft -or $latest.prerelease -or -not (Test-Shape ([string]$latest.tag_name) '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$')) {
                Stop-Install "The latest release of $($script:RepoWeb), $($latest.tag_name), is no stable release."
            }
            return [string]$latest.tag_name
        }
        'main' { return (Find-Branched 'main') }
    }
    return (Resolve-ArchiveChannel $Name)
}

# Base64 DER of a PEM, without its armour
function ConvertFrom-Pem([string]$Pem) {
    $body = ($Pem -split "`r?`n" | Where-Object { $_ -and $_ -notmatch '^-----' }) -join ''
    return [Convert]::FromBase64String($body)
}

# The r and s of an ASN.1 DER signature of ECDSA P-256, each 32 bytes, as .NET checks one; $null for bytes that are no such signature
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

# Whether the ECDSA P-256 key of the PEM made the signature of the data: through ImportSubjectPublicKeyInfo where .NET has it, else
# through the ECCPUBLICBLOB of Windows CNG built from the point at the end of the key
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

# Whether the Ed25519 key of the PEM made the signature of the file, checked by an openssl on PATH, which .NET has no Ed25519 to stand for
function Test-Ed25519([string]$File, [string]$SignatureFile, [string]$Pem) {
    $openssl = Get-Command openssl -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
    if (-not $openssl) { return $null }
    $keyFile = Join-Path $script:Work 'key.pem'
    [IO.File]::WriteAllText($keyFile, $Pem)
    $ErrorActionPreference = 'Continue'
    & $openssl.Path pkeyutl -verify -pubin -inkey $keyFile -rawin -in $File -sigfile $SignatureFile *> $null
    return ($LASTEXITCODE -eq 0)
}

# Checks the signature of a file against the keys the script trusts, a key retired before the file was published refused: stops with the
# words of why a signature does not hold
function Assert-Signature([string]$File, [string]$SignatureFile, $Published, [string]$What) {
    $text = ([IO.File]::ReadAllText($SignatureFile)) -replace '\s', ''
    try { $der = [Convert]::FromBase64String($text) } catch { $der = $null }
    if (-not $der -or $der.Length -eq 0) { Stop-Install "The signature of $What is not base64, so it was not trusted, and nothing was installed." }
    $derFile = Join-Path $script:Work 'signature.der'
    [IO.File]::WriteAllBytes($derFile, $der)
    $data = [IO.File]::ReadAllBytes($File)
    $retiredOnly = $false
    $unchecked = $false
    foreach ($key in $TrustedKeys) {
        $info = ConvertFrom-Pem $key.Pem
        # The key info of Ed25519: its algorithm 1.3.101.112 (2b 65 70) and a point of 32 bytes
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
    if ($retiredOnly) { Stop-Install "The signature of $What was made with a key retired before it was published, so it was not trusted, and nothing was installed." }
    if ($unchecked) {
        Stop-Install "The signature of $What is checked with an Ed25519 key, which needs openssl, and this computer has none on PATH. Install one, such as the openssl of Git for Windows, or run the script with -InsecureSkipSignature to install by the checksum alone."
    }
    Stop-Install "The signature of $What was not made by a key this script trusts, so it was not trusted, and nothing was installed."
}

# Takes the program alone out of the archive: the one entry icebath.exe at its root or in its one top folder, nothing else written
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
        if (-not $entry) { Stop-Install "$(Split-Path -Leaf $Archive) holds no icebath.exe, so nothing was installed." }
        if ($entry.Length -gt $ProgramLimit) { Stop-Install "The program in $(Split-Path -Leaf $Archive) is larger than any program of icebath, so nothing was installed." }
        $in = $entry.Open()
        $out = [IO.File]::Open($Destination, [IO.FileMode]::Create, [IO.FileAccess]::Write)
        try { $in.CopyTo($out) } finally { $out.Dispose(); $in.Dispose() }
    } finally {
        $zip.Dispose()
    }
}

# Whether two PATH entries name one folder, case and a trailing separator aside, as samePath of internal/install compares them
function Test-SamePath([string]$A, [string]$B) {
    return $A.TrimEnd('\', '/') -ieq $B.TrimEnd('\', '/')
}

# Tells the programs of the session that the user's environment changed, as env_windows.go does, so a terminal opened next reads it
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

# Puts the folder first on the user PATH of the registry, the kind of the value kept, and tells the session: whether it added it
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

# Whether the user PATH of the registry holds the folder
function Test-UserPath([string]$Folder) {
    $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment')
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

# Registers icebath in Apps and Features under the user's Uninstall key, as env_windows.go reads and removes it. Its uninstall tells the
# person where icebath removes itself and opens it, since icebath takes no command line to do it
function Register-Apps([string]$Tree, [string]$Shown) {
    $program = Join-Path $Tree 'icebath.exe'
    $words = 'icebath removes itself from its Uninstall screen. Type /uninstall in the icebath window that opens now.'
    $powershell = Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
    $command = "Write-Host '$words'; Start-Process -FilePath '$($program -replace "'", "''")'; Start-Sleep -Seconds 8"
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

# The stamp of a folder as lines of name and value, as ReadStamp of internal/install reads it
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

# The folder of the program of an icebath that holds a stamp, as install.Of looks for it: the program's folder, else the one above
function Find-StampedTree([string]$Program) {
    $folder = Split-Path -Parent $Program
    foreach ($candidate in @($folder, (Split-Path -Parent $folder))) {
        if ($candidate -and (Test-Path -LiteralPath (Join-Path $candidate $StampName))) { return $candidate }
    }
    return $null
}

# Who keeps a program when a package manager does, as internal/install/steward.go tells them; $null for none
function Get-Steward([string]$Program) {
    $lower = $Program.ToLowerInvariant()
    foreach ($layout in @(@('\scoop\apps\', 'Scoop'), @('\scoop\shims\', 'Scoop'), @('\microsoft\winget\packages\', 'WinGet'),
            @('\microsoft\winget\links\', 'WinGet'), @('\chocolatey\lib\', 'Chocolatey'), @('\chocolatey\bin\', 'Chocolatey'),
            @('\pipx\venvs\', 'pipx'), @('\site-packages\', 'pipx'))) {
        if ($lower.Contains($layout[0])) { return $layout[1] }
    }
    return $null
}

# Puts the program in its folder: a new one in place by a rename, a running one renamed aside first as swap_windows.go names it, which the
# update sweeps once nothing runs it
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
        Write-Note "An icebath of this folder is running, so the program it runs was set aside as $(Split-Path -Leaf $aside) until it closes."
    }
}

function Install-Icebath {
    if (-not $Tier) { $Tier = 'full' }
    if ($Tier -cnotin @('full', 'noextras', 'core')) { Stop-Install "$Tier is no tier of icebath: give full, noextras or core." }
    if ($Channel -and (-not (Test-Shape $Channel '^[a-z0-9]+(-[a-z0-9]+)*$') -or $Channel.Length -gt 32)) {
        Stop-Install "$Channel is no channel name: a channel is named with lower case letters and digits joined by dashes, such as stable, main or canary."
    }
    if ($Version) {
        # Read by Resolve-Tag, which runs inside this function
        $Version = $Version -replace '^v', ''
        if (-not (Test-Shape $Version '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$')) {
            Stop-Install "$Version is no version of icebath, such as 1.4.2 or 1.5.0-main.4."
        }
    }
    if ($Checkout -and ($From -or $Version -or $Channel)) {
        Stop-Install '-Checkout publishes the program built in the checkout, which has no release to choose, so leave out -From, -Version and -Channel.'
    }
    $names = @($Without)
    if ($SkipBrowser) { $names += 'chromium' }
    if ($SkipComputerUse) { $names += 'cua-driver' }
    $leftOut = @()
    foreach ($name in $names) {
        if (-not (Test-Shape $name '^[a-z0-9][a-z0-9._-]{0,63}$')) { Stop-Install "$name is no name of a program. Programs are named in lower case, such as chromium or cua-driver." }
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
        Write-Warn 'GITHUB_TOKEN holds characters no GitHub token has, so it is not sent.'
        $token = ''
    }
    $script:Token = $token
    $proxyAddress = $Proxy
    if (-not $proxyAddress -and $PSVersionTable.PSVersion.Major -lt 6) { $proxyAddress = $env:HTTPS_PROXY }
    if ($proxyAddress) { $script:WebProxy = New-Object Net.WebProxy($proxyAddress, $true) }
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

    $arch = Get-Architecture
    # The tree: the checkout, the folder given, an earlier install of the script on the PATH, else the user's Programs folder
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
    if ($existing -and -not (Test-SamePath $existing.Path $program)) {
        $steward = Get-Steward $existing.Path
        if ($existingMethod -ceq 'checkout') {
            Write-Note "The command icebath ran the source checkout at $existingTree. New terminals run this install; setup-icebath.ps1 there publishes the checkout again."
        } elseif ($existingMethod -ceq 'script') {
            Write-Note "Another install of icebath is at $existingTree. Open it and type /uninstall to remove it; new terminals run this one."
        } elseif ($steward) {
            Write-Note "$steward installed icebath too, at $($existing.Path). New terminals run this install, as its folder comes first on the user PATH; remove the other with $steward's own command if you no longer want it."
        } else {
            Write-Note "Another icebath is at $($existing.Path). New terminals run this install, as its folder comes first on the user PATH."
        }
    } elseif (Test-Path -LiteralPath $program) {
        Write-Note "icebath is installed in $tree already, so this install replaces it there."
    }

    $tag = ''
    if (-not $Checkout) {
        $script:Work = New-Work
        $published = $null
        $digest = ''
        if ($From) {
            if (-not (Test-Path -LiteralPath $From -PathType Container)) { Stop-Install "$From is no folder. -From names the folder holding the archive of a release, checksums.txt and checksums.txt.sig." }
            if ($Version) {
                $tag = "v$Version"
                $archive = Get-ArchiveName $tag $arch
            } else {
                $prefix = 'icebath'
                if ($Tier -ne 'full') { $prefix = "icebath-$Tier" }
                $found = @(Get-ChildItem -LiteralPath $From -File | Where-Object { $_.Name -clike "$($prefix)_*_windows_$arch.zip" })
                if ($found.Count -eq 0) { Stop-Install "$From holds no archive of the $Tier tier for windows/$arch, such as $(Get-ArchiveName 'v1.0.0' $arch)." }
                if ($found.Count -gt 1) { Stop-Install "$From holds the archives of more than one release. Pass -Version to say which one to install." }
                $archive = $found[0].Name
                $tag = 'v' + ($archive.Substring($prefix.Length + 1) -split '_')[0]
            }
            foreach ($file in @($archive, 'checksums.txt')) {
                if (-not (Test-Path -LiteralPath (Join-Path $From $file))) { Stop-Install "$From holds no $file of the release $($tag -replace '^v', '')." }
                Copy-Item -LiteralPath (Join-Path $From $file) -Destination (Join-Path $script:Work $file)
            }
            if (Test-Path -LiteralPath (Join-Path $From 'checksums.txt.sig')) {
                Copy-Item -LiteralPath (Join-Path $From 'checksums.txt.sig') -Destination (Join-Path $script:Work 'checksums.txt.sig')
            }
            Write-Step "Installing icebath $($tag -replace '^v', '') for windows/$arch ($Tier) from $From"
        } else {
            $name = $script:ChannelName
            if (-not $name) { $name = 'stable' }
            $tag = Resolve-Tag $name
            if (-not (Test-Shape $tag '^v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$')) { Stop-Install "The release $tag is named as no version of icebath is." }
            $release = Invoke-GitHub "$($script:Repo.Api)/releases/tags/$tag" -Missing
            if (-not $release) { Stop-Install "$($script:RepoWeb) has published no release $tag. Its releases are listed at $($script:RepoWeb)/releases." }
            if ($release.draft) { Stop-Install "The release $tag of $($script:RepoWeb) is a draft, which nobody may install yet." }
            $published = $release.published_at
            $archive = Get-ArchiveName $tag $arch
            $assets = @{}
            foreach ($asset in $release.assets) { $assets[[string]$asset.name] = $asset }
            if (-not $assets.ContainsKey($archive)) { Stop-Install "The release $tag has no build for windows/$arch of the $Tier tier ($archive). Its files are listed at $($script:RepoWeb)/releases/tag/$tag." }
            if (-not $assets.ContainsKey('checksums.txt')) { Stop-Install "The release $tag lists no checksums.txt, so its files can't be checked, and nothing was installed." }
            foreach ($asset in @($assets[$archive], $assets['checksums.txt'], $assets['checksums.txt.sig'])) {
                if (-not $asset) { continue }
                $url = [string]$asset.browser_download_url
                if (-not ($url.StartsWith('https://') -or ($url.StartsWith('http://') -and $script:Repo.Scheme -eq 'http'))) {
                    Stop-Install "The release $tag names a file at an address the script does not trust."
                }
            }
            $digest = ([string]$assets[$archive].digest) -replace '^sha256:', ''
            if (-not $script:Commit) {
                $named = Invoke-GitHub "$($script:Repo.Api)/commits/$tag" -Soft
                if ($named -and (Test-Shape ([string]$named.sha) '^[0-9a-f]{40}$')) { $script:Commit = [string]$named.sha }
            }
            Write-Step "Downloading icebath $($tag -replace '^v', '') for windows/$arch ($Tier)"
            Receive-ReleaseFile $assets['checksums.txt'].browser_download_url (Join-Path $script:Work 'checksums.txt') 'checksums.txt'
            if ($assets.ContainsKey('checksums.txt.sig')) {
                Receive-ReleaseFile $assets['checksums.txt.sig'].browser_download_url (Join-Path $script:Work 'checksums.txt.sig') 'checksums.txt.sig'
            }
            Receive-ReleaseFile $assets[$archive].browser_download_url (Join-Path $script:Work $archive) $archive -Bar
        }

        # The signature of the checksums, then the archive against its checksum and the digest GitHub publishes of it
        $sums = Join-Path $script:Work 'checksums.txt'
        if ($TrustedKeys.Count -eq 0) {
            Write-Note 'This script carries no key to check the signature of a release with, so the release is checked by its checksum alone.'
        } elseif ($InsecureSkipSignature) {
            Write-Warn 'The signature of the release is not checked, as -InsecureSkipSignature asks: it is checked by its checksum alone.'
        } elseif (-not (Test-Path -LiteralPath "$sums.sig")) {
            Stop-Install "The release $($tag -replace '^v', '') is not signed, so nothing was installed. Run the script with -InsecureSkipSignature to install it by its checksum alone."
        } else {
            Assert-Signature $sums "$sums.sig" $published "the release $($tag -replace '^v', '')"
            Write-Good "The checksums of $($tag -replace '^v', '') carry a signature made with a key this script trusts"
        }
        $want = $null
        foreach ($line in [IO.File]::ReadAllLines($sums)) {
            if ($line.Trim() -match '^([0-9a-fA-F]{64})\s+\*?(\S.*)$' -and $Matches[2].Trim() -ceq $archive) { $want = $Matches[1].ToLowerInvariant(); break }
        }
        if (-not $want) { Stop-Install "The checksums of $($tag -replace '^v', '') list no $archive, so nothing was installed." }
        $got = (Get-FileHash -LiteralPath (Join-Path $script:Work $archive) -Algorithm SHA256).Hash.ToLowerInvariant()
        if ($got -ne $want) { Stop-Install "$archive did not download as its checksum says, so nothing was installed. Run the script again." }
        if ($digest -and (Test-Shape $digest '^[0-9a-fA-F]{64}$') -and $digest.ToLowerInvariant() -ne $want) {
            Stop-Install "The checksum of $archive and the digest GitHub publishes of it disagree, so nothing was installed."
        }
        Write-Good "$archive matches its checksum"

        New-Item -ItemType Directory -Force -Path $tree | Out-Null
        $staged = Join-Path $tree ".icebath.install.$PID.exe"
        try {
            Expand-Program (Join-Path $script:Work $archive) $staged
            Install-Program $staged $program
        } finally {
            if (Test-Path -LiteralPath $staged) { Remove-Item -LiteralPath $staged -Force }
        }
        Write-Good "icebath $($tag -replace '^v', '') is in $tree"
    } elseif (-not (Test-Path -LiteralPath $program)) {
        Stop-Install "$program is not there. Build it first: setup-icebath.ps1 in the checkout does."
    }

    # The user PATH, the session's PATH, and the entry of Apps and Features
    $userPath = @()
    if ($NoModifyPath) {
        if (-not (Test-UserPath $tree)) { Write-Note "The user PATH was left as it is, as asked. Put $tree on it to run icebath by its name." }
    } else {
        if (Add-UserPath $tree) { Write-Good "The user PATH holds $tree" }
        $userPath += $tree
    }
    if (-not (($env:Path -split ';') | Where-Object { Test-SamePath $_ $tree })) { $env:Path = "$tree;$env:Path" }
    $apps = ''
    if (-not $Checkout) {
        Register-Apps $tree ($tag -replace '^v', '')
        $apps = $AppsName
    }

    # The stamp, the last file of the install, in the order WriteStamp of internal/install writes it; only a channel the person named is kept
    $old = Read-Stamp $tree
    $method = 'script'
    $repositoryWeb = $script:RepoWeb
    if ($Checkout) {
        $method = 'checkout'
        $tag = ''
        $script:Commit = ''
        $git = Get-Command git -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
        if ($git) {
            # What git says on its error stream is no failure of the install, which Windows PowerShell would take it for under Stop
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
    foreach ($pair in $old) {
        if ($pair[0] -ceq 'completion' -and (Test-Path -LiteralPath $pair[1])) { $lines.Add("completion=$($pair[1])") }
    }
    foreach ($name in $leftOut) { $lines.Add("without=$name") }
    if ($apps) { $lines.Add("apps=$apps") }
    $lines.Add('completed=' + [DateTime]::UtcNow.ToString('yyyy-MM-ddTHH:mm:ssZ'))
    $stamp = Join-Path $tree $StampName
    $stagedStamp = "$stamp.$PID"
    [IO.File]::WriteAllText($stagedStamp, (($lines -join "`n") + "`n"), (New-Object Text.UTF8Encoding($false)))
    Move-Item -LiteralPath $stagedStamp -Destination $stamp -Force

    # What the person does next
    if ($Checkout) { Write-Good "The command icebath runs the program built in $Checkout" } else { Write-Good "icebath $($tag -replace '^v', '') is installed" }
    if ($script:RunAsFile -and -not $NoModifyPath) {
        Write-Host "`n   Open a new terminal, then run icebath to start.`n"
    } else {
        Write-Host "`n   Run icebath to start.`n"
    }
    if (-not $Checkout) {
        if ($leftOut.Count -gt 0) {
            Write-Note "The first time it starts, icebath installs the programs its features use, but $($leftOut -join ', '), and writes the completions of PowerShell."
        } else {
            Write-Note 'The first time it starts, icebath installs the programs its features use, such as Chromium for its browser, and writes the completions of PowerShell. /programs lists them.'
        }
    }
    Write-Note 'To remove icebath, open it and type /uninstall.'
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
