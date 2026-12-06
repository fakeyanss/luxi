# luxi 总体设计大纲 v0.1

> 状态：v0.1 草案已落地并冻结为设计基线；实现相对本草案的修订、以及"待定问题"的拍板结论，见第 11 节。本文只定 "结构、边界、取舍"，不写具体实现细节。
>
> 阅读顺序：第 1~10 节是原始方案基线，第 11 节是当前实现的权威补充说明；两者冲突处以第 11 节为准。

## 1. 定位

luxi 是一个**无状态 S3 网关**：对外提供 AWS S3 协议，内部把 bucket 按配置路由到本地文件系统 / 对象存储 / NFS / WebDAV 等后端，并以各后端自己的凭证重签访问。

一句话边界：**luxi 不持有元数据。关掉 luxi，后端数据仍是原生状态，可被其他工具直接读取。**

> 实现修订（v0.2）：对象存储后端不再统一抽象成 "S3 兼容入口"，而是按厂商使用各自的原生协议 + 官方 Go SDK；对外协议仍是 S3。详见 11.2。

### 非目标（明确不做，避免滑向 "存储系统本体"）



* 版本控制、对象锁（Object Lock / WORM）、桶复制（CRR）、生命周期规则

* 多租户账号体系与配额（第一阶段只有 "身份列表 + bucket 白名单"）

* 自有的对象元数据库、纠删码、分布式一致性

* 多后端同名 bucket 的合并命名空间

## 2. 总体架构

### 2.1 分层



```
                 ┌───────────────────────────────────────────┐
  S3 客户端 ───▶ │ api        协议层：路由 / 请求解析 / 响应序列化 │
                 │            XML、错误码、req-id、访问日志        │
                 ├───────────────────────────────────────────┤
                 │ auth       SigV4 校验（header / presigned）    │
                 │            身份表 → 可见 bucket 集合           │
                 ├───────────────────────────────────────────┤
                 │ ns         命名空间解析：mount 优先，动态区兜底 │
                 │            bucket 名校验、op 合法集            │
                 ├───────────────────────────────────────────┤
                 │ backend    StorageBackend 接口 + capability   │
                 ├──────────┬──────────┬──────────┬───────────┤
                 │ local    │ nfs      │ s3       │ webdav    │
                 │ (fs)     │ (fs 复用) │ (代理+重签)│ (MKCOL/PUT)│
                 └──────────┴──────────┴──────────┴───────────┘
```

要点：**协议层不认得后端，后端不认得 HTTP**。中间由 `ns` 把 `(bucket, key)` 翻译成 `(backend, target)`。

> 上图是 v0.1 的最小后端集。落地后 backend 层扩展为 `local / nfs / 通用 s3 / webdav / 具名原生 provider（8 类）`，并新增 `providers` 注册表与 `native` 共享适配层；修订后的架构图见 11.2。

### 2.2 两段信任链



```
客户端 ──(① 用 luxi 的 aksk 签)──▶ luxi ──(② 用该后端的 aksk 重签)──▶ 后端
```



* ① 与 ② 完全独立，互不复用凭证。

* 因此客户端 `Authorization` **不得**透传到后端；只白名单透传业务语义头（`Content-Type`、`Content-MD5`、`Range`、`If-Match`/`If-None-Match`、`x-amz-meta-*`、`x-amz-storage-class`）。

* 归属：`Authorization`、`Host`、`x-amz-date`、`x-amz-content-sha256`、`x-amz-security-token` 一律丢弃，由后端 SDK 重新生成。

### 2.3 无状态原则（可执行的三条判据）



1. 任何一次 list/get 都能仅由后端状态 + 配置推导出来，不依赖 luxi 写过的任何文件。

2. 除 "可再生的缓存" 外不落盘；若必须落（见 5.3），该文件删掉不影响数据可读性。

3. 进程可随时被 kill / 多实例并存，不产生语义差异。

## 3. 服务模式

### 3.1 身份



* 配置里维护 `identities: [{access_key, secret_key, allowed_buckets}]`，**列表化**，即使当前只有一条。

* `allowed_buckets` 支持 `*` 或显式列表；`GET /` 的结果必须先按它过滤，再按可见性过滤，**绝不透出后端全部桶**。

* `skip_auth: true` 是显式配置项，启动时打 WARN；只跳过验签，不跳过 req-id、访问日志、bucket 白名单。

### 3.2 后端凭证



* 每个 backend 一份自己的凭证，只在配置里出现；不建议进 git，支持 `${ENV_VAR}` 占位。

* 启动时校验配置文件权限（world-readable 时打 WARN）。

### 3.3 审计



* 访问日志字段：req-id、身份、method、bucket、key、状态码、字节数、耗时、命中的 backend、上游状态码。

* 这条是网关唯一的审计面，必须从 M1 就完整。

## 4. 命名空间模型（混合）

### 4.1 两类实体



| 类型              | 含义                          | 可创建桶 | 可删桶 | 典型用途              |
| --------------- | --------------------------- | ---- | --- | ----------------- |
| `mount`         | 静态挂载：既有目录 / 桶映射为固定 bucket 名 | 否    | 否   | 接管 NAS 上已有数据、只读共享 |
| `dynamic`（root） | 动态区：客户端可自由建桶，实体落在后端原生位置     | 是    | 视配置 | 当 "把一块盘变成对象存储" 用  |

