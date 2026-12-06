# luxi

> luxi，取「露晞」之意，出自两汉乐府古辞《薤露》：
>
> 薤上露，何易晞。
> 露晞明朝更复落，人死一去何时归。
>
> 谨以本项目纪念我永眠的朋友。
>
> 这个项目的原型，源自他在工作中实现的一套存储网关服务：以百度 BOS 协议为入口，向内桥接 S3 兼容对象存储，或本地文件系统、NFS 等，用以简化视频转码云服务在私有化交付中的存储接入。

无状态 S3 网关：对外提供 AWS S3 协议，内部按配置把 bucket 路由到本地文件系统 / NFS / WebDAV，或各家对象存储的**原生协议**（OSS / COS / TOS / BOS / GCS / Azure Blob / MinIO / Ceph RGW），并以各后端自己的凭证重签访问。

核心边界：**luxi 不持有元数据。关掉 luxi，后端数据仍是原生状态，可被其他工具直接读取。** 各对象存储后端使用官方 Go SDK 和各自的签名协议，不使用它们的 S3 兼容入口。

English: [README.en.md](README.en.md) · 设计大纲见 [docs/design.md](docs/design.md)。

## 1. 功能清单

**S3 协议网关**

- 寻址：path-style，以及基于 `server.virtual_host_domains` 白名单的 virtual-host-style（DNS 通配解析与 TLS 证书由部署环境准备）
- 桶操作：CreateBucket、HeadBucket、DeleteBucket、ListBuckets
- 对象操作：PutObject、GetObject、HeadObject、DeleteObject、DeleteObjects（quiet 模式）、CopyObject
- 列举：ListObjects V1（marker 分页）、ListObjects V2（continuation-token 分页）、单字符 delimiter / common prefixes、`encoding-type=url`、`max-keys=0`
- 传输：Range 单段读取、If-Match / If-None-Match 等条件头、`aws-chunked` 流式上传（三种载荷模式，含 trailer 签名与 trailer 校验和：CRC32 / CRC32C / CRC64NVME / SHA1 / SHA256）
- 条件写：PutObject 支持 `If-None-Match: *`（不存在才创建）与 `If-Match`（ETag 匹配才覆盖），local / NFS / WebDAV 原子实现，其余后端返回 `501`
- SSE-C：AES-256-CTR 网关层透明加解密，密钥不落库，元数据只存 IV 与 key MD5；支持 PUT / GET / HEAD / Range，缺密钥或密钥不匹配返回 `400`
- 完整性：`Content-MD5` 与 `x-amz-checksum-*` 在读取时校验，不匹配返回 `BadDigest`，不会落下半个对象
- Multipart：CreateMultipartUpload、UploadPart、UploadPartCopy、CompleteMultipartUpload、AbortMultipartUpload、ListParts（`part-number-marker` / `max-parts`）、ListMultipartUploads（`prefix` / `delimiter` / `key-marker` / `upload-id-marker` / `max-uploads`）
- Presigned URL：query SigV4 校验，含过期时间与参数篡改检测
- POST Object：浏览器表单直传，校验 presigned POST policy（签名、过期、`eq` / `starts-with` / `content-length-range` 条件与字段覆盖），支持 `${filename}`、`success_action_status` 与 `success_action_redirect`

**鉴权与安全**

- SigV4 校验（header 与 query），身份列表 + bucket 白名单
- 两段信任链：客户端用 luxi 凭证签名，后端用各自凭证重签，客户端 `Authorization` 不透传
- 环境变量占位符注入凭证；配置权限与 `skip_auth: true` 启动时告警
- key 逐段转义、保留前缀拒绝、符号链接逃逸拒绝、原子写（临时文件 + rename）

**存储后端**

