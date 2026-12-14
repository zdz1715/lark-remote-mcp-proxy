@echo off
setlocal enabledelayedexpansion

set "APP_NAME=lark-remote-mcp-proxy"
if not defined REPO set "REPO=zdz1715/lark-remote-mcp-proxy"
set "CUSTOM_DIR=%INSTALL_DIR%"
set "REQ_VERSION=%VERSION%"
set "NO_PATH=0"
set "FORCE=0"

:parse_args
if "%~1"=="" goto :args_done
if /i "%~1"=="-d" goto :handle_dir
if /i "%~1"=="--dir" goto :handle_dir
if /i "%~1"=="-v" goto :handle_ver
if /i "%~1"=="--version" goto :handle_ver
if /i "%~1"=="--no-path" (
    set "NO_PATH=1"
    shift
    goto :parse_args
)
if /i "%~1"=="-f" (
    set "FORCE=1"
    shift
    goto :parse_args
)
if /i "%~1"=="--force" (
    set "FORCE=1"
    shift
    goto :parse_args
)
if /i "%~1"=="-h" goto :show_usage
if /i "%~1"=="--help" goto :show_usage
echo [ERROR] Unknown parameter: %~1 >&2
goto :show_usage_err

:handle_dir
if "%~2"=="" (
    echo [ERROR] Missing value for %~1 option. >&2
    exit /b 1
)
set "CUSTOM_DIR=%~2"
shift
shift
goto :parse_args

:handle_ver
if "%~2"=="" (
    echo [ERROR] Missing value for %~1 option. >&2
    exit /b 1
)
set "REQ_VERSION=%~2"
shift
shift
goto :parse_args

:show_usage
echo Usage: install.cmd [options]
echo.
echo Options:
echo   -d, --dir ^<path^>      Custom installation directory (default: %%LOCALAPPDATA%%\Programs\%APP_NAME%)
echo   -v, --version ^<tag^>   Specific release version (e.g. v0.1.0; default: latest)
echo   -f, --force           Force reinstall even if the target version is already installed
echo   --no-path             Do not add the install directory to user Path
echo   -h, --help            Display this help message
exit /b 0

:show_usage_err
call :show_usage
exit /b 1

:args_done
set "TARGET_DIR=!LOCALAPPDATA!\Programs\!APP_NAME!"
if not "!CUSTOM_DIR!"=="" set "TARGET_DIR=!CUSTOM_DIR!"
set "BINARY_PATH=!TARGET_DIR!\!APP_NAME!.exe"

REM 1. Detect Architecture
echo Detecting system environment...
set "CPU_ARCH=%PROCESSOR_ARCHITECTURE%"
if defined PROCESSOR_ARCHITEW6432 set "CPU_ARCH=%PROCESSOR_ARCHITEW6432%"
if /i "!CPU_ARCH!"=="AMD64" (
    set "ARCH=amd64"
) else if /i "!CPU_ARCH!"=="ARM64" (
    set "ARCH=arm64"
) else (
    echo Fatal: Unsupported CPU architecture: !CPU_ARCH!. Supported: amd64, arm64. >&2
    exit /b 1
)
echo OK: Platform detected: windows_!ARCH!

REM 2. Resolve Version (via releases/latest redirect to avoid GitHub API rate limits)
if "!REQ_VERSION!"=="" (
    echo Querying latest release...
    set "LATEST_URL="
    for /f "usebackq delims=" %%U in (`curl -fsSL -o NUL -w "%%{url_effective}" "https://github.com/!REPO!/releases/latest" 2^>nul`) do set "LATEST_URL=%%U"
    if defined LATEST_URL (
        set "TAG_PART=!LATEST_URL:*/releases/tag/=!"
        if not "!TAG_PART!"=="!LATEST_URL!" set "REQ_VERSION=!TAG_PART!"
    )
    if "!REQ_VERSION!"=="" (
        echo Fatal: Failed to resolve latest release from GitHub. Check network/proxy or set VERSION. >&2
        exit /b 1
    )
)
echo OK: Target version: !REQ_VERSION!

if exist "!BINARY_PATH!" (
    set "INSTALLED_VER="
    for /f "usebackq delims=" %%V in (`"!BINARY_PATH!" version 2^>nul`) do (
        if not defined INSTALLED_VER set "INSTALLED_VER=%%V"
    )
    if /i "!INSTALLED_VER!"=="!REQ_VERSION!" (
        if "!FORCE!"=="0" (
            echo OK: !APP_NAME! !REQ_VERSION! is already installed at !BINARY_PATH!.
            echo     Use --force to reinstall.
            exit /b 0
        )
    )
    if defined INSTALLED_VER (
        echo Upgrading !APP_NAME! ^(!INSTALLED_VER! -^> !REQ_VERSION!^)...
    )
)

set "ARCHIVE_BASE=!APP_NAME!_!REQ_VERSION!_windows_!ARCH!"
set "ARCHIVE_NAME=!ARCHIVE_BASE!.zip"
set "RELEASE_BASE_URL=https://github.com/!REPO!/releases/download/!REQ_VERSION!"
set "ARCHIVE_URL=!RELEASE_BASE_URL!/!ARCHIVE_NAME!"
set "CHECKSUMS_URL=!RELEASE_BASE_URL!/checksums.txt"

