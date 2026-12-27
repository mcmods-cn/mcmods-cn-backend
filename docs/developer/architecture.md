# 系统架构与数据流

[开发者导航](README.md) · [本地开发](local-development.md) · [系统与权限地图](design-notes/system-map.md)

后端用同一份 Go 程序承载 HTTP API 和 Worker。API 验证身份、处理读写并向在线用户推送变化。Worker 处理导入、通知、索引和周期性维护。两端共享 PostgreSQL 中的业务记录、审批状态与待派发任务。

```mermaid
flowchart TD
    Web["社区前端"] --> API["HTTP API"]
    API -->|"查询与提交"| DB["PostgreSQL"]
    API -->|"缓存与限流"| Cache["Redis"]
    API -->|"检索"| Search["Typesense（可选）"]
    DB -->|"读取已提交的发件箱"| Dispatch["Worker 派发器"]
    Dispatch --> Bus["NATS JetStream"]
    Bus --> Jobs["Worker 消费任务"]
    Jobs -->|"校验并写回结果"| DB
    Jobs -->|"更新索引"| Search
    Jobs --> Files["对象存储与外部服务"]
    API -->|"授权与文件确认"| Files
    API -->|"实时通知"| Web
```

## 从一次投稿跟到发布

1. **建稿**。前端可以手工填写，也可以请求后台读取外部项目。导入任务把结果交还编辑器，提交人仍要通过项目权限检查。游戏资料包另走原包校验、资料版本绑定与导入修订流程。[项目元数据](design-notes/project-metadata-imports.md) · [资料导入范围](design-notes/game-import-review-scope.md)
2. **提交**。路由解析公开标识并定位真实对象，处理器在写事务中复核操作者和所属项目、锁定基线、写修订与审核请求。待审预览读取该次修订。公开查询只读取满足发布和可见条件的数据。[标识约定](design-notes/dual-id-architecture.md) · [审核预览](design-notes/project-reviews.md)
3. **发布**。审核入口再次检查当前权限、状态与归属。通过后更新公开数据，涉及目录变更时推进 `catalog_dataset_state` 的版本。退回时保留审核决定，已有公开内容继续按原发布状态展示。[公开目录规则](design-notes/public-catalog-source-policy.md)
4. **派发与恢复**。需异步处理的事件通过 `queue.EnqueueTx` 随业务事务写入 `nats_outbox`。派发器向 JetStream 发布并记录确认。确认后崩溃可能造成重投，消费者应核实当前状态并按事件或任务身份去重。通知以持久化记录为准，SSE 负责及时提示。[投递语义](design-notes/OUTBOX_JETSTREAM_DESIGN.md) · [队列恢复](design-notes/queue-recovery.md)

## 改动从哪里开始

| 目录或文件 | 主要职责与检查点 |
| --- | --- |
| [main.go](../../main.go) · [internal/app](../../internal/app/runtime.go) · [lifecycle](../../internal/lifecycle/) | 读取配置、组装依赖、按角色启动服务和排空任务。依赖恢复前检查就绪状态。 |
| [httpapi](../../internal/httpapi/server.go) · [security](../../internal/security/) · [antiabuse](../../internal/antiabuse/) | 路由、会话与请求校验。写入时按实际目标复核权限和撤销状态。 |
| [database](../../internal/database/schema.go) · [cmd/db-initialize](../../cmd/db-initialize/) | 领域表、约束、安装与代际校验。变更结构时同时检查升级入口、结构指纹和恢复测试。 |
| [catalogvisibility](../../internal/catalogvisibility/) · [querycache](../../internal/querycache/) · [searchindex](../../internal/searchindex/) | 在公开范围内查询，缓存键区分语言、筛选和数据版本。搜索索引可从数据库重建，私有结果不进入公共缓存。 |
| [queue](../../internal/queue/events.go) · [activity](../../internal/activity/) · [progression](../../internal/progression/) | 定义事件、记录用户活动、结算成长任务。新增事件要覆盖重投、超时和中断恢复。 |
| [serverprobe](../../internal/serverprobe/) · [mailer](../../internal/mailer/) · [文件上传](../../internal/httpapi/oss_handlers.go) | 服务器探测、邮件和文件处理。上传完成要核对归属与实际字节，删除有独立的重试记录。 |
| [tools](../../tools/) · [scripts](../../scripts/) · [deploy](../../deploy/README.md) | 隔离环境、负载驱动、审计工具、部署清单和恢复手册。 |

## 进程与数据边界

- 默认 `APP_ROLE=all` 在单进程内运行两种角色。拆分后业务请求只分配给 `api`，`worker` 仍提供探针。若只运行 API，发件箱会积压。共享模式的 Redis 和连接预算见[部署设置](configuration-and-deployment.md)。
- [前端](https://github.com/mcmods-cn/mcmods-cn-frontend)负责表单、浏览器传输和呈现。[导出工具](https://github.com/mcmods-cn/mcmods_exporter)定义游戏对象的采集方式。后端核验原件、来源与投影范围，区分原始观察、编辑结果与公开衍生物。跨仓变更应记录三个提交、样本摘要和实际验证范围。
- 诊断发布后内容未更新时，依次核对修订状态、公开过滤、目录版本、发件箱、消费进度与搜索投影。可从[缓存失效](design-notes/CACHE_KEYS_AND_INVALIDATION.md)、[搜索重建](design-notes/typesense-search.md)和[测试门禁](testing-and-ci.md)继续排查。
