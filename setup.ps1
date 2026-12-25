<#
.SYNOPSIS
Installs TresorBot Sun, Earth, or both from the official Windows amd64 GitHub release.

.DESCRIPTION
Downloads and verifies every selected release asset before changing the installation.
Installs binaries under ~/.local/bin and creates (but never overwrites) role configs under
~/.config/tresorbot. Does not require administrator privileges or modify PATH/services.

When a terminal is available it asks which component this machine should run, the admin
password for a freshly created config, and (for Earth) which agent adapters to install,
so the dashboards are usable as soon as the services start. Set TRESORBOT_NONINTERACTIVE=1
to skip every prompt, or pass -Adapters to choose Earth adapters without being asked.

.PARAMETER Role
sun, earth, or both. Asked interactively when omitted.

.PARAMETER Prerelease
Include prereleases when selecting the newest published release.

.PARAMETER Version
Install a pinned version. Accepts vN.N.N with an optional prerelease suffix.

.PARAMETER Adapters
Earth agent adapters to install without prompting: names, numbers from the list, "all" or "none".

.EXAMPLE
.\setup.ps1 -Role sun

.EXAMPLE
.\setup.ps1 -Role both -Prerelease

.EXAMPLE
.\setup.ps1 -Role earth -Version v1.2.3 -Adapters pi,claude-code
#>
[CmdletBinding()]
param(
    [ValidateSet('sun', 'earth', 'both')]
    [string] $Role,
    [switch] $Prerelease,
    [string] $Version = $env:TRESORBOT_VERSION,
    [string] $Adapters = ''
)

$ErrorActionPreference = 'Stop'

function Get-Release {
    param([string] $PinnedVersion, [bool] $WantPrerelease)
    $repo = 'https://api.github.com/repos/Ladbaby/TresorBot/releases'
    $headers = @{ Accept = 'application/vnd.github+json'; 'User-Agent' = 'TresorBot-setup' }
    if ($PinnedVersion) {
        if ($PinnedVersion -notmatch '^v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z]+(?:[.-][0-9A-Za-z]+)*)?$') {
            throw "Invalid version '$PinnedVersion'. Expected vN.N.N with an optional prerelease suffix."
        }
        return [pscustomobject]@{ tag_name = $PinnedVersion }
    }
    if ($WantPrerelease) {
        $releases = Invoke-RestMethod -Uri $repo -Headers $headers
        $release = $releases | Where-Object { -not $_.draft } | Select-Object -First 1
    } else {
        $release = Invoke-RestMethod -Uri "$repo/latest" -Headers $headers
        if ($release.draft) { $release = $null }
    }
    if (-not $release) { throw 'No matching published release was found.' }
    return $release
}

function Get-Asset {
    param($Release, [string] $Name)
    return [pscustomobject]@{ browser_download_url = "https://github.com/Ladbaby/TresorBot/releases/download/$($Release.tag_name)/$Name" }
}

function Confirm-Checksum {
    param([string] $Path, [string] $Name, [string[]] $Manifest)
    $entries = @($Manifest | Where-Object { $_ -match ('^([0-9a-fA-F]{64})\s+\*?(?:\./)?' + [regex]::Escape($Name) + '\s*$') })
    if ($entries.Count -ne 1) { throw "Missing or ambiguous checksum for '$Name'." }
    $expected = [regex]::Match($entries[0], '^([0-9a-fA-F]{64})').Groups[1].Value
    $stream = [IO.File]::OpenRead($Path)
    $sha = [Security.Cryptography.SHA256]::Create()
    try { $actual = [BitConverter]::ToString($sha.ComputeHash($stream)).Replace('-', '') }
    finally { $stream.Dispose(); $sha.Dispose() }
    if ($actual -ne $expected) { throw "SHA256 verification failed for '$Name'." }
}

function Read-Answer {
    param([string] $Question, [string] $Default = '')
    if ($Default) { Write-Host -NoNewline "$Question [$Default]: " }
    else { Write-Host -NoNewline "${Question}: " }
    $reply = Read-Host
    if ([string]::IsNullOrEmpty($reply)) { return $Default }
    return $reply.Trim()
}

