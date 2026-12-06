# luxi

> "luxi" (露晞) alludes to *Xie Lu* (薤露), an old Han-dynasty folk song:
>
> 薤上露，何易晞。
> 露晞明朝更复落，人死一去何时归。
>
> *Dew on the scallion — how quickly it dries. The dew returns at dawn, but a man who is gone returns no more.*
>
> This project is dedicated to my friend who is gone.
>
> Its prototype came from a storage gateway he built at work: a BOS-protocol frontend bridging inward to S3-compatible object storage, local filesystems and NFS, making storage onboarding simple for privately deployed video-transcoding services.

[中文](README.md) · Design outline: [docs/design.md](docs/design.md)

Stateless S3 gateway: exposes the AWS S3 protocol externally and routes buckets internally to local filesystems / NFS / WebDAV or to the **native protocols** of major object stores (OSS / COS / TOS / BOS / GCS / Azure Blob / MinIO / Ceph RGW), re-signing each upstream request with that backend's credentials.

Core boundary: **luxi holds no metadata. With luxi stopped, backend data stays in its native form and remains readable by other tools.** Object-store backends use official Go SDKs and their own signing protocols, never their S3-compatible endpoints.

## 1. Features

**S3 protocol gateway**

- Addressing: path-style plus virtual-host-style gated by the `server.virtual_host_domains` allowlist (wildcard DNS and TLS certificates are prepared outside luxi)
- Bucket operations: CreateBucket, HeadBucket, DeleteBucket, ListBuckets
- Object operations: PutObject, GetObject, HeadObject, DeleteObject, DeleteObjects (quiet mode), CopyObject
- Listing: ListObjects V1 (marker paging), ListObjects V2 (continuation-token paging), single-character delimiter / common prefixes, `encoding-type=url`, `max-keys=0`
- Transfer: single-range GET, conditional headers (`If-Match` / `If-None-Match`), streaming `aws-chunked` uploads in all three payload modes, including trailer signatures and trailing checksums (CRC32 / CRC32C / CRC64NVME / SHA1 / SHA256)
- Conditional writes: PutObject honours `If-None-Match: *` (create only if absent) and `If-Match` (overwrite only on ETag match); implemented atomically for local / NFS / WebDAV and `501` elsewhere
- SSE-C: AES-256-CTR encryption and decryption inside the gateway; keys are never persisted, only the IV and key MD5 are stored as metadata. PUT / GET / HEAD / Range are supported; a missing or mismatched key returns `400`
- Integrity: `Content-MD5` and `x-amz-checksum-*` are verified while the body streams; a mismatch returns `BadDigest` before any object is committed
- Multipart: CreateMultipartUpload, UploadPart, UploadPartCopy, CompleteMultipartUpload, AbortMultipartUpload, ListParts (`part-number-marker` / `max-parts`), ListMultipartUploads (`prefix` / `delimiter` / `key-marker` / `upload-id-marker` / `max-uploads`)
- Presigned URL: query SigV4 verification with expiry and parameter-tamper detection
- POST Object: browser form uploads validated against a presigned POST policy (signature, expiry, `eq` / `starts-with` / `content-length-range` conditions, and field coverage), with `${filename}`, `success_action_status` and `success_action_redirect`

**Authentication and security**

- SigV4 verification (header and query), identity list plus bucket allowlist
- Two independent trust chains: clients sign with luxi credentials, luxi re-signs with backend credentials; client `Authorization` is never forwarded
- Environment-variable placeholders for secrets; startup warnings for world-readable configs and `skip_auth: true`
- Per-segment key escaping, reserved-prefix rejection, symlink-escape rejection, atomic writes (temp file + rename)

**Storage backends**

