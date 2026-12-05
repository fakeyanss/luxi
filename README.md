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

设计大纲见 [docs/design.md](docs/design.md)。

## 1. 功能清单

**S3 协议网关**

- 桶操作：CreateBucket、HeadBucket、DeleteBucket、ListBuckets
- 对象操作：PutObject、GetObject、HeadObject、DeleteObject、DeleteObjects、CopyObject
- 列举：ListObjects V1（marker 分页）、ListObjects V2（continuation-token 分页）、delimiter / common prefixes
- 传输：Range 单段读取、If-Match / If-None-Match 等条件头、`aws-chunked` 流式上传
- Multipart：CreateMultipartUpload、UploadPart、CompleteMultipartUpload、AbortMultipartUpload、ListParts、ListMultipartUploads
- Presigned URL：query SigV4 校验，含过期时间与参数篡改检测

**鉴权与安全**

- SigV4 校验（header 与 query），身份列表 + bucket 白名单
- 两段信任链：客户端用 luxi 凭证签名，后端用各自凭证重签，客户端 `Authorization` 不透传
- 环境变量占位符注入凭证；配置权限与 `skip_auth: true` 启动时告警
- key 逐段转义、保留前缀拒绝、符号链接逃逸拒绝、原子写（临时文件 + rename）

**存储后端**

- 静态 mount 优先 + 单后端动态区兜底；只读 mount 返回 `403 AccessDenied`
- local：原生目录结构，元数据集中放在 bucket 根下的 `.luxi_meta` 镜像树
- NFS：复用文件系统布局，额外提供启动挂载校验、瞬时错误（ESTALE / EIO / 超时）有界重试
- WebDAV：MKCOL / PROPFIND / GET / HEAD / PUT / DELETE；不支持的能力由 capability 返回 `501`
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
- `/debug/pprof/`：由 `server.pprof_enabled` 开启
- `SIGHUP` 重新加载配置：重建依赖图并原子替换，失败时保留旧配置

## 2. 架构图

### 分层

```mermaid
flowchart TB
    C["S3 客户端"] --> A["api<br/>路由 · XML · 错误码 · req-id · 访问日志"]
    A --> U["auth<br/>SigV4(header / presigned) · aws-chunked<br/>身份与 bucket 白名单"]
    U --> N["routing<br/>bucket 到 backend/target 解析"]
    N --> K["contracts.StorageBackend<br/>能力位 capability"]
    K --> P["providers → native<br/>官方 Go SDK · 各家原生协议<br/>OSS / COS / TOS / BOS / GCS / Azure / MinIO / Ceph"]
    K --> L["local<br/>原生目录 + .luxi_meta"]
    K --> F["nfs<br/>FS 布局 + 挂载校验 + 重试"]
    K --> S["通用 S3 后端<br/>AWS SDK v2 重签"]
    K --> W["WebDAV<br/>MKCOL / PROPFIND / PUT"]
```

协议层不认得后端，后端不认得 HTTP；中间由 `routing` 包把 `(bucket, key)` 翻译成 `(backend, target)`。全项目只有一个后端接口 `contracts.StorageBackend`（同时承载 S3Error 与 bucket/key 校验）；具名 provider 用官方 SDK 把各家原生协议收敛成同一份 `StorageBackend`，`native` 只是包内私有的共享适配实现。

### 两段信任链

```mermaid
sequenceDiagram
    participant C as S3 客户端
    participant L as luxi
    participant B as 存储后端
    C->>L: ① 用 luxi 的 AK/SK 签名
    L->>B: ② 用该后端的 AK/SK 重签
```

两段凭证完全独立。客户端的 `Authorization`、`Host`、`x-amz-date`、`x-amz-content-sha256`、`x-amz-security-token` 一律丢弃，只按业务语义透传 `Content-Type`、`Content-MD5`、`Range`、条件头、`x-amz-meta-*` 等。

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

`test/e2e/s3_compat_test.go` 是 HTTP 层端到端测试（由 `make test` 覆盖）：用 AWS SDK for Go v2 的 `s3.Client` 打真实 luxi handler，走完整 SigV4 流程，覆盖桶/对象生命周期、用户元数据、Range、条件头、V1/V2 列举、CopyObject、DeleteObjects、multipart 完整生命周期，以及 presigned PUT/GET。不再依赖 Python / boto3 / 虚拟环境。单元测试另用 AWS SDK 签名请求验证 URI 编码、query 排序、签名篡改拒绝和 `aws-chunked` 验签。

`internal/providers/native_protocol_test.go` 与 `native_protocol_head_test.go` 用 `httptest` 为每个原生 provider 做线协议断言：验证 OSS 的 `OSS4-HMAC-SHA256`、COS 的 `q-sign-algorithm`、TOS 的 `TOS4-HMAC-SHA256`、BOS 的 `bce-auth-v1`、Azure 的 `SharedKey`、GCS 的 JSON API 路径，以及 MinIO 的 `AWS4-HMAC-SHA256`，并确认这些请求没有携带 `x-amz-*` 头（MinIO 除外，其对象层原生协议即 S3）。`native` 层另有内存驱动单测覆盖 multipart 仿真、CopyObject 条件与 staging key 隐藏。

### 已知边界

- 只支持 path-style 请求，虚拟 host-style 未实现。
- 单字节 delimiter、单段 Range；多段 Range 返回 `InvalidArgument`。
- 本地后端禁止跟随指向 bucket root 之外的符号链接；列举时跳过所有符号链接。
- 动态区只归属一个 backend；静态 mount 优先，创建同名 bucket 返回 `BucketAlreadyExists`。
- `.luxi_meta` 是可整体删除的元数据镜像；删掉后数据仍可读，ETag 会按 size 变化按需重算。
- NFS 复用文件系统数据布局；一致性、`rename` 原子性和锁语义取决于服务端。重试只覆盖可重放的操作，不修复服务端数据损坏；`verify_mount` 默认为关闭。
- 通用 S3 后端必须用 `backends.s3` 提供 endpoint / region / access_key / secret_key；客户端凭证不会透传到上游。对非 `io.Seeker` 输入，PutObject / UploadPart 返回的大小为 0，Head / Get / List 返回准确大小。
- 原生 provider 的 multipart / CopyObject 由 `native` 层用普通对象操作仿真：分片暂存于 bucket 内 `.luxi-mpu/<uploadID>/` 前缀下，列举时对客户端隐藏，完成后清理；上传 ID 自带状态，luxi 不落本地元数据，任意实例都能续传。代价是 CompleteMultipartUpload 会把分片读回网关再写出，超大对象建议直接用厂商 SDK 的分片能力。
- WebDAV 后端不支持 Range、条件头、CopyObject、multipart 和 delimiter 列举，能力位会如实返回 `501`。
- AWS CLI、mc、rclone 本机未安装，未直接实跑；纯 Go 兼容性测试覆盖了它们依赖的核心 SDK 流程。5GB 大文件未实跑。
- 各云厂商真实账号 / 私有端点未做联调；原生 provider 通过包内 `httptest` 线协议断言与官方 SDK 构造器测试覆盖（`make test`）。MinIO / Ceph RGW 的对象层原生协议就是 S3，因此这两类仍使用 SigV4，而不是伪装成其他协议。
