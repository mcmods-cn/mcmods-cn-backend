# 交付和恢复操作手册

路径以本仓库根为起点。应用发布、维护 Job、监控与备份分开授权。`base` 是供组合使用的资源，应用镜像带 `release-required` 占位符。生产只使用审核过的不可变发布记录。

## 离线验证

开发机安装 Python 3.10+、PyYAML 6 和包含 Kustomize v5 的 kubectl。发布脚本只用 Python 标准库，实际验签和部署还会调用已登录的 gh、docker buildx 和 kubectl。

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
2. 所有业务 Pod 关闭 SA token，非 root、只读根、丢弃 Linux capabilities。私有仓库的拉取授权在命名空间的 application 和 maintenance ServiceAccount 上配置。每个命名空间预置 `public-tls` 和 Secret。应用使用 `backend-runtime`，DDL、只读验库和对象检查分别使用 `backend-db-initialize`、`backend-db-verify` 和 `backend-object-check`。初始化凭据仅在维护窗口可读。禁止业务账户获得 DDL 权限。预置同名 Secret 的数据键，精确拼写见 [环境样例](../.env.example)。
3. 运行时用 `DATABASE_URL` 指向同一可写 PostgreSQL 主库并校验证书，配独立随机的 `JWT_SECRET`、`SETTINGS_ENCRYPTION_KEY`、`ANTI_ABUSE_HMAC_SECRET`、`ANTI_ABUSE_IP_HASH_SECRET` 和 `REDIS_PASSWORD`、`NATS_TOKEN` 或 NATS 用户名密码、`TYPESENSE_API_KEY`。轮换窗口按 [密钥轮换说明](../docs/key-rotation.md) 保留前一代。默认关闭 Yggdrasil，启用须提供持久签名私钥和正式公网地址。API 的 Typesense 访问至少要能读 alias、集合定义并搜索，Worker 才需要写入。示例共用运行时引用，若供应商支持细分权限，拆为角色专用 Secret 并把各自 resourceVersion 加入发布校验。
4. Job 使用各自的 `DATABASE_URL`，验库仅允许读取定义、元数据和必要业务记录。Job 也经过统一 Config 校验，可在各自 Secret 里禁用 Typesense 和 NATS（含 JetStream），给无关签名字段独立的临时随机值。对象检查必须提供真实配置解密键及轮换期上一把键。`-object-check` 校验现有配置和 multipart 生命周期，未配置或明确禁用可通过。依赖 OSS 的业务还需验证 `health.state=ready` 及私有桶读写、回源和 CORS。
5. 根据真实服务修改 `base/config.yaml`、`base/networkpolicy.yaml`、`base/maintenance.yaml`、Gateway 和 routes。`data` 空间的 postgres、redis、nats、typesense 标签、集群 DNS、`monitoring`、`gateway-system` 和 `10.90.0.0/24` 批准的出口地址均须现场确认。出口示例是目的地址白名单，需配合网关路由与域名策略，禁止直接放开全网。自签 CA 用只读卷或平台信任链。Redis TLS 可加 `REDIS_TLS_CA_FILE`、`REDIS_TLS_CERT_FILE`、`REDIS_TLS_KEY_FILE`。Sentinel 与数据端统一信任及服务名，证书须覆盖，发现地址与通告地址均应可达。Cluster 仅 DB 0，整个数据域同槽，评估单槽容量。切换模式前冻结写入，迁移或等待共享配额及租约过期，版本化更换命名空间，验证撤销与限流后接流。
6. 安装 Prometheus Operator、kube-state-metrics、Metrics Server、自定义指标适配器和 Grafana sidecar，按需要单独部署 `deploy/observability` 到 monitoring。适配器必须提供 Pod 指标 `mcmods_http_in_flight`、`mcmods_worker_active`，确认 kube-state-metrics 提供 `kube_endpoint_address_available` 并告警测试。仅 monitoring 可以抓取 `9090/metrics`。全局统计按 data_domain 取有效单样本，检查 `snapshot_up` 与时间戳。选主需要有会话语义的 PG 连接，一个采集器占用池中一个连接。禁止使用事务池代理承载会话锁。

## 容量和入口

