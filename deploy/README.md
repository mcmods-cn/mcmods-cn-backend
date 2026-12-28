# 交付和恢复操作手册

路径以本仓库根为起点。应用发布、维护 Job、监控与备份分开授权。`base` 是供组合使用的资源，应用镜像带 `release-required` 占位符。生产只使用审核过的不可变发布记录。

## 离线验证

开发机安装与 go.mod 匹配的 Go、Python 3.10+、PyYAML 6 和包含 Kustomize v5 的 kubectl。发布脚本使用 PyYAML，实际验签和部署还会调用已登录的 gh、docker buildx 和 kubectl。

```sh
python3 -B -m unittest discover -s deploy/tests -p '*_test.py' -v
python3 -B local-lab/lab.py render
kubectl kustomize deploy/overlays/single-zone-nm
kubectl kustomize deploy/overlays/multi-zone
kubectl kustomize deploy/overlays/failover-a-to-b
```

这些命令仅读取文件。最终的 CRD、准入策略、DNS、存储类、节点标签和数据路径还要在目标集群做服务端预检和隔离演练。`deploy/jobs` 供独立渲染，批量 apply 它会绕过迁移顺序。

## 上线前置条件

1. 使用支持 `preStop.sleep` 的 Kubernetes，示例基线为 1.34。准备 `mcmods-a` 与可选的 `mcmods-b` 命名空间，每区至少两台有余量的节点，标记 `mcmods.cn/lan=zone-a|zone-b`、`mcmods.cn/rack` 和主机名。检查区内 DNS、CNI 的 NetworkPolicy、CSI 加密、时钟及 Gateway API v1 的超时支持。GatewayClass 示例为 `envoy`，同一站点在两区各有独立 HTTPS 入口，外层负载均衡器只导向已授权入口。
2. 所有业务 Pod 关闭 SA token，非 root、只读根、丢弃 Linux capabilities。私有仓库的拉取授权在命名空间的 application 和 maintenance ServiceAccount 上配置。每个命名空间预置 `public-tls` 和 Secret。应用读取不可变的 `backend-common` 和各自的 `backend-search-api`、`backend-search-worker`，DDL、只读验库和对象检查分别使用 `backend-db-initialize`、`backend-db-verify` 和 `backend-object-check`。初始化凭据仅在维护窗口可读。禁止业务账户获得 DDL 权限。预置同名 Secret 的数据键，精确拼写见 [环境样例](../.env.example)。
3. 运行时用 `DATABASE_URL` 指向同一可写 PostgreSQL 主库并校验证书，配独立随机的 `JWT_SECRET`、`SETTINGS_ENCRYPTION_KEY`、`ANTI_ABUSE_HMAC_SECRET`、`ANTI_ABUSE_IP_HASH_SECRET` 和 `REDIS_PASSWORD`、`NATS_TOKEN` 或 NATS 用户名密码、`TYPESENSE_API_KEY`。轮换窗口按 [密钥轮换说明](../docs/developer/design-notes/key-rotation.md) 保留前一代。默认关闭 Yggdrasil，启用须提供持久签名私钥和正式公网地址。API 的 Typesense 访问至少要能读 alias、集合定义、检查点文档（`documents:get`）并搜索，Worker 才需要写入。将 `TYPESENSE_API_KEY` 单独放入两个搜索 Secret，API 用查询钥，Worker 用索引管理钥。禁止把搜索写钥放入公共配置或 API。可用 `--bindings bindings.json` 将各逻辑名映射到同角色的不可变版本，例如 `{"mcmods-a":{"backend-common":"backend-common-v7","backend-search-api":"backend-search-api-v3"}}`。保留回退窗口内旧版对象和 UID。
4. Job 使用各自的 `DATABASE_URL`，验库仅允许读取定义、元数据和必要业务记录。Job 也经过统一 Config 校验，可在各自 Secret 里禁用 Typesense 和 NATS（含 JetStream），给无关签名字段独立的临时随机值。对象检查必须提供真实配置解密键及轮换期上一把键。`-object-check` 校验现有配置和 multipart 生命周期，未配置或明确禁用可通过。依赖 OSS 的业务还需验证 `health.state=ready` 及私有桶读写、回源和 CORS。
5. 根据真实服务修改 `base/config.yaml`、`base/networkpolicy.yaml`、`base/maintenance.yaml`、Gateway 和 routes。`data` 空间的 postgres、redis、nats、typesense 标签、集群 DNS、`monitoring`、`gateway-system` 和 `10.90.0.0/24` 批准的出口地址均须现场确认。HTTP、邮件等出口经批准网关。游戏状态探测只允许直连经应用复核的公网 IPv4 / IPv6 TCP 25565，拒绝私网、回环、元数据和过渡地址。非标准 SRV 端口不在支持范围。脚本按渲染后的策略预检正反例。接流前在隔离环境用 API 和 Worker 身份分别验证可控公网测试服、私网诱饵和非授权端口的实际连通性，核查 CNI 流日志及额外叠加策略。自签 CA 用只读卷或平台信任链。Redis TLS 可加 `REDIS_TLS_CA_FILE`、`REDIS_TLS_CERT_FILE`、`REDIS_TLS_KEY_FILE`。Sentinel 与数据端统一信任及服务名，证书须覆盖，发现地址与通告地址均应可达。Cluster 仅 DB 0，v2 前缀下的 `{unread}`、`{presence}`、`{realtime}` 各自同槽。其余键按 CRC32 分配至 4096 个哈希标签，轮换期间同一配额的新旧键共用标签。分别评估热点槽和总容量。切换模式前冻结写入，迁移或等待共享配额及租约过期，版本化更换命名空间，验证撤销与限流后接流。
6. 安装 Prometheus Operator、kube-state-metrics、Metrics Server、自定义指标适配器和 Grafana sidecar，按需要单独部署 `deploy/observability` 到 monitoring。适配器必须提供 Pod 指标 `mcmods_http_short_in_flight`、`mcmods_sse_connections`、`mcmods_worker_active`，确认 kube-state-metrics 提供 `kube_endpoint_address_available` 并告警测试。仅 monitoring 可以抓取 `9090/metrics`。全局统计按 data_domain 取有效单样本，检查 `snapshot_up` 与时间戳。指标采集使用 PostgreSQL 的 `metrics_lease` 行租约，30 秒过期，成功后约 15 秒续租，采样结束即归还连接，样本超过 25 秒停止导出。搜索写入仍使用会话级咨询锁，禁止用事务池代理承载此锁。