### 4.2 解析顺序



```
resolve(bucket):
  1. 命中 mount 表  → 该 mount 的 backend / target / rw 权限
  2. 否则若 dynamic 开启且名字合法 → 动态区 backend 下的同名实体
  3. 否则 NoSuchBucket
```

### 4.3 约束



* **动态区只归属一个 backend**（`dynamic.backend`）。这是消除 "S3 扁平桶名空间无法表达同名桶" 的唯一干净办法。

* 静态 `mount` 优先；创建桶时若名字被 mount 占用 → `409 BucketAlreadyExists`，不覆盖。

* `ListBuckets` = mount 列表 ∪ 动态区枚举，∪ 之后再按 `allowed_buckets` 过滤；排序、分页按 S3 规范。

* bucket 名统一按 S3 规范校验（长度、字符集、不允许 `/`、不允许大写 / 下划线等），静态 mount 的名字也必须合规，否则启动即失败。

### 4.4 object key → 后端路径 映射



* key 是 UTF-8 字节串，长度上限按 S3（1024 字节）。

* 路径分段：`/` 视为目录分隔，空段拒绝，`..`/`.` 段拒绝，绝对路径拒绝。

* 逐段转义：本地 / Windows/SMB 上的非法字符做编码，保证 `key → path → key` 可还原。

* 结尾 `/`：视为目录标记对象（零字节），对应本地真实目录；`ListObjects` 的 CommonPrefixes 语义与之对齐。

* **保留前缀**：key 的第一段若等于元数据保留目录名（默认 `.luxi_meta`），一律拒绝（`InvalidArgument`），不允许业务数据占用。

* 符号链接策略：**拒绝跟随指向 root 之外的符号链接**（安全红线，M1 必须做）。

## 5. 后端抽象

### 5.1 接口草案（只示意，不是最终签名）



```
type StorageBackend interface {
    Capability() Capability
    // bucket 级
    ListBuckets / CreateBucket / HeadBucket / DeleteBucket
    // object 级
    ListObjects / HeadObject / GetObject / PutObject / DeleteObject / CopyObject
    // multipart（可选）
    CreateMultipartUpload / UploadPart / CompleteMultipartUpload / AbortMultipartUpload
}
```

### 5.2 Capability 协商

后端声明能力，协议层据此决定：直接执行 / 降级 / 返回 `501 NotImplemented`。**绝不假装成功。**

能力项（初始集）：create\_bucket、delete\_bucket、range、conditional（If-Match/If-None-Match/If-Modified-Since）、copy、delete\_multi、multipart、list\_delimiter、presign\_proxy。


**只读 mount 的独立能力集（已定）**：`mode: ro` 的 mount 在协议层裁剪能力——拒绝 `PutObject`、`DeleteObject`、`CreateBucket`、`DeleteBucket`、multipart 写操作，以及目标落在只读区的 `CopyObject`，统一返回 `403 AccessDenied`（这是权限而非能力缺失，不能用 `501`）。这样"接管既有数据"天然带只读保护，不需要额外的 ACL 配置。
### 5.3 各后端要点（差异即风险）



| 后端        | 映射                           | 主要难点                                                 |
| --------- | ---------------------------- | ---------------------------------------------------- |
| local（fs） | key → 目录 / 文件                | 原子写（临时文件 + rename）、ETag / 元数据落点、符号链接、文件系统非法字符        |
| nfs       | 文件系统布局 + 挂载校验 + 有界瞬时错误重试（v0.2 改为一等后端，见 11.4） | 一致性语义更弱、`rename` 原子性依赖服务端、延迟高、可能锁文件不可靠；重试只覆盖可重放操作，不修复服务端数据损坏 |
| s3        | bucket/key 直通 + prefix       | 重签（见 4.2）、region/LocationConstraint、流式透传不落内存、错误码二次映射 |
| webdav    | bucket → collection，key → 资源 | 普遍无 Range、无 ETag 一致性、MKCOL 幂等、目录列举成本高                |

#### 5.3.1 元数据落点：集中式 `_meta` 镜像（已定）

不采用 " 每个对象旁边放一个 `.meta`"，改为在 **bucket 根目录下建一个镜像树**，key 结构 1:1 复制：



```
<bucket-root>/
├── path/abc.mp4                     # 数据本体，原生可读
└── .luxi_meta/
    └── path/abc.mp4/meta.json       # 元数据，与 key 一一对应
```

为什么这个结构优于同名侧车文件：



* **不在数据树里制造噪声**：列举只需遍历数据树，镜像树天然被排除，不需要在每个目录里过滤 `*.meta`。

* **不产生 "文件 / 目录同名" 冲突**：数据侧 `path/abc.mp4` 是文件，镜像侧 `path/abc.mp4/` 是目录，两者在不同根下互不干扰。

* **可整体丢弃**：删掉 `.luxi_meta` 数据仍完整可读，满足第 2.3 节的无状态判定。

