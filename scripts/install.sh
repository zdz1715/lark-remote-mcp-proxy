#!/usr/bin/env bash
#
# lark-remote-mcp-proxy - Unix Installer Script (macOS / Linux)
#
# Downloads, verifies SHA-256 checksum, and installs lark-remote-mcp-proxy.
#

set -euo pipefail

REPO="${REPO:-zdz1715/lark-remote-mcp-proxy}"
APP_NAME="lark-remote-mcp-proxy"
TARGET_DIR="${INSTALL_DIR:-$HOME/.local/bin}"
REQUESTED_VERSION="${VERSION:-}"
FORCE=false

show_usage() {
    cat <<EOF
Usage: install.sh [options]

Options:
  -d, --dir <path>        Specify a custom installation directory (default: \$HOME/.local/bin)
  -v, --version <tag>     Install a specific release version (e.g. v0.1.0; default: latest)
  -f, --force             Force reinstall even if the target version is already installed
  -h, --help              Display this help message

Environment variables:
  INSTALL_DIR             Same as --dir
  VERSION                 Same as --version
  REPO                    GitHub repository (default: zdz1715/lark-remote-mcp-proxy)
EOF
}

while [ "$#" -gt 0 ]; do
    case "$1" in
        -d|--dir)
            if [ -z "${2:-}" ]; then
                echo "[ERROR] Missing path for --dir parameter" >&2
                exit 1
            fi
            TARGET_DIR="$2"
            shift
            ;;
        -v|--version)
            if [ -z "${2:-}" ]; then
                echo "[ERROR] Missing value for --version parameter" >&2
                exit 1
            fi
            REQUESTED_VERSION="$2"
            shift
            ;;
        -f|--force)
            FORCE=true
            ;;
        -h|--help)
            show_usage
            exit 0
            ;;
        *)
            echo "[ERROR] Unknown parameter: $1" >&2
            show_usage >&2
            exit 1
            ;;
    esac
    shift
done

echo "⠋ Detecting system environment..."

case "$(uname -s)" in
    Darwin) os="darwin" ;;
    Linux)  os="linux" ;;
    *)
        echo "Fatal: Unsupported operating system: $(uname -s). Supported: macOS, Linux, Windows." >&2
        exit 1
        ;;
esac

case "$(uname -m)" in
    x86_64|amd64)  arch="amd64" ;;
    arm64|aarch64) arch="arm64" ;;
    *)
        echo "Fatal: Unsupported architecture: $(uname -m). Supported: amd64, arm64." >&2
        exit 1
        ;;
esac

echo "✓ Platform detected: ${os}_${arch}"

DOWNLOADER=""
if command -v curl >/dev/null 2>&1; then
    DOWNLOADER="curl"
elif command -v wget >/dev/null 2>&1; then
    DOWNLOADER="wget"
else
    echo "Fatal: Either curl or wget is required but neither is installed." >&2
    exit 1
fi

download_file() {
    local src="$1"
    local dst="$2"
    if [ "$DOWNLOADER" = "curl" ]; then
        curl -fsSL -o "$dst" "$src"
    else
        wget -q -O "$dst" "$src"
    fi
}

download_with_progress() {
    local src="$1"
    local dst="$2"
    if [ "$DOWNLOADER" = "curl" ]; then
        curl -fL --progress-bar -o "$dst" "$src"
    else
        wget -q --show-progress -O "$dst" "$src" 2>/dev/null || wget -O "$dst" "$src"
    fi
}

resolve_latest_version() {
    local latest_url=""
    if [ "$DOWNLOADER" = "curl" ]; then
        latest_url="$(curl -fsSL -o /dev/null -w '%{url_effective}' "https://github.com/${REPO}/releases/latest" 2>/dev/null || true)"
    else
        latest_url="$(wget --max-redirect=0 -S "https://github.com/${REPO}/releases/latest" 2>&1 | sed -n 's/^[[:space:]]*[Ll]ocation:[[:space:]]*//p' | tr -d '\r' | head -n 1 || true)"
    fi
    case "$latest_url" in
        */releases/tag/*)
            printf '%s\n' "${latest_url##*/releases/tag/}"
            ;;
    esac
}

version="$REQUESTED_VERSION"
if [ -z "$version" ]; then
    echo "⠋ Querying latest release..."
    version="$(resolve_latest_version)"
    if [ -z "$version" ]; then
        echo "Fatal: Could not resolve latest release from GitHub. Check network/proxy or pass --version <tag>." >&2
        exit 1
    fi
fi

echo "✓ Target version: ${version}"

BINARY_PATH="${TARGET_DIR}/${APP_NAME}"
if [ -x "$BINARY_PATH" ]; then
    installed_version="$("$BINARY_PATH" version 2>/dev/null | head -n 1 | tr -d '\r' || true)"
    if [ "$installed_version" = "$version" ] && [ "$FORCE" != true ]; then
        echo "✓ ${APP_NAME} ${version} is already installed at ${BINARY_PATH}."
        echo "  Use --force to reinstall."
        exit 0
    fi
    if [ -n "$installed_version" ]; then
        echo "⠋ Upgrading ${APP_NAME} (${installed_version} -> ${version})..."
    fi