- 静态 mount 优先 + 单后端动态区兜底；只读 mount 返回 `403 AccessDenied`
- local：原生目录结构，元数据集中放在 bucket 根下的 `.luxi_meta` 镜像树
- NFS：复用文件系统布局，额外提供启动挂载校验、瞬时错误（ESTALE / EIO / 超时）有界重试
- WebDAV：MKCOL / PROPFIND / GET / HEAD / PUT / DELETE / COPY；Range、条件头与 CopyObject 直接透传给上游，不支持的能力由 capability 返回 `501`
- 具名原生对象存储 provider（官方 Go SDK，各自协议）：
  - 阿里云 OSS（V4 签名 / `x-oss-*`）、腾讯云 COS（q-sign-algorithm）、火山引擎 TOS（TOS4 签名 / `x-tos-*`）、百度云 BOS（BCE 签名 / `x-bce-*`）
  - Google Cloud Storage（JSON API）、Azure Blob（Shared Key / `x-ms-*`）
  - MinIO（官方 minio-go SDK）、Ceph RGW（S3 是 RGW 的对象层原生协议，走 path-style S3 后端）
- 原生 provider 共享一层 `native`：能力协商、错误归一化，以及用普通对象操作实现的无状态 multipart / CopyObject 语义；S3 语义不因 SDK 差异而缺失
- `backends.s3` 仍保留给通用 S3 后端；它不是任何云厂商的「S3 兼容入口」预设

**运维**

- 访问日志：req-id、身份、method、bucket、key、状态码、字节数、耗时、命中后端、上游状态码
- `/healthz`、`/version`
- `/metrics`：Prometheus 文本格式，请求数、延迟 summary、响应字节数
- 限流：单进程令牌桶，`server.rate_limit` 下配 global / 每桶 / 每后端三档（`rps` + `burst`），超限返回 `503 SlowDown` 与 `Retry-After`；无外部依赖，多实例各自限各自的份额
- `/debug/pprof/`：由 `server.pprof_enabled` 开启
- `SIGHUP` 重新加载配置：重建依赖图并原子替换，失败时保留旧配置

## 2. 架构图

![luxi 分层架构与两段信任链](docs/images/luxi-layered-architecture.svg)

协议层与存储后端解耦：`api` 只处理 S3 协议语义，`routing` 将 `(bucket, key)` 解析为 `(backend, target)`，后端只实现 `contracts.StorageBackend`、不感知 HTTP。全项目唯一后端接口是 `contracts.StorageBackend`（同时承载 S3Error 与 bucket/key 校验）；具名 provider 用官方 SDK 把各家原生协议收敛到该接口，`native` 是包内私有的共享适配实现。

两段凭证隔离：客户端用 luxi AK/SK 验签，luxi 用后端 AK/SK 重签；客户端 `Authorization`、`Host`、`x-amz-date` 等签名头不透传，仅透传业务语义头（`Content-Type`、`Content-MD5`、`Range`、条件头、`x-amz-meta-*`）。

## 3. 快速开始

```bash
make build
./target/luxi -c conf/default.yaml
```

默认监听 `:9000`，动态区根目录 `./data/luxi-buckets`，默认身份为 `luxi` / `luxi-secret-change-me`，且 `skip_auth: true` 方便本地调试。

```bash
# 建桶并写入对象（默认配置跳过验签）
curl -X PUT http://127.0.0.1:9000/hello-bucket
printf 'hello luxi\n' | curl -X PUT --data-binary @- http://127.0.0.1:9000/hello-bucket/hello.txt
curl http://127.0.0.1:9000/hello-bucket/hello.txt
curl http://127.0.0.1:9000/hello-bucket?list-type=2
```

生产环境请通过配置文件覆盖密钥，并把凭证放进环境变量占位符：

```yaml
server:
  skip_auth: false
  # 使用 virtual-host-style 时配置域名白名单；DNS 与证书在 luxi 之外准备
  # virtual_host_domains: ["s3.example.com"]

identities:
  - access_key: "${LUXI_ACCESS_KEY}"
    secret_key: "${LUXI_SECRET_KEY}"
    allowed_buckets: ["prod-bucket"]
```

配置文件可用 `-c <path>` 指定，也可用 `LUXI_CONFIG` 环境变量指定；`-c embedded` 使用二进制内置配置。world-readable 的配置和 `skip_auth: true` 会在启动时打 WARN。动态区默认不允许删桶，需要时设置 `dynamic.allow_delete_bucket: true`。

使用 NFS 挂载作为后端时，可开启启动校验，避免误把本地目录当成 NFS：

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

`verify_mount: true` 会读取 `/proc/mounts`（macOS 用 `mount` 命令）确认根目录位于 NFS 挂载内；`retries` 只对可安全重放的读操作和幂等写操作生效，带 body 的上传与非幂等操作不重试。