function Set-ConfigAdminPassword {
    param([string] $Path, [string] $Password)
    $escaped = $Password.Replace("'", "''")
    $lines = [Collections.Generic.List[string]]::new()
    $lines.AddRange([string[]](Get-Content -LiteralPath $Path))
    $replaced = $false
    for ($i = 0; $i -lt $lines.Count; $i++) {
        if ($lines[$i] -match '^admin_password:') {
            if (-not $replaced) { $lines[$i] = "admin_password: '$escaped'"; $replaced = $true }
            else { $lines.RemoveAt($i); $i-- }
        }
    }
    if (-not $replaced) { $lines.Add("admin_password: '$escaped'") }
    [IO.File]::WriteAllText($Path, (($lines -join "`n") + "`n"))
}

function New-AdminPassword {
    $bytes = New-Object byte[] 16
    $rand = [Security.Cryptography.RandomNumberGenerator]::Create()
    try { $rand.GetBytes($bytes) } finally { $rand.Dispose() }
    return [BitConverter]::ToString($bytes).Replace('-', '').ToLowerInvariant()
}

function Get-AgentHint {
    param([string] $Name)
    $homeDir = if ($env:HOME) { $env:HOME } else { $env:USERPROFILE }
    switch ($Name) {
        'pi' {
            $cmd = Get-Command pi -ErrorAction SilentlyContinue
            if ($cmd) { return "detected: pi found at $($cmd.Source)" }
            if (Test-Path -LiteralPath (Join-Path $homeDir '.pi')) { return "detected: found $(Join-Path $homeDir '.pi')" }
        }
        'claude-code' {
            $cmd = Get-Command claude -ErrorAction SilentlyContinue
            if ($cmd) { return "detected: claude found at $($cmd.Source)" }
            if (Test-Path -LiteralPath (Join-Path $homeDir '.claude')) { return "detected: found $(Join-Path $homeDir '.claude')" }
        }
        'codex' {
            $cmd = Get-Command codex -ErrorAction SilentlyContinue
            if ($cmd) { return "detected: codex found at $($cmd.Source)" }
            if (Test-Path -LiteralPath (Join-Path $homeDir '.codex')) { return "detected: found $(Join-Path $homeDir '.codex')" }
        }
    }
    return 'not detected, still installable'
}

function Get-AgentCatalogue {
    $headers = @{ Accept = 'application/vnd.github+json'; 'User-Agent' = 'TresorBot-setup' }
    $release = Invoke-RestMethod -Uri 'https://api.github.com/repos/Ladbaby/TresorBot-agents/releases/latest' -Headers $headers
    $tag = [string]$release.tag_name
    if (-not $tag) { throw 'Agent adapter release has no tag.' }
    $digests = (Invoke-WebRequest -Uri "https://github.com/Ladbaby/TresorBot-agents/releases/download/$tag/digests.txt" -UseBasicParsing).Content
    $list = @()
    foreach ($line in ($digests -split "`r?`n")) {
        $parts = $line.Trim() -split '\s+'
        if ($parts.Count -lt 3 -or $parts[0] -notlike '*.json') { continue }
        if ($parts[1] -notmatch '^[0-9a-fA-F]{64}$') { continue }
        $name = $parts[0] -replace '\.json$', ''
        $version = 'unknown'
        if ($parts[2] -match '^(?<name>[^@]+)@(?<ver>.+)$') { $name = $Matches['name']; $version = $Matches['ver'] }
        $list += [pscustomobject]@{ Name = $name; Version = $version; Bundle = $parts[0]; Digest = $parts[1].ToLowerInvariant() }
    }
    if ($list.Count -eq 0) { throw 'Agent adapter release lists no bundles.' }
    return [pscustomobject]@{ Tag = $tag; Adapters = $list }
}