| 模式 | web / api / worker | PostgreSQL 预算 |
|---|---|---|
| single-zone-nm | A 区 3 / 2 / 2，固定 | 10 个运行和退出中的后端实例 × 10 + 4 维护 + 12 其他 = 116，配置上限 120 |
| multi-zone | A 最少 3 / 2 / 2，B 最少 2 / 4 / 2。每区最多 8 / 6 / 4 | 两区 API 和 Worker 峰值按每组 2 × max + 1 计算，共 44 × 10 + 16 = 456，配置上限 460 |

运行连接含主池与 Worker 分配的 8 和活动池 2。PG 可用连接需扣除管理保留量并覆盖其他客户。APP_REPLICA_COUNT 取 API 与 Worker 的最低合计 4 或 10，供 NATS fleet 对比。HPA 高于最低值时另与各区实际副本数比对。调整上限前先做过载、积压恢复和最后一个可用实例测试。滚动禁止主动不可用，最多增加一台，Ready 稳定后再继续。PDB 保护自愿驱逐，强删和缩容能绕过 PDB。节点维护先补容量。后端 75 秒宽限包含 5 秒 preStop、65 秒应用排空及余量。磁盘预算按同时进行的下载、归档展开和中间产物峰值另加余量设置。

入口应清理外部代理头，按连接对端重建 XFF，禁止客户端直接接触 edge。示例中的 `10.81.0.0/24` 仅代表 Gateway 数据面，`10.82.0.0/24` 仅代表可到达 API 的受控代理。不要把全 Pod 网段设为可信。前端 SSR 若转发客户端身份，也必须使用单独可验证的受控来源。edge 清除厂商位置头，仅向 API 传递重建后的地址。静态文件在回滚窗口保留前后两个版本，私有页面禁缓存。公网拒绝探针和指标，SSE 关闭缓冲、缓存与压缩，入口超时需覆盖 30 分钟长流。默认体积 12 MiB，大文件使用 OSS 直传。Gateway 和上游 CDN 同时关闭非幂等重试。edge 连接失败返回 503 和 5 秒退避，保留下游应用的原始错误。edge 自身无可用端点时，需在外层配置同样的 503、Retry-After 和 no-store 响应并实测。维护端口 8082 返回 503 和 30 秒退避。

## 发布和回退