配套规则（缺一条就会出 bug）：



1. **同一个 mapper**：镜像路径与数据路径必须由同一套 `key → 相对路径` 函数生成（同一份转义、同一份长度截断），否则两棵树会漂移。

2. **过长 / 非法 key 的 hash 回退**：单段超过文件系统上限或路径超过 `PATH_MAX` 时，镜像路径回退为 `_hash/<sha256 前两位>/<sha256>`；数据侧同样需要回退策略，两侧规则必须一起定义。

3. **写序：先数据、后元数据**。崩溃窗口内出现 "有数据无 meta"，读时按缺省值降级（`Content-Type` 按扩展名猜、ETag 退化为 size+mtime 弱标识），绝不因为缺 meta 而报错。

4. **删除序：先数据、后元数据**，并逐级向上清理空的镜像目录，否则镜像树会无限加深。残留 meta 指向不存在的数据是允许的，下次同 key 写入时覆盖即可。

5. **列举永远只看数据树**，`.luxi_meta` 不参与 `ListObjects`/CommonPrefixes。

6. **外部直写降级**：NFS / 本地工具可以直接写数据树，此时 meta 不会更新。规则是**文件系统是唯一真相源**：meta 中记录的 size 与实际不符时以实际为准，ETag 视为失效并按需重算一次后写回。

7. **meta 只存 "文件系统表达不了的"**：不重复存 size /mtime（直接从 `stat` 取，避免两份真相）；存 ETag (MD5)、`Content-Type`、`x-amz-meta-*`、`Content-MD5`、multipart 分片结构、schema 版本。

8. **fs 上的 multipart 落地**：分片先写进 `.luxi_meta/.tmp/<uploadId>/<partNumber>`，`CompleteMultipartUpload` 时按 part 序号顺序拼接成单个文件（IO 放大一倍，这是"保持原生可读"的代价）。ETag 按 S3 规则计算：`md5(concat(part_md5)) + "-" + partCount`，并写进 meta 的 `multipart` 字段。

`meta.json` 草案：



```
{
  "v": 1,
  "etag": "9b2cf1...",
  "content_type": "video/mp4",
  "content_md5": "rL0Y20zC+Fzt72VPzMSk2A==",
  "user_meta": { "author": "yanss" },
  "multipart": null,
  "created": "2026-11-29T20:00:00Z"
}
```

目录名建议用 `.luxi_meta` 而非 `_meta`：Unix 上默认隐藏，`ls` 不打扰；同时它作为保留前缀的冲突面比 `_meta` 更小（业务里几乎不会有人用带点的目录名）。注意 Windows/SMB 上点前缀没有隐藏属性，所以冲突防护只能靠第 4.4 节的保留前缀校验，不能靠 "看不见"。

> 备选方案（保留但不作为默认）：
>
> `metadata: none`
>
> （完全不落 meta，纯原生）、
>
> `metadata: xattr`
>
> （macOS/Linux 可读性最好但 rsync/tar 默认不保留，跨机器会丢）。

### 5.4 错误模型

单一 `S3Error{Code, Message, HTTPStatus, Resource, RequestId}`，所有后端错误先归一化再输出。初始映射表（骨架）：



| 场景       | 码                            |
| -------- | ---------------------------- |
| 桶不存在     | `NoSuchBucket` 404           |
| key 不存在  | `NoSuchKey` 404              |
| 创建已存在    | `BucketAlreadyExists` 409    |
| 桶名不合法    | `InvalidBucketName` 400      |
| 无权限      | `AccessDenied` 403           |
| Range 非法 | `InvalidRange` 416           |
| 参数非法     | `InvalidArgument` 400        |
| 能力不支持    | `NotImplemented` 501         |
| 后端内部错误   | `InternalError` 500（不泄露后端细节） |


## 6. API 覆盖矩阵

| 阶段 | API | 备注 |
|---|---|---|
| M1 | `ListBuckets` / `CreateBucket` / `HeadBucket` / `DeleteBucket`（默认关） | 桶闭环 |
| M1 | `ListObjectsV2` / `PutObject` / `GetObject` / `HeadObject` / `DeleteObject` | 对象闭环，含 Range、conditional |
| M1 | Multipart 全套（Create / UploadPart / Complete / Abort / ListParts / ListMultipartUploads） | `aws cli` 大文件必需 |
| M2 | `ListObjects(V1)` / `CopyObject` / `DeleteObjects`（批量） | 兼容老 SDK |
| M2 | Presigned URL（query 签名） | 浏览器直传、分享链接 |
| M3 | 后端补齐：webdav、nfs；S3 代理全量 | |
| M4 | 可观测：metrics、pprof、配置 reload | |

明确不做：`Select`、`ObjectLock`、`Versioning`、桶策略 / ACL 管理、`Notification`。

## 7. 配置与运行



```
server:   { addr, read_timeout, max_body_size, skip_auth }
log:      { level, format, file }
identities: [ { access_key, secret_key, allowed_buckets } ]
dynamic:  { enabled: true, backend: local, root: /data/luxi-buckets, allow_delete_bucket: false }
mounts:   [ { name, backend, target, mode: ro|rw } ]
backends: { local: {...}, s3: {...}, webdav: {...}, nfs: {...} }
providers: { <name>: { type, endpoint, region, access_key, secret_key, ... } }   # v0.2 新增
```