# Returns an object with Valid and the zero-based Indices picked. A result
# object is used instead of a bare array because PowerShell unrolls arrays on
# return, which would make "none" indistinguishable from an invalid answer.
function Resolve-AdapterSelection {
    param([string] $Text, $Catalogue)
    $items = @($Catalogue.Adapters)
    $tokens = @($Text.ToLowerInvariant() -split '[\s,]+' | Where-Object { $_ })
    if ($tokens.Count -eq 0) { return [pscustomobject]@{ Valid = $true; Indices = @() } }
    if ($tokens.Count -eq 1 -and $tokens[0] -eq 'none') { return [pscustomobject]@{ Valid = $true; Indices = @() } }
    if ($tokens.Count -eq 1 -and $tokens[0] -eq 'all') { return [pscustomobject]@{ Valid = $true; Indices = @(0..($items.Count - 1)) } }
    $picked = @()
    foreach ($token in $tokens) {
        $index = -1
        if ($token -match '^[0-9]+$') {
            $index = [int]$token - 1
            if ($index -lt 0 -or $index -ge $items.Count) { return [pscustomobject]@{ Valid = $false; Indices = @() } }
        } else {
            for ($i = 0; $i -lt $items.Count; $i++) {
                if ($items[$i].Name -eq $token) { $index = $i; break }
            }
            if ($index -lt 0) { return [pscustomobject]@{ Valid = $false; Indices = @() } }
        }
        if ($picked -notcontains $index) { $picked += $index }
    }
    return [pscustomobject]@{ Valid = $true; Indices = @($picked) }
}