- Static mounts take precedence, with a single-backend dynamic zone as fallback; read-only mounts return `403 AccessDenied`
- local: native directory layout, metadata mirrored under `.luxi_meta` in the bucket root
- NFS: reuses the filesystem layout, adds mount verification and bounded retry on transient errors (ESTALE / EIO / timeouts)
- WebDAV: MKCOL / PROPFIND / GET / HEAD / PUT / DELETE / COPY; Range, conditional headers and CopyObject are forwarded to the upstream server, and unsupported capabilities return `501` via the capability bits
- Named native object-store providers (official Go SDKs, native protocols):
  - Alibaba Cloud OSS (`OSS4-HMAC-SHA256` / `x-oss-*`), Tencent COS (`q-sign-algorithm`), Volcengine TOS (`TOS4-HMAC-SHA256` / `x-tos-*`), Baidu BOS (`bce-auth-v1` / `x-bce-*`)
  - Google Cloud Storage (JSON API), Azure Blob (Shared Key / `x-ms-*`)
  - MinIO (official minio-go SDK), Ceph RGW (S3 is RGW's native object layer, served by the path-style S3 backend)
- Named providers share one `native` layer: capability negotiation, error normalization, and stateless multipart / CopyObject emulation built on plain object operations, so S3 semantics do not vary with SDK differences
- `backends.s3` remains for generic S3 backends; it is not an "S3-compatible preset" for any cloud vendor

**Operations**

- Access logs: req-id, identity, method, bucket, key, status, bytes, duration, matched backend, upstream status
- `/healthz`, `/version`
- `/metrics`: Prometheus text format — request count, latency summary, response bytes
- `/debug/pprof/` behind `server.pprof_enabled`
- `SIGHUP` reloads configuration: rebuilds the dependency graph and swaps it atomically, keeping the old config on failure

## 2. Architecture

![luxi layered architecture and two trust chains](docs/images/luxi-layered-architecture.en.svg)

Protocol and storage are decoupled: `api` handles S3 protocol semantics only, `routing` resolves `(bucket, key)` into `(backend, target)`, and backends implement `contracts.StorageBackend` without any HTTP awareness. `contracts.StorageBackend` is the single backend interface in the project (it also carries S3Error and bucket/key validation); named providers converge their native protocols onto it through official SDKs, while `native` is a private in-package shared adapter.

The two credential chains are isolated: the client is verified with luxi AK/SK, and luxi re-signs with the backend AK/SK. Signature headers such as `Authorization`, `Host` and `x-amz-date` are never forwarded; only business-semantic headers pass through (`Content-Type`, `Content-MD5`, `Range`, conditionals, `x-amz-meta-*`).

## 3. Quick Start

```bash
make build
./target/luxi -c conf/default.yaml
```

The default listener is `:9000`, the dynamic-zone root is `./data/luxi-buckets`, and the default identity is `luxi` / `luxi-secret-change-me` with `skip_auth: true` for local debugging.

```bash
# Create a bucket and write an object (auth is skipped by default)
curl -X PUT http://127.0.0.1:9000/hello-bucket
printf 'hello luxi\n' | curl -X PUT --data-binary @- http://127.0.0.1:9000/hello-bucket/hello.txt
curl http://127.0.0.1:9000/hello-bucket/hello.txt
curl http://127.0.0.1:9000/hello-bucket?list-type=2
```

In production, override the secrets in a config file and use environment-variable placeholders:

```yaml
server:
  skip_auth: false
  # For virtual-host-style, list the domains served by this gateway.
  # DNS and certificates are managed outside luxi.
  # virtual_host_domains: ["s3.example.com"]

identities:
  - access_key: "${LUXI_ACCESS_KEY}"
    secret_key: "${LUXI_SECRET_KEY}"
    allowed_buckets: ["prod-bucket"]
```

The config file can be selected with `-c <path>` or `LUXI_CONFIG`; `-c embedded` uses the binary's built-in config. World-readable configs and `skip_auth: true` produce WARN messages at startup. Bucket deletion in the dynamic zone is disabled by default; enable it with `dynamic.allow_delete_bucket: true`.

To use an NFS mount as a backend, enable mount verification so a plain local directory is not mistaken for NFS:

```yaml
dynamic:
  enabled: true
  backend: nfs
  root: /mnt/nas/luxi-buckets
backends:
  nfs:
    retries: 2
    retry_delay: "100ms"
    verify_mount: true
```

`verify_mount: true` reads `/proc/mounts` (or runs `mount` on macOS) to confirm that the root lies inside an NFS mount. `retries` applies only to safely replayable reads and idempotent writes; uploads with a body and non-idempotent operations are not retried.

To connect an object store, use a named provider and reference its name from `dynamic.provider` or `mounts[].provider`. `backend` and `provider` cannot appear together:

```yaml
providers:
  aliyun:
    type: oss
    region: "cn-hangzhou"
    endpoint: "https://oss-cn-hangzhou.aliyuncs.com"
    access_key: "${ALIYUN_ACCESS_KEY}"
    secret_key: "${ALIYUN_SECRET_KEY}"
  gcp:
    type: gcs
    project_id: "${GCP_PROJECT_ID}"
    credentials_file: "/etc/luxi/gcp.json"
  azure:
    type: azure
    account_name: "${AZURE_ACCOUNT_NAME}"
    account_key: "${AZURE_ACCOUNT_KEY}"

dynamic:
  enabled: true
  provider: aliyun
  allow_delete_bucket: false

mounts:
  - name: archive
    provider: gcp
    target: my-gcs-bucket      # upstream bucket name
    mode: ro
```

Supported `type` values: `oss`, `cos`, `tos`, `bos`, `gcs`, `azure`, `minio`, `ceph`. `gcs` supports `credentials_file` / `credentials_json`, falling back to Application Default Credentials; `azure` requires `account_name` plus `account_key`; the other types require `access_key` plus `secret_key`, with `region` also required for `oss` / `tos` and `endpoint` for `tos` / `bos` / `minio` / `ceph`. `insecure: true` allows self-hosted HTTP endpoints, and `anonymous: true` is for local unauthenticated testing.

Operations endpoints: `/healthz`, `/version` and `/metrics` are always available; `/debug/pprof/` is exposed when `pprof_enabled: true`; send `SIGHUP` to trigger a config reload.

## 4. Development

Directory layout:

```
main.go                  Entry point
conf/                    Embedded default config
internal/
  api/                  S3 protocol layer: routing, XML, error codes, response headers
  app/                  Wiring and lifecycle, config reload
  auth/                 SigV4 verification, identities, streaming chunk verification
  backend/local/        Local filesystem backend
  backend/nfs/          NFS backend (filesystem layout + mount check + bounded retry)
  backend/native/       Shared native-provider adapter (capability / errors / stateless multipart)
  backend/oss|cos|tos|bos|gcs|azure|minio/  Official Go SDK drivers for each native protocol
  backend/s3/           Generic S3 backend (upstream re-sign; Ceph RGW reuses it)
  backend/webdav/       WebDAV backend
  config/               Config parsing and validation (config.go / validate.go / options.go)
  contracts/            Backend interface, DTOs, S3Error, bucket/key validation
  routing/              bucket -> backend/target resolution
  logger/               zerolog setup (used by app only)
  observability/        Access logs, metrics
  providers/            Named provider registry (type -> official SDK driver)
scripts/e2e.sh           End-to-end script (LUXI_E2E_BACKEND=nfs switches to NFS)
test/e2e/               AWS SDK Go v2 black-box S3 client end-to-end tests
```

Common commands:

```bash
make build          # Build ./target/luxi
make test           # go test ./...
make vet            # go vet ./...
make run            # Start with the default config
make e2e            # Start a real process and run end-to-end checks (local backend)
make e2e-nfs        # Same, using the NFS backend
```

`make test` runs `go test ./...`, which already includes the HTTP-layer e2e tests, wire-protocol assertions for every native provider, in-memory driver tests for `native`, and config/wiring tests. There is no need for separate make targets.

CI is configured in `.github/workflows/ci.yml`: pushes to `main` and pull requests run a gofmt check, `make all` (test + vet + build), `go test -race ./...`, `make e2e` and `make e2e-nfs`.

`make e2e` starts a real process with a temporary `skip_auth: true` config and uses curl to check healthz, metrics, bucket creation, V1/V2 listing, Put/Get/Range, CopyObject, multipart, deletion of objects and buckets. `make e2e-nfs` runs the same checks against the NFS backend (no real NFS server in the test environment, so `verify_mount: false` and a temporary directory stands in for the mount).

`test/e2e/s3_compat_test.go` is the HTTP-layer end-to-end test (covered by `make test`): it drives a real luxi handler with the official AWS SDK for Go v2 `s3.Client` through full SigV4, covering the bucket/object lifecycle, user metadata, Range, conditional headers, V1/V2 listing, CopyObject, DeleteObjects, the full multipart lifecycle, and presigned PUT/GET. A separate case exercises SDK virtual-host addressing and SigV4 through a local transport rewrite, so no wildcard DNS is needed. It no longer depends on Python, boto3 or a virtualenv. Unit tests additionally use AWS SDK-signed requests to verify URI encoding, query sorting, signature-tamper rejection and `aws-chunked` verification.

`internal/providers/native_protocol_test.go` and `native_protocol_head_test.go` use `httptest` to assert wire formats for each native provider: OSS (`OSS4-HMAC-SHA256`), COS (`q-sign-algorithm`), TOS (`TOS4-HMAC-SHA256`), BOS (`bce-auth-v1`), Azure (`SharedKey`), GCS JSON API paths and MinIO (`AWS4-HMAC-SHA256`), and confirm that no `x-amz-*` headers are sent (except MinIO, whose native object protocol is S3). The `native` layer also has in-memory driver tests covering multipart emulation, CopyObject conditions and hidden staging keys.

### Known limitations

- Virtual-host-style requires a `server.virtual_host_domains` allowlist; wildcard DNS and TLS certificates are the deployment's responsibility, not luxi's.
- Delimiter is limited to one character per the S3 spec; multi-range GETs return `InvalidArgument` (S3 has no multi-range GetObject API, and a gateway would have to read the backend multiple times).
- The local backend refuses to follow symlinks escaping the bucket root and skips all symlinks when listing.
- The dynamic zone belongs to one backend; static mounts take precedence, and creating a same-named bucket returns `BucketAlreadyExists`.
- `.luxi_meta` is a deletable metadata mirror; after deletion data remains readable and ETags are recomputed from size on demand.
- The generic S3 backend must be configured under `backends.s3` with endpoint / region / access_key / secret_key; client credentials are never forwarded upstream. For non-`io.Seeker` inputs, PutObject / UploadPart report size 0 while Head / Get / List report accurate sizes.
- SSE-C objects cannot use multipart, CopyObject or POST Object (`501`); SSE-S3 / SSE-KMS are not supported (`501`). Encryption uses CTR mode: confidentiality only, with integrity left to TLS and request checksums.
- Conditional writes are implemented for local / NFS / WebDAV only; the generic S3 backend and native providers do not forward `If-None-Match` yet and return `501`.
- The WebDAV backend supports Range, conditional headers, CopyObject (COPY method) and DeleteObjects; multipart and delimiter listing are not supported and report `501` through the capability bits. `x-amz-metadata-directive: REPLACE` cannot be expressed over WebDAV and returns `501`.
- Bucket `?lifecycle` passes through unchanged on the generic S3, MinIO, OSS and COS backends: luxi sends a `GET/PUT/DELETE /{bucket}?lifecycle` signed with the backend credentials, never decodes or rewrites the payload, and only maps the status code. BOS and TOS store the same rules as JSON, so their documents are converted through `internal/lifecycle`: an S3 `Days` offset becomes BOS's `$(lastModified)+PnD`, `Expiration` / `Transition` / `AbortIncompleteMultipartUpload` are split into BOS's one-action rules, and storage classes map `STANDARD_IA`, `GLACIER_IR`↔`COLD`, `GLACIER`↔`ARCHIVE`. Conversion only covers semantics both sides have: a tag or object-size filter, `NoncurrentVersionExpiration`, `ExpiredObjectDeleteMarker`, more than one transition in a rule, or a storage class without a counterpart makes the whole document answer `501` instead of being written with fields dropped. Every other backend (GCS / Azure / local / NFS / WebDAV) and every other subresource (`?acl`, `?policy`, `?tagging`, `?versioning`, `?versions`, ...) returns `501` instead of being treated as a plain read or write. Only lifecycle is forwarded because it runs purely in the background upstream and never takes part in authorization; ACL and bucket policy are resource-side authorization and would form a second permission model next to the identity whitelist; bucket tags feed upstream billing and lifecycle rules. `?location` answers with an empty `LocationConstraint`, matching us-east-1.
- POST Object only works on the bucket root, with the key supplied by the form; form fields such as `x-amz-server-side-encryption` are not forwarded to backends and are rejected unless the policy covers them.
- Checksums are verified on write but not persisted, so later Get / Head responses do not carry `x-amz-checksum-*`.
