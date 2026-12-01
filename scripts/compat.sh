#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN="${ROOT}/target/luxi"
VENV="${ROOT}/target/compat-venv"
PORT="${LUXI_COMPAT_PORT:-19001}"
ADDR="127.0.0.1:${PORT}"
TMP="$(mktemp -d)"
PID=""

cleanup() {
  local rc=$?
  if [[ -n "${PID}" ]] && kill -0 "${PID}" 2>/dev/null; then
    kill "${PID}" 2>/dev/null || true
    wait "${PID}" 2>/dev/null || true
  fi
  if [[ ${rc} -ne 0 && -f "${TMP}/server.log" ]]; then
    echo "--- server log ---" >&2
    cat "${TMP}/server.log" >&2
  fi
  rm -rf "${TMP}"
}
trap cleanup EXIT

if [[ ! -x "${BIN}" ]]; then
  echo "build the binary first: make build" >&2
  exit 1
fi

if [[ ! -x "${VENV}/bin/python" ]]; then
  python3 -m venv "${VENV}"
fi
if ! "${VENV}/bin/python" -c 'import boto3' >/dev/null 2>&1; then
  "${VENV}/bin/pip" install -q boto3
fi

cat > "${TMP}/config.yaml" <<EOF
server:
  addr: "${ADDR}"
  read_timeout: "30s"
  write_timeout: "30s"
  max_body_size: 134217728
  skip_auth: false
log:
  level: "info"
  format: "console"
identities:
  - access_key: "e2e"
    secret_key: "e2e-secret"
    allowed_buckets: ["*"]
dynamic:
  enabled: true
  backend: "local"
  root: "${TMP}/buckets"
  allow_delete_bucket: true
mounts: []
EOF
chmod 600 "${TMP}/config.yaml"

"${BIN}" -c "${TMP}/config.yaml" > "${TMP}/server.log" 2>&1 &
PID=$!

for _ in $(seq 1 50); do
  if curl -fsS "http://${ADDR}/healthz" > /dev/null 2>&1; then
    break
  fi
  if ! kill -0 "${PID}" 2>/dev/null; then
    echo "server exited during startup" >&2
    exit 1
  fi
  sleep 0.1
done

"${VENV}/bin/python" "${ROOT}/scripts/compat_test.py" \
  --endpoint "http://${ADDR}" \
  --access-key "e2e" \
  --secret-key "e2e-secret"
