#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN="${ROOT}/target/luxi"
PORT="${LUXI_E2E_PORT:-19000}"
BACKEND="${LUXI_E2E_BACKEND:-local}"
ADDR="127.0.0.1:${PORT}"
TMP="$(mktemp -d)"
PID=""

cleanup() {
  if [[ -n "${PID}" ]] && kill -0 "${PID}" 2>/dev/null; then
    kill "${PID}" 2>/dev/null || true
    wait "${PID}" 2>/dev/null || true
  fi
  rm -rf "${TMP}"
}
trap cleanup EXIT

if [[ ! -x "${BIN}" ]]; then
  echo "build the binary first: make build" >&2
  exit 1
fi

cat > "${TMP}/config.yaml" <<EOF
server:
  addr: "${ADDR}"
  read_timeout: "30s"
  write_timeout: "30s"
  max_body_size: 104857600
  skip_auth: true
log:
  level: "info"
  format: "console"
identities:
  - access_key: "e2e"
    secret_key: "e2e-secret"
    allowed_buckets: ["*"]
dynamic:
  enabled: true
  backend: "${BACKEND}"
  root: "${TMP}/buckets"
  allow_delete_bucket: true
mounts: []
backends:
  nfs:
    retries: 1
    retry_delay: "1ms"
    verify_mount: false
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
    cat "${TMP}/server.log" >&2
    exit 1
  fi
  sleep 0.1
done

BASE="http://${ADDR}"
check() {
  local desc="$1"
  local got="$2"
  local want="$3"
  if [[ "${got}" != "${want}" ]]; then
    echo "FAIL ${desc}: got '${got}', want '${want}'" >&2
    cat "${TMP}/server.log" >&2
    exit 1
  fi
  echo "PASS ${desc}"
}

health="$(curl -fsS "${BASE}/healthz")"
check "healthz" "${health}" "ok"

metrics="$(curl -fsS "${BASE}/metrics")"
if [[ "${metrics}" != *"luxi_http_requests_total"* ]]; then
  echo "FAIL metrics" >&2
  exit 1
fi
echo "PASS metrics"

status="$(curl -sS -o /dev/null -w '%{http_code}' -X PUT "${BASE}/e2e-bucket")"
check "CreateBucket" "${status}" "200"

listing="$(curl -fsS "${BASE}/")"
if [[ "${listing}" != *"<Name>e2e-bucket</Name>"* ]]; then
  echo "FAIL ListBuckets" >&2
  exit 1
fi
echo "PASS ListBuckets"

status="$(curl -sS -o /dev/null -w '%{http_code}' -X PUT --data-binary 'hello world' -H 'Content-Type: text/plain' "${BASE}/e2e-bucket/hello.txt")"
check "PutObject" "${status}" "200"

body="$(curl -fsS "${BASE}/e2e-bucket/hello.txt")"
check "GetObject" "${body}" "hello world"

range="$(curl -fsS -H 'Range: bytes=0-4' "${BASE}/e2e-bucket/hello.txt")"
check "GetObject range" "${range}" "hello"

listing="$(curl -fsS "${BASE}/e2e-bucket?list-type=2")"
if [[ "${listing}" != *"<Key>hello.txt</Key>"* ]]; then
  echo "FAIL ListObjectsV2" >&2
  exit 1
fi
echo "PASS ListObjectsV2"

init="$(curl -fsS -X POST "${BASE}/e2e-bucket/big.bin?uploads")"
upload_id="$(sed -n 's:.*<UploadId>\([^<]*\)</UploadId>.*:\1:p' <<< "${init}")"
if [[ -z "${upload_id}" ]]; then
  echo "FAIL CreateMultipartUpload: ${init}" >&2
  exit 1
fi
echo "PASS CreateMultipartUpload"

status="$(curl -sS -o /dev/null -w '%{http_code}' -X PUT --data-binary 'multipart-body' "${BASE}/e2e-bucket/big.bin?partNumber=1&uploadId=${upload_id}")"
check "UploadPart" "${status}" "200"

complete='<CompleteMultipartUpload><Part><PartNumber>1</PartNumber></Part></CompleteMultipartUpload>'
status="$(curl -sS -o /dev/null -w '%{http_code}' -X POST --data-binary "${complete}" "${BASE}/e2e-bucket/big.bin?uploadId=${upload_id}")"
check "CompleteMultipartUpload" "${status}" "200"

body="$(curl -fsS "${BASE}/e2e-bucket/big.bin")"
check "GetObject after multipart" "${body}" "multipart-body"

listing="$(curl -fsS "${BASE}/e2e-bucket?max-keys=1")"
if [[ "${listing}" != *"<ListBucketResult"* || "${listing}" != *"<IsTruncated>true</IsTruncated>"* ]]; then
  echo "FAIL ListObjectsV1" >&2
  exit 1
fi
echo "PASS ListObjectsV1"

status="$(curl -sS -o /dev/null -w '%{http_code}' -X PUT -H 'x-amz-copy-source: /e2e-bucket/hello.txt' "${BASE}/e2e-bucket/copied.txt")"
check "CopyObject" "${status}" "200"
body="$(curl -fsS "${BASE}/e2e-bucket/copied.txt")"
check "GetObject after copy" "${body}" "hello world"

status="$(curl -sS -o /dev/null -w '%{http_code}' -X DELETE "${BASE}/e2e-bucket/copied.txt")"
check "DeleteCopiedObject" "${status}" "204"

status="$(curl -sS -o /dev/null -w '%{http_code}' -X DELETE "${BASE}/e2e-bucket/hello.txt")"
check "DeleteObject" "${status}" "204"

status="$(curl -sS -o /dev/null -w '%{http_code}' -X DELETE "${BASE}/e2e-bucket/big.bin")"
check "DeleteMultipartObject" "${status}" "204"

status="$(curl -sS -o /dev/null -w '%{http_code}' -X DELETE "${BASE}/e2e-bucket")"
check "DeleteBucket" "${status}" "204"

echo "e2e (${BACKEND}) passed; data dir: ${TMP}/buckets"