接入对象存储用具名 provider，`dynamic.provider` / `mounts[].provider` 引用名字即可。`backend` 与 `provider` 不能同时出现：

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
    target: my-gcs-bucket      # 上游 bucket 名
    mode: ro
```

可用 `type`：`oss`、`cos`、`tos`、`bos`、`gcs`、`azure`、`minio`、`ceph`。`gcs` 支持 `credentials_file` / `credentials_json`，两者都不填时用 Application Default Credentials；`azure` 需要 `account_name` + `account_key`；其余类型需要 `access_key` + `secret_key`，`oss` / `tos` 还需要 `region`，`tos` / `bos` / `minio` / `ceph` 还需要 `endpoint`。`insecure: true` 允许自建 HTTP 端点，`anonymous: true` 用于本地无鉴权测试。

运维接口：`/healthz`、`/version`、`/metrics` 默认可用；`pprof_enabled: true` 时暴露 `/debug/pprof/`；发送 `SIGHUP` 触发配置重载。

## 4. 开发

目录结构：

```
main.go                 入口
conf/                   嵌入式默认配置
internal/
  api/                  S3 协议层：路由、XML、错误码、响应头
  app/                  装配与生命周期、配置重载
  auth/                 SigV4 校验、身份、流式 chunk 验签
  backend/local/        本地文件系统后端
  backend/nfs/          NFS 后端（文件系统布局 + 挂载校验 + 瞬时错误重试）
  backend/native/      原生 provider 共享适配层（能力 / 错误 / 无状态 multipart）
  backend/oss|cos|tos|bos|gcs|azure|minio/  各家官方 SDK 的原生协议驱动
  backend/s3/           通用 S3 后端（上游重签；Ceph RGW 复用此后端）
  backend/webdav/       WebDAV 后端
  config/               配置解析与校验（config.go / validate.go / options.go）
  contracts/            后端接口、DTO、S3Error 与 bucket/key 校验
  routing/              bucket -> backend/target 解析
  logger/               zerolog 配置（仅 app 使用）
  observability/        访问日志、metrics
  providers/            具名 provider 注册表（type -> 官方 SDK 驱动）
