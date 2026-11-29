# luxi 总体设计大纲 v0.1

> 状态：草案，待评审。本文只定 "结构、边界、取舍"，不写具体实现细节。

## 1. 定位

luxi 是一个**无状态 S3 网关**：对外提供 AWS S3 协议，内部把 bucket 按配置路由到本地文件系统 / S3 兼容对象存储 / NFS / WebDAV 等后端，并以各后端自己的凭证重签访问。

一句话边界：**luxi 不持有元数据。关掉 luxi，后端数据仍是原生状态，可被其他工具直接读取。**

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
| nfs       | 复用 fs 实现                     | 一致性语义更弱、`rename` 原子性依赖服务端、延迟高、可能锁文件不可靠               |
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
```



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

测试策略：



* 单元：SigV4 官方测试向量、key↔path 互转性质测试、错误码映射表

* e2e：docker minio + 本地 fs，`scripts/e2e.sh` 可重复运行

* 兼容性：接入 `ceph/s3-tests` 的一个子集（先跑 basic /list/multipart 三类）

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

3. NFS 后端是复用 fs 实现（推荐，低风险）还是独立实现（可做更细的错误映射）。

4. ~~是否为只读 mount 提供独立 capability 子集~~ → **已定：提供**，见 5.2。