### 运行时兼容性

- `APP_ENV=production` 要求 PostgreSQL 单主机 URL 带 `sslmode=verify-full`，Redis 开启 TLS，NATS 每个地址用 `tls://`，Typesense 用 HTTPS。SMTP 仅支持 465 隐式 TLS 或 587 强制 STARTTLS。配置系统信任链。启用 Turnstile 时使用官方验证地址，客户端与服务端须约定 `TURNSTILE_HOSTNAME` 和 `TURNSTILE_ACTION`（默认 `mcmods.cn` 和 `write`）。
- 冻结前检查所有启用任务的条件、奖励与货币，停用依赖 `view` 的奖励任务并排空旧意图。验库会拒绝无效任务。`activity_reward_exceptions` 的旧意图缺少历史策略时须人工核对，禁止按当前任务补发。
- 接流前核对 JetStream 主流和死信流的消息数上限 400 万和 50 万、单条上限 1 MiB 及持久消费者参数。生产者事件上限 960 KiB。变更持久消费者或启用 JetStream 需要独立维护窗口，先冻结、备份并核对消费回执。保留已发布但未完成任务。Worker 未绑定全部预期订阅时禁止接流。检查 `queue_recovery_exceptions`、死信和邮件不确定回执，先对账再重发。
- 搜索索引版本变化后等待 Worker 重建，检查检查点、隔离行和最老待处理记录。检查点过期时查询回退到 SQL。创建或切换结果不确定时，先比对 `search_create_intents`、实际集合、别名及检查点，禁止盲删或手改别名。

