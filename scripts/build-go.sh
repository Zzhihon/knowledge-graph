#!/usr/bin/env bash
set -euo pipefail

# Build the pure-Go (CGO_ENABLED=0) single binary `bin/kg-go`.
# Designed to run cleanly on mac-air (or CI) without Xcode CLT.

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
REPO_ROOT="$(cd -- "${SCRIPT_DIR}/.." && pwd -P)"
GO_DIR="${REPO_ROOT}/go"
OUT_PATH="${OUT:-${REPO_ROOT}/bin/kg-go}"

if ! command -v go >/dev/null 2>&1; then
  echo "[build-go] ERROR: 'go' binary not found in PATH" >&2
  exit 1
fi

if [[ ! -f "${GO_DIR}/go.mod" ]]; then
  echo "[build-go] ERROR: missing ${GO_DIR}/go.mod" >&2
  exit 1
fi

VERSION="${VERSION:-0.1.0-dev}"
COMMIT="${COMMIT:-$(git -C "${REPO_ROOT}" rev-parse --short HEAD 2>/dev/null || echo "unknown")}"
BUILD_DATE="${BUILD_DATE:-$(date -u +"%Y-%m-%dT%H:%M:%SZ")}"
LDFLAGS="-s -w -X main.Version=${VERSION} -X main.Commit=${COMMIT} -X main.BuildDate=${BUILD_DATE}"

mkdir -p "$(dirname -- "${OUT_PATH}")"

export CGO_ENABLED=0
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"

echo "[build-go] Building ${OUT_PATH} (CGO_ENABLED=0, version=${VERSION}, commit=${COMMIT})"
(
  cd -- "${GO_DIR}"
  go build -trimpath -ldflags "${LDFLAGS}" -o "${OUT_PATH}" ./cmd/kg
)
echo "[build-go] Built $(ls -lh "${OUT_PATH}")"
