# 配置、部署与恢复

[开发者导航](README.md) · [环境变量样例](../../.env.example) · [部署与恢复手册](../../deploy/README.md)

本文说明配置之间的约束和操作顺序。生产所需的角色、网络策略、签名、发布锁、放流条件和回退命令以部署手册为准。在仓库根目录执行示例命令。

## 按职责准备配置

| 用途 | 关键设置与检查方法 |
| --- | --- |
| 运行环境 | `APP_ENV`、`APP_ADDR`、`APP_ROLE`、`MCMODS_SKIP_DOTENV`。生产显式设 `production`，由运行环境注入配置并关闭自动读取 `.env`。默认监听 `:8080`。 |
| 浏览器与代理 | `FRONTEND_ORIGIN`、`TRUSTED_PROXY_CIDRS`。生产填 HTTPS 来源，仅含协议、主机和可选端口。直连时可信网段留空，代理在入口重写外部转发头。 |
| PostgreSQL | `DATABASE_URL`、`DB_SCHEMA_MODE`、`DB_MAX_CONNS`。连接串覆盖分项连接配置。核对实际库名、证书与权限。安装完成后运行服务使用 `verify`。 |
| Redis | `REDIS_MODE`、`REDIS_ADDR` 或 `REDIS_ADDRS`、`REDIS_NAMESPACE`、`REDIS_TLS_ENABLED`。区分单机、Sentinel 与 Cluster。各环境独立，同一写入域共享命名空间。见[限流与恢复](design-notes/redis-rate-limiting.md)。 |
| NATS 与 JetStream | `NATS_ENABLED`、`NATS_URL`、`NATS_JETSTREAM_ENABLED`、`NATS_SUBJECT_PREFIX`、`NATS_JETSTREAM_STREAM`。核对认证、流容量、保留期、消费者与积压。JetStream 依赖 NATS。见[凭据配置](design-notes/nats-settings.md)与[队列恢复](design-notes/queue-recovery.md)。 |
| 搜索与外部来源 | `TYPESENSE_ENABLED`、`TYPESENSE_URL`、`TYPESENSE_API_KEY`、`MODRINTH_TOKEN`、`CURSEFORGE_API_KEY`、`GITHUB_TOKEN`。搜索读写密钥按角色区分。第三方导入只配置需要的供应商。 |
| 邮件、存储与登录 | `SMTP_ENABLED`、`SMTP_HOST`、`SMTP_FROM`、`YGGDRASIL_ENABLED`。检查发信和回信地址、对象存储私有读写与上传完成、[第三方登录](design-notes/oauth-settings.md)回调。启动器认证启用时配置正式地址和持久签名私钥。 |
| 运维与负载 | `METRICS_ADDR`、`APP_ZONE`、`APP_RELEASE`、`LOG_FORMAT`、`WORKER_TASK_CONCURRENCY`。指标端口仅供监控访问，按版本、区域核对错误、队列和连接池余量。 |

### 密钥与权限

分别为 `JWT_SECRET`、`SETTINGS_ENCRYPTION_KEY`、`ANTI_ABUSE_HMAC_SECRET` 和 `ANTI_ABUSE_IP_HASH_SECRET` 生成独立的随机密钥，建议每把使用至少 32 字节随机材料。通过服务器端 Secret 或支持的 `_FILE` 变量注入。同一写入域的 API、Worker 和滚动替换实例应使用一致的密钥集。先准备兼容的读取窗口，再轮换写入密钥并核对旧数据，具体顺序见[密钥轮换](design-notes/key-rotation.md)。

数据库安装、只读验库与日常运行分开授权。供应商配置通过受权限控制的管理入口维护。避免将连接串、验证码、签名地址和原始凭据写入日志、镜像或浏览器配置。

### OSS 保存与生命周期

`PUT /api/v1/admin/config/oss` 使用阿里云 OSS 协议。区域填写 `cn-hangzhou` 这类签名区域，服务端点填写区域主机。留空分发端点时使用服务端点。新配置会忽略旧表单中未经确认的 `https://oss.mcmods.cn` 占位值。独立分发域名须由运维核实私有访问后，将完整 HTTPS 源加入 `MCMODS_OSS_PRIVATE_ORIGINS`。自定义 API 主机须加入 `MCMODS_OSS_API_HOSTS`。两项都用英文逗号分隔，API 与 worker 使用相同配置。