> v0.2 新增 `providers` 具名注册表，`dynamic.provider` / `mounts[].provider` 按名字引用；`backend` 与 `provider` 互斥，逐类型凭证校验见 11.3。



* 启动加载一次；`SIGHUP` reload 作为 M4。

* 启动期强校验：mount 重名、dynamic 与 mount 冲突、bucket 名合规、backend 引用存在、凭证占位可解析，任一失败直接退出（fail fast，不带病运行）。

* 运维面：`/healthz`、`/version`、req-id 透出、结构化日志。


## 8. 里程碑与验收

| 里程碑 | 内容 | 验收标准 |
|---|---|---|
| M0 | 命名统一（module → `github.com/fakeyanss/luxi`）、配置加载、目录骨架 | `go build` 通过，README 与设计一致 |
| M1 | local 后端 + 桶/对象闭环 + multipart + SigV4（header） | `aws s3 mb/ls/cp/mv/rm`、5GB 大文件 `cp`、`rclone` 基本可用 |
| M2 | presigned、批量删、ListObjectsV1、CopyObject | 浏览器直传走 presign 可用；`mc` 可用 |
| M3 | webdav / nfs / s3 代理 | 三种后端各自 e2e 脚本通过 |
| M4 | 可观测与运维化 | 指标可采集、配置可 reload |
| 后续 | NFS 一等后端；8 类具名原生 provider；纯 Go 测试栈 | `make test` / `go test -race ./...` / `make e2e-nfs` 通过 |

> M0~M4 与后续项均已落地，里程碑状态与验收命令见 11.7。

测试策略：



* 单元：SigV4 官方测试向量、key↔path 互转性质测试、错误码映射表

* e2e：`scripts/e2e.sh` 拉起真实进程，覆盖 local 与 nfs 两种后端，可重复运行

* 兼容性：~~接入 `ceph/s3-tests` 的一个子集~~ → **已改为纯 Go**：AWS SDK Go v2 `s3.Client` 黑盒打真实 luxi HTTP 服务，见 11.6

## 9. 风险清单



1. **签名兼容长尾**：canonical request 的 URI 编码（空格、`+`、`~`）、chunked 上传、`UNSIGNED-PAYLOAD`，任一不一致都表现为 `SignatureDoesNotMatch`。

2. **大文件内存**：PutObject 必须流式（fs 写临时文件、s3 直传），禁止 `io.ReadAll`。

3. **fs 一致性**：读时并发写、rename 原子性、NFS 上的锁失效。

4. **webdav 能力弱**：无 Range 会导致视频拖动、断点续传失效，需要在 capability 里如实声明。

5. **符号链接逃逸**：最容易被忽视的安全洞。

6. **"加功能即滑向 C"**：每次想支持版本 / 锁 / 复制时，先回到第 1 节的非目标清单确认。

## 10. 待定问题（需要拍板）



1. ~~元数据落点选 A/B/C~~ → **已定：集中式 `.luxi_meta` 镜像树，见 5.3.1**。

2. ~~M1 是否直接支持 multipart~~ → **已定：M1 直接支持**，见第 6、8 节。

3. ~~NFS 后端是复用 fs 实现还是独立实现~~ → **已定：一等 NFS 后端**（复用数据布局，独立做挂载校验与错误重试），见 11.4。

4. ~~是否为只读 mount 提供独立 capability 子集~~ → **已定：提供**，见 5.2。

---

## 11. 实现落地修订（v0.2，权威补充）

> 本节记录从 v0.1 草案到当前实现的方向调整与拍板结论。第 1~10 节保留为原始设计基线；凡与本节冲突，以本节为准。本节不改动 2.2 的两段信任链、2.3 的无状态判据、第 4 节命名空间模型与 5.3.1 的元数据镜像规则——这些约束在落地时全部保留。

### 11.1 两段方向调整

1. **对外仍是 S3，对内走原生协议。** 曾考虑把各云厂商实现为 "S3 兼容 endpoint 预设"，该方案被否决：它把厂商差异压缩到一个 endpoint 字符串里，签名版本、用户元数据头、列举分页、错误码与 region 语义仍会退化成 S3 假设，遇到厂商特有能力只能降级。最终每家对象存储使用自己的原生协议 + 官方 Go SDK，由 luxi 完成 S3 ↔ 原生协议的双向翻译。
2. **测试栈改为纯 Go。** 原计划的 Python / boto3 + `ceph/s3-tests` 子集已移除；现用 AWS SDK Go v2 的 `s3.Client` 作黑盒客户端，配合 `httptest` 做线协议断言。

"无状态" 判据（2.3 节三条）未放宽，反而对原生 provider 更严格：连 multipart 状态都不落在 luxi 本地，而是藏在后端 bucket 内的暂存对象里（11.5）。

### 11.2 后端清单与修订架构