`pins.json` 由两仓流水线记录拼成，字段为 `generation`（整数 176）、`commit`、`webCommit`（40 位小写提交 SHA）、`api`、`web`（形如 `ghcr.io/mcmods-cn/mcmods-cn-backend@sha256:<64位小写十六进制>` 和对应 frontend）。将审核过的文件、两平台索引、SBOM、漏洞扫描和证明存入受控发布档案。后端的 [GitHub 制品证明](https://cli.github.com/manual/gh_attestation_verify) 校验来源仓库、工作流和提交，两个仓库的 [buildx 镜像检查](https://docs.docker.com/reference/cli/docker/buildx/imagetools/inspect/) 都核对架构及 revision 标签。前端签名和构建期公网变量由前端流水线复核。

```sh
python3 -B deploy/release/verify-images.py pins.json --registry
python3 -B deploy/release/check-schema.py pins.json --context "$CTX" --environment multi-zone
python3 -B deploy/release/rollout.py pins.json --context "$CTX" --environment multi-zone
python3 -B deploy/release/rollback.py previous.json --context "$CTX" --environment multi-zone
```

默认只预演。写操作显式加 `--execute`。部署控制身份应限定在批准命名空间和资源类型。使用 `mcmods-a/mcmods-release-lock` 串行化。失败保留锁，复核所有 Job UID、数据与入口状态后，授权人员才可释放对应锁。禁止对未知结果直接重跑迁移。

- 首次安装先建命名空间和密钥，以 `mcmods-release` field manager 应用渲染结果中的配置、SA、网络策略。已有站点先执行 `traffic.py maintenance --context "$CTX" --environment multi-zone --execute`。停止 HPA、所有 API、Worker、定时写入器与外部写入者，撤销数据面写权，等待在途事务结束。空库同样记录初始状态，入口可不存在。
- 冻结证据 JSON 必须包含 `context`、`zones`（按顺序列出 mcmods-a、mcmods-b）、`target`（目标 API digest 引用）、`writeAccessRevoked=true` 和非空的 `postgresBackup`、`walPosition`、`objectVersions`、`streamBackup`、`keyVersion`、`restoreDrill`、`approval`。它是外部审计记录的引用，脚本无法替代真实写权撤销和还原演练。将 `--initialize --freeze-evidence freeze.json --execute` 加到 check-schema，仅在一个区执行一次 `db-initialize` 后运行 `-verify`。不自动引导管理员。
- 验库通过后恢复应用账号必要权限。普通发布和同代回退均只验库，不执行 DDL。依次进行每区服务端 dry-run、配置和 Service、验库与对象检查、Worker、API、web、edge、路由确认。核对可用副本、端点、SSE、每个 API 的搜索就绪、全区 NATS 修订和业务冒烟。窗口内不能混跑不兼容消费者。回退用前一次相同代际且业务兼容的制品对和对应清单、密钥版本。跨代失败保持维护，恢复匹配的数据、对象、流和密钥后重新验库。
- 禁止自动跨区。只有两个区共用同一数据域且写权已被外部控制系统隔离时，才可执行 `traffic.py failover --environment multi-zone --context "$CTX" --evidence switch.json --execute`。证据包括 `context`、`direction`（failover 或 failback）、`issuedAt`（最近 300 秒内的 Unix 秒）、`domain`、`approval`、`fenceReceipt`、`capacityReport`、`latencyReport`、`restorePoint`，以及均为 true 的 `sharedDataDomain`、`singleWriterVerified`、`capacityPassed`、`latencyPassed`、`reconciliationPassed`。仅修改授权和 A 区 HTTPRoute。整个 A 区网关故障时，另由外部 DNS/LB 切走。回切用新的 failback 证据。切流期间暂停普通发布，后者会恢复默认同区路由。

## 备份、还原与对账

`deploy/backup` 只在一个授权区执行。准备加密的 `backup-vault` PVC、异地不可变副本、独立密钥托管、保留期与告警。禁止仅在 Pod 卷上保留备份。CronJob 各自读取 `mcmods-backup-postgres`（libpq 环境变量）、`mcmods-backup-queue`（NATS_URL、授权及 NATS_STREAM）、`mcmods-backup-objects`（兼容 S3 的专用只读源、写入目标账号及 SOURCE_BUCKET、BACKUP_BUCKET）。引入第三方工具镜像前在本地镜像策略中锁定审核过的多架构 digest。若实际 OSS 无兼容 S3 接口，按同一清单和校验约束使用供应商原生快照与跨域复制。

1. 逻辑备份用于可移植还原。自管 PostgreSQL 的物理备份默认暂停，获得独立复制凭据 `mcmods-backup-basebackup`、验证磁盘、表空间及连续 WAL 归档后再启用。托管库使用供应商 PITR。在隔离网络还原最近有效物理基线，设置归档恢复命令和目标时间或 LSN，核对时间线、定义指纹与目标事务。逻辑备份结束时记录的 LSN 只作参考。
2. 对象任务检查源和目标版本控制、记录版本和未完成上传列表、复制当前对象。启用供应商历史版本和删除标记复制，保存源到备份版本的映射。`sync` 不会重建全部历史版本。用提交的 stored SHA-256 复核字节，禁止用 multipart ETag 替代。流按主流及 _DLQ 分开保存，包含消费者，冻结时复核消息数和顺序位置。
3. `restore-check.yaml` 独立按需执行，不随 CronJob 启动。`mcmods-restore-check` 必须指向空的 `postgres-restore.data.svc/restore_check_*` 库，`mcmods-restore-queue` 必须使用隔离的 `nats-restore.data.svc`，各自指定 `RESTORE_STAMP`。`mcmods-restore-objects` 要求源桶、备份桶、OBJECT_KEY、OBJECT_VERSION、BACKUP_VERSION、EXPECTED_SHA256 和只读授权。真实演练要按清单遍历，示例对象 Job 验单个样本。恢复后运行同版本 `db-initialize -verify`，按 processed_events 和业务回执清查 Outbox，未知邮件留待人工确认，重新构建索引和派生缓存。
4. 记录冻结 UTC 时刻、提交位置、可还原的最后一个已确认事务、恢复完成和业务通过时刻。按故障点与最后可恢复提交之差记录 RPO，按事故开始到业务验收之差记录 RTO，分别与批准值比较。未核清库存、密钥、账本与唯一写权之前保持维护。