function Show-AdapterInstallHint {
    param([string] $BinDir, [string] $Tag, $Items, [int[]] $Indices)
    foreach ($i in $Indices) {
        $item = $Items[$i]
        Write-Host ("  `"$BinDir/tresorbot-earth.exe`" agent install `"https://github.com/Ladbaby/TresorBot-agents/releases/download/$Tag/$($item.Bundle)`" --sha256 $($item.Digest)")
    }
}

try {
    if ($env:OS -ne 'Windows_NT') { throw 'This installer supports Windows only.' }
    $nativeArch = $env:PROCESSOR_ARCHITEW6432
    if (-not $nativeArch) { $nativeArch = $env:PROCESSOR_ARCHITECTURE }
    if ($nativeArch -ne 'AMD64') { throw "Windows amd64 is required (detected '$nativeArch')." }

    Add-Type -AssemblyName System.IO.Compression
    Add-Type -AssemblyName System.IO.Compression.FileSystem

    # Piped runs and redirected input have no terminal to answer prompts on, so
    # every question falls back to its default, matching the old one-shot flow.
    $interactive = $false
    if ($env:TRESORBOT_NONINTERACTIVE -notmatch '^(1|true|yes)$') {
        try { $interactive = -not [Console]::IsInputRedirected } catch { $interactive = $false }
    }
    if (-not $Role) {
        if (-not $interactive) { throw 'Specify -Role sun, earth, or both when no terminal is available.' }
        while ($true) {
            Write-Host ''
            Write-Host 'What should this machine run?'
            Write-Host '  1) Sun   - keeps your bots, memory and dashboard'
            Write-Host '  2) Earth - runs bots on this machine'
            Write-Host '  3) Both  - both on this machine'
            $choice = (Read-Answer 'Choice (1-3)').ToLowerInvariant()
            if ($choice -in @('1', 'sun')) { $Role = 'sun'; break }
            if ($choice -in @('2', 'earth')) { $Role = 'earth'; break }
            if ($choice -in @('3', 'both')) { $Role = 'both'; break }
            Write-Host 'Enter 1, 2 or 3.'
        }
    }
    if ($Adapters -and $Role -eq 'sun') { throw '-Adapters only applies to an Earth install.' }

    $wantPrerelease = $Prerelease.IsPresent -or ($env:TRESORBOT_PRERELEASE -match '^(1|true|yes)$')
    if ($Version -and $Prerelease) { throw 'Use either -Version or -Prerelease, not both.' }
    $release = Get-Release -PinnedVersion $Version -WantPrerelease $wantPrerelease
    $versionTag = [string]$release.tag_name
    if ($versionTag -notmatch '^v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z]+(?:[.-][0-9A-Za-z]+)*)?$') { throw "Release has invalid version tag '$versionTag'." }

    $roles = if ($Role -eq 'both') { @('sun', 'earth') } else { @($Role) }
    $installHome = if ($env:HOME) { $env:HOME } else { $env:USERPROFILE }
    if (-not $installHome) { throw 'Could not determine home directory.' }
    $binDir = Join-Path $installHome '.local/bin'
    $configDir = Join-Path $installHome '.config/tresorbot'
    $stage = Join-Path ([IO.Path]::GetTempPath()) ('tresorbot-setup-' + [guid]::NewGuid().ToString('N'))
    [void][IO.Directory]::CreateDirectory($stage)
    $createdConfigs = @()

    try {
        $manifestAsset = Get-Asset $release 'checksums.txt'
        $manifestPath = Join-Path $stage 'checksums.txt'
        Invoke-WebRequest -Uri $manifestAsset.browser_download_url -OutFile $manifestPath -UseBasicParsing
        $manifest = Get-Content -LiteralPath $manifestPath
        $prepared = @()

        foreach ($itemRole in $roles) {
            $base = "tresorbot-$itemRole-windows-amd64-$versionTag"
            $zipAsset = Get-Asset $release "$base.zip"
            $configAsset = Get-Asset $release "$itemRole.example.yaml"
            $zipPath = Join-Path $stage "$base.zip"
            $examplePath = Join-Path $stage "$itemRole.example.yaml"
            Invoke-WebRequest -Uri $zipAsset.browser_download_url -OutFile $zipPath -UseBasicParsing
            Confirm-Checksum $zipPath "$base.zip" $manifest
            if (-not (Test-Path -LiteralPath (Join-Path $configDir "$itemRole.yaml"))) {
                Invoke-WebRequest -Uri $configAsset.browser_download_url -OutFile $examplePath -UseBasicParsing
                Confirm-Checksum $examplePath "$itemRole.example.yaml" $manifest
                if ((Get-Item -LiteralPath $examplePath).Length -le 0) { throw 'Empty example configuration.' }
            }

            $exeName = "tresorbot-$itemRole-windows-amd64.exe"
            $exePath = Join-Path $stage $exeName
            $archive = [IO.Compression.ZipFile]::OpenRead($zipPath)
            try {
                $entries = @($archive.Entries | Where-Object { $_.FullName -ceq $exeName })
                if ($entries.Count -ne 1 -or $entries[0].Length -le 0) { throw "Archive must contain exactly one non-empty '$exeName'." }
                $input = $entries[0].Open()
                $output = [IO.File]::Create($exePath)
                try { $input.CopyTo($output) } finally { $output.Dispose(); $input.Dispose() }
            } finally { $archive.Dispose() }
            if ((Get-Item -LiteralPath $exePath).Length -le 0) { throw "Extracted executable '$exeName' is empty." }
            $prepared += [pscustomobject]@{ Role = $itemRole; Exe = $exePath; Example = $examplePath }
        }

        # All selected assets are downloaded, verified, and extracted before installation starts.
        [void][IO.Directory]::CreateDirectory($binDir)
        [void][IO.Directory]::CreateDirectory($configDir)
        foreach ($item in $prepared) {
            $destExe = Join-Path $binDir "tresorbot-$($item.Role).exe"
            if (Test-Path -LiteralPath $destExe) {
                $backup = "$destExe.bak"
                if (Test-Path -LiteralPath $backup) { Remove-Item -LiteralPath $backup -Force }
                Move-Item -LiteralPath $destExe -Destination $backup
            }
            Move-Item -LiteralPath $item.Exe -Destination $destExe -Force
            $destConfig = Join-Path $configDir "$($item.Role).yaml"
            if (-not (Test-Path -LiteralPath $destConfig)) {
                Copy-Item -LiteralPath $item.Example -Destination $destConfig
                $createdConfigs += $item.Role
            }
        }
    } finally {
        if (Test-Path -LiteralPath $stage) { Remove-Item -LiteralPath $stage -Recurse -Force }
    }

    # The example configs ship placeholders. Setting a real one here means the
    # dashboard works on first start instead of asking for a YAML edit.
    foreach ($itemRole in $createdConfigs) {
        $destConfig = Join-Path $configDir "$itemRole.yaml"
        if ($interactive) {
            Write-Host ''
            Write-Host "Set the admin password for the $itemRole dashboard."
            $password = Read-Answer 'Admin password (leave empty to generate one)'
            if (-not $password) {
                $password = New-AdminPassword
                Write-Host "Generated admin password: $password"
                Write-Host "Note it down; it is stored in $itemRole.yaml too."
            }
            try {
                Set-ConfigAdminPassword -Path $destConfig -Password $password
                Write-Host "Saved the admin password in $destConfig"
            } catch {
                Write-Host "Could not update $destConfig; edit admin_password by hand." -ForegroundColor Yellow
            }
        }
        if ((Get-Content -LiteralPath $destConfig -Raw) -match 'admin_password:\s*[''"]?(replace-with-your-owner-password|your-earth-admin-password)[''"]?\s*(\r?\n|$)') {
            Write-Host "Note: $destConfig still has the example admin_password. Set it before starting $itemRole." -ForegroundColor Yellow
        }
    }

    # Detection of a local agent is only a hint for the default answer: every
    # published adapter stays selectable even when its agent is not installed.
    $agentHostOk = $true
    if ($Role -ne 'sun') {
        $catalogue = $null
        try {
            $catalogue = Get-AgentCatalogue
        } catch {
            Write-Host "Could not fetch the agent adapter catalogue: $($_.Exception.Message)" -ForegroundColor Yellow
            Write-Host "Install an adapter later with: `"$binDir/tresorbot-earth.exe`" agent install <bundle-url> --sha256 <digest>"
            $agentHostOk = $false
        }
        if ($catalogue) {
            $items = @($catalogue.Adapters)
            if ($Adapters -and $Adapters.ToLowerInvariant() -eq 'none') {
                Write-Host 'No agent adapters selected.'
            } else {
                Write-Host ''
                Write-Host "Available agent adapters ($($catalogue.Tag)):"
                $defaults = @()
                for ($i = 0; $i -lt $items.Count; $i++) {
                    $hint = Get-AgentHint $items[$i].Name
                    Write-Host ("  {0}) {1} {2} - {3}" -f ($i + 1), $items[$i].Name, $items[$i].Version, $hint)
                    if ($hint -like 'detected*') { $defaults += ($i + 1) }
                }
                $picked = $null
                $asked = $false
                if ($Adapters) {
                    $picked = Resolve-AdapterSelection -Text $Adapters -Catalogue $catalogue
                    if (-not $picked.Valid) { throw "Unknown adapter selection: $Adapters (use listed names, numbers, all or none)." }
                    $asked = $true
                } elseif ($interactive) {
                    $defaultText = if ($defaults.Count -gt 0) { ($defaults -join ' ') } else { 'none' }
                    while ($null -eq $picked -or -not $picked.Valid) {
                        $reply = Read-Answer 'Install which adapters? Numbers or names separated by spaces, "all" or "none"' $defaultText
                        $picked = Resolve-AdapterSelection -Text $reply -Catalogue $catalogue
                        if (-not $picked.Valid) { Write-Host 'Pick numbers from the list, adapter names, "all" or "none".' }
                    }
                    $asked = $true
                } else {
                    Write-Host ''
                    Write-Host 'No agent adapters were installed because no terminal was available to ask.'
                    Write-Host 'Install one when Node.js 20+ and npm are on PATH:'
                    Show-AdapterInstallHint -BinDir $binDir -Tag $catalogue.Tag -Items $items -Indices @(0..($items.Count - 1))
                    $agentHostOk = $false
                }
                $indices = @()
                if ($null -ne $picked) { $indices = @($picked.Indices) }
                if ($indices.Count -gt 0) {
                    # Installing an adapter needs Node.js 20+ and npm, so check before
                    # starting: a missing runtime prints the commands to run later
                    # instead of leaving a half-installed adapter behind.
                    $missing = @()
                    if (-not (Get-Command node -ErrorAction SilentlyContinue)) { $missing += 'node' }
                    if (-not (Get-Command npm -ErrorAction SilentlyContinue)) { $missing += 'npm' }
                    if ($missing.Count -gt 0) {
                        Write-Host ''
                        Write-Host "Earth runs its agent adapters on Node.js 20+, and npm is needed to install them, but $($missing -join ' and ') was not found on PATH." -ForegroundColor Yellow
                        Write-Host 'Install Node.js 20+, then run:'
                        Show-AdapterInstallHint -BinDir $binDir -Tag $catalogue.Tag -Items $items -Indices $indices
                        $agentHostOk = $false
                    } else {
                        $nodeVersion = (& node --version 2>$null)
                        if ($nodeVersion -match '^v(\d+)' -and [int]$Matches[1] -lt 20) {
                            Write-Host "Warning: Node.js $nodeVersion is installed, but agent adapters need Node.js 20 or newer." -ForegroundColor Yellow
                        }
                        $installed = @(); $failed = @()
                        foreach ($i in $indices) {
                            $item = $items[$i]
                            $url = "https://github.com/Ladbaby/TresorBot-agents/releases/download/$($catalogue.Tag)/$($item.Bundle)"
                            Write-Host ''
                            Write-Host "Installing the $($item.Name) adapter..."
                            & (Join-Path $binDir 'tresorbot-earth.exe') agent install $url --sha256 $item.Digest
                            if ($LASTEXITCODE -eq 0) { $installed += $item.Name }
                            else {
                                Write-Host "Could not install the $($item.Name) adapter. Retry with:" -ForegroundColor Yellow
                                Show-AdapterInstallHint -BinDir $binDir -Tag $catalogue.Tag -Items $items -Indices @($i)
                                $failed += $item.Name
                            }
                        }
                        if ($installed.Count -gt 0) { Write-Host "Installed agent adapters: $($installed -join ' ')" }
                        if ($failed.Count -gt 0) { Write-Host "Some adapters failed to install: $($failed -join ' ')" -ForegroundColor Yellow }
                    }
                } elseif ($asked) {
                    Write-Host 'No agent adapters selected.'
                }
            }
        }
    }

    Write-Host ''
    Write-Host "Installed TresorBot $versionTag ($($roles -join ', ')) under $binDir."
    Write-Host 'Edit each config, then start the components you installed:'
    foreach ($itemRole in $roles) {
        Write-Host "  & `"$binDir/tresorbot-$itemRole.exe`" --config `"$configDir/$itemRole.yaml`""
    }
    Write-Host ''
    Write-Host 'After starting, finish setup in the web dashboards:'
    $step = 0
    if ($roles -contains 'sun') {
        $step++
        Write-Host "  $step. Sun:   open http://127.0.0.1:11520 and use Settings -> Connect Tresor."
    }
    if ($roles -contains 'earth') {
        $step++
        Write-Host "  $step. Earth: open http://127.0.0.1:11521 and use `"Connect to Sun`"."
    }
    if ($Role -ne 'sun' -and -not $agentHostOk) {
        $step++
        Write-Host "  $step. Install an agent adapter on this Earth (the commands above) before a bot can run on it."
    }
    Write-Host ''
    Write-Host 'No services have been started.'
    Write-Host 'Getting started guide:'
    Write-Host '  https://ladbaby.github.io/TresorBot-docs/docs/user/getting-started'
    Write-Host 'Add ~/.local/bin to your user PATH manually if desired; this installer does not change PATH.'
} catch {
    Write-Error $_
    exit 1
}
