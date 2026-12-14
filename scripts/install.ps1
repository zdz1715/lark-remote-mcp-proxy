#
# lark-remote-mcp-proxy - Windows Installer Script (PowerShell)
#
# Downloads, verifies SHA-256 checksum, installs lark-remote-mcp-proxy.exe,
# and optionally adds the install directory to the user's Path.
#
# Usage:
#   irm https://raw.githubusercontent.com/zdz1715/lark-remote-mcp-proxy/main/scripts/install.ps1 | iex
#   & ([scriptblock]::Create((irm https://raw.githubusercontent.com/zdz1715/lark-remote-mcp-proxy/main/scripts/install.ps1))) -Version v0.1.0
#

param(
    [string]$Dir = "",
    [string]$Version = "",
    [switch]$NoPath,
    [string]$Repo = "zdz1715/lark-remote-mcp-proxy"
)

$ErrorActionPreference = "Stop"
$AppName = "lark-remote-mcp-proxy"

if ([string]::IsNullOrWhiteSpace($Dir)) {
    if (-not [string]::IsNullOrWhiteSpace($env:INSTALL_DIR)) {
        $Dir = $env:INSTALL_DIR
    } else {
        $Dir = Join-Path $env:LOCALAPPDATA "Programs\$AppName"
    }
}

if ([string]::IsNullOrWhiteSpace($Version) -and -not [string]::IsNullOrWhiteSpace($env:VERSION)) {
    $Version = $env:VERSION
}

Write-Host "Detecting system environment..."

$archRaw = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString().ToLowerInvariant()
switch ($archRaw) {
    "x64"   { $arch = "amd64" }
    "amd64" { $arch = "amd64" }
    "arm64" { $arch = "arm64" }
    default {
        Write-Error "Unsupported architecture: $archRaw. Supported: amd64, arm64."
        exit 1
    }
}

Write-Host "OK: Platform detected: windows_$arch"

if ([string]::IsNullOrWhiteSpace($Version)) {
    Write-Host "Querying latest release..."
    $release = Invoke-RestMethod -Uri "https://api.github.com/repos/$Repo/releases/latest" -Headers @{ "User-Agent" = $AppName }
    $Version = $release.tag_name
    if ([string]::IsNullOrWhiteSpace($Version)) {
        Write-Error "Failed to determine latest release tag from GitHub API."
        exit 1
    }
}

Write-Host "OK: Target version: $Version"

$archiveBase = "${AppName}_${Version}_windows_${arch}"
$archiveName = "${archiveBase}.zip"
$releaseBaseUrl = "https://github.com/$Repo/releases/download/$Version"
$archiveUrl = "$releaseBaseUrl/$archiveName"
$checksumsUrl = "$releaseBaseUrl/checksums.txt"

$stagingDir = Join-Path ([System.IO.Path]::GetTempPath()) ("${AppName}-install-" + [System.Guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Path $stagingDir -Force | Out-Null

try {
    $archivePath = Join-Path $stagingDir $archiveName
    $checksumsPath = Join-Path $stagingDir "checksums.txt"

    Write-Host "Downloading $archiveName..."
    Invoke-WebRequest -Uri $archiveUrl -OutFile $archivePath -UseBasicParsing
    Invoke-WebRequest -Uri $checksumsUrl -OutFile $checksumsPath -UseBasicParsing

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
        Write-Error "Could not find checksum entry for $archiveName in checksums.txt."
        exit 1
    }

    $actualHash = (Get-FileHash -Path $archivePath -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($actualHash -ne $expectedHash) {
        Write-Error "SHA-256 checksum mismatch for $archiveName. Expected: $expectedHash, Actual: $actualHash"
        exit 1
    }
    Write-Host "OK: Download complete and SHA-256 verified."

    Write-Host "Extracting binary..."
    Expand-Archive -Path $archivePath -DestinationPath $stagingDir -Force

    $extractedBinary = Join-Path $stagingDir "$archiveBase\$AppName.exe"
    if (-not (Test-Path $extractedBinary)) {
        Write-Error "Expected binary not found at $extractedBinary."
        exit 1
    }

    New-Item -ItemType Directory -Path $Dir -Force | Out-Null
    $binaryPath = Join-Path $Dir "$AppName.exe"
    Copy-Item -Path $extractedBinary -Destination $binaryPath -Force

    Write-Host "OK: Installed $AppName $Version to $binaryPath"

    $addedToPath = $false
    if (-not $NoPath) {
        $userPath = [Environment]::GetEnvironmentVariable("Path", "User")
        $entries = @()
        if (-not [string]::IsNullOrWhiteSpace($userPath)) {
            $entries = $userPath.Split(";") | Where-Object { -not [string]::IsNullOrWhiteSpace($_) }
        }
        $normalizedDir = $Dir.TrimEnd("\")
        $alreadyInPath = $false
        foreach ($entry in $entries) {
            if ($entry.TrimEnd("\").Equals($normalizedDir, [System.StringComparison]::OrdinalIgnoreCase)) {
                $alreadyInPath = $true
                break
            }
        }
        if (-not $alreadyInPath) {
            $newUserPath = if ([string]::IsNullOrWhiteSpace($userPath)) { $Dir } else { "$userPath;$Dir" }
            [Environment]::SetEnvironmentVariable("Path", $newUserPath, "User")
            $env:Path = "$env:Path;$Dir"
            $addedToPath = $true
            Write-Host "OK: Added $Dir to user Path."
        }
    }

    Write-Host ""
    Write-Host "Next steps:"
    if ($NoPath) {
        Write-Host "  `"$binaryPath`" login"
        Write-Host "  `"$binaryPath`" setup"
    } else {
        if ($addedToPath) {
            Write-Host "  (Restart your terminal if '$AppName' is not recognized in other windows)"
        }
        Write-Host "  $AppName login"
        Write-Host "  $AppName setup"
    }
} finally {
    if (Test-Path $stagingDir) {
        Remove-Item -Path $stagingDir -Recurse -Force -ErrorAction SilentlyContinue
    }
}
