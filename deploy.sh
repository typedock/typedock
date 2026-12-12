#!/usr/bin/env bash
# Deploy TypeDock to any SSH-accessible FastCGI shared host (Apache + mod_fcgid).
#
# Subdirectory or root deploy example:
#   DEPLOY_HOST=user@shared-host.example.com \
#   DEPLOY_DIR=/home/user/example.com/public_html/blog \
#   DEPLOY_URL=https://example.com/blog \
#   DEPLOY_PORT=22 \
#   SSH_KEY=~/.ssh/id_ed25519 \
#   ./deploy.sh
#
# Or build a standalone upload archive (no SSH needed):
#   GOOS=linux GOARCH=amd64 ./deploy.sh --bundle
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
GOOS="${GOOS:-linux}"
GOARCH="${GOARCH:-amd64}"
BUILD_BIN="${SCRIPT_DIR}/public/app.fcgi"

echo "==> 1. Building static ${GOOS}/${GOARCH} FastCGI binary..."
GOOS="${GOOS}" GOARCH="${GOARCH}" "${SCRIPT_DIR}/build.sh" "${BUILD_BIN}"

if [[ "${1:-}" == "--bundle" ]]; then
  STAGE="${SCRIPT_DIR}/dist/typedock-fcgi-stage"
  ARCHIVE="${SCRIPT_DIR}/dist/typedock-fcgi-${GOOS}-${GOARCH}.tar.gz"
  rm -rf "${STAGE}"
  mkdir -p "${STAGE}" "${SCRIPT_DIR}/dist"
  cp -a "${SCRIPT_DIR}/public/.htaccess" "${STAGE}/"
  cp -a "${BUILD_BIN}" "${STAGE}/app.fcgi"
  cp -a "${SCRIPT_DIR}/public/admin" "${STAGE}/admin"
  cp -a "${SCRIPT_DIR}/themes" "${STAGE}/themes"
  cp -a "${SCRIPT_DIR}/plugins" "${STAGE}/plugins"
  mkdir -p "${STAGE}/uploads" "${STAGE}/storage"
  chmod 700 "${STAGE}/storage"
  chmod 755 "${STAGE}/app.fcgi"
  tar -czf "${ARCHIVE}" -C "${STAGE}" .
  rm -rf "${STAGE}"
  echo "==> Bundle ready: $(ls -lh "${ARCHIVE}")"
  echo "Upload & extract directly into your webroot (e.g. /home/<user>/example.com/public_html/)."
  exit 0
fi

: "${DEPLOY_HOST:?Set DEPLOY_HOST (e.g. user@shared-host.example.com)}"
: "${DEPLOY_DIR:?Set DEPLOY_DIR (e.g. /home/user/example.com/public_html/blog)}"
DEPLOY_PORT="${DEPLOY_PORT:-22}"
DEPLOY_URL="${DEPLOY_URL:-}"
SSH_KEY="${SSH_KEY:-}"

SSH_OPTS=(-p "${DEPLOY_PORT}" -o BatchMode=yes -o StrictHostKeyChecking=accept-new)
RSYNC_SSH="ssh -p ${DEPLOY_PORT} -o BatchMode=yes -o StrictHostKeyChecking=accept-new"
if [[ -n "${SSH_KEY}" ]]; then
  SSH_OPTS+=(-i "${SSH_KEY}")
  RSYNC_SSH+=" -i ${SSH_KEY}"
fi

echo "==> 2. Preparing remote directory structure (${DEPLOY_DIR})..."
ssh "${SSH_OPTS[@]}" "${DEPLOY_HOST}" \
  "mkdir -p '${DEPLOY_DIR}/admin' '${DEPLOY_DIR}/uploads' '${DEPLOY_DIR}/themes' '${DEPLOY_DIR}/plugins' '${DEPLOY_DIR}/storage'"

echo "==> 3. Syncing flat webroot binary, .htaccess, admin assets, themes, and plugins..."
rsync -az -e "${RSYNC_SSH}" \
  "${BUILD_BIN}" "${SCRIPT_DIR}/public/.htaccess" \
  "${DEPLOY_HOST}:${DEPLOY_DIR}/"

rsync -az --delete -e "${RSYNC_SSH}" \
  "${SCRIPT_DIR}/public/admin/" "${DEPLOY_HOST}:${DEPLOY_DIR}/admin/"

rsync -az --delete -e "${RSYNC_SSH}" \
  "${SCRIPT_DIR}/themes/" "${DEPLOY_HOST}:${DEPLOY_DIR}/themes/"

rsync -az --delete -e "${RSYNC_SSH}" \
  "${SCRIPT_DIR}/plugins/" "${DEPLOY_HOST}:${DEPLOY_DIR}/plugins/"

echo "==> 4. Running remote DB migrations & restarting FastCGI safely..."
ssh "${SSH_OPTS[@]}" "${DEPLOY_HOST}" bash -s <<EOF
set -euo pipefail
chmod 755 '${DEPLOY_DIR}/app.fcgi'
chmod 700 '${DEPLOY_DIR}/storage'
'${DEPLOY_DIR}/app.fcgi' -root '${DEPLOY_DIR}' -cli migrate
# IMPORTANT: Use pkill -x (exact process name) so SSH session is never killed!
pkill -x app.fcgi || true
EOF

if [[ -n "${DEPLOY_URL}" ]]; then
  BASE_URL="${DEPLOY_URL%/}"
  echo "==> 5. Smoke checking ${BASE_URL}/healthz..."
  curl -fsSL "${BASE_URL}/healthz" && echo ""
  echo "==> 6. Verifying storage/ and config.json are blocked (expect HTTP 403)..."
  for PROTECTED in "/storage/cms.db" "/config.json"; do
    STATUS="$(curl -s -o /dev/null -w '%{http_code}' "${BASE_URL}${PROTECTED}" || true)"
    echo "GET ${BASE_URL}${PROTECTED} -> HTTP ${STATUS}"
    if [[ "${STATUS}" != "403" ]]; then
      echo "WARNING: Expected 403 for ${PROTECTED}, got ${STATUS}!" >&2
      exit 1
    fi
  done
fi

echo "==> Deploy complete!"