| 分类 | `type` / `backend` | 对内协议 / 实现 | 官方 Go SDK |
| --- | --- | --- | --- |
| 文件 | `local` | 原生目录树 + `.luxi_meta` 镜像 | 标准库 |
| 文件 | `nfs` | 同 local 布局 + 挂载校验 + 有界重试 | 标准库 |
| 文件 | `webdav` | MKCOL / PROPFIND / GET / HEAD / PUT / DELETE | `net/http` |
| 通用 S3 | `backends.s3` | SigV4 重签代理（流式透传） | `aws-sdk-go-v2/service/s3` |
| 具名 provider | `oss` | `OSS4-HMAC-SHA256` / `x-oss-*` | `alibabacloud-oss-go-sdk-v2` |
| 具名 provider | `cos` | `q-sign-algorithm=sha1` / `x-cos-*` | `cos-go-sdk-v5` |
| 具名 provider | `tos` | `TOS4-HMAC-SHA256` / `x-tos-*` | `ve-tos-golang-sdk/v2` |
| 具名 provider | `bos` | `bce-auth-v1` / `x-bce-*` | `bce-sdk-go` |
| 具名 provider | `gcs` | GCS JSON API（`/b/<bucket>/o`） | `cloud.google.com/go/storage` |
| 具名 provider | `azure` | Azure Blob REST / `SharedKey` / `x-ms-*` | `sdk/storage/azblob` |
| 具名 provider | `minio` | `AWS4-HMAC-SHA256` | `minio-go/v7` |
| 具名 provider | `ceph` | path-style S3（Ceph RGW 对象层） | `aws-sdk-go-v2/service/s3` |

> **诚实的例外**：MinIO 与 Ceph RGW 的对象层原生协议本身就是 S3，因此这两类仍走 SigV4，而不是伪装成别的协议。RADOS 是 Ceph 集群内部协议，不是对象存储 API，不作为网关后端协议。除此之外的 6 类 provider 请求都不携带 `x-amz-*` 头，已由线协议测试断言。

修订后的分层与两段信任链（v0.1 图的后端层展开，信任链已并入同一张图）：

![luxi 分层架构与两段信任链](images/luxi-layered-architecture.svg)

`providers` 只做 `type → 官方 SDK 驱动` 的构造：每个 provider 的 `New` 直接接收 `config.ProviderSpec`，不存在第二份配置结构；`native` 把各家 SDK 收敛成同一份 `StorageBackend` 契约，其 `primitives` / `adapter` 都是包内私有实现。协议层仍然不认得后端，后端仍然不认得 HTTP。

### 11.3 配置修订

在第 7 节的骨架上新增：

```yaml
providers:
  aliyun:
    type: oss
    region: "cn-hangzhou"
    endpoint: "https://oss-cn-hangzhou.aliyuncs.com"
    access_key: "${ALIYUN_ACCESS_KEY}"
    secret_key: "${ALIYUN_SECRET_KEY}"
dynamic:
  enabled: true
  provider: aliyun          # 与 dynamic.backend 二选一
mounts:
  - name: archive
    provider: gcp           # 与 mounts[].backend 二选一
    target: my-gcs-bucket   # 上游真实 bucket 名，必须是合法 S3 bucket 名
    mode: ro
```

约束（均在启动时 fail-fast，不带病运行）：

* `backend` 与 `provider` **互斥**：同时声明或都不声明，启动失败。
* 未知 `type`、未知 provider 引用、缺失必需凭证，启动失败。支持类型：`oss`、`cos`、`tos`、`bos`、`gcs`、`azure`、`minio`、`ceph`。
* 逐类型凭证：`azure` 要 `account_name` + `account_key`；`gcs` 支持 `credentials_file` / `credentials_json`，都不填时走 ADC；其余要 `access_key` + `secret_key`；`oss` / `tos` 要 `region`，`tos` / `bos` / `minio` / `ceph` 要 `endpoint`。
* `insecure: true` 允许自建 HTTP 端点；`anonymous: true` 用于本地无鉴权联调。凭证仍支持 `${ENV_VAR}` 占位。
* 日志 / 指标里的后端名统一由 `BackendName()` 给出：普通后端是 `backend` 值，具名 provider 是 `provider:<name>`。
* `SIGHUP` reload 会重建整张依赖图（含 provider 客户端），失败保留旧配置——M4 的原子替换语义对 provider 同样生效。

### 11.4 待定问题 3 的结论：一等 NFS 后端

v0.1 的推荐 "复用 fs 实现" 被**部分采纳**：`internal/backend/nfs` 内嵌 `*local.Backend`，数据布局、`.luxi_meta`、key 映射全部复用，避免两棵树漂移；但以下两点必须独立，故做成一等后端而非配置别名：

* **挂载校验** `verify_mount`：读 Linux `/proc/mounts`，macOS/BSD 回退到 `mount` 输出，确认 root 确实落在 NFS 挂载内，避免误把本地目录当 NFS 用（默认关闭，测试环境可关）。
* **瞬时错误有界重试**：`ESTALE`、`EIO`、`ETIMEDOUT`、`EINTR`、`EAGAIN`、`EHOSTDOWN`、`EHOSTUNREACH`、`ECONNRESET`、`ENOTCONN` 等按 `retries` + `retry_delay` 重放。