保存和后台健康检查只读存储桶。检查包括私有 ACL、阻止公共访问、匿名 HEAD 返回 403、从未开启版本控制、存储根目录内没有生效的过期删除规则，以及覆盖根目录且无其他筛选条件的 1–7 天未完成分片清理规则。失败时按请求编号查 `stage`、`operation`、`reason`，有服务响应时还会提供状态码与受限的错误码。遇到 `unattested_delivery_origin` 请先核对分发端点。读取配置时返回的标识掩码可原样回传，切换位置或身份必须重新提供凭据。

管理员可通过 `POST /api/v1/admin/config/oss/lifecycle` 单独核查规则，需 `oss.write`。通过 HTTPS 在请求体提交 `provider`、`region`、`endpoint`、`bucket`、`prefix` 和该桶的独立凭据字段，临时凭据还需令牌。根目录使用小写并明确指定。接口不复用已保存的凭据，不改变站点配置或启用上传。

| provider | 寻址与签名 |
| --- | --- |
| `aliyun` | 原生 OSS 签名，标准区域端点或已允许的 CNAME |
| `aws` | 区域服务主机和相应区域，默认虚拟主机寻址 |
| `cos` | `cos.<region>.myqcloud.com`，桶名含 APPID，签名区域使用 `ap-*` 等实际地域 |
| `r2` | 账户的 R2 S3 服务主机，区域 `auto` |
| `minio`、`s3` | 允许的 S3 网关主机及部署区域，MinIO 默认 `us-east-1` |

S3 兼容接口使用 SigV4，服务主机须列入 `MCMODS_OSS_API_HOSTS`。路径寻址时传 `usePathStyle=true`，COS 使用虚拟主机寻址。生命周期验证通过仅说明规则符合要求。站点存取、签名、图像处理和私有性检查仍依赖 OSS 协议。