scripts/e2e.sh          端到端脚本（LUXI_E2E_BACKEND=nfs 切到 NFS 后端）
test/e2e/               AWS SDK Go v2 黑盒 S3 客户端端到端测试
```

常用命令：

```bash
make build          # 构建 ./target/luxi
make test           # go test ./...
make vet            # go vet ./...
make run            # 用默认配置启动
make e2e            # 拉起真实进程并跑端到端检查（local 后端）
make e2e-nfs        # 同上，但使用 nfs 后端
```

`make test` 跑 `go test ./...`，已包含 HTTP 层 e2e、各家 provider 的线协议断言、native 内存驱动测试与配置/装配测试，不需要再拆成多个 make 目标。

CI 配置见 `.github/workflows/ci.yml`：push 到 `main` 或提 PR 时跑 gofmt 检查、`make all`（test + vet + build）、`go test -race ./...`、`make e2e` 与 `make e2e-nfs`。

`make e2e` 用 `skip_auth: true` 的临时配置拉起真实进程，通过 curl 覆盖 healthz、metrics、建桶、V1/V2 列举、Put/Get/Range、CopyObject、Multipart、删对象和删桶。`make e2e-nfs` 用同一套检查验证 NFS 后端（测试环境没有真实 NFS 服务，因此 `verify_mount: false`，目录由临时目录充当）。

`test/e2e/s3_compat_test.go` 是 HTTP 层端到端测试（由 `make test` 覆盖）：用 AWS SDK for Go v2 的 `s3.Client` 打真实 luxi handler，走完整 SigV4 流程，覆盖桶/对象生命周期、用户元数据、Range、条件头、V1/V2 列举、CopyObject、DeleteObjects、multipart 完整生命周期，以及 presigned PUT/GET。另有一例用 SDK 的 virtual-host 寻址验证 Host 解析与 SigV4 签名（本地 transport 改写目标地址，无需通配 DNS）。不再依赖 Python / boto3 / 虚拟环境。单元测试另用 AWS SDK 签名请求验证 URI 编码、query 排序、签名篡改拒绝和 `aws-chunked` 验签。

`internal/providers/native_protocol_test.go` 与 `native_protocol_head_test.go` 用 `httptest` 为每个原生 provider 做线协议断言：验证 OSS 的 `OSS4-HMAC-SHA256`、COS 的 `q-sign-algorithm`、TOS 的 `TOS4-HMAC-SHA256`、BOS 的 `bce-auth-v1`、Azure 的 `SharedKey`、GCS 的 JSON API 路径，以及 MinIO 的 `AWS4-HMAC-SHA256`，并确认这些请求没有携带 `x-amz-*` 头（MinIO 除外，其对象层原生协议即 S3）。`native` 层另有内存驱动单测覆盖 multipart 仿真、CopyObject 条件与 staging key 隐藏。

### 已知边界

- virtual-host-style 需配置 `server.virtual_host_domains` 白名单；通配 DNS 与 TLS 证书由部署环境准备，luxi 不参与域名解析。
- delimiter 按 S3 规范限定单个字符；多段 Range 返回 `InvalidArgument`（S3 无多段 GetObject 接口，网关只能多次读取后端，故不提供）。
- 本地后端禁止跟随指向 bucket root 之外的符号链接；列举时跳过所有符号链接。
- 动态区只归属一个 backend；静态 mount 优先，创建同名 bucket 返回 `BucketAlreadyExists`。
- `.luxi_meta` 是可整体删除的元数据镜像；删掉后数据仍可读，ETag 会按 size 变化按需重算。
- 通用 S3 后端必须用 `backends.s3` 提供 endpoint / region / access_key / secret_key；客户端凭证不会透传到上游。对非 `io.Seeker` 输入，PutObject / UploadPart 返回的大小为 0，Head / Get / List 返回准确大小。
- SSE-C 对象不支持 multipart、CopyObject 与 POST Object（`501`）；SSE-S3 / SSE-KMS 不支持（`501`）。加密用 CTR 模式，只保证机密性，完整性由 TLS 与请求校验和负责。
- 条件写目前只在 local / NFS / WebDAV 上实现；generic S3 与原生 provider 尚未透传 `If-None-Match`，调用会得到 `501`。
- WebDAV 后端支持 Range、条件头、CopyObject（COPY 方法）和 DeleteObjects；不支持 multipart 与 delimiter 列举，能力位会如实返回 `501`。CopyObject 的 `x-amz-metadata-directive: REPLACE` 无法在 WebDAV 上表达，返回 `501`。
- 桶的 `?lifecycle` 在 generic S3、MinIO、OSS、COS 上原样透传：网关用自己的后端凭证发一个 `GET/PUT/DELETE /{bucket}?lifecycle`，请求体不解码也不改写，只有状态码参与映射。BOS 与 TOS 的文档是 JSON，走 `internal/lifecycle` 做显式转换：S3 的 `Days` 映射成 BOS 的 `$(lastModified)+PnD`，`Expiration` / `Transition` / `AbortIncompleteMultipartUpload` 拆成 BOS 的单一 action 规则，存储类型按 `STANDARD_IA` / `GLACIER_IR`↔`COLD` / `GLACIER`↔`ARCHIVE` 对应。转换只能覆盖两侧都有的语义，遇到 tag 或 object-size 过滤、`NoncurrentVersionExpiration`、`ExpiredObjectDeleteMarker`、一条规则多个 transition、没有对应档位的存储类型时整份文档返回 `501` 而不是丢字段后照写。其余后端（GCS / Azure / local / NFS / WebDAV）与其余子资源（`?acl`、`?policy`、`?tagging`、`?versioning`、`?versions` 等）返回 `501`，不会被当成普通读写。只放行 lifecycle 的理由：它在后端纯后台执行，不参与请求鉴权；ACL 与 policy 是资源侧授权，透传会与 identities 白名单形成两套权限模型；tagging 会被上游计费与生命周期规则消费。`?location` 按 us-east-1 返回空的 `LocationConstraint`。
- POST Object 只在桶根路径生效，key 由表单提供；不支持 `x-amz-server-side-encryption` 等表单字段透传，遇到未覆盖的字段按 policy 拒绝。
- 校验和只在写入时校验，不落库：后续 Get / Head 不返回 `x-amz-checksum-*`。