重试边界（安全红线）：只覆盖可安全重放的读操作与幂等写操作（`ListBuckets` / `CreateBucket` / `HeadBucket` / `DeleteBucket` / `ListObjects` / `HeadObject` / `GetObject` / `DeleteObject` / `AbortMultipartUpload` / `ListParts` / `ListMultipartUploads`）；**带 body 的上传和非幂等操作一律不重试**（`PutObject`、`CopyObject`、`CreateMultipartUpload`、`UploadPart`、`CompleteMultipartUpload`），否则会重复写数据。重试不修复服务端数据损坏；一致性、`rename` 原子性和锁语义仍取决于 NFS 服务端。

### 11.5 `native` 共享适配层与无状态 multipart

架构上**只有一个后端接口**：`contracts.StorageBackend`。local / nfs / s3 / webdav 与所有原生 provider 都直接实现它，协议层只认这一份契约。

`native` 包内的 `primitives` 是**包内私有**的窄契约（11 个方法：`Name()` / `Capability()` 两个元信息，加 9 个数据面原语：`ListBuckets`、`CreateBucket`、`HeadBucket`、`DeleteBucket`、`ListObjects`、`HeadObject`、`GetObject`、`PutObject`、`DeleteObject`）。它不是第二个对外接口，只是 `native.Adapt(p primitives) contracts.StorageBackend` 的实现细节。每个 provider 包内的 `driver` 也是未导出类型，只负责把自己的 SDK 调用映射到这 9 个原语；`Adapt` 返回的适配器再把它们补成完整的 `contracts.StorageBackend`：

* **能力补齐**：强制打开 `Copy`、`DeleteMulti`、`Multipart`（由普通对象操作仿真实现），关闭 `PresignProxy`。其余能力位由各驱动如实声明，不假装支持。
* **错误归一化**：`MapStatus(err, status, code, op)` 把 `oss.ServiceError` / `cos.Error` / `tos.TosServerError` / `bce.BceServiceError` / `googleapi.Error` / `azcore.ResponseError` / `minio.ErrorResponse` / smithy 错误统一映射到 5.4 的 `S3Error` 表，不向客户端泄露后端细节。
* **条件判定**：`CheckConditions` 统一处理 `If-Match` / `If-None-Match` 等条件头。

**无状态 multipart 仿真**（对 2.3 判据 1、3 的关键兑现）：

* uploadID 是 32 位随机 hex，自带状态；分片写进后端 bucket 内的 `.luxi-mpu/<uploadID>/<8 位 partNumber>`，发起信息写成同前缀下的 `_meta` 隐藏对象。
* `ListObjects` 过滤 `.luxi-mpu/` 前缀的对象与 CommonPrefixes，客户端看不到暂存数据。
* `CompleteMultipartUpload` 用 `io.MultiReader` 按 part 序号拼接分片写出目标对象，然后尽力清理暂存对象；`Abort` 删除整个前缀。
* luxi 不落任何本地元数据，任意实例都能续传另一个实例发起的上传；进程随时被 kill 不产生语义差异。

**代价（必须如实记录）**：Complete 会把分片读回网关再写出，没有服务端 copy 能力，IO 放大且列举要扫描暂存前缀；超大对象建议直接使用厂商 SDK 的分片上传。`CopyObject` 同样是 Get+Put 流式实现，源条件由元数据判定，不是服务端原子 copy。

### 11.6 测试栈与验收修订

纯 Go，全部命令不依赖 Python / boto3 / 虚拟环境：

| 命令 | 覆盖 |
| --- | --- |
| `go test ./...` / `go test -race ./...` | 全部单元、集成与 HTTP 层 e2e 测试，含竞态；`make test` / `make all` 复用同一命令，不再拆出 `compat` / `e2e-backends` / `e2e-providers` 等子集目标 |
| HTTP 层 e2e（`test/e2e/`） | AWS SDK Go v2 `s3.Client` 黑盒打真实 luxi handler，完整 SigV4；覆盖桶/对象生命周期、用户元数据、Range、条件头、V1+V2 列举、CopyObject、DeleteObjects、multipart 全流程、presigned PUT/GET |
| `make e2e` / `make e2e-nfs` | 拉起真实进程，curl 覆盖 healthz、metrics、建桶、列举、Put/Get/Range、CopyObject、Multipart、删对象、删桶 |
| provider 线协议测试 | 8 类 provider 构造器 + `httptest` 线协议断言（OSS/COS/TOS/BOS/Azure/GCS/MinIO 的签名头与请求路径，并确认非 S3 provider 不带 `x-amz-*`）+ `native` 内存驱动单测 + 配置/装配测试；都由 `go test ./...` 覆盖 |

单元测试另覆盖 SigV4 官方向量、URI 编码与 query 排序、签名篡改拒绝、`aws-chunked` 验签、key↔path 互转、错误码映射、multipart staging 隐藏。

