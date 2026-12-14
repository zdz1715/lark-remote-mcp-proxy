#
# lark-remote-mcp-proxy - Windows Installer Script (PowerShell 5.1+ / 7+)
#
# Usage:
#   irm https://raw.githubusercontent.com/zdz1715/lark-remote-mcp-proxy/main/scripts/install.ps1 | iex
#   $env:VERSION="v0.1.0"; irm https://raw.githubusercontent.com/zdz1715/lark-remote-mcp-proxy/main/scripts/install.ps1 | iex
#

$ErrorActionPreference = "Stop"
Set-StrictMode -Version Latest

if ($ExecutionContext.SessionState.LanguageMode -ne 'ConstrainedLanguage') {
    try {
        [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
    } catch {
        # Ignore failure, TLS 1.2 might already be default or restricted.
    }
}

$hasPath = ($null -ne $MyInvocation.MyCommand) -and ($null -ne $MyInvocation.MyCommand.PSObject.Properties['Path'])
$scriptPath = if ($hasPath) { $MyInvocation.MyCommand.Path } else { $null }
$isSourced = [string]::IsNullOrEmpty($scriptPath) -or ($MyInvocation.InvocationName -eq '.')

$script:stagingDir = $null
$script:installExitCode = 0

function Fail-Install {
    param([string]$Message)
    Write-Error $Message -ErrorAction Continue
    if ($isSourced) {
        throw $Message
    } else {
        $script:installExitCode = 1
    }
}

function Invoke-Install {
    param($ScriptArgs)

    $appName = "lark-remote-mcp-proxy"
    $repo = if (-not [string]::IsNullOrWhiteSpace($env:REPO)) { $env:REPO } else { "zdz1715/lark-remote-mcp-proxy" }
    $targetDir = if (-not [string]::IsNullOrWhiteSpace($env:INSTALL_DIR)) { $env:INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA "Programs\$appName" }
    $version = if (-not [string]::IsNullOrWhiteSpace($env:VERSION)) { $env:VERSION } else { "" }
    $noPath = $false
    $force = $false

    for ($i = 0; $i -lt $ScriptArgs.Count; $i++) {
        $arg = $ScriptArgs[$i]
        switch ($arg) {
            { $_ -eq "-d" -or $_ -eq "--dir" -or $_ -eq "-Dir" } {
                if ($i + 1 -lt $ScriptArgs.Count) {
                    $targetDir = $ScriptArgs[$i + 1]
                    $i++
                } else {
                    Fail-Install "Error: Missing value for $arg option."
                    return
                }
            }
            { $_ -eq "-v" -or $_ -eq "--version" -or $_ -eq "-Version" } {
                if ($i + 1 -lt $ScriptArgs.Count) {
                    $version = $ScriptArgs[$i + 1]
                    $i++
                } else {
                    Fail-Install "Error: Missing value for $arg option."
                    return
                }
            }
            { $_ -eq "--no-path" -or $_ -eq "-NoPath" } {
                $noPath = $true
            }
            { $_ -eq "-f" -or $_ -eq "--force" -or $_ -eq "-Force" } {
                $force = $true
            }
            { $_ -eq "-h" -or $_ -eq "--help" } {
                Write-Host "Usage: install.ps1 [options]"
                Write-Host ""
                Write-Host "Options:"
                Write-Host "  -d, --dir <path>      Custom installation directory (default: %LOCALAPPDATA%\Programs\$appName)"
                Write-Host "  -v, --version <tag>   Specific release version (e.g. v0.1.0; default: latest)"
                Write-Host "  -f, --force           Force reinstall even if the target version is already installed"
                Write-Host "  --no-path             Do not add the install directory to user Path"
                Write-Host "  -h, --help            Display this help message"
                $script:installExitCode = 0
                return
            }
            default {
                Fail-Install "Error: Unknown parameter: $arg"
                return
            }
        }
    }

    # 1. Detect Architecture (compatible with Windows PowerShell 5.1 & PowerShell 7+)
    Write-Host "Detecting system environment..."
    $archRaw = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
    $archUpper = if ($null -ne $archRaw) { $archRaw.ToUpperInvariant() } else { "" }
    if ($archUpper -eq "AMD64" -or $archUpper -eq "X64") {
        $arch = "amd64"
    } elseif ($archUpper -eq "ARM64") {
        $arch = "arm64"
    } else {
        Fail-Install "Fatal: Unsupported CPU architecture: $archRaw. Supported: amd64, arm64."
        return
    }
    Write-Host "OK: Platform detected: windows_$arch"

    # 2. Resolve Version (via releases/latest redirect to avoid GitHub API rate limits)
    $curlExe = Get-Command curl.exe -ErrorAction SilentlyContinue
    if ([string]::IsNullOrWhiteSpace($version)) {
        Write-Host "Querying latest release..."
        $latestUrl = ""
        try {
            if ($null -ne $curlExe) {
                $latestUrl = (& $curlExe.Source -fsSL -o NUL -w "%{url_effective}" "https://github.com/$repo/releases/latest").Trim()
                if ($LASTEXITCODE -ne 0) {
                    throw "curl.exe exited with code $LASTEXITCODE"
                }
            } else {
                $req = [System.Net.HttpWebRequest]::Create("https://github.com/$repo/releases/latest")
                $req.AllowAutoRedirect = $false
                $req.UserAgent = $appName
                $resp = $req.GetResponse()
                try {
                    $latestUrl = $resp.Headers["Location"]
                } finally {
                    $resp.Close()
                }
            }
        } catch {
            Fail-Install "Fatal: Failed to resolve latest release from GitHub. Check network/proxy or set `$env:VERSION. Details: $_"
            return
        }
        if ($latestUrl -match "/releases/tag/([^/?#]+)") {
            $version = $Matches[1]
        }
        if ([string]::IsNullOrWhiteSpace($version)) {
            Fail-Install "Fatal: Could not determine latest release tag from $latestUrl."
            return
        }
    }
    Write-Host "OK: Target version: $version"

    $binaryPath = Join-Path $targetDir "$appName.exe"
    if (Test-Path $binaryPath) {
        $installedVersion = ""
        try {
            $installedVersion = (& $binaryPath version 2>$null | Select-Object -First 1)
            if ($null -ne $installedVersion) { $installedVersion = $installedVersion.Trim() }
        } catch {
            $installedVersion = ""
        }
        if ($installedVersion -eq $version -and -not $force) {
            Write-Host "OK: $appName $version is already installed at $binaryPath."
            Write-Host "    Use --force to reinstall."
            $script:installExitCode = 0
            return
        }
        if (-not [string]::IsNullOrWhiteSpace($installedVersion)) {
            Write-Host "Upgrading $appName ($installedVersion -> $version)..."
        }
    }

    $archiveBase = "${appName}_${version}_windows_${arch}"
    $archiveName = "${archiveBase}.zip"
    $releaseBaseUrl = "https://github.com/$repo/releases/download/$version"
    $archiveUrl = "$releaseBaseUrl/$archiveName"
    $checksumsUrl = "$releaseBaseUrl/checksums.txt"

    # 3. Staging Directory & Download (with progress bar)
    $stagingDir = Join-Path ([System.IO.Path]::GetTempPath()) ("${appName}-install-" + [System.Guid]::NewGuid().ToString("N"))
    try {
        New-Item -ItemType Directory -Path $stagingDir -Force | Out-Null
    } catch {
        Fail-Install "Fatal: Failed to create staging directory at $stagingDir. Details: $_"
        return
    }
    $script:stagingDir = $stagingDir

    $archivePath = Join-Path $stagingDir $archiveName
    $checksumsPath = Join-Path $stagingDir "checksums.txt"

    Write-Host "Downloading $archiveName..."
    try {
        if ($null -ne $curlExe) {
            & $curlExe.Source -fL --progress-bar -o $archivePath $archiveUrl
            if ($LASTEXITCODE -ne 0) {
                throw "curl.exe exited with code $LASTEXITCODE"
            }
            & $curlExe.Source -fsSL -o $checksumsPath $checksumsUrl
            if ($LASTEXITCODE -ne 0) {
                throw "curl.exe failed to download checksums.txt (exit code $LASTEXITCODE)"
            }
        } else {
            $prevProgress = $ProgressPreference
            try {
                $ProgressPreference = 'Continue'
                Invoke-WebRequest -Uri $archiveUrl -OutFile $archivePath -UseBasicParsing
                $ProgressPreference = 'SilentlyContinue'
                Invoke-WebRequest -Uri $checksumsUrl -OutFile $checksumsPath -UseBasicParsing
            } finally {
                $ProgressPreference = $prevProgress
            }
        }
    } catch {
        Fail-Install "Fatal: Failed to download release artifacts from $releaseBaseUrl. Details: $_"
        return
    }

    # 4. SHA-256 Verification
    $expectedHash = ""
    foreach ($line in Get-Content -Path $checksumsPath) {
        if ($line -match "^\s*([0-9a-fA-F]{64})\s+\*?(.+?)\s*$") {
            if ($Matches[2] -eq $archiveName) {
                $expectedHash = $Matches[1].ToLowerInvariant()
                break
            }
        }
    }
    if ([string]::IsNullOrWhiteSpace($expectedHash)) {
        Fail-Install "Fatal: Could not find checksum entry for $archiveName in checksums.txt."
        return
    }

    $actualHash = $null
    if ($ExecutionContext.SessionState.LanguageMode -ne 'ConstrainedLanguage') {
        try {
            $actualHash = (Get-FileHash -Path $archivePath -Algorithm SHA256).Hash.ToLowerInvariant()
        } catch {
            # Fallback to certutil below
        }
    }
    if ($null -eq $actualHash) {
        try {
            $certutilOut = certutil -hashfile $archivePath SHA256
            if ($LASTEXITCODE -eq 0 -and $certutilOut.Count -ge 2) {
                $actualHash = ($certutilOut[1] -replace '\s').ToLowerInvariant()
            }
        } catch {
            # Handled below
        }
    }
    if ($null -eq $actualHash) {
        Fail-Install "Fatal: Failed to compute SHA-256 hash for $archiveName."
        return
    }
    if ($actualHash -ne $expectedHash) {
        Fail-Install "Security Halt: SHA-256 checksum mismatch for $archiveName. Expected: $expectedHash, Actual: $actualHash"
        return
    }
    Write-Host "OK: Download complete and SHA-256 verified."

    # 5. Extract, Place Binary & Unblock
    Write-Host "Extracting binary..."
    try {
        Expand-Archive -Path $archivePath -DestinationPath $stagingDir -Force
    } catch {
        Fail-Install "Fatal: Failed to extract $archiveName. Details: $_"
        return
    }

    $extractedBinary = Join-Path $stagingDir "$archiveBase\$appName.exe"
    if (-not (Test-Path $extractedBinary)) {
        Fail-Install "Fatal: Expected binary not found at $extractedBinary."
        return
    }

    $binaryPath = Join-Path $targetDir "$appName.exe"
    try {
        if (-not (Test-Path $targetDir)) {
            New-Item -ItemType Directory -Path $targetDir -Force | Out-Null
        }
        Copy-Item -Path $extractedBinary -Destination $binaryPath -Force
        Unblock-File -Path $binaryPath -ErrorAction SilentlyContinue
    } catch {
        Fail-Install "Write Error: Failed to install binary to $binaryPath (is it currently running?). Details: $_"
        return
    }
    Write-Host "OK: Installed $appName $version to $binaryPath"

    # 6. Update User Path
    $addedToPath = $false
    if (-not $noPath) {
        $userPath = [Environment]::GetEnvironmentVariable("Path", "User")
        $entries = @()
        if (-not [string]::IsNullOrWhiteSpace($userPath)) {
            $entries = $userPath.Split(";") | Where-Object { -not [string]::IsNullOrWhiteSpace($_) }
        }
        $normalizedDir = $targetDir.TrimEnd("\")
        $alreadyInPath = $false
        foreach ($entry in $entries) {
            if ($entry.TrimEnd("\").Equals($normalizedDir, [System.StringComparison]::OrdinalIgnoreCase)) {
                $alreadyInPath = $true
                break
            }
        }
        if (-not $alreadyInPath) {
            $newUserPath = if ([string]::IsNullOrWhiteSpace($userPath)) { $targetDir } else { "$userPath;$targetDir" }
            [Environment]::SetEnvironmentVariable("Path", $newUserPath, "User")
            $env:Path = "$env:Path;$targetDir"
            $addedToPath = $true
            Write-Host "OK: Added $targetDir to user Path."
        }
    }

    Write-Host ""
    Write-Host "Next steps:"
    if ($noPath) {
        Write-Host "  `"$binaryPath`" login"
        Write-Host "  `"$binaryPath`" setup"
    } else {
        if ($addedToPath) {
            Write-Host "  (Restart your terminal if '$appName' is not recognized in other windows)"
        }
        Write-Host "  $appName login"
        Write-Host "  $appName setup"
    }

    $script:installExitCode = 0
}

try {
    Invoke-Install $args
} finally {
    if ($null -ne $script:stagingDir -and (Test-Path $script:stagingDir)) {
        Remove-Item -Path $script:stagingDir -Recurse -Force -ErrorAction SilentlyContinue
    }
}

if ($script:installExitCode -ne 0) {
    if ($isSourced) {
        throw "Fatal: Installation failed."
    } else {
        exit $script:installExitCode
    }
}