fi

archive_base="${APP_NAME}_${version}_${os}_${arch}"
archive_name="${archive_base}.tar.gz"
release_base_url="https://github.com/${REPO}/releases/download/${version}"
archive_url="${release_base_url}/${archive_name}"
checksums_url="${release_base_url}/checksums.txt"

STAGING_DIR="$(mktemp -d 2>/dev/null || mktemp -d -t "${APP_NAME}")"
tmp_target=""
cleanup() {
    rm -rf "${STAGING_DIR:-}" 2>/dev/null || true
    rm -f "${tmp_target:-}" 2>/dev/null || true
}
trap cleanup EXIT

archive_path="${STAGING_DIR}/${archive_name}"
checksums_path="${STAGING_DIR}/checksums.txt"

echo "⠋ Downloading ${archive_name}..."
if ! download_with_progress "$archive_url" "$archive_path"; then
    echo "Fatal: Failed to download ${archive_url}." >&2
    exit 1
fi

if ! download_file "$checksums_url" "$checksums_path"; then
    echo "Fatal: Failed to download ${checksums_url}." >&2
    exit 1
fi

expected_hash="$(awk -v file="$archive_name" '$2 == file || $2 == "*" file { print $1; exit }' "$checksums_path")"
if [ -z "$expected_hash" ]; then
    echo "Fatal: Could not find checksum entry for ${archive_name} in checksums.txt." >&2
    exit 1
fi

if command -v sha256sum >/dev/null 2>&1; then
    actual_hash="$(sha256sum "$archive_path" | awk '{print $1}')"
elif command -v shasum >/dev/null 2>&1; then
    actual_hash="$(shasum -a 256 "$archive_path" | awk '{print $1}')"
else
    echo "Fatal: Neither sha256sum nor shasum is available to verify download integrity." >&2
    exit 1
fi

if [ "$actual_hash" != "$expected_hash" ]; then
    echo "Security Halt: SHA-256 checksum mismatch for ${archive_name}." >&2
    echo "  Expected: ${expected_hash}" >&2
    echo "  Actual:   ${actual_hash}" >&2
    exit 1
fi
echo "✓ Download complete and SHA-256 verified."

echo "⠋ Extracting binary..."
if ! tar -xzf "$archive_path" -C "$STAGING_DIR"; then
    echo "Extraction Error: Failed to extract ${archive_name}." >&2
    exit 1
fi

extracted_binary="${STAGING_DIR}/${archive_base}/${APP_NAME}"
if [ ! -f "$extracted_binary" ]; then
    echo "Extraction Error: Expected binary not found at ${extracted_binary}." >&2
    exit 1
fi

if ! mkdir -p "$TARGET_DIR" 2>/dev/null; then
    echo "Write Error: Permission denied creating ${TARGET_DIR}. Re-run with '--dir <writable_path>'." >&2
    exit 1
fi

# Write to a fresh temp file in TARGET_DIR and atomically rename so macOS Apple Silicon
# gets a new inode (avoiding cached code-signature SIGKILL on in-place overwrite).
tmp_target="${TARGET_DIR}/.${APP_NAME}.tmp.$$"
if ! cp "$extracted_binary" "$tmp_target" 2>/dev/null; then
    echo "Write Error: Permission denied writing to ${TARGET_DIR}. Re-run with '--dir <writable_path>'." >&2
    exit 1
fi

chmod +x "$tmp_target" || echo "Warning: Could not set executable bit on ${tmp_target}." >&2

if [ "$os" = "darwin" ]; then
    xattr -d com.apple.quarantine "$tmp_target" 2>/dev/null || true
fi

if ! mv -f "$tmp_target" "$BINARY_PATH" 2>/dev/null; then
    echo "Write Error: Failed to replace ${BINARY_PATH}. Re-run with '--dir <writable_path>'." >&2
    exit 1
fi
tmp_target=""

echo "✓ Installed ${APP_NAME} ${version} to ${BINARY_PATH}"

in_path=false
case ":${PATH}:" in
    *":${TARGET_DIR}:"*) in_path=true ;;
esac

echo ""
if [ "$in_path" = true ]; then
    echo "Next steps:"
    echo "  ${APP_NAME} login"
    echo "  ${APP_NAME} setup"
else
    shell_rc="$HOME/.profile"
    case "${SHELL:-}" in
        */zsh)  shell_rc="$HOME/.zshrc" ;;
        */bash) shell_rc="$HOME/.bashrc" ;;
    esac
    echo "Note: ${TARGET_DIR} is not currently in your PATH."
    echo ""
    echo "Option 1 - Run directly via absolute path (no PATH change needed):"
    echo "  ${BINARY_PATH} login"
    echo "  ${BINARY_PATH} setup"
    echo ""
    echo "Option 2 - Add ${TARGET_DIR} to PATH:"
    echo "  echo 'export PATH=\"${TARGET_DIR}:\$PATH\"' >> ${shell_rc}"
    echo "  source ${shell_rc}"
    echo "  ${APP_NAME} login && ${APP_NAME} setup"
fi