默认仅查询。确认桶和根目录归属、暂停其他生命周期编辑后，显式传 `initializeIfMissing=true` 可在服务返回明确的无策略 404 时创建七天清理规则并立即回读。已有文档须由管理员保留其他规则并手动修改。[阿里云 OSS](https://www.alibabacloud.com/help/zh/oss/developer-reference/putbucketlifecycle) 和 [S3](https://docs.aws.amazon.com/AmazonS3/latest/API/API_PutBucketLifecycleConfiguration.html) 的 PUT 用整个文档更新策略。应用锁不能协调云控制台或外部程序的并发修改。写入超时或回读失败后，先只读复查。

### 目录卡片与外部下载

模组、整合包和生态项目列表依次读取 `?locale=`、`mcmods-ui-locale`、`Accept-Language`。模组和整合包只使用当前已发布版本的审核通过译文。可用 `CATALOG_LINK_ONLY_PROJECT_IDS` 指定仅保留上游链接的项目公开 ID，用英文逗号分隔。默认留空。指定项目不展示或签发 Modrinth 与 CurseForge 外部下载，原始来源信息与已审核的站内文件仍保留。

### 多副本与连接预算

`APP_ROLE=all` 适合单进程开发。拆分 `api` 和 `worker`、`APP_REPLICA_COUNT` 大于 1 或显式设置 `APP_SHARED_MODE=true` 时，须同时开启以下四项。

```dotenv
REDIS_ENABLED=true
REDIS_REQUIRED=true
REDIS_RATE_LIMIT_FAIL_CLOSED=true
REDIS_AUTH_RATE_LIMIT_ENABLED=true
```

`DB_PEAK_INSTANCES` 计入所有区域同时存活的 API、Worker、滚动增量和仍在排空的进程。`DB_WORKER_MAX_CONNS` 从主池上限划出，活动池单独计算。

```text
DB_PEAK_INSTANCES × (DB_MAX_CONNS + ACTIVITY_DB_MAX_CONNS)
  + DB_MAINTENANCE_MAX_CONNS + DB_OTHER_CONNS
```

该总数必须在扣除保留槽后的可用连接数内，并满足显式设置的 `DB_CONNECTION_BUDGET`。计入并发维护作业和其他数据库客户端。清理和重建等依赖会话锁的任务使用直连或保持后端会话的连接代理。

## 数据库安装、发布和恢复

当前基线为 PostgreSQL 18.6，generation 184 (upgrade from 172, 173, 174, 175, 176, 177, 178, 179, 180, 181, 182, 183)。[安装定义](../../internal/database/initialize.go)与[升级分支](../../internal/database/p1_upgrade.go)决定兼容范围。结构变更后用 `python3 -B deploy/release/baseline.py --write` 更新文档，再不带参数复查。

1. **准备**。从候选提交构建 `go build -o db-initialize ./cmd/db-initialize`。空库先确认目标和权限。升级前暂停扩缩容，排空各区 API、Worker、定时任务和工具，撤销旧写入方权限，记录一致恢复点并备份。迁移锁只协调使用同一把锁的程序。
2. **安装或升级**。由独立维护 Job 在确认的目标库执行 `./db-initialize -timeout 30m`。默认超时为两分钟。空库在事务内安装结构、必需权限和系统身份。同代库重复运行复核现有结构。首次管理员另按[本地开发中的初始化步骤](local-development.md)创建。
3. **复查**。使用 `./db-initialize -verify` 只读校验元数据、代际、定义和实时目录指纹。它不能与 `--bootstrap-admin` 合用。服务默认 `auto` 可安装空库，`verify` 只校验。两种服务启动模式都不会升级旧库。
4. **处理异常**。升级中断后先保持停写，查明原事务及维护作业是否完成，再决定重试或恢复。遇到不支持的来源代际，使用与该库配对的程序和快照。[旧代际记录](design-notes/database-177.md) · [数据库函数修复](design-notes/database-function-repair.md)

备份可用 `pg_dump --format=custom --no-owner --no-privileges`。还原到独立空库时使用 `pg_restore --single-transaction --exit-on-error --no-owner --no-privileges`。核对同一快照的业务行数、系统身份与样本后，将 `DATABASE_URL` 指向恢复库，运行配套版本的 `db-initialize` 重建事务标记，再执行 `-verify`。角色授权、对象文件与版本、密钥版本和队列进度需分别对账。回退时使用配套镜像和恢复点，详见[备份、还原与对账](../../deploy/README.md#备份还原与对账)。

## Docker 与 Kubernetes

[Dockerfile](../../Dockerfile) 的默认目标包含应用与 `/app/db-initialize`。`maintenance` 目标包含归档工具。构建使用 BuildKit，组织代理需要额外证书时通过 `--secret id=proxy_ca,src=/path/to/approved-ca.pem` 提供。

```sh
docker build -t mcmods-backend:local .
docker build --target maintenance -t mcmods-maintenance:local .
docker run --rm --entrypoint /app/db-initialize mcmods-backend:local -h
```

运行容器时让数据库和消息服务地址在容器网络内可达。应用使用非 root 用户。生产发布选取同一提交生成并验签的应用、维护镜像摘要。

用带 Kustomize v5 的 kubectl 在本地渲染所选布局，检查镜像、网络、网关、资源限额和凭据引用。

```sh
kubectl kustomize deploy/overlays/single-zone-nm
kubectl kustomize deploy/overlays/multi-zone
python3 -B local-lab/lab.py render
```

渲染结果用于离线检查。正式上线按[发布和回退](../../deploy/README.md#发布和回退)依次执行预检、冻结、独立初始化、验库、工作负载恢复和审批接流。维护 Job 分步运行，避免批量应用整个 `deploy/jobs`。

## 接流与排空

`/live` 判断进程状态，`/ready` 判断强制依赖和采样新鲜度。失败或样本过期时停止接流，恢复需要连续两次成功。分离部署时同时检查 Worker 领取、积压与消费进度。收到退出信号后停止领取、关闭 SSE，HTTP 最多排空 20 秒，整个进程共享 65 秒期限。容器额外留出 `preStop` 和信号传递时间。[监控与扩缩](../../deploy/README.md#监控与扩缩) · [本地演练](design-notes/local-lab.md)
