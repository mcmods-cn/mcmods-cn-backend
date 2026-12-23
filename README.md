# MCMods-cn 后端

本站的 HTTP API、审核和后台任务使用 Go 与 PostgreSQL。玩家在游戏里生成资料包，编辑者在前端选定项目与资料版本，后端核验原包、保存修订并控制发布。涉及游戏对象的生产规则在 [exporter](https://github.com/mcmods-cn/mcmods_exporter)，页面与浏览器传输在 [frontend](https://github.com/mcmods-cn/mcmods-cn-frontend)。

上线和回滚前，核对验收绑定的三仓提交、下述数据库基线、发行产物及目标环境待验项。[当前版本与验收](docs/governance.md#当前版本与验收) · [系统与权限地图](docs/system-map.md) · [安全复核](docs/security-review-2026-11.md)

## 本地启动

使用 [go.mod](go.mod) 声明的 Go 1.26.12 工具链。CI 采用 PostgreSQL 18.6。开发者可以用仓库脚本启动独立的 PostgreSQL、Redis 和带 JetStream 的 NATS。首次运行需要 Python 3.9+、本机 Docker daemon 以及下载固定镜像的权限。

```sh
go version
python3 -B tools/testing/isolated_environment.py --go "$(command -v go)" up
. .audit-test-environment/activate.sh
APP_ADDR=127.0.0.1:8081 FRONTEND_ORIGIN=http://127.0.0.1:3001 go run .
```

访问 `http://127.0.0.1:8081/ready` 检查依赖，读取 `/api/v1/site/config` 验证一次数据库请求。前端开发服务应使用上面配置的 origin。签名、邮件、OSS、OAuth、AI、外部项目源和 Typesense 分别配置，基础浏览与登录可在隔离栈内验证。首次空库的合成管理员密码在工具创建的私有环境文件中。[隔离环境与清理](docs/testing-isolated-environment.md)

在自管环境下从 [.env.example](.env.example) 配置数据库、JWT 签名、设置加密密钥与前端 origin。密钥在服务端注入，浏览器只读取前端的公开构建变量。启用反向代理时配置可信网段。多副本需要共享限流与 Redis 故障策略，管理员通过权限受控的设置接口管理供应商凭据。[认证撤销](docs/session-revocation.md) · [共享限流](docs/redis-rate-limiting.md) · [OAuth](docs/oauth-settings.md)

使用 Docker 的 BuildKit 构建器运行 `docker build -t mcmods-backend .`。需要组织代理 CA 的环境可在构建命令中加入 `--secret id=proxy_ca,src=/path/to/approved-ca.pem`，仅在下载 Go 模块时将该证书追加到系统信任链。

## 多副本启动和排空

默认 `APP_ROLE=all` 在同一进程启动 API 与 Worker。拆分后将业务流量只发到 `api`，为 `worker` 单独配置管理端口的探针。两种角色都在 `APP_ADDR` 上提供 `/live` 与 `/ready`。API 维护 SSE 广播、未读校对与只读搜索检查，Worker 负责派发、消费、索引写入和定时维护。只启动 API 会让数据库发件箱持续积压。

同一写入域设置 `APP_SHARED_MODE=true`，按可能同时存在的 API 数填写 `APP_REPLICA_COUNT`，包含跨区和滚动重叠。拆分角色或多副本会自动启用共享校验。所有实例使用同一套 [Secret 与轮换步骤](docs/key-rotation.md) 和 [Redis 配置](docs/redis-rate-limiting.md)。在独立 Job 完成数据库安装后，服务设 `DB_SCHEMA_MODE=verify`。

将 `DB_PEAK_INSTANCES` 设为所有区域的 API 和 Worker 峰值进程总数，计入滚动增量和仍在排空的实例。按最大单实例池配置核算，前台与后台共用 `DB_MAX_CONNS` 上限，`DB_WORKER_MAX_CONNS` 从中划出。下式须同时满足 `DB_CONNECTION_BUDGET`（如设置）与数据库扣除保留槽后的可用连接数。维护 Job 并行时将额外作业计入 `DB_OTHER_CONNS`。

```text
DB_PEAK_INSTANCES × (DB_MAX_CONNS + ACTIVITY_DB_MAX_CONNS)
  + DB_MAINTENANCE_MAX_CONNS + DB_OTHER_CONNS
```

强制依赖失败或样本超过 8 秒时，`/ready` 返回 503。恢复需要连续两次成功。存活探针只检查进程。收到 SIGINT 或 SIGTERM 后立即停止领取、关闭 SSE，HTTP 最多排空 20 秒，整个进程共享 65 秒截止时间。部署时另为 preStop、信号传递与进程退出留出时间。

## 修改入口

| 任务 | 从这里开始 |
| --- | --- |
| 新增页面所需的 API | 在 `internal/httpapi/server.go` 找邻近路由和鉴权入口，依业务 ID 在事务内校验对象范围，复用对应领域的 DTO、持久化函数、响应格式与前端 `app/_lib` 客户端。 |
| 增加一种目录资料或导入数据 | 对照 exporter 的 schema、真实包与 `catalog_import_*` 领域。将源观察与可编辑的站内定义分开，在相应业务层处理来源、版本、审核和派生呈现。[资料链与权限地图](docs/system-map.md) |
| 增加后台任务 | 查 `internal/queue/events.go`、`internal/queue/nats.go`、`internal/config` 与 `internal/app/runtime.go`，随业务事务写入 `queue.EnqueueTx`，在消费端校验当前权限、状态和幂等键。先复用已有任务、恢复入口和指标。[事件与发件箱](OUTBOX_JETSTREAM_DESIGN.md) · [恢复](docs/queue-recovery.md) |
| 修改公开目录或缓存 | 在发布事务中更新 `catalog_dataset_state`，读取使用 `internal/catalogvisibility` 及 `writeCachedCatalog`。认证和用户私有数据走独立路径。[公开目录](docs/public-catalog-source-policy.md) · [缓存键](CACHE_KEYS_AND_INVALIDATION.md) |
| 修改文件处理 | `internal/httpapi/oss_upload_byte_binding*.go` 处理拥有者、真实字节与完成语义。`oss_deletion_outbox.go` 负责登记删除和重试。导入原件、站内衍生媒体与公开文件有各自的读取条件。[存储布局与字节绑定](docs/oss-object-layout.md) |
| 增加数据库实体 | 在 `internal/database/schema.go` 登记领域定义。测试用同一个 `database.Initialize` 安装空库，涉及约束和事务的行为在真实 PostgreSQL 验证。 |

## 验证

从已经激活的专用测试环境分别运行基础门和数据库门。基础门也使用该环境的 PostgreSQL，部分 HTTP 测试会创建独立子库。每个 opt-in 测试的 SKIP 含义见隔离环境说明。

```sh
env -u MCMODS_TEST_DATABASE_URL MCMODS_RUN_DB_INTEGRATION=0 MCMODS_RUN_ACTIVITY_LOAD=0 go test -mod=readonly ./... -count=1
go vet -mod=readonly ./...
go build -mod=readonly ./...
go run ./tools/testing/db_suite
go test -race -p 1 ./internal/queue ./internal/querycache -count=1
```

账号与收藏链使用前端 `test:live`。配套驱动可以在新隔离范围内启动、校验并回收数据库与进程，清理前重验创建时记录的数据库 OID、所有者和随机标记。游戏包验证应保留导出原件、生产提交和 SHA-256。[账号和服务验证](docs/testing-isolated-environment.md#实际服务检查与测试) · [游戏包联调](docs/testing-isolated-environment.md#真实游戏包经浏览器和-jetstream-的验证) · [当前门禁结果](docs/governance.md#当前版本与验收)

## 数据库安装、发布和恢复

在已确认用途的 PostgreSQL 18.6 空库配置服务端环境。当前基线为 generation 180 (upgrade from 172, 173, 174, 175, 176, 177, 178, 179)。[第 177 代历史操作说明](docs/database-177.md)。从同一提交构建维护程序 `go build -o db-initialize ./cmd/db-initialize`。生产环境在单独的 Job 中使用具备 DDL 权限的账号执行 `./db-initialize -timeout 30m`，完成后再启动 API 与 Worker。命令独立检查数据库配置，默认时限为 2 分钟。首次安装 DDL、必需权限和禁用密码登录的系统身份共用一个事务。对同一代库重复执行会复核结构，保留账号、授权与业务数据。

服务设置 `DB_SCHEMA_MODE=verify` 时，启动过程在只读事务内检查 `public.schema_metadata` 唯一行、代际、DDL 定义指纹和实时目录指纹。空库或任一项不符时拒绝接流。单机开发默认 `auto`，允许在空库安装。两种启动模式都不会升级旧库。独立命令不继承服务启动模式，传 `-verify` 可仅做上述只读校验，此时禁止同时使用 `-bootstrap-admin`。活动清理、日志保留和搜索重建等任务需要 PostgreSQL 直连或能保持同一后端会话的连接代理。

从支持的来源代际升级前，暂停扩缩容，排空所有区域的 API、Worker、定时任务、管理工具等写入方，收回旧进程的写权限，再冻结恢复点并备份。迁移锁仅协调使用该锁的操作。确认原版 DDL 和目录指纹匹配后，`db-initialize` 持有维护锁执行升级。早期来源需分批准备 Outbox，最终切换在事务内完成。中断后保持停写，核对原事务是否终止及是否已提交，再决定重试或恢复。其他旧版本的库用对应应用版本读取，只有已核实归属的开发库才可重建。[隔离环境重建](docs/testing-isolated-environment.md#重建任务自有环境)

外部更新日志和镜像下载分别以所属项目及供应商身份定键。项目换来源后仍保留自己的已发布内容和人工修订。

在 PostgreSQL 集成 CI 中，服务容器使用同版本的 `pg_dump --format=custom` 与 `pg_restore --single-transaction --exit-on-error`，向独立空库恢复完整结构和数据，再比较系统身份公开 ID 并运行同一份 `db-initialize`。转储使用 `--no-owner --no-privileges`，部署时单独恢复环境角色、授权和对象存储文件。[恢复门禁](.github/workflows/ci.yml)

计算目录指纹时，安装事务使用 PostgreSQL 默认的间隔表示（`IntervalStyle=postgres`）和标识符引用方式（`quote_all_identifiers=off`）。评分记录保存其实际计入的分数及趋势权重。发布状态、账号或开发者资格变化时，项目、类别和评分维度通过同一写入规则校正。爬虫每日配额以首次写入草稿的时间统计。旧代际须用配套程序和数据库快照恢复；在已核实归属的空库安装当前代际。

```sh
go run ./cmd/db-initialize
go run ./cmd/db-initialize -verify
# 通过私密环境注入 SEED_ADMIN_PASSWORD，可选设置 SEED_ADMIN_EMAIL，再运行一次。
go run ./cmd/db-initialize --bootstrap-admin
```

先执行 `db-initialize` 安装或升级，再使用 `--bootstrap-admin`。该选项只在已核验的当前代库上创建首位管理员，且只能成功一次。部署配置在操作结束后撤掉初始密码。重启保留管理员变更过的权限、账号状态和站点设置。[功能与验证台账](docs/governance.md#当前版本与验收) · [数据库函数恢复](docs/database-function-repair.md)

将与源码配对的 PostgreSQL 备份恢复到隔离空库，先核对同一快照的行数和业务摘要，以目标库的 `DATABASE_URL` 运行同版本 `go run ./cmd/db-initialize` 重建恢复库事务标记，再用 `go run ./cmd/db-initialize -verify` 复核版本和结构指纹。备份和恢复的参数使用 `pg_dump --format=custom --no-owner --no-privileges` 和 `pg_restore --single-transaction --exit-on-error --no-owner --no-privileges`。恢复后核对样本业务记录，并校对独立托管的数据库授权、对象版本、密钥版本和队列进度，再接入应用。回退时保留与对应源码版本配套的镜像和快照。[实库恢复验收](docs/governance.md#当前版本与验收) · [对象生命周期](docs/oss-object-layout.md)

准备数据库及已启用的依赖，再启动同时承载 API 和后台 Worker 的后端进程。`/live` 判断进程，`/ready` 返回依赖状态与初始化失败原因。启用 JetStream 时另核对实际 durable 的就绪、积压和消费进度。前端按目标公开域名与代理路径构建，API 信任的代理网段要与实际部署一致。[队列运维](docs/queue-recovery.md) · [前端部署配置](https://github.com/mcmods-cn/mcmods-cn-frontend#readme)

GitHub `main` 上的构建结果可从 [Actions](https://github.com/mcmods-cn/mcmods-cn-backend/actions) 查看。容器发布入口为 `v*` 标签或手动工作流。过去的压测、审计与整改可从[历史索引](docs/history/README.md)追溯。[发布容器工作流](.github/workflows/release-container.yml)
