#!/usr/bin/env bash
# Idempotent Cloud Agent install: pin Go to the version in go.mod and fetch modules.
# Safe to re-run. Does not start the server (that belongs in start.sh).
set -euo pipefail

cd_module_root() {
  if [[ -f go.mod ]]; then
    return 0
  fi
  if [[ -f /agent/repos/typedock/go.mod ]]; then
    cd /agent/repos/typedock
    return 0
  fi
  if [[ -f /workspace/go.mod ]]; then
    cd /workspace
    return 0
  fi
  echo "typedock module root not found (expected go.mod)" >&2
  exit 1
}

cd_module_root

GO_VERSION="1.27.4"
# Published checksum for go1.27.4.linux-amd64.tar.gz from https://go.dev/dl/?mode=json
GO_SHA256="7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840"

have_go=0
# Compare the installed binary, not a toolchain GOTOOLCHAIN=auto would download
# because go.mod says `go 1.27.4`.
if command -v go >/dev/null 2>&1; then
  got="$(GOTOOLCHAIN=local go version 2>/dev/null || true)"
  if [[ "${got}" == "go version go${GO_VERSION} "* ]]; then
    have_go=1
  fi
fi

if [[ "${have_go}" -ne 1 ]]; then
  arch="$(uname -m)"
  if [[ "${arch}" != "x86_64" ]]; then
    echo "Go ${GO_VERSION} install supports linux/amd64 only (got ${arch})" >&2
    exit 1
  fi
  tmp="$(mktemp -d)"
  trap 'rm -rf "${tmp}"' EXIT
  tarball="${tmp}/go.tgz"
  curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz" -o "${tarball}"
  echo "${GO_SHA256}  ${tarball}" | sha256sum -c -
  sudo rm -rf /usr/local/go
  sudo tar -C /usr/local -xzf "${tarball}"
  sudo ln -sfn /usr/local/go/bin/go /usr/local/bin/go
  sudo ln -sfn /usr/local/go/bin/gofmt /usr/local/bin/gofmt
  hash -r
  trap - EXIT
  rm -rf "${tmp}"
fi

if [[ -x /usr/local/go/bin/go ]]; then
  export PATH="/usr/local/go/bin:${PATH}"
fi
export CGO_ENABLED=0
export GOTOOLCHAIN=local
hash -r
go version
go mod download
# Warm the build cache so later `go test` / `go run` do not recompile the world.
CGO_ENABLED=0 go build -o /tmp/typedock-install-check .
rm -f /tmp/typedock-install-check
echo "install ok: $(go env GOVERSION) modules cached"
