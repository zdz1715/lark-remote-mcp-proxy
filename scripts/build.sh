#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT_DIR}"

APP_NAME="${APP_NAME:-lark-remote-mcp-proxy}"
DIST_DIR="${DIST_DIR:-dist}"
APPVERSION_PKG="github.com/zdz1715/appversion"

if [[ -z "${VERSION:-}" ]]; then
  if VERSION="$(git describe --tags --exact-match 2>/dev/null)"; then
    :
  elif VERSION="$(git describe --tags --always --dirty 2>/dev/null)"; then
    :
  else
    VERSION="v0.0.0-dev"
  fi
fi

GIT_COMMIT="$(git rev-parse HEAD 2>/dev/null || echo unknown)"
if [[ -z "$(git status --porcelain 2>/dev/null || true)" ]]; then
  GIT_TREE_STATE="clean"
else
  GIT_TREE_STATE="dirty"
fi
BUILD_DATE="$(date -u +'%Y-%m-%dT%H:%M:%SZ')"

DEFAULT_TARGETS="darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 windows/amd64 windows/arm64"
TARGETS="${TARGETS:-${DEFAULT_TARGETS}}"

LDFLAGS="-s -w"
LDFLAGS+=" -X ${APPVERSION_PKG}.name=${APP_NAME}"
LDFLAGS+=" -X ${APPVERSION_PKG}.version=${VERSION}"
LDFLAGS+=" -X ${APPVERSION_PKG}.gitCommit=${GIT_COMMIT}"
LDFLAGS+=" -X ${APPVERSION_PKG}.gitTreeState=${GIT_TREE_STATE}"
LDFLAGS+=" -X ${APPVERSION_PKG}.buildDate=${BUILD_DATE}"

rm -rf "${DIST_DIR}"
mkdir -p "${DIST_DIR}/.stage"

echo "Building ${APP_NAME} ${VERSION} (${GIT_COMMIT:0:7}, ${GIT_TREE_STATE})"

for target in ${TARGETS}; do
  goos="${target%/*}"
  goarch="${target#*/}"

  bin_name="${APP_NAME}"
  if [[ "${goos}" == "windows" ]]; then
    bin_name="${APP_NAME}.exe"
  fi

  archive_base="${APP_NAME}_${VERSION}_${goos}_${goarch}"
  stage_dir="${DIST_DIR}/.stage/${archive_base}"
  mkdir -p "${stage_dir}"

  echo "  -> ${goos}/${goarch}"
  CGO_ENABLED=0 GOOS="${goos}" GOARCH="${goarch}" \
    go build -trimpath -ldflags "${LDFLAGS}" -o "${stage_dir}/${bin_name}" .

  for extra in README.md LICENSE; do
    if [[ -f "${extra}" ]]; then
      cp "${extra}" "${stage_dir}/"
    fi
  done

  if [[ "${goos}" == "windows" ]]; then
    archive_path="${ROOT_DIR}/${DIST_DIR}/${archive_base}.zip"
    if command -v zip >/dev/null 2>&1; then
      (cd "${DIST_DIR}/.stage" && zip -q -r "${archive_path}" "${archive_base}")
    else
      python3 -c '
import os, sys, zipfile
root, base, out = sys.argv[1], sys.argv[2], sys.argv[3]
src = os.path.join(root, base)
with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED) as zf:
    for dirpath, _, filenames in os.walk(src):
        for fn in filenames:
            full = os.path.join(dirpath, fn)
            zf.write(full, os.path.relpath(full, root))
' "${DIST_DIR}/.stage" "${archive_base}" "${archive_path}"
    fi
  else
    tar -czf "${DIST_DIR}/${archive_base}.tar.gz" -C "${DIST_DIR}/.stage" "${archive_base}"
  fi
done

rm -rf "${DIST_DIR}/.stage"

(
  cd "${DIST_DIR}"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum *.tar.gz *.zip 2>/dev/null > checksums.txt || true
  else
    shasum -a 256 *.tar.gz *.zip 2>/dev/null > checksums.txt || true
  fi
)

echo ""
echo "Artifacts written to ${DIST_DIR}/:"
ls -lh "${DIST_DIR}"
