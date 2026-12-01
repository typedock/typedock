#!/usr/bin/env bash
# Boot the TypeDock dev server. Holds the process in the foreground.
# SQLite (the default driver) plus zero-touch install when the database has no users.
# Credentials below are the public local-dev values from CONTRIBUTING.md, not real secrets.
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

if [[ -x /usr/local/go/bin/go ]]; then
  export PATH="/usr/local/go/bin:${PATH}"
fi
export CGO_ENABLED=0
export GOTOOLCHAIN=local
hash -r
export DB_DRIVER=sqlite
export APP_URL="${APP_URL:-http://127.0.0.1:8080}"
export TYPEDOCK_SITE_NAME="${TYPEDOCK_SITE_NAME:-TypeDock Dev}"
export TYPEDOCK_ADMIN_EMAIL="${TYPEDOCK_ADMIN_EMAIL:-admin@example.com}"
export TYPEDOCK_ADMIN_PASSWORD="${TYPEDOCK_ADMIN_PASSWORD:-local-dev-password}"
export TYPEDOCK_SEED_DEMO="${TYPEDOCK_SEED_DEMO:-true}"

if curl -fsS --max-time 2 http://127.0.0.1:8080/healthz >/dev/null 2>&1; then
  echo "TypeDock already listening on :8080"
  exit 0
fi

echo "Starting TypeDock on :8080 (sqlite, zero-touch admin ${TYPEDOCK_ADMIN_EMAIL})"
exec go run . -http :8080