REM 3. Staging Directory & Download (with progress bar)
set "STAGING_DIR=!TEMP!\!APP_NAME!-install-!RANDOM!!RANDOM!"
mkdir "!STAGING_DIR!" 2>nul
if not exist "!STAGING_DIR!" (
    echo Fatal: Failed to create staging directory !STAGING_DIR!. >&2
    exit /b 1
)
set "ARCHIVE_PATH=!STAGING_DIR!\!ARCHIVE_NAME!"
set "CHECKSUMS_PATH=!STAGING_DIR!\checksums.txt"

echo Downloading !ARCHIVE_NAME!...
curl -fL --progress-bar "!ARCHIVE_URL!" -o "!ARCHIVE_PATH!"
if !ERRORLEVEL! neq 0 (
    echo Fatal: Failed to download !ARCHIVE_URL!. >&2
    rmdir /s /q "!STAGING_DIR!" >nul 2>&1
    exit /b 1
)

curl -fsSL "!CHECKSUMS_URL!" -o "!CHECKSUMS_PATH!"
if !ERRORLEVEL! neq 0 (
    echo Fatal: Failed to download !CHECKSUMS_URL!. >&2
    rmdir /s /q "!STAGING_DIR!" >nul 2>&1
    exit /b 1
)

REM 4. SHA-256 Verification
set "EXPECTED_HASH="
for /f "usebackq tokens=1,2" %%A in ("!CHECKSUMS_PATH!") do (
    set "FNAME=%%B"
    if "!FNAME:~0,1!"=="*" set "FNAME=!FNAME:~1!"
    if /i "!FNAME!"=="!ARCHIVE_NAME!" set "EXPECTED_HASH=%%A"
)
if "!EXPECTED_HASH!"=="" (
    echo Fatal: Could not find checksum entry for !ARCHIVE_NAME! in checksums.txt. >&2
    rmdir /s /q "!STAGING_DIR!" >nul 2>&1
    exit /b 1
)

set "ACTUAL_HASH="
for /f "usebackq skip=1 tokens=*" %%i in (`certutil -hashfile "!ARCHIVE_PATH!" SHA256 2^>nul`) do (
    if not defined ACTUAL_HASH (
        set "ACTUAL_HASH=%%i"
        set "ACTUAL_HASH=!ACTUAL_HASH: =!"
    )
)
if /i not "!ACTUAL_HASH!"=="!EXPECTED_HASH!" (
    echo Security Halt: SHA-256 checksum mismatch for !ARCHIVE_NAME!. >&2
    echo   Expected: !EXPECTED_HASH! >&2
    echo   Actual:   !ACTUAL_HASH! >&2
    rmdir /s /q "!STAGING_DIR!" >nul 2>&1
    exit /b 1
)
echo OK: Download complete and SHA-256 verified.

REM 5. Extract, Place Binary & Unblock
echo Extracting binary...
tar -xf "!ARCHIVE_PATH!" -C "!STAGING_DIR!"
if !ERRORLEVEL! neq 0 (
    echo Fatal: Failed to extract !ARCHIVE_NAME!. >&2
    rmdir /s /q "!STAGING_DIR!" >nul 2>&1
    exit /b 1
)

set "EXTRACTED_BIN=!STAGING_DIR!\!ARCHIVE_BASE!\!APP_NAME!.exe"
if not exist "!EXTRACTED_BIN!" (
    echo Fatal: Expected binary not found at !EXTRACTED_BIN!. >&2
    rmdir /s /q "!STAGING_DIR!" >nul 2>&1
    exit /b 1
)

if not exist "!TARGET_DIR!" mkdir "!TARGET_DIR!"
if not exist "!TARGET_DIR!" (
    echo Fatal: Failed to create target directory !TARGET_DIR!. >&2
    rmdir /s /q "!STAGING_DIR!" >nul 2>&1
    exit /b 1
)

copy /y "!EXTRACTED_BIN!" "!BINARY_PATH!" >nul
if !ERRORLEVEL! neq 0 (
    echo Write Error: Failed to write !BINARY_PATH! (is it currently running?). >&2
    rmdir /s /q "!STAGING_DIR!" >nul 2>&1
    exit /b 1
)
del "!BINARY_PATH!:Zone.Identifier" >nul 2>&1
rmdir /s /q "!STAGING_DIR!" >nul 2>&1

echo OK: Installed !APP_NAME! !REQ_VERSION! to !BINARY_PATH!

REM 6. Update User Path (via PowerShell to avoid setx 1024-char truncation)
if "!NO_PATH!"=="0" (
    powershell -NoProfile -ExecutionPolicy Bypass -Command ^
        "$dir = '!TARGET_DIR!'.TrimEnd('\');" ^
        "$p = [Environment]::GetEnvironmentVariable('Path', 'User');" ^
        "$parts = if ($p) { $p.Split(';') | Where-Object { $_ } } else { @() };" ^
        "if (-not ($parts | Where-Object { $_.TrimEnd('\').Equals($dir, [StringComparison]::OrdinalIgnoreCase) })) {" ^
        "  $next = if ($p) { \"$p;$dir\" } else { $dir };" ^
        "  [Environment]::SetEnvironmentVariable('Path', $next, 'User');" ^
        "  Write-Host \"OK: Added $dir to user Path.\"" ^
        "}"
)

echo.
echo Next steps:
if "!NO_PATH!"=="1" (
    echo   "!BINARY_PATH!" login
    echo   "!BINARY_PATH!" setup
) else (
    echo   (Restart your terminal for PATH changes to take effect)
    echo   !APP_NAME! login
    echo   !APP_NAME! setup
)
exit /b 0