**仍未覆盖**（诚实边界）：各云厂商真实账号 / 私有端点未联调；5GB 大文件未实跑；本机未安装 AWS CLI / mc / rclone，未直接实跑这三类客户端；多段 Range 未实现（S3 无对应 API）。virtual-host-style 已实现，由 `server.virtual_host_domains` 白名单控制，通配 DNS 与 TLS 证书属部署侧准备。详见 README "已知边界"。

### 11.7 里程碑状态

| 里程碑 | 状态 | 主要验收 |
| --- | --- | --- |
| M0 | 已完成 | `go build ./...`；README 与实现一致 |
| M1 | 已完成 | local 后端桶/对象闭环、multipart、header SigV4 |
| M2 | 已完成 | presigned、DeleteObjects、ListObjectsV1、CopyObject |
| M3 | 已完成 | WebDAV / 通用 S3 代理；NFS 另以一等后端补齐 |
| M4 | 已完成 | `/metrics`、`/debug/pprof/`、`SIGHUP` 原子 reload |
| 后续 | 已完成 | NFS 一等后端、8 类具名原生 provider、纯 Go 测试栈 |

### 11.8 仍待办

不改动第 1 节 "非目标" 清单。~~接入 CI 跑 `make all` + `make compat` + `make e2e-*`~~ → **已接入**：`.github/workflows/ci.yml` 在 push 到 `main` 与 PR 时跑 gofmt 检查、`make all`（test + vet + build）、`go test -race ./...`、`make e2e` 与 `make e2e-nfs`。重复的 `compat` / `e2e-backends` / `e2e-providers` 目标已移除，它们本来就是 `go test ./...` 的子集。仍待办（工程层面的后续项，不是新功能承诺）：在具备凭证的环境做各厂商真实联调与 5GB 大文件实测；补装 AWS CLI / mc / rclone 做第三方客户端实测；在真实域名环境验证 virtual-host-style 的部署配置；按需评估多段 Range。

### 11.9 模块收敛（结构修订，功能不变）

包数量由 27 收敛到 24，消除的是重复概念与增量留下的碎片，不是能力：

- `domain` 并入 `contracts`：S3Error、bucket/key 校验与 DTO、后端接口同属共享模型层；全项目只剩一个后端接口 `contracts.StorageBackend`。
- `namespace` 改名为 `routing`：它做的是 bucket→backend 路由，不再是含混的"命名空间"。
- `native.Options` 删除：provider 的 `New` 直接接收 `config.ProviderSpec`，不再逐字段复制配置；`OpKind` 移入 `native/errors.go`。
- `internal/backend/ceph` 删除：RGW 的对象层原生协议就是 S3，改为 `providers.New` 中一个 `case "ceph"`，复用通用 S3 后端并强制 path-style。
- 删除零引用代码：`pkg/routines` 与 `native.Options.ConnectionString`；`pkg/logger` 移入 `internal/logger`。
- 测试目标收敛：只保留 `make test` / `make all`（`go test ./...`）与进程级 `make e2e` / `make e2e-nfs`；HTTP 层 e2e 与 provider 线协议断言仍在原位置，由 `go test ./...` 统一执行。
- 大文件按职责拆分：`api/handlers.go` → bucket/object/multipart/common 四个文件；`local/backend.go` → backend/bucket/list/object/path 五个文件；`config/config.go` → config/validate/options 三个文件。纯代码移动，行为未变。

### 11.10 协议细节修订

- virtual-host-style 由 `server.virtual_host_domains` 白名单开启，Host 解析集中在 `api/addressing.go`；DNS 通配解析与 TLS 证书属部署侧，不在实现范围内。SigV4 仍按收到的 Host 验签。
- delimiter 按 S3 规范限定单个字符；多字符返回 `InvalidArgument`，单个多字节字符仍合法。
- `encoding-type=url` 由 `api` 层独占序列化：后端统一返回原始 key，不再透传该参数给 OSS/COS/TOS/S3 SDK，避免上游已编码导致双重转义。
- `max-keys=0` 返回空页并可标记 `IsTruncated`，不再被当作默认值 1000；`DeleteObjects` 支持 `Quiet`，安静模式只返回错误项。

### 11.11 协议完整性补全

上一轮实现把主链路铺完了，但有几处不是"没实现"而是"会静默做错"；本节记录修正。