## 容量和入口

| 模式 | web / api / worker | PostgreSQL 预算 |
|---|---|---|
| single-zone-nm | A 区 3 / 2 / 2，固定 | 10 个运行和退出中的后端实例 × 10 + 4 维护 + 12 其他 = 116，配置上限 120 |
| multi-zone | A 最少 3 / 2 / 2，B 最少 2 / 4 / 2。每区最多 8 / 6 / 4 | 两区 API 和 Worker 峰值按每组 2 × max + 1 计算，共 44 × 10 + 16 = 456，配置上限 460 |

运行连接含主池与 Worker 分配的 8 和活动池 2。PG 可用连接需扣除管理保留量并覆盖其他客户。APP_REPLICA_COUNT 取 API 与 Worker 的最低合计 4 或 10，供 NATS fleet 对比。HPA 高于最低值时另与各区实际副本数比对。调整上限前先做过载、积压恢复和最后一个可用实例测试。滚动禁止主动不可用，最多增加一台，Ready 稳定后再继续。每个角色的 PDB 限制同时不可用至多 1 个，保护自愿驱逐，强删和缩容能绕过 PDB。节点维护先补容量。后端 95 秒宽限包含 5 秒 preStop、65 秒应用排空及 25 秒余量。确认 `shutdown_complete=true`，排空失败或超时按异常退出处理并核对未决任务。磁盘预算按同时进行的下载、归档展开和中间产物峰值另加余量设置。

入口应清理外部代理头，按连接对端重建 XFF，禁止客户端直接接触 edge。示例中的 `10.81.0.0/24` 仅代表 Gateway 数据面，`10.82.0.0/24` 仅代表可到达 API 的受控代理。不要把全 Pod 网段设为可信。前端 SSR 若转发客户端身份，也必须使用单独可验证的受控来源。edge 清除厂商位置头，仅向 API 传递重建后的地址。静态文件在回滚窗口保留前后两个版本，私有页面禁缓存。公网拒绝探针和指标，SSE 关闭缓冲、缓存与压缩，入口超时需覆盖 30 分钟长流。默认体积 12 MiB，大文件使用 OSS 直传。Gateway 和上游 CDN 同时关闭非幂等重试。edge 连接失败返回 503 和 5 秒退避，保留下游应用的原始错误。edge 自身无可用端点时，需在外层配置同样的 503、Retry-After 和 no-store 响应并实测。维护端口 8082 返回 503 和 30 秒退避。

<a id="alerts"></a>
## 监控与扩缩

API 分别以每 Pod 30 个短请求、500 条 SSE 及 CPU 60% 为目标，HPA 采用各目标建议值的最大值。用独立短流和长流压测确认容量。搜索面板按区域和角色对照已就绪数、期望副本数及比例。对照 `up` 和采集时间区分零就绪和无样本。

主流与死信流各有独立的采样成功标记、最近成功时间和 80% / 95% 容量提醒。启用 JetStream 后，任一流连续一分钟没有 45 秒内的成功样本，先查选主、连接与 INFO 权限。搜索最老积压超过 300 秒，或删除、迁移、分片清理存在死信，持续两分钟后分别告警。先核查对应任务的错误、引用关系、幂等回执与供应商状态，再用受控入口重试。

## 发布和回退

当前版本要求 generation 184 (upgrade from 172, 173, 174, 175, 176, 177, 178, 179, 180, 181, 182, 183)。获取同一变更单批准的两仓 CI 制品。按提交验签、检查两种 Linux 架构和 revision，存档 SBOM、扫描、前端静态清单与公开配置摘要。只读门禁共用 70 分钟截止时间。受保护引用按架构更新构建缓存，仅构建与签发步骤有包写权限。手动发布时选择 `measure_cache`，在独立 builder 中强制重跑编译层，保留冷、热缓存的阶段日志与各架构耗时。

