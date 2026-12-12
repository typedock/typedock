#!/usr/bin/env bash
set -euo pipefail

OUTPUT="${1:-public/app.fcgi}"
GOOS="${GOOS:-linux}"
GOARCH="${GOARCH:-amd64}"
VERSION="${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo 0.1.0-dev)}"
UPDATE_PUBLIC_KEYS="${UPDATE_PUBLIC_KEYS:-}"

mkdir -p "$(dirname "${OUTPUT}")"

LDFLAGS="-s -w -X github.com/typedock/typedock/internal/core.Version=${VERSION}"
if [[ -n "${UPDATE_PUBLIC_KEYS}" ]]; then
  LDFLAGS="${LDFLAGS} -X github.com/typedock/typedock/internal/update.DefaultPublicKeysCSV=${UPDATE_PUBLIC_KEYS}"
fi

echo "Building ${OUTPUT} (version=${VERSION}, ${GOOS}/${GOARCH}, CGO_ENABLED=0)..."
CGO_ENABLED=0 GOOS="${GOOS}" GOARCH="${GOARCH}" go build \
  -trimpath \
  -ldflags="${LDFLAGS}" \
  -o "${OUTPUT}" .

chmod +x "${OUTPUT}"
if command -v sha256sum >/dev/null 2>&1; then
  sha256sum "${OUTPUT}" | tee "${OUTPUT}.sha256"
fi
echo "Done: $(ls -lh "${OUTPUT}")"
