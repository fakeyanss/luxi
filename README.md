# luxi

> luxi，取「露晞」之意，出自两汉乐府古辞《薤露》：
>
> 薤上露，何易晞。
> 露晞明朝更复落，人死一去何时归。
>
> 谨以本项目纪念我永眠的朋友。
>
> 这个项目的原型，源自他在工作中实现的一套存储网关服务：以百度 BOS 协议为入口，向内桥接 S3 兼容对象存储，或本地文件系统、NFS 等，用以简化视频转码云服务在私有化交付中的存储接入。

无状态 S3 网关：对外提供 AWS S3 协议，内部按配置把 bucket 路由到本地文件系统 / NFS，并以各后端自己的凭证重签访问。

核心边界：**luxi 不持有元数据。关掉 luxi，后端数据仍是原生状态，可被其他工具直接读取。**

设计大纲见 [docs/design.md](docs/design.md)。

## 当前状态

本分支 `feat/stateless-s3-gateway` 用新实现替换了旧原型，完成 M0 + 大部分 M1：

- [x] module 统一为 `github.com/fakeyanss/luxi`
- [x] 配置加载、环境变量占位、启动期强校验
- [x] 分层：`api` / `auth` / `namespace` / `backend` / `contracts`
- [x] SigV4 校验（header，含 `aws-chunked` 流式上传）、身份与 bucket 白名单
- [x] 命名空间：静态 mount 优先 + 单后端动态区
- [x] local 后端：桶/对象闭环、Range、conditional、原子写、符号链接逃逸防护
- [x] 集中式 `.luxi_meta` 镜像树，数据树原生可读
- [x] Multipart 全套（Create / UploadPart / Complete / Abort / ListParts / ListMultipartUploads）
- [x] 访问日志（req-id、身份、method、bucket、key、状态、字节、耗时、后端）
- [x] `/healthz`、`/version`
- [x] DeleteObjects（M2 提前实现）
- [x] ListObjects V1（M2）
- [x] CopyObject（M2）
- [x] Presigned URL（query SigV4，M2）
- [x] webdav / nfs / s3 代理后端（M3）
- [x] metrics / pprof / reload（M4）

## 目录结构

```
cmd/luxi/               入口
conf/                   嵌入式默认配置
internal/
  api/                  S3 协议层：路由、XML、错误码、响应头
  app/                  装配与生命周期
  auth/                 SigV4 校验、身份、流式 chunk 验签
  backend/local/        本地文件系统后端（NFS 复用此实现）
  backend/s3proxy/      S3 兼容后端代理（上游重签）
  backend/webdav/       WebDAV 后端
  config/               配置解析与校验
  contracts/            后端接口与 DTO
  domain/               与协议/后端无关的值对象和错误
  namespace/            bucket -> backend/target 解析
  observability/        访问日志
pkg/                    可复用工具
scripts/e2e.sh          本地端到端脚本
```

## 快速开始

```bash
make build
./target/luxi -c conf/default.yaml
```

默认监听 `:9000`，动态区根目录 `./data/luxi-buckets`，默认身份为 `luxi` / `luxi-secret-change-me`。生产环境请通过配置文件覆盖密钥，并把凭证放进环境变量占位符：

```yaml
identities:
  - access_key: "${LUXI_ACCESS_KEY}"
    secret_key: "${LUXI_SECRET_KEY}"
    allowed_buckets: ["prod-bucket"]
```

配置文件可从 `-c <path>` 指定，也可以用 `LUXI_CONFIG` 环境变量指定；`-c embedded` 使用二进制内置配置。world-readable 配置和 `skip_auth: true` 会在启动时打 WARN。

运维面：`/metrics` 默认开启（Prometheus 文本格式）；`pprof_enabled: true` 时暴露 `/debug/pprof/`；向进程发送 `SIGHUP` 会重新加载配置并原子替换依赖，失败时保留旧配置。

## 验证

```bash
make test
make vet
make e2e
```

`make e2e` 用 `skip_auth: true` 的临时配置拉起真实进程，通过 curl 覆盖建桶、列举、Put/Get/Range、Multipart 和删桶。SigV4 的兼容性由单元测试用 AWS SDK 签名请求验证，包括 URI 编码、query 排序和 `aws-chunked` 分片验签。

## 已知边界

- 只支持 path-style 请求，虚拟 host-style 未实现。
- `ListObjects V2` 单字节 delimiter、单段 Range；多段 Range 返回 `InvalidArgument`。
- 本地后端禁止跟随指向 bucket root 之外的符号链接；列举时跳过所有符号链接。
- 动态区只归属一个 backend；静态 mount 优先，创建同名 bucket 返回 `BucketAlreadyExists`。
- `.luxi_meta` 是可整体删除的元数据镜像；删掉后数据仍可读，ETag 会按 size 变化按需重算。
- NFS 复用 local 后端；一致性、`rename` 原子性和锁语义取决于服务端。
- S3 代理后端必须用 `backends.s3` 提供 endpoint / region / access_key / secret_key；客户端凭证不会透传到上游。
- WebDAV 后端不支持 Range、conditional、CopyObject、multipart 与 delimiter 列举，能力位会如实返回 `501`。