代际相同也要核对定义和目录指纹。本开发基线按可见列顺序计算目录指纹，服务器搜索触发器逐列判断变更，使逻辑还原后仍可复验。早期同代开发库如指纹不同，应保留匹配的镜像与备份。仅经确认可丢弃的自有测试库可以重建，禁止手改 `schema_metadata` 跳过验证。

```sh
python3 -B deploy/release/package.py backend.json frontend.json --output release --context "$CTX" --environment multi-zone
python3 -B deploy/release/verify-images.py release/pins.json --registry
python3 -B deploy/release/rollout.py release/pins.json --context "$CTX" --environment multi-zone
```

`plan.json` 列出目标资源。保留签名的 `backend.json` 和已审核的 `pins.json`、`traffic.json`。发布时校验计划摘要，禁止临时更改渲染输入。首次安装先准备命名空间、Secret 与数据库身份，再用 `kubectl --context "$CTX" apply --server-side --field-manager=mcmods-release -f release/bootstrap.json` 建立配置、网络、服务和维护入口。已有站点保留原路由。下列命令只在相应步骤已获批准时执行。单区把环境统一改为 `single-zone-nm`。

### 冻结和初始化

1. 执行维护切换，确认各区 site 的 public/https 已接受且唯一指向本区 edge:8082。停止 HPA、API、Worker、定时器与外部写者，排空事务，撤销业务写权并验证。冻结数据库、对象、流和密钥版本。新站也需完成隔离和维护入口检查。
2. 由独立审批方在每区预置不可变 ConfigMap `database-identity`，`data.id` 等于受控数据库标识，`data.generation` 等于实际源代际字符串。`freeze.json` 中的 `sourceGeneration` 填同值整数，新库为 0，`definition` 必须与签名制品一致。填妥发布包 `freeze.json` 的全部字段，`jobSecrets` 使用 `{"mcmods-a/backend-db-initialize-v2":["UID","resourceVersion"],"mcmods-a/backend-db-verify-v2":["UID","resourceVersion"]}` 格式，必须等于实际绑定，审批时复核对应连接均指向该数据库。填入 kube-system UID、变更单、写权撤销凭据、恢复演练和各项恢复点。
3. 冻结和每次接流都用新的 32 位十六进制令牌，时间为 Unix 秒，有效期最长 300 秒。独立审批方在 `mcmods-approvals` 创建不可变 ConfigMap `freeze-<token>`、`resume-<token>` 或 `traffic-<token>`，`data.sha256` 为 `common.digest` 对完整证明对象的摘要。发布者在该空间只读，只能在 A 区创建一次性 `used-<token>`，禁止修改或删除已用令牌。审批不可替代外部写权隔离。

```sh
python3 -B deploy/release/traffic.py maintenance --context "$CTX" --environment multi-zone --journal traffic.jsonl --execute
# 完成上述隔离、备份与审批后执行
python3 -B deploy/release/check-schema.py release/pins.json --context "$CTX" --environment multi-zone --bindings bindings.json --journal migration.jsonl --initialize --freeze-evidence release/freeze.json --execute
```

只在 A 区执行初始化并复核，不自动引导管理员。普通验库省略 `--initialize --freeze-evidence ...`。核对完成后按批准流程恢复必要权限。

### 工作负载与恢复

若任一区 API 或 Worker 副本为零，在 `release/resume.json` 的 `deployments` 中填写所有零副本目标，例如 `{"mcmods-a/worker":"实际 UID"}`。核对上下文、集群 UID、区域、目标镜像、变更单和写权恢复凭据。独立审批方确认后填 `writersAuthorized=true`，使用新的 `resume-<token>`，确保全区验库结束时仍在五分钟有效期内。普通非零发布省略 `--resume-evidence`。