- **aws-chunked 三种模式**：除 `STREAMING-AWS4-HMAC-SHA256-PAYLOAD` 外，补齐 `...-PAYLOAD-TRAILER`（分块签名 + trailer 签名）与 `STREAMING-UNSIGNED-PAYLOAD-TRAILER`。当前 AWS SDK 默认携带 CRC32 等灵活校验和，走的就是后两种；此前它们落进 `default` 分支，未解帧的 body 会被原样写入对象。未知 `STREAMING-*` 现在直接 `InvalidArgument`。
- **校验和**：新增 `internal/checksum`，统一 crc32 / crc32c / crc64nvme / sha1 / sha256（CRC-64/NVME 以公开校验值 `123456789 → ae8b14860a799888` 锁定）。trailer 校验和与 trailer 签名在 `auth` 层校验；`Content-MD5` 与 `x-amz-checksum-*` 在 `api` 层边读边校验。校验和只用于写入校验，不落库。
- **子资源拦截**：桶与对象上未实现的子资源（`?acl` / `?tagging` / `?versioning` / `?policy` / `?versions` / `?torrent` 等）在进入后端之前返回 `501`。此前 `PUT /bucket?versioning` 会走 CreateBucket，`DELETE /bucket?tagging` 会删桶。`?location` 按 us-east-1 返回空的 `LocationConstraint`。
- **UploadPartCopy**：`x-amz-copy-source` 出现在 UploadPart 上时按服务端复制处理（源可位于另一后端），支持 `x-amz-copy-source-range` 与 copy-source 条件；此前会被当成空 body 的普通分片，写出 0 字节并静默损坏对象。
- **multipart 列举分页**：`ListParts` 支持 `part-number-marker` / `max-parts`，`ListMultipartUploads` 支持 `prefix` / `delimiter` / `key-marker` / `upload-id-marker` / `max-uploads`，两者都返回真实的 `IsTruncated` 与下一页标记，并按 key + uploadId 排序。分页放在协议层，后端仍返回完整列表。
- **native 的列举信息**：`ListMultipartUploads` 之前返回空 key。暂存标记对象现在保存目标 key（`luxi-mpu-key`，完成时剔除），列举时回读，`Initiated` 取标记对象的修改时间。
- **WebDAV 能力补齐**：Range、条件头、CopyObject（COPY 方法）与 DeleteMulti 打开；multipart 与 delimiter 列举仍不支持并如实 `501`。
### 11.12 POST Object、条件写、SSE-C、限流与 lifecycle

- **POST Object** 在 `api` 层实现：流式解析 `multipart/form-data`，校验 policy 签名、过期、`eq` / `starts-with` / `content-length-range` 与字段覆盖，再把 `file` 部分交给普通 PutObject。`x-amz-algorithm` / `x-amz-credential` / `x-amz-date` 与 `policy`、`x-amz-signature`、`file`、`x-ignore-*` 一样豁免字段覆盖检查——boto3 生成的 policy 本来就不列它们。
- **条件写**落在后端：`Capability.ConditionalWrite` + `PutObjectOptions.IfMatch/IfNoneMatch`。local / NFS 用 `link(2)` 做 create-if-absent，`EEXIST` 即 `412`，不依赖"先查后写"；WebDAV 透传两个头。其余后端返回 `501` 而不是忽略前提条件。
- **SSE-C** 在 `api` 层做 AES-256-CTR 透明加解密，后端只看到密文。客户密钥不落库，元数据仅保留 IV 与 key MD5（`luxi-sse-c-*` 保留前缀，响应剥离且不允许客户端通过 `x-amz-meta-` 伪造）。Range 读按密文偏移定位 keystream。multipart、CopyObject、POST Object 的 SSE-C 组合返回 `501`。
- **限流**是单进程令牌桶：`server.rate_limit` 的 global / per-bucket / per-backend 三档必须同时允许。luxi 无状态，多实例各限各的份额，不引外部存储。
- **lifecycle** 通过可选接口 `contracts.BucketLifecycleBackend` 表达：实现该接口即为能力，未实现的后端由适配器回答 `501`。接口直接以 lifecycle 命名，不带子资源参数——ACL、policy、tagging 被永久拒绝，抽象层没有第二种取值，留一个 `name` 参数只会让每个方法开头都写一遍"是不是 lifecycle"。放行 lifecycle 的唯一理由是它在后端纯后台执行，不与请求主体发生关系。`?acl`、`?policy` 与 `?tagging` 明确不透传：前两者是资源侧授权，会与 identities 白名单形成两套权限模型；后者会被上游的计费与生命周期规则消费。静默转发都会造成"看起来成功、语义已偏"的错误。
- **lifecycle 的覆盖范围**：generic S3 与 MinIO 走 `internal/backend/sigv4http`（v4 签名直发原始 HTTP），OSS 走 SDK 的 `InvokeOperation`、COS 走 `AuthorizationTransport` 签发的原始请求 —— 这四家都不解码载荷，因此不会被 SDK 版本裁剪字段。BOS 与 TOS 的文档是 JSON，语义与 S3 同构但线格式不同，由 `internal/lifecycle`（S3 XML 的严格模型 + 严格解析）配合各自的编解码器显式转换：BOS 的 `dateGreaterThan` 支持 `$(lastModified)+PnD`，正好对应 S3 的 `Days`，但一条规则只能有一个 action，因此 `Expiration` / `Transition` / `AbortIncompleteMultipartUpload` 会被拆成多条同资源规则；TOS 的 JSON 键名就是 S3 元素名，逐字段对应。转换是**全有或全无**：tag / object-size 过滤、`NoncurrentVersionExpiration`、`ExpiredObjectDeleteMarker`、单规则多 transition、无对应存储类型，任一出现都让整份文档返回 `501`，绝不丢字段后照写。GCS 用 bucket metadata 的 JSON 表达、Azure 的 lifecycle 是 ARM 管理策略而非数据面接口，与 S3 的 XML 子资源不是同一模型，统一返回 `501`。原生 provider 通过私有的 `native.lifecycleDriver` 可选接口接入，未实现的驱动由适配器在三个方法里直接回答 `501`。