```sh
python3 -B deploy/release/rollout.py release/pins.json --context "$CTX" --environment multi-zone --bindings bindings.json --archive current.json --journal rollout.jsonl --resume-evidence release/resume.json --execute
python3 -B deploy/release/review-release.py current.json --archive-sha256 "$SHA" --context "$CTX" --environment multi-zone --journal rollout.jsonl --dependencies key-check.json
python3 -B deploy/release/rollback.py previous.json --archive-sha256 "$PREVIOUS_SHA" --context "$CTX" --environment multi-zone --journal rollback.jsonl
```

所有区先完成服务端 dry-run、策略和不可变 Secret 验证，仅预置不可变配置。各区的验库与对象检查全部成功且恢复审批通过后，才更新共享资源，依次滚动 Worker、API、Web、edge。按授权将停用的自动扩缩工作负载启动到 HPA 最低副本数并核查 ScalingActive。按角色实际引用的配置与 Secret 版本触发更新。普通发布和同代回退都不改 HTTPRoute，也不执行 DDL。核对 SSE、搜索和 NATS 修订，不混跑不兼容消费者。

档案只新建一次，保存两区渲染件、Job、制品、集群和密钥版本引用。输出的 SHA-256 独立托管。仅使用锁中最近 64 个验收摘要覆盖的格式 2 档案回退。锁中保留资源清单及 UID，回退按所有权和 UID 清理已退出计划的配置、策略、HPA 和 PDB，身份不符时停止。回退预演显示当前与目标镜像、配置摘要和 Secret 版本，核对业务、权限和密钥兼容后加 `--execute`。跨代失败保持维护，恢复匹配版本的数据、对象、流和密钥。

中断会保留 `mcmods-a/mcmods-release-lock`。对照 journal 和集群检查 UID、Job 终态、写者和恢复点。缺记录或过期 Job 须另查审计日志，不得猜测迁移结果。经人工批准用原 resourceVersion 将确认的锁 owner 改为 `idle`。已完成迁移只重验，应用可从全区预检重新开始并使用新档案路径。密钥撤旧还要检查[跨区依赖](../docs/developer/design-notes/key-rotation.md)。

### 审批接流

只有明确执行 `restore` 才从本地维护恢复。`failover` 把 A 的本地业务切往 B，`failback` 从 B 回切 A。各自使用新证明，将 `archiveSHA256` 绑定到当前已验收档案，保留模板 `trafficSHA256`，填写 `sourceGenerations` 各区当前 site 路由代际，确认共享数据域、唯一写权、容量、延迟和对账完成。外部网关配置独立的 `probe-a.mcmods.cn` 和 `probe-b.mcmods.cn` TLS 验证监听器，直达本区业务入口，覆盖响应头 `X-Mcmods-Probe-Zone` 为命名空间名。脚本核验 Deployment 的当前版本、EndpointSlice 的 Pod UID、地址和 Ready 状态，再对该监听器读取版本目录，拒绝重定向。变更后通过对应网关地址使用真实域名的 Host 和 SNI 再次验证路由和响应区域。整个网关故障另由 DNS/LB 值班人员处理。

```sh
python3 -B deploy/release/traffic.py restore --context "$CTX" --environment multi-zone --archive current.json --evidence release/restore.json --journal traffic.jsonl --execute
```

## 备份、还原与对账

仅在一个授权区运行，使用加密 `backup-vault` PVC、异地不可变副本和独立密钥托管。维护镜像随同一提交双架构构建、扫描与签发。以下入口验签后才输出摘要固定的清单。禁止直接应用含占位符的 YAML。

```sh
python3 -B deploy/release/maintenance.py backend.json > scheduled.json
python3 -B deploy/release/maintenance.py backend.json --restore --recovery-set "$SET_SHA" --context "$CTX" --namespace mcmods-a --execute --metrics "$TEXTFILE_DIR/mcmods-restore.prom"
```

- 每个任务用独立的 `mcmods-backup-*` 或 `mcmods-restore-*` Secret。设置 `MIN_FREE_BYTES`、`RETENTION_DAYS`，监控剩余空间、页数、时长和最新成功批次。只清退超过保留期且 `OFFSITE_RECEIPTS_JSON` 中目录名与 COMPLETE 文件摘要匹配的批次。校验前仅写 `.partial`，中断残留由值班人员确认无活动任务后处理。保管卷必须支持所有节点间的 `flock`，备份独占，恢复共享。按最慢任务校准截止时间及临时磁盘空间。
- 三类任务都配置相同的 `BACKUP_SCOPE` 和各自的 `KEY_VERSION`。在同一 UTC 日完成且范围与冻结凭据相同时生成 `set-<sha256>`。一致性恢复点要求三者均设置 `FROZEN=true` 和相同的外部 `FREEZE_RECEIPT`，保持冻结至全部成功。普通在线集合只证明各批次身份，需要单独对账。跨日或凭据不同须协调重跑。独立保存输出的集合摘要 `SET_SHA`。每次演练使用新的空目标，脚本注入 `RESTORE_SET_SHA256`，顺序创建三个新 Job 并核对 UID、终态。只有全部成功才更新 node-exporter 文本指标。将经确认的摘要写入 `VERIFIED_RECOVERY_SET_SHA256`，用 `RESTORE_PINS_JSON` 数组额外保留指定集合文件名或批次目录。异地确认同时覆盖集合文件和各批次。
- PostgreSQL 使用 libpq 连接参数、`PGSSLMODE=verify-full` 和可信 CA。逻辑备份与元数据、用户、评论、Outbox 和消费回执在同一个导出快照读取。恢复到空的 `postgres-restore.data.svc/restore_check_*`，逐项复核后执行同版本初始化和只读验证。物理备份默认暂停，确认复制权限、表空间及 WAL 连续归档后再启用。在隔离库做 PITR，核对时间线和目标事务。
- 队列使用 `NATS_STREAM` 和 `NATS_TOKEN` 或用户名密码。主流及 `_DLQ` 分别保存快照响应和前后消费者 ACK 界限。`FROZEN=true` 要求全程不变。仅向空的隔离 `nats-restore.data.svc` 恢复。核对消费回执和不确定的邮件交付，再重建索引与派生缓存。
- S3 备份桶必须开启版本控制。业务私有源桶保持从未启用版本控制，配置 `SOURCE_UNVERSIONED=true`，只允许在完整外部冻结期间全量备份。其他启用版本控制的源才支持增量。设置 `SOURCE_BUCKET`、`BACKUP_BUCKET`、`SOURCE_PREFIX` 和 `INVENTORY_BATCH`，按前缀分页，保留删除标记、未完成上传，以及源键与版本到目标键、版本和实际字节 SHA-256 的映射。供应商增量清单使用 `DELTA_KEY`、`DELTA_VERSION`、`DELTA_SHA256`、`PARENT_BATCH`、`PARENT_ARCHIVE` 和 `PARENT_MANIFEST_SHA256`。每批使用独立批号，父批次必须可追溯到完整基线。首行 JSON 为 source、prefix、batch、parent，后续每行一条带 deleted、pending 标志的版本事件。周日完整核对。按全量及后续增量链验证恢复。默认只读目标桶，`SAMPLE_STRIDE=1` 流式全检，`COMPARE_SOURCE=true` 额外比对源版本。使用专用授权和源版本锁，不以 multipart ETag 代替内容摘要。
- 记录冻结时刻、最后可恢复事务、恢复结束及业务通过时刻，对照获批 RPO、RTO。未核清库存、密钥、账本和唯一写权前保持维护。
