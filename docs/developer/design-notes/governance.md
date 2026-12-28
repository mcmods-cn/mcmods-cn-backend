# 三仓维护与验收台账

当前构建和依赖安全门使用 Go 1.26.12，模块语言版本保持 1.26.0。下文历史验收记录保留实测工具链版本。

本页记录各轮变更的依据、复跑方式和待验事项。[系统地图](system-map.md)用于查业务和权限入口。[历史材料](../archive/history/README.md)保留既有证据。

## 当前版本与验收

数据库要求 PostgreSQL 18.6 和 generation 184 (upgrade from 172, 173, 174, 175, 176, 177, 178, 179, 180, 181, 182, 183)。当前代际和可升级来源由数据库包生成。每个候选版本都需另附本次提交、镜像摘要、迁移与恢复证据，不能沿用历史通过数。[安装与恢复](../configuration-and-deployment.md#数据库安装发布和恢复) · [发布和回退](../../../deploy/README.md#发布和回退)

- 本地门核对新装、只读校验、上一代升级、逻辑恢复和数据库测试的实际终态。
- 目标环境待验包括双架构制品证明、两区准入与 CNI、网关验证入口、外部写隔离、供应商副本和恢复时限。

```sh
python3 -B deploy/release/baseline.py
go run ./cmd/db-initialize -verify
go test -count=1 -v ./internal/database -run '^TestGeneration179CatalogAndServerUpgradeIntegration$'
```

按[隔离配置](testing-isolated-environment.md)启用数据库门，检查上一代用例为 PASS。以下各轮数字只覆盖对应的日期、源码和运行条件。

## 2026-11-30 历史验收记录

11 月 30 日复查使用后端 `7aebdf9a8814b2a7cd8923b0ee89bc89aebe1f45`、前端 `3be5ae9c5e994f99b3ed7bd6a67c299ff22779c0` 与 exporter `5d1e387155eb6a3dd4b3bd0e08c82ba053d363f2`。运行记录和导出包按各自产出提交标注。[前端状态与截图](https://github.com/mcmods-cn/mcmods-cn-frontend/blob/3be5ae9/docs/frontend-state-recovery.md) · [导出契约与复验步骤](https://github.com/mcmods-cn/mcmods_exporter/blob/5d1e387/docs/contract-validation.md)

| 门禁 | 实际结果与范围 |
| --- | --- |
| PostgreSQL 全量 | Go 1.26.11、PostgreSQL 18.6、generation 172。100 批发现并执行 2,466 个顶层用例，2,425 通过、41 条件跳过、零失败，runner 退出 0。子用例 2,250 通过、1 条件跳过。专项验证按原用例名补齐 39 个顶层跳过和 1 个子用例跳过，原始跳过仍保留。重新初始化与备份恢复使用同一安装入口。[后端综合门](https://github.com/mcmods-cn/mcmods-cn-backend/actions/runs/45414396484) |
| Redis、JetStream 与搜索 | 同一后端质量、并行 race、容器及真实服务专项通过。三个同机 JetStream 节点各保留独立数据，重复三次验证 leader 停机、订阅重连、原消息字节恢复和后续交付。目标跨主机网络仍需验收。[真实服务专项](https://github.com/mcmods-cn/mcmods-cn-backend/actions/runs/45414396419) |
| 投稿与评论 | 简单项目和整合包收到 428 后可打开验证窗，取消后保留表单和基准修订。失效证明退出旧窗口，重新打开可加载验证脚本。迟到的评论回执只清理对应草稿，重新挂载的附件编辑器可以继续提交。真实 Chromium 的验证服务响应由夹具提供。[浏览器门](https://github.com/mcmods-cn/mcmods-cn-frontend/actions/runs/46460976435) · [截图与复跑](https://github.com/mcmods-cn/mcmods-cn-frontend/blob/3be5ae9/docs/ui/README.md) |
| 发行运行 | 后端 `7aebdf9` 和前端 `7c0f461` 的 OCI 在隔离 Linux 上以配置 UID 65532 和 1001、零有效 capabilities 运行。真实 PostgreSQL、Redis、NATS、TLS 1.3、登录退出、一次通知交付及 6 项 Chromium 冒烟均通过。前端后继提交只更新浏览器夹具和说明。[前端镜像构建](https://github.com/mcmods-cn/mcmods-cn-frontend/actions/runs/46458180656) |
| 导出与包生命周期 | 失败的 PNG 与 OBJ 不会替换完整文件，遗留私有暂存文件会阻止发布 ZIP。真实 Fabric 开发包经浏览器分片续传，完成请求只计一次配额，独立审核前匿名不可读，审核后公开配方、模型和 PNG 与原包相符。另一份已发布的小包在签名到期后删除了一次原件，公开派生文件仍可读。注册表分步写出后，实游戏对照的 13 份注册表和 6,322 项资源内容一致。[导出契约](https://github.com/mcmods-cn/mcmods_exporter/blob/5d1e387/docs/contract-validation.md) · [双加载器构建](https://github.com/mcmods-cn/mcmods_exporter/actions/runs/46460574656) |

后端依赖扫描未发现应用可达的受影响符号。5 项记录属于已引入模块，未匹配实际导入的软件包。[扫描日志](https://github.com/mcmods-cn/mcmods-cn-backend/actions/runs/46457818475)

本次发行归档使用工作流制品 `15399475600`。Fabric 和 Forge 均在独立的 Minecraft 1.20.1 标准实例中被对应加载器识别。[JAR 下载与校验](https://github.com/mcmods-cn/mcmods_exporter/actions/runs/46460574656/artifacts/15399475600)

| 加载器 | remapped JAR 的 SHA-256 |
| --- | --- |
| Fabric | `1712e74555d8ed82a4ea702135fcb43dbab3caea1d707427f4ee955bbf96323a` |
| Forge | `a7b8df031c43497a475e698887dd23a6a1b5da924908e30a6832ae35f860b70e` |

分步注册表写出的同输入对照使用 JDK 17、一个游戏 CPU 和 Mesa 软件渲染。写入单步最大值由 925.178 ms 降至 10.521 ms，注册表全部步骤耗时由 8,461 ms 升至 9,752 ms。两轮的活跃 tick P95 分别为 54.920 ms 与 56.107 ms，完整帧 P95 分别为 112.937 ms 与 80.239 ms。两轮最长的活跃 tick 都发生在注册表阶段，进程日志同时记录了约 1.89 s 和 1.57 s 的完整 GC 暂停。旧钩子未给每帧记录绝对时间，主机 CPU 和 I/O 计数也包含其他进程。该对照仅适用于实际使用的单核软件环境。[性能复验方法](https://github.com/mcmods-cn/mcmods_exporter/blob/5d1e387/docs/contract-validation.md#measuring-export-work-per-tick)

剩下的两项 PostgreSQL 条件用例需要真实人机验证回执。在有效 Minecraft 会话中使用正式 remapped Fabric 和 Forge JAR 入世界并导出，再将同一未修改 ZIP 上传，完成独立审核和匿名核对。目标云服务、跨主机故障恢复和实体 GPU 的验收依赖目标环境。保留各次运行的原始失败与跳过，按[隔离验证说明](testing-isolated-environment.md)复跑对应用例。

头像限流专项中，同一创作者遵守 `Retry-After` 等待 3,292 秒，原草稿再次提交得到 201。随后独立审核夹具持有的旧会话已到期，第四份审核返回 401，原专项整体仍失败。保留已通过的限流恢复证据，复跑时为同一独立审核者重新登录。[同账号限流原始运行](https://github.com/mcmods-cn/mcmods-cn-backend/actions/runs/46450526917)

### 11 月 24 日复查记录

2026-11-24 的复查起点为后端 `650a423d`、前端 `f7e2beed`、exporter `91b0fafe`。完整性检查按各仓实际 Git 树和内容哈希运行。新一轮逐行阅读、以前同哈希的记录、二进制与格式核验分别统计。发布时需配对实际验过的源码与产物。

| 本次复查的业务链 | 复跑入口和验收范围 |
| --- | --- |
| 对象存储和项目媒体 | `TestPublicMediaReadFailureIsReported` 验证存储读取出错时的 HTTP 状态。`TestStoredOSSImagesDoNotSignUnboundPrivateFilesIntegration` 在真实 PostgreSQL 上核对权限及查询次数。32 名作者、64 名成员的同一页从 64 次查询减至 1 次。`TestAuditCMP003OSSUploadTicketCommitsReservationBlueprintSessionAndActivityHTTPIntegration` 包含协议替身中止超时后的持久化补偿和重试。 |
| 资料导入与展示 | Fabric 开发客户端输出的 ZIP 的 SHA-256 为 `b0ade4147adc0f0b25632c6cd99464b31851ca57c29c621bb9e31657b34043b6`。同一份 ZIP 由 Chromium 续传，单节点 JetStream 投递，真实 PostgreSQL 存储，独立审核后匿名读取 5,830 项目录。此次 HTTP 联调使用受控对象存储。正式加载器入世界产包另行验收。 |
| 当时数据库 | 安装入口 `cmd/db-initialize` 使用 generation 172。项目成员资格会影响评分、收藏、评论和浏览的统计。开发库版本不符时按[任务自有环境重建流程](testing-isolated-environment.md#重建任务自有环境)办理。已有 171 备份须用与其配对的应用读取。新代际首次安装、并发及最终综合测试各自绑定其运行版本。 |

### 复查中已验证的边界

| 操作 | 已取得的证据与复跑入口 |
| --- | --- |
| 创建项目、等待审核 | 创建 Mod、整合包和简单项目时，发布事务在准备图标和等待 slug 锁后重新读取审核策略。普通用户提交后仍受项目范围权限约束。真实 PostgreSQL 在持锁期间切换设置，旧实现返回过期的审核状态。创建回执现在在同一事务中读取，提交成功后无需重新查询数据库。 |
| 收藏夹导出完成或失败 | 终态、产物引用和通知在同一事务完成。测试在准备通知时等待数据库行锁，恢复后检查此尝试仍持有有效租约。归属已变或租约自然截止时，该尝试回滚。见 `TestFavoriteExportLeaseDuringNotificationIntegration`。 |
| 资料模板更改类型 | 已部署根目录的子类型标识须保留。检查和写入同一事务持有目录表锁，其他资料页仍可修改资源与详情。删除整个模板时会检查所有直接引用。见 `TestTemplateSchemaGuardDistinguishesDisableDeleteAndReferencesIntegration`。 |
| 运行时间与分配 | Forge/NeoForge 的稳定构建版本选择保留原比较规则，改为一次扫描。相同 Go 1.26.11、单线程、2,048 个合成版本各测六次，中位耗时从 6.44 ms 降至 0.553 ms，每次分配从 4,406,376 字节降至 393,024 字节。复跑 `go test ./internal/httpapi -run '^$' -bench '^BenchmarkSelectLoaderArtifactVersion$' -benchmem -count=6`。 |
| 目录布局深分页 | PostgreSQL 18.6，同一回滚事务、十万行和两个栏目。先对每个范围取主键页，再统一截取 501 项并补详情。五次交替执行、剔除首对后，中间页的 SQL 执行中位数从 1,538 ms 降至 19 ms，500 个结果的内容与顺序一致。稀有词从 18 ms 升至 29 ms，无结果从 4 ms 升至 9 ms。完整 HTTP 门另跑 `TestModContentSectionCursorSearchAndGraphIntegration`。 |
| 蓝图归一化和封面 | 相同十万个非空气方块，Go 单线程六轮测量，每次额外分配从 4,800,512 字节降至 0。解码拒绝方块索引数量与声明体积不符的 Sponge 数据。封面回归解码实际 PNG 检查细长结构两端的方块颜色。[蓝图生命周期](blueprint-and-comment-lifecycle.md) |
| 备份恢复 | PostgreSQL 18.6 在恢复时会重新解析触发器的 `WHEN`。曾有一处等价的行比较在恢复后生成不同的定义文本，导致同一安装程序拒绝启动。改用逐字段、NULL 安全比较后，在两个独立库比对了最终结构的 10,162 条定义，合成项目的公开 ID 一致。该次结构取自 `b7ce2abd`，定义 SHA-256 为 `9f860add623943cee7ee7376b8acadaa4de49ef38050b723fd6f29311679bafc`。CI 的 `postgres-integration` 使用同一安装程序复查还原库。[持续验收入口](../../../.github/workflows/ci.yml) |
| 日志保留 | 分类选择继承时将 `categoryDays` 中的该项保存为 0，实际保留期来自 `defaultDays`。站点策略 365 天的集成回归覆盖保留 180 天日志、清理 400 天日志。复跑 `TestSavedLogCategoryCanInheritTheSiteRetentionIntegration`。 |
| 皮肤对象收据 | 网页和启动器共用的纹理写入会保留本次生成的对象键。即使对象存储已写入但客户端未收到成功回执，事务回滚后也可回收遗留字节。真实 PostgreSQL 与受控对象服务验证了保留待删记录、删除旧对象、重试使用新键。[文件约定](oss-object-layout.md) |

玩家档案与皮肤操作在取得账户和目标行锁后，按当前会话、额度和对象归属决定是否写入。普通用户第二个档案等待期间调高额度，提交后可正常创建，且仅保留一个默认档案。管理员在 PNG 处理期间改为要求审核，新皮肤随即进入待审核。回归入口为 `TestPlayerProfileCreationUsesNewQuotaAfterAccountLock` 和 `TestSkinCreationUsesReviewPolicyInForceAfterFileProcessing`。

资料字段可保存最多 2,048 条引用。审核发布后，事务会逐条登记尚未解析的引用。只修改目录布局的显示方式时保留目录外的父进度。JEI categories v7 的候选保留未知数量及显式 0，v6 维持原有数量规则。[导入契约](import-asset-registry.md)

完整 PostgreSQL 门禁按一次运行的固定提交计数。运行中止、测试断言失败、条件跳过分别保留。合并修复后需重新运行整门，所需服务和隔离步骤见[测试环境](testing-isolated-environment.md)。正式 Fabric 和 Forge 发行包的入世界导出、目标云服务与跨主机恢复仍待验收。

### 发行文件、逐文件记录与复验

exporter 的 `1e00e8b` 在 JDK 17 上完成 JUnit、Fabric/Forge 构建与 Python 契约检查。下载该次 GitHub Actions 的原始产物，核对归档 SHA-256 后，把两个 remapped JAR 分别装入独立标准 Minecraft 1.20.1 实例。Fabric Loader 0.16.14 和 Forge 47.4.21 均识别 0.10.2。实例在游戏会话登录处停止。[发行构建与下载](https://github.com/mcmods-cn/mcmods_exporter/actions/runs/45398625511) · [游戏帧与导出 tick 的原始对照](https://github.com/mcmods-cn/mcmods_exporter/blob/1e00e8b/docs/contract-validation.md#matched-client-traces-from-24-november-2026)

| 加载器 | 该次发行 JAR 的 SHA-256 |
| --- | --- |
| Fabric | `3c5f6e36bb78cc6c727cf62b0da41025b22ad8cdd97ee22b700287fba290dc18` |
| Forge | `df04c2fea15b0021499667c6eefe16e4e1ca32f60628e853b05d36878cbbbcae` |

早先 `e751c8b` 的构建也通过加载识别。两次构建间的 JAR 字节差异限于 Architectury 注入类的随机名称和该类对自身的引用。安装或回退时核对选定工作流的 SHA256SUMS。[早先构建](https://github.com/mcmods-cn/mcmods_exporter/actions/runs/45390514931)

PostgreSQL 18.6 上，131 条待解析 Mod 关系原需 268 次 SQL，已有目标的关系会得到错误回执。现在按锁定的实际关系生成回执，同一输入共 8 次 SQL。清理队列按失败时间和 ID 读取死信；十万条工单、五千条死信的同一热缓存样本，取最近 50 条的通用计划从 1,968 个共享缓存页降至 23 个，返回的 ID 和顺序一致。[对象死信恢复](queue-recovery.md#oss-对象删除)

`2daeee3` 的隔离专项使用 PostgreSQL、Redis、单节点 NATS/JetStream 与 Typesense。广播可用性需要等待本连接的订阅重放得到 broker 确认。该版本的质量、race 与容器门和真实服务专项可分别复跑。完整数据库门由 `go run ./tools/testing/db_suite` 发现并执行全部批次。[真实服务专项](https://github.com/mcmods-cn/mcmods-cn-backend/actions/runs/45396570140) · [Go 依赖检查](https://github.com/mcmods-cn/mcmods-cn-backend/actions/runs/45396570180) · [完整数据库运行](https://github.com/mcmods-cn/mcmods-cn-backend/actions/runs/45396570211)

| 回归路径 | 正常使用和故障恢复的验证 |
| --- | --- |
| 外部项目文件镜像 | 向对象存储发送字节前，先为本次传输的独立键登记延期清理。登记文件成功时在同一事务撤销清理。数据库提交确认丢失时，由持久回执决定保留或回收。原实现的两个并发连接可使已登记记录失去字节；修复后保留字节。运行 `TestUnacknowledgedProjectMirrorRetainsOnlyItsOwnDelayedCleanupIntegration`。 |
| 创作者编辑冲突 | `TestCreatorProfileEditUsesTheRevisionReadByTheEditorIntegration` 验证缺少基准返回 428、基准过期返回 409。读取当前基准后，相同草稿可以立即提交。拒绝路径先回滚 PostgreSQL 事务再释放本请求的重复内容预留。成功写入仍保留重复提交保护。 |
| 蓝图转换 | API 和 Worker 在同一张蓝图行上协调。转换请求等待行锁时，若 Worker 已发布目标格式，请求直接返回现有版本。应用连接池固定 UTC 与 READ COMMITTED，显式请求更强隔离的只读事务保留原设置。运行 `TestBlueprintConversionUsesTheVariantPublishedWhileAdmissionWaits`。 |
| 图像、目录与操作区 | 前端共用 Mod 和整合包卡片，保留缺失值与 0 的区别，长翻译随容器宽度换行。提供同组三条合成目录记录的真实 Chromium 桌面和手机对照。[截图与复跑命令](https://github.com/mcmods-cn/mcmods-cn-frontend/blob/main/docs/ui/README.md#mod-与整合包目录卡片) |

`2daeee3` 后端与 `0ef6b61` 前端的 OCI 镜像在隔离 Linux 中以 UID 65532 和 1001 运行，有效 capabilities 为零。TLS 1.3 下匿名目录、登录退出、通知投递和 Markdown 页面及 KaTeX 字体均通过。通知提交返回 202，Worker 发布一次，随后列表可读。两进程收到 TERM 后停止。前端 `8e04f9f` 只新增锁文件测试断言，发行镜像内 3,125 份运行文件和 907 份运行追踪及清单均不含该测试。[后端镜像构建](https://github.com/mcmods-cn/mcmods-cn-backend/actions/runs/45396552869) · [前端镜像构建](https://github.com/mcmods-cn/mcmods-cn-frontend/actions/runs/45398316297)

同一未修改 Fabric 开发包经这份前端镜像、真实后端 HTTP 业务、Worker、PostgreSQL 18.6 和单节点 JetStream 完成全程。浏览器在第 1、3 片确认后离开，仅续传第 2、4、5、6、7 片。完成确认依次得到 201 和 200，只计一次配额。独立审核前匿名读取返回 403，批准后匿名目录含 5,830 项，公开模型的 1,110 个数值和火把图像像素与包内来源相符。此联调使用受控对象存储协议，后端运行在固定版本的 Go 集成程序中。正式玩家会话产包、目标 OSS 和跨主机恢复各自待验。[浏览器与游戏包验证入口](testing-isolated-environment.md#真实游戏包经浏览器和-jetstream-的验证)

容量抽样使用 `9bda905` 后端及 `0c31c4b` 前端，在 1、4 并发下对健康、匿名目录和认证各发 80 次，共 480 次返回 200。单并发认证 P99 为 362 ms。这一负载只覆盖本机样本。

前端功能分支 `8e04f9f` 的云端完整门通过 439 项单测。在真实 Chromium 中，424 个用例有 423 个通过，1 个因没有注入原始游戏几何 ZIP 而跳过。KaTeX 的公式、字体、错误恢复和手机 AI 后台只读操作均通过，依赖扫描的同一低危公告从 4 条锁文件记录降为 0。[完整前端门](https://github.com/mcmods-cn/mcmods-cn-frontend/actions/runs/45398621877) · [锁文件审计](https://github.com/mcmods-cn/mcmods-cn-frontend/actions/runs/45398621846)

前端 main 在相同提交 `8e04f9f` 上复跑，单测 439 项通过，Chromium 有 421 项通过、1 项失败、1 项取消、1 项缺少原始几何 ZIP 而跳过。同一版本在本机注入原包后曾通过全部 424 项。针对云端两个异常，在真实浏览器将操作固定在第一次可交互的帧，确认了两处产品问题。[该次 main 运行](https://github.com/mcmods-cn/mcmods-cn-frontend/actions/runs/45400170972)

| 操作 | 观察到的差异 |
| --- | --- |
| 编辑掉落表高级 JSON | 旧实现已显示输入错误，却仍能提交上一次合法值。字段现在直接向表单登记有效性。输入无效时实际 PUT 从 1 次降到 0 次。纠正一个字段时其它无效池继续阻止保存，全部纠正后按 Enter 只提交一次人工差量。 |
| 首次打开举报弹窗选两份附件 | 旧实现第一次选文件时没有申请上传，输入却已清空。弹窗现在把打开它的同一会话传给文件处理。新镜像的首个文件发出 1 个上传票据请求；切换账号后请求取消，第二张票据、上传完成和举报提交均为 0 次。简中 390 × 844 深色视口还验证了 Tab、Escape 和新账号显示空草稿。[界面对照与复跑](https://github.com/mcmods-cn/mcmods-cn-frontend/blob/main/docs/ui/README.md) |

英文浅色桌面和简中深色窄屏中，掉落表保存按钮锁定后仍与可用状态逐像素相同。共享编辑器在 `c3ca2f2` 上为顶部与底部的原生按钮使用同一禁用样式。真实 Chromium 测得两处不透明度均从 1 降至 0.5，纠正输入后均恢复到 1。该版本的实际前端镜像配合 `2daeee3` 后端，也通过本机 TLS、登录退出、通知 Worker 和同一未改 ZIP 的续传、独立审核及匿名展示。[正式前端镜像](https://github.com/mcmods-cn/mcmods-cn-frontend/actions/runs/45403447980) · [截图、用例和输入](https://github.com/mcmods-cn/mcmods-cn-frontend/blob/6d8a8e8/docs/ui/README.md)

后端 `0c9e61f` 的质量、并行 race、容器构建及四种服务专项均通过。真实服务专项为 31 项顶层和 6 项子用例，零跳过。完整 PostgreSQL 门使用独立数据库、全部发现的批次和逐名输出。维护者可从指定运行的 PostgreSQL 步骤分别核对各用例终态和 `DB_SUITE runner_exit`。此前本机冻结版本 `9cfab4d` 的完整门运行了 99 批，2,434 个顶层用例中有 2,372 个通过、21 个失败、41 个跳过，退出码为 1。对已暴露的配方查询、自动化回执、收藏额度及创作者修订夹具按各自版本留证。[当次完整数据库门](https://github.com/mcmods-cn/mcmods-cn-backend/actions/runs/45399009308) · [当次真实服务专项](https://github.com/mcmods-cn/mcmods-cn-backend/actions/runs/45399009326) · [当次 Go 依赖审计](https://github.com/mcmods-cn/mcmods-cn-backend/actions/runs/45399009317)

较早的托管门 `840f009` 运行 100 批，顶层 2,411 通过、8 失败、41 跳过，子例 2,246 通过、1 失败、1 跳过，退出码 1。两份皮肤夹具只给写处理函数传入用户编号，生产实现重新检查活动会话后提前返回 401。`c853006` 用已签发的合成编辑员会话和具备对应写权限的合成所有者完成原有操作。定向 PostgreSQL 门的两项顶层、三项子例均通过，验证单连接更新成功写入，以及私有纹理冲突返回 409 后数据库保持原值。整门另按该次运行核对。[原完整门](https://github.com/mcmods-cn/mcmods-cn-backend/actions/runs/45391231761) · [修正两份夹具](https://github.com/mcmods-cn/mcmods-cn-backend/commit/c853006735612d3ce8cbe9d78d03ff99bd60d490) · [修正后的完整门](https://github.com/mcmods-cn/mcmods-cn-backend/actions/runs/45403881389)

前端评论和 Markdown 编辑器的选区由一次 React 提交负责。旧版在全选后把 45 个字符缩为 36 个，原来的末行进入了重载后的草稿。旧版在满 10,000 个码点的评论开头加粗时还会删掉原文末字，插入贴纸则会超过上限。现在编辑器会保留原稿与选区，正文可以缩短后再提交。第一次打开评论线程时，保存收到 503 后可重新打开同一身份的草稿；遇到版本冲突则显示当前内容，等待用户重新编辑。真实 Chromium 在 `c0a445b` 的发行镜像上验证这些操作，错误响应由受控 API 提供。原来只匹配源码字符串的修订测试已换成观察实际请求版本和 409 后再次保存的行为测试。[前后截图和键盘操作](https://github.com/mcmods-cn/mcmods-cn-frontend/blob/7fd7923/docs/ui/README.md#评论上限与编辑失败) · [前端发行镜像](https://github.com/mcmods-cn/mcmods-cn-frontend/actions/runs/45406883177)

保留期专项在 PostgreSQL 18.6 和受控 OSS 上等待真实十分钟。上传票据有效期间，原始上传对象仍可读，针对该对象键的 DELETE 请求为零。到期后两个 Worker 合计删除该原始键一次，并保留了审计身份。完整数据库门会条件跳过这项长测试；专项结果单列。复跑 `TestAuditGR001DefaultTicketRealExpiryRemovesOriginalPrivateBytesIntegration` 时按[测试环境说明](testing-isolated-environment.md)准备隔离资源。早先的同包旅程还观测到一次原始导入事件被投递两次，业务只产生一份导入修订和一笔配额。该次要求单次投递的运行退出 1。发行检查需要分别核对 stream 序号、数据库尝试、最终修订、通知和配额。[队列交付及恢复](queue-recovery.md)

逐文件记录包含三个固定 Git SHA、每份文件的 Git blob、SHA-256、分类、连续阅读区间或格式核验依据。条目保留实际阅读者的职责与调用链记录。将三仓完整 Git 克隆放在同一目录，在后端仓库运行下列命令。工具从归档提取逐份声明，重新读取对应 Git 对象并检查区间，运行验证在输出中单列。[逐文件记录](../archive/audit/current-review.json.gz) · [核对工具](../../../tools/audit/review_snapshot.py)

```sh
work=$(mktemp -d)
gzip -dc docs/developer/archive/audit/current-review.json.gz > "$work/proof.json"
python3 -c 'import json,sys; print(json.dumps(json.load(open(sys.argv[1]))["snapshots"]))' "$work/proof.json" > "$work/pins.json"
python3 -B tools/audit/review_snapshot.py --workspace .. --snapshots "$work/pins.json" \
  --proof "$work/proof.json" --output "$work/verified.json" --require-complete
```

记录绑定收录源码的提交。存放压缩记录的后续提交，可另用 `gzip -t` 校验文件，并用上述命令验证解压后的内容。

### 2026-11-23 冻结快照的验收


2026-11-23 的验收绑定以下三个源码快照。核对镜像、JAR 和原包时使用各自产物所记录的源码提交。后端账号旅程使用单独验过的联调驱动 `2861d713be36521489c43c3836db3026c6625657`，该提交的差异是测试驱动读取调度器当前的忙状态说明。[受控账号联调入口](testing-isolated-environment.md#实际服务检查与测试)

| 仓库 | 验收源码 | 当前维护入口 |
| --- | --- | --- |
| 后端 | [db0acc9edd57ee9be3f6a8ff9126119719393f96](https://github.com/mcmods-cn/mcmods-cn-backend/tree/db0acc9edd57ee9be3f6a8ff9126119719393f96) | [启动](../local-development.md)与[恢复](../configuration-and-deployment.md#数据库安装发布和恢复) |
| 前端 | [a71d99fb30227b5931468e078989b70ace882589](https://github.com/mcmods-cn/mcmods-cn-frontend/tree/a71d99fb30227b5931468e078989b70ace882589) | [运行和浏览器验证](https://github.com/mcmods-cn/mcmods-cn-frontend#readme) |
| exporter | [5d058d38984c26ee1eb96cf29bdd92dc32617f4b](https://github.com/mcmods-cn/mcmods_exporter/tree/5d058d38984c26ee1eb96cf29bdd92dc32617f4b) | [包契约和发行验证](https://github.com/mcmods-cn/mcmods_exporter/blob/main/docs/contract-validation.md) |

上述冻结快照的逐文件台账核对了 2,707 个跟踪文件。2,591 个文件有连续审读及语义记录，116 个完成格式或来源核验。后端 1,808 个、前端 750 个、exporter 149 个，三个快照的待审及待复审均为零。后续修改使用其各自的新内容哈希复核。复跑台账完整性使用 [review_snapshot.py](../../../tools/audit/review_snapshot.py)。

| 验收 | 运行环境与实际结果 |
| --- | --- |
| 后端基础与完整库 | Go 1.26.11、PostgreSQL 18.6、空库 generation 171。基础门含 vet、build 和并行 race。完整 `go run ./tools/testing/db_suite` 运行 94 批，顶层 2,250 通过、41 条件跳过，子用例 2,041 通过、1 条件跳过。退出 0，零失败。需要直接变更测试库 public 对象的三项在独占库另行通过。 |
| 真实服务与恢复 | PostgreSQL、Redis 7.4.11、NATS 2.11.17 和 Typesense 29.0 专项通过 30 个顶层和 6 个子用例。并行重连复验通过 56 项，具名重启场景另通过 8 次。三个同宿主真实 JetStream 节点完成三次 leader 停机复验。跨主机条件由目标环境核验。 |
| 前端及发行构建 | 前端通过类型检查、lint、418 项单元和 336 项 Chromium 测试。标准 Dockerfile 通过构建并以非 root 运行。Exporter 使用 JDK 17 与 Gradle 8.8，通过 77 项 JUnit、54 项真实包及合成契约检查和 Fabric、Forge 标准构建。两个干净加载器实例识别了对应 JAR。 |
| 最新原包到匿名页面 | 使用 `5d058d3` 的 Fabric 开发客户端导出的原包。该原包 SHA-256 为 `31a50489c64c63ee843f350ad84a0c1668dffecd3229795b1389cdca651782e1`。真实 Chromium 经可信本地 HTTPS、真实 PostgreSQL、Redis、JetStream 和受控对象存储完成中止、续传、独立审核及匿名读取。一个生效修订，投递与 ACK 各一次，零重投。首次在已有 broker 的运行触及存储预留上限，数据库降级完成业务，真实 JetStream 验收在全新隔离服务复跑通过。 |

该冻结版本曾在 PostgreSQL 18.6 空库安装 generation 171，并用与该版本配对的备份验证恢复。已存在的目标库先核对代际和结构指纹。空库并发安装、重复启动、版本拒绝以及合成数据备份恢复均有真库结果。按业务数据和凭据的保留范围配对源码、镜像及数据库快照，部署后在目标反代核对就绪、Cookie、上传与消费者进度。[数据库安装与回退](../configuration-and-deployment.md#数据库安装发布和恢复) · [队列恢复](queue-recovery.md)

正式 Minecraft 会话中的发行 JAR 入世界和同包回放待验。目标 TLS、跨主机恢复、实体 GPU、Windows ACL 及启用的云 OSS、OAuth、SMTP、AI 供应商均按部署范围单独核验。本地结果使用隔离服务和合成账号。GitHub 主分支的执行状态以相应仓库的 Actions 为准。[后端 CI](https://github.com/mcmods-cn/mcmods-cn-backend/actions/workflows/ci.yml) · [真实服务工作流](https://github.com/mcmods-cn/mcmods-cn-backend/actions/workflows/real-services.yml) · [前端 CI](https://github.com/mcmods-cn/mcmods-cn-frontend/actions/workflows/ci.yml) · [exporter 契约与构建](https://github.com/mcmods-cn/mcmods_exporter/actions/workflows/contracts.yml)

## 第三轮工作记录

2026-11-22 的初始记录对应当时的 GitHub 默认分支和工作树。实施在各仓的 `governance/round3` 上，审查快照以完整提交号固定。当前结果见[本页验收](#当前版本与验收)。

| 仓库 | 冻结的 `main` |
| --- | --- |
| 后端 | `d14e10b4dcdeab3c7e2277dd371efa0249888eb8` |
| 前端 | `2e14be341e338d81a419df8b52c495db6667264f` |
| exporter | `452941e6b8e77f84613fabb219b2cd8209d397f6` |

`tools/audit/review_snapshot.py` 读取指定的 Git 树，按路径和内容哈希合并人工记录。冻结清单共 2,671 个跟踪文件。连续审读、调用链语义和运行验证分别记录，修改字节和受影响的调用链需要复核。除了正常逐行审读，锁、发行二进制、样包和图像使用各自的校验方式。完整性门在仍有缺口时应失败。

| 事项 | 已核对的影响与处理 |
| --- | --- |
| R2-REVIEW1 | 实际 PostgreSQL 锁等待后旧 Mod/整合包审核仍能提交，且一条全站教程路由曾接受仅有项目级审核的身份。与目录审核复用事务内的当前会话和授权解析，按实际目标判断审核范围。 |
| R3-PROJECT-STATE | 举报治理隐藏后的项目曾被旧批准或驳回恢复公开。普通修订和维护发布根据锁后的治理记录拒绝重发。整合包和简单项目另有两个编辑者的丢更新，提交入口现在按项目行锁后的当前 published revision 校验基线。 |
| R2-LOG2 | 既有回复在父评论隐藏后仍透出摘要。旧评论衍生日志在父评论或目标失去公开性后仍可通过短码访问。日志写入使用原事务和租约，评论衍生与用户主动建立的独立分享分别绑定；分享读取沿当前评论和目标权限。前端清除跨会话的旧日志状态。 |
| R3-COMMUNITY | 实际插眼和直达通知曾向失权账号返回回复摘要。通知仅保留权限深链和中性提醒，Worker 重验接收者范围。标签和配方类型的插眼列表复用同一公开来源判断。游戏讨论答案采纳和删除曾并发清空已结算答案，现按讨论行、评论的顺序锁定并复查采纳结果。 |
| R3-CONFIG 和 R3-TOOL | staging/production 过去接受示例文件曾公开的密钥。当前拒绝这些值，示例由部署注入。测试工具以实际容器标签和回环映射核对可变状态文件中的 URL。 |
| R3-FE | 取消后的上传曾继续提交对象字节。恢复过的已完成导入曾永久禁用工作区。部署带 `/service` 路径时，站点图标上传绕过了前缀。已各自保留行为回归，代理的会话 Cookie 路径说明随前端更新。 |
| R3-FE-VERSION-DETAIL-SESSION | 实际 Chromium 在同页切换合成账号时保留上一账号的待审核详情。资料详情使用会话代际重新加载，取消上一代的详情、相关资源和导入配方请求。新会话可继续读取公开资料。 |
| R3-CATALOG-REVIEW-IDENTITY | 真库复现配方类型被同一内部序号的模组待审记录改写显示。目录详情按写入使用的领域和公开 ID 查询，对自身提交、无记录和读取失败分别保留现有语义。 |
| R3-OSS-PUT-OWNERSHIP | 源码发现导出包完成路径的目录判断比签发、续传宽。三个入口复用同一上传人目录，原业务分类仍用于导入。正常签发、续签、确认及对象终止后的续签拒绝通过隔离 PostgreSQL 与回环对象存储验证。Chromium 使用同一真实 57,546,342 字节原包重试，保留两片，补传五片，确认返回 201/200，只有一次绑定及配额结算。 |
| R3-AI-RESULT-COMMIT | 真库受控拒绝任务完成时，旧代码仍留下目录、社区和通知译文。现共用完成事务，三类译文和目录审核记录回滚，供应商已知或未知用量保留独立账目。回环 TLS 替身也验证正常完成和终态重复交付。 |
| R3-MODRINTH-RELEASE | 回环响应使用实际 Modrinth 字段，真实 PG 复现自动日志用当前时间和标题代替发布日期及版号。自动化复用项目文件 DTO，保留源版号、日期、发布渠道和文件哈希。原调度和重复交付回归通过。 |
| R3-DB | generation 169 将同一安装定义接到应用、配置和 CI。保留当前修订、审核、来源、队列、权限和字节证明。管理员单独 bootstrap，重复启动检查 DDL 和真实结构指纹。仍有效的索引、函数、OSS 诊断与恢复保留，旧开发代际升级入口退出。 |
| R3-EX | 导出 ZIP 编码、校验和交付采用有界后台收尾，成功与取消在客户端生命周期判断后发布。修正实际 Minecraft 属性计算、locale 相关协议标识、remapped 交易入口，以及 worldgen 文件来源契约校验。 |

同机 PostgreSQL 18.6 隔离库中，30,000 条合成项目覆盖 active、archived 和缺失 code。`idx_mods_project_code` 与唯一约束的索引签名相同，定向读取仍使用唯一索引，移除独立索引释放 958,464 B。5 轮交替写入测试使用各 4,000 行和回滚事务，WAL 中位从 3,364,876 B 到 3,045,499 B，耗时中位从 1,101.721 ms 到 1,129.675 ms。目录热路径生产容量有待另测。

冻结后的 169 安装含 291 个表、1,150 个索引、187 个函数、253 个应用触发器、4,079 条约束和 3 个视图。隔离 PostgreSQL 18.6 分别验证并发安装、初始化中断、版本拒绝和权限保留。使用 `pg_dump --format=custom --no-owner --no-privileges` 保留的合成数据由 `pg_restore --single-transaction --exit-on-error --no-owner --no-privileges` 恢复到独立空库，应用启动复核通过。部署时单独配置数据库角色与授权。备份与恢复同时考虑对象文件、任务及搜索投影的保留和校对。[索引及函数恢复](database-function-repair.md) · [对象生命周期](oss-object-layout.md)

本轮生成的 Fabric 开发客户端包 `e4a79df5bc8219b9d0d4f4009b917fa59991d7465072b4b49eba77870e667c38` 已经实际 Chromium 上传、JetStream 业务导入、另一账号独立审核，再以同一修订匿名打开配方。一个 ready 任务、一个生效修订，投递与确认各一次，未重投。首次匿名导航超时后仅重试匿名读取，导出图的解码 RGBA 与原 ZIP 一致。对象存储使用回环替身。[单包验收入口](testing-isolated-environment.md#真实游戏包经浏览器和-jetstream-的验证)

当时的发布顺序从部署 PostgreSQL、Redis、JetStream 和对象前缀开始。该批回退涉及 169 与 168 的历史边界，操作使用与源码配对的快照。当前部署与回退见 [README](../configuration-and-deployment.md#数据库安装发布和恢复)。

第三轮逐行审查的后续状态见下节。运行记录分别绑定源提交、隔离真实服务、开发游戏原包、发行产物和目标部署条件。

### 2026-11-23 第三轮接续

从后端 `d24c576536547fddb461fb7ee7008771c672c975`、前端 `2c6da361ab50629a17bd90d19563401bafbd0f01` 和 exporter `01b50137fb3dee206507f96c245e7554fb814ec3` 继续。此节保存阶段性发现、历史结果与复验线索。该阶段的最终结果见[2026-11-23 冻结快照的验收](#2026-11-23-冻结快照的验收)。

| 事项 | 已核对的影响与处理 |
| --- | --- |
| R3-CI-FIXTURE | 续做基线的 PostgreSQL 作业调用 2,260 项顶层测试，共 91 批。2,214 通过、40 跳过、6 失败。五项依赖默认管理员或其它活跃账号，图标编辑夹具漏传现有修订 ID。改为各自创建普通账号或取得正确修订，六项定向复验通过。原综合结果和跳过保留。[原作业](https://github.com/mcmods-cn/mcmods-cn-backend/actions/runs/45024571515) |
| R3-NATS-REPLAY | 真实回环 broker 中暂停订阅重放，旧代码提前报告广播就绪，连续五次未收到就绪之后的早期广播。现在由当前连接在订阅重放后取得 PONG 再报告就绪。两次真实多包并行 `-race` 分别通过 42 和 56 项，加温轮原具名用例与 HTTP 重连用例实际重叠。Core NATS 仍是即时广播。[重连与恢复](queue-recovery.md) |
| R3-SERVER-SETTINGS | 真库复现三种不可读配置会以 200 返回给管理员。读、写、公开投稿和清理对现值使用同一校验，缺记录保留默认。对损坏设置返回 503，并保留原值。真库另复现 160 字名称和 1,000 字简介在已配置允许的情况下返回 500。generation 170 由同一对硬上限定义数据库约束和 HTTP 设置校验，默认仍是 80、240。普通创建、审核、更新、匿名详情和超限拒绝均经真库验证。 |
| R3-SERVER-STATE | 两种真实 PG 调度分别证实失去公开状态和任务接管后，晚到结果仍更新最新状态。现在已批准的当前领取记录才可写样本和探测来源。服务器审核在锁住投稿后使用项目审核共用入口重新检查当前会话和审核权限。既有并发审核、通知回滚和探测样本事务通过。 |
| R3-CONCURRENT-EDITS | 真库验证手工 Minecraft 版本配置与同步竞争造成编辑丢失、改名后保存旧权限线路误改别的线路。版本目录复用同步写锁并返回可重试冲突。权限线路先锁原记录，旧地址返回 404。另修复导入暂存和清理按当前任务尝试统一校验，已用两种导入的正常恢复路径复验。 |
| R3-SEARCH-ORDER | 两个搜索 Worker 可让旧的作者名称最后到达 Typesense，虽然 PostgreSQL 队列已经清空。投影写入与重建共用排他会话锁，竞争 drain 留到后续轮询，生产事务继续入队。回环测试验证顺序，官方 Typesense 29.0 单节点通过别名切换、公开目录和现有导入路径。客户端只向配置的端点发请求。同机 800 条合成文档测试中，两个 Worker 的同步耗时中位由 293 ms 变为 539 ms，适用范围见验证收据。[搜索投影与边界](typesense-search.md) |
| R3-FOLLOW-PAGE | 100,000 条同分布、同索引、相同游标及计划条件下，深页过滤由 50,000 行降为 1 行，缓冲页由 566 降为 5。单条模拟查询用时由 5.58–8.44 ms 降为 0.032–0.038 ms。现有索引保留，同时间戳的 ID 顺序和实际跨页由真库断言。 |
| R3-BLUEPRINT-LEASE | 执行、续租和生成产物共用当前任务锁。获取锁后用 PostgreSQL 当前时钟判断有效期，最终产物绑定、任务状态和通知用同一事务提交。真实 PostgreSQL 170 的 `-race` 通过 14 项顶层、11 项子用例，覆盖超期、物理写入失败、晚到物理删除补偿及请求去重。 |
| R3-SKIN-RECEIPT | 五种正常皮肤或档案写入已提交，但后置读取故障仍使 HTTP 报 500。成功响应现在来自同一业务事务内的既有投影。故障回归与既有切面共 9 项顶层、7 项子用例通过真实 PostgreSQL 170 `-race`。可按会话变化的皮肤元数据返回 `private, no-store`。 |
| R3-PRESENCE1 | 源码核对发现另一 API 实例仍可保留旧公开在线设置。卡片每次从当前用户记录确认账号与显示设置，统计继续使用已有缓存。两实例正常公开设置回归使用真实 PostgreSQL 加回环 Redis 替身，通过 4 项顶层与 7 项子用例。前端再次展开重新读取，两个并发消费者只共享进行中的同会话请求。 |
| R3-STATS1 | 真库使用跨越 UTC 日的 PostgreSQL 时区时，旧近 7 天和 30 天计数是 3 与 5，UTC 日事实是 2 与 4。新版三个查询范围一致，全部范围重用累计结果，近期统计最多读取 30 日的区间。保留原错误和活动保留回归。 |
| R3-QUOTA-FIXTURE | 旧并发夹具手写额度表，并在事务初始化错误时可能等不到同步信号。当前安装定义复用正常计数触发器，独占 schema 中观测真实锁等待后验证一笔成功、一笔额度拒绝。受控存储错误保留原额度、预留和日记录并返回 500，解除故障后可重试。 |
| R3-OPS-DIAGNOSTICS | 当前诊断要求已安装的文件来源证明列，从损坏 schema 读取失败时退出非零。合成负载配置使用实际服务器分页与 428 风控合同，SIGINT 保留部分结果并退出非零。查询计划脚本在专用数据库实际运行，删除计划触发器执行后回滚。[可重放入口](load-testing.md) |
| R3-AUTOMATION-LEASE | 真实 PostgreSQL 观测到了普通任务在锁上等过截止，旧事务仍写入结果。资格查询先取得任务、配置和来源的行锁，再用当前时钟比较租约，恢复和正常成功路径保留。真库 `-race` 过 3 项顶层和 6 项子用例。 |
| R3-AUTOMATION-SCOPE | 项目用正常权限换绑合法来源后，旧 Worker 把原项目的发布记作新项目已有。generation 171 分别用项目范围及供应商身份标识外部 release 和下载文件。真实 PG、正常 HTTP 和受控供应商/存储覆盖换绑、旧人工修订、新日志更新、重新扫描、匿名下载列表及同项目重复。已发布原项目历史保留。 |
| R3-AUTOMATION-SCHEDULE | 操作者在 Worker 正常请求供应商时把下一次计划改为月度。旧完成和末次失败都用暂存的周计划覆盖时间。新终态复用摘要入口，按领取时配置与当前配置的更新时间保持新计划。PostgreSQL 171 `-race` 过 5 项顶层、8 项子用例。 |
| R3-UNREAD-EPOCH | 全局通知使旧 Redis 快照失效后，正常私聊增量曾把旧通知计数重新标为最新。Lua 只更新同一 epoch 的记录。两个缓存实例在官方 Redis 7.4.11 和回环替身上真红绿，修后相关 8 项测试各 3 次通过，保留从权威计数重建的断言。 |
| R3-CHANGELOG-LOCK | 普通编辑先获得修订聚合锁，更新日志同步先锁了来源和条目，再等待同一个聚合锁。隔离 PostgreSQL 171 的两次正常并发编辑都使同步收到 SQLSTATE 40P01。同步复用修订聚合锁，并在拿锁后重新确认人工覆盖和当前版本。原始用例、独立批准、待审阻断及换绑相关五项定向 `-race` 在修复分支各通过三次。 |
| R3-MIRROR-LOCK | 源码核查发现扫描状态修改先锁存储文件，原镜像发布先锁镜像。发布事务现沿扫描路径先锁存储文件，再核对镜像的当前绑定。回归继续检查扫描结果变化后没有生成可下载文件或发布事件。 |

Generation 170 使用同一个空库安装命令。PostgreSQL 18.6 上，以两个普通 owner 身份验证并发安装、重复执行、版本拒绝，以及独立空库备份恢复。实际有 291 个表、1,150 个索引、187 个函数、253 个应用触发器、4,079 条约束和 3 个视图。恢复后保存合成服务器的长名称、简介与同一公开路由，重复初始化保留这些数据。旧 169 的验证收据与原源码和快照配对。操作说明见 README。[安装与恢复](../configuration-and-deployment.md#数据库安装发布和恢复)

冻结候选 `6c28b4c16f9579b1c49dee6699a57bf95a0cb44a` 使用 Go 1.26.11 和 PostgreSQL 18.6 从空库安装 169，无预置可登录管理员。91 批全部执行，顶层 2,225 通过、40 条件跳过，实际子用例 2,006 通过、1 条件跳过，零失败，退出码 0。收据列出每个用例、跳过原因和三条转述的子进程输出。目标门禁与最新三仓源码及数据库基线配对执行。旧门禁的通过和跳过保持原样。

后续候选 `914bb9bfd77b911533cad9c273a9198d6fe934e2` 同工具链从空库安装 171。94 批全部完成，发现并调用 2,290 项顶层测试，2,249 通过、41 条件跳过，实际子用例 2,041 通过、1 条件跳过，零失败，退出码 0。普通质量门覆盖率 30.3%。官方 PostgreSQL、Redis、JetStream 与 Typesense 专项另通过 30 项顶层和 6 项子用例。并行重连复验 56 次通过。原队列与 HTTP 广播的专项有 7 个实际交叠窗口，8 次均通过。以上收据绑定此提交，随后发布锁序修改使用新冻结运行。

同版 PostgreSQL 18.6 的普通 owner 并发空库安装及合成备份恢复通过。171 实库有 291 个表、1,148 个索引和 4,079 个约束。与 170 对比，外部日志和下载的项目范围唯一索引同时覆盖各自的项目路由外键，相关四个旧索引由两个索引接替。其余索引定义相同。恢复以与应用源码配对的 catalog 和数据事实为准。

开发游戏原包、标准启动器识别正式 JAR、凭有效玩家会话入世界的状态见[当前版本与验收](#当前版本与验收)。

阶段验收使用生产 Dockerfile 构建的后端 `914bb9b` 和前端 `202502f`。本地可信 HTTPS 检查了非 root、路径前缀、Cookie、退出及真实库就绪。Exporter `71e548a` 的原开发包在该组镜像经实际 Chromium 续传、独立审核及匿名查看资料和配方，原包保持私有。后续 `a71d99f` 的 336 项浏览器用例通过，包含真实 ZIP 像素。保留共载时 WebGL 超时和同产物的隔离复验。

## 第二轮工作记录

2026-11-22 查阅三仓远端默认分支与本地干净工作树，三仓 `main` 与外部复核基线一致。第二轮候选分支为 `governance/round2`。

| 仓库 | 核对的 main 基线 |
| --- | --- |
| backend | `913c031d718e506c98b566fb3ade26849a662f06` |
| frontend | `8cdc6179980ed048d508c8e16eb500183f5d05b0` |
| exporter | `b136ed66b404b6971519c21600356cb8f29faf90` |

| 阶段 | 当前工作与验收 |
| --- | --- |
| S0 门禁 | 显式建立 owner-only 测试目录，更新被生产查询使用的日志复用夹具。托管 quality、race、PostgreSQL、container 和真实服务通过。exporter 新增 JDK 17、JUnit 与两个 loader 构建门，保留 Python 契约。条件跳过见下。 |
| S1 安全与配置 | 授权版本、AI 整份设置及浏览器写入能力已有基线失败、修正和独立验证。 |
| S2 业务与维护 | [九域范围矩阵](system-map.md#第二轮审查范围)记录实际入口与遗漏。HTTP/Worker 共用日志分享事务操作，前端共用后台面板、分类排序与校验规则。 |
| S3 运行与界面 | 事务回执失败及等待锁跨租约已有回归。exporter 语言阶段切分、受限诊断、真实客户端重跑与 Chromium 交互已取得证据。正式 launcher 入世界仍需有效登录。 |
| S4 集成 | 记录 0.10.2 两 loader 小包和原版大包的单任务、独审及匿名展示。主分支交接组合以通过门禁的源码为底，独立发行 JAR 与跨主机部署验证保留在待验项。 |

R2-CI1 · 已复现缺陷，测试夹具。Go 1.26.11 的 `testing.TempDir` 按 `0777` 创建套件子目录，再由 umask 收窄。常见 `022` 下，修复工具测试在输出及备份读取阶段触发业务本来需要的保护。`cmd/repair-creator-avatar-drafts/main_test.go` 现在为所属目录显式设 `0700`，另验证放开组权限时读写均拒绝。既有文件所有权、独占写和符号链接保护仍由原测试检验。[基线 Actions](https://github.com/mcmods-cn/mcmods-cn-backend/actions/runs/44973891382)

### 第二轮门禁记录

外部复核基线的 PostgreSQL 作业调用 2,249 项顶层测试，共 93 批。2,205 通过、42 条件跳过、2 失败，失败均为上述权限夹具。唯一失败批的日志已保留。S0 及中间提交在更新候选分支时取消了尚在执行的全库作业。

`0ec0771` 的 PostgreSQL 作业调用 2,261 项顶层测试，共 94 批。2,217 通过、43 条件跳过、1 失败。第 47 批的既有日志分享复用测试使用了缺少 `id` 和 `owner_user_id` 的临时表。生产表已有两列。`def7a28` 对齐夹具并加强 `reused=true` 断言，保留两次批量请求的 207、顺序、已完成来源复用和缺失项错误。独占 PostgreSQL 复现原失败，修复后定向 `-race` 3 次通过。原第 47 批以原测试顺序重跑 30 项顶层和 19 项子用例通过，零跳过。独立复核比对了生产 schema 和 HTTP 断言。[保留的全库失败](https://github.com/mcmods-cn/mcmods-cn-backend/actions/runs/44981595729)

最终托管全库在 `def7a28` 调用 2,261 项顶层测试，共 94 批。2,218 通过、43 条件跳过，子用例 1,958 通过、1 条件跳过，零失败。条件项包括子进程入口、真实服务、独占数据库、游戏输入、浏览器夹具和外部平台数据。独立跑过的专项仍在全库原始结果中保留跳过标记。quality、race 与 container 同次通过。[最终后端 Actions](https://github.com/mcmods-cn/mcmods-cn-backend/actions/runs/44986017957) · [门禁命令](../testing-and-ci.md)

`def7a28` 的真实专项在 Go 1.26.11 下对 PostgreSQL 18.6、Redis 7.4.11、单节点 JetStream 2.11.17 和 Typesense 29.0 执行 `-race`。30 项顶层和 6 项子用例通过，零跳过。5 项需要独占库名的独立回归及其 24 项子用例另在本机临时 PostgreSQL 中通过 `-race`，仅回收本轮资源。[托管专项](https://github.com/mcmods-cn/mcmods-cn-backend/actions/runs/44986017953) · [复跑说明](testing-isolated-environment.md#redisjetstreamtypesense-专项-ci)

前端 `2e14be3` 的 Node 24.19/npm 11.17、Next 16.4.6 托管门完成安装、类型检查、构建、容器、414 项单元测试及 Chromium 浏览器测试。托管浏览器 301 通过，有 1 项缺真实 ZIP 条件跳过。本机补入已登记的原版 0.10.1 包运行同一浏览器套件，302 通过，零跳过。[前端 Actions](https://github.com/mcmods-cn/mcmods-cn-frontend/actions/runs/44981722430) · [真包复跑入口](https://github.com/mcmods-cn/mcmods-cn-frontend/blob/2e14be341e338d81a419df8b52c495db6667264f/README.md#验证与发布)

exporter `452941e` 的 Actions 跑完 Python 契约、JDK 17 下的 `:common:test` 和 Fabric／Forge 双构建。本机 JUnit 65 通过，零跳过。构建与实际游戏样本的生产提交 `3ad1dd8` 一致，差异仅见两份 Markdown。[exporter Actions](https://github.com/mcmods-cn/mcmods_exporter/actions/runs/44983230557)

`def7a28` 的 Go 依赖门报告零可调用漏洞，另有五个仅模块层公告。前端锁文件审计保留四条低危路径，均来自同一 KaTeX 公告。Gitleaks 检查本轮三仓增量与脱敏交接材料，零匹配。[Go 扫描](https://github.com/mcmods-cn/mcmods-cn-backend/actions/runs/44986018057) · [npm 审计](https://github.com/mcmods-cn/mcmods-cn-frontend/actions/runs/44981722392)

本机用两个仓库现有 Dockerfile 构建并启动 `def7a28` 后端和 `2e14be3` 前端。后端进程 UID 65532，独占 PostgreSQL、Redis、JetStream 都 ready，`/ready` 和公开配置为 200，匿名 `/me` 为 401。前端进程 UID 1001，`/login` 和公开构建配置为 200，登录页面有 CSP nonce。构建按既有方式注入受信 CA 下载依赖，后端运行文件系统检查无该 CA。仅回收此次资源，镜像和启动收据随包提供。[容器构建入口](../local-development.md)

### 第二轮发现及决策

| 编号与状态 | 证据、修复和剩余边界 |
| --- | --- |
| R2-AUTH1 · P0 · 已复现缺陷，已修复 | 双实例普通 miss 的四条时序使旧版在撤权或会话更新后仍给新请求 204。旧 Redis 物理重启及单写者传播中断也能重现。一个主库快照判定当前会话与权限版本，版本化规则缓存保留，已有提交后 503 继续表达传播失败。热请求每次增加 1 条 SQL。同机交替样本的 P50 中位 1.792→3.488 ms，P95 中位 35.491→26.728 ms，宿主有并行负载，生产容量待测。 |
| R2-AUTH2 · P1 · 已复现缺陷，已修复 | 共享授权加载的定向测试发现等待期间规则到期时，迟来的等待者仍可使用旧结果。共享加载只发布可复用结果，越过期限的等待者按当前条件重读。 |
| R2-AI1 · P1 · 已复现缺陷，已修复 | 两个独立管理员先后保存使预算 10,000→10,017→10,000。配置修订号在现有事务锁内复核，旧写返回 409。草稿可逐字段对照最新值，显式确认后再次保存。 |
| R2-AI2 · P2 · 已复现缺陷，已修复 | 仅 `ai.read` 的旧表单在桌面和手机各发一个被后端 403 拒绝的 PUT。统一面板能力规则后，两种视口和实际 API 的只读者均零写入。保存收到撤权响应要擦除敏感输入，版本冲突仍保留当前有权会话的草稿。 |
| R2-AI3 · P1 · 已复现缺陷，已修复 | 加密配置中的已知配额 `null` 被显示成默认 10,000。修复后拒收并保留原密文，显式 0 与合法省略字段分别处理。换供应商来源需显式更换或清除已保存密钥，自动带出旧凭据的静态风险已有行为回归，供应商网络未调用。 |
| R2-LOG1 · P1 · 已复现缺陷，已修复 | 绑定失败留下 1 个 ready 分享和 1 份脱敏条目。共享 `publishFileLogShareTx` 后在同一事务内失败结果为 0/0/0，任务接管后为 1/1/1。另有四个基线用例确认数据库锁等待穿过租约期限的错误。行锁后与最终更新前复核真实时钟，完成、重试及最终失败均能回滚。 |
| R2-UI1 · P1 · 已复现缺陷，已修复 | 分类重命名在两个实际视口的旧 PATCH 中清空已有语言说明。现在只修改选中译名，保留说明、其它语种和失败草稿。分类树、候选父节点和移动使用同一层级/排序规则。 |
| R2-UI2 · P2 · 维护性问题，已处理 | `admin-panels.tsx` 统一 16 组 62 项的标题、描述、显示条件和渲染。119 个角色场景比较 7,378 对读判断均一致。有自己的对象级能力的模块沿原规则。移除仅前端无调用的收藏全量覆盖函数，保留服务器兼容路由。 |
| R2-REG1 · P2 · 已测限制 | 旧整库接口仍按顺序返回全部数据。实际 103 条数据同分页的 100+3 一致，未审核两路匿名都拒绝。旧调用成本随数据增长，保留契约供现有调用，新调用走有界分页。 |
| R2-EX1 · P2 · 已复现缺陷，已修复 | 对象或打包失败的原始 cause 在旧版可能只剩类名。现在单独的私有日志保留受限样本。真实碰撞失败的暂存清单可定位阶段且无日志成员。采样写入上限不保证第三方异常对象的 CPU 上限，Windows ACL 仍待实机。 |
| R2-CI2 · P1 · 已复现缺陷，测试夹具 | 专项首个 GitHub 失败在冷重启后的第 17 次请求，两套 API 只有第一套通过就绪且第二套返回 429。重复对照核实 PostgreSQL 和 Redis 容量均已归零。夹具在既有截止时间内等待两个 go-redis 客户端各自恢复。 |
| R2-CI3 · P1 · 已复现缺陷，测试夹具 | 日志复用的临时表未跟进生产列。已对齐列和有效分享码。真实 PostgreSQL 红绿对照及原批次复跑见门禁记录。 |
| R2-REVIEW1 · 高置信静态风险，待复现 | `reviewModRevision` 取行锁后调用 `canReviewProjectSubmission`，使用请求进入时的授权快照。待用独立连接验证一条已经开始的普通项目审核在锁等待期间撤权后的行为，并核对是否采用资料审核的锁后规则。 |
| R2-LOG2 · 高置信静态风险，待复现 | `CommentLogAttachmentWorker.completeJob` 锁定评论、附件和租约。删除会阻止发布。隐藏或封禁是否应取消已排队的脱敏分享，需要和社区可见性政策一起核对。使用合成评论在取得租约后改变可见性，再检查生成状态及匿名入口。 |
| 已排除 | 第一轮 race 作业的红是目录权限检查，本轮用真实 go test 复现同一普通失败并修正夹具，没有 Go race 报告。日志附件失败留下的是需凭码访问的脱敏条目，未发现原文件被匿名返回。 |

### 第二轮真实运行

游戏链冻结组合为 API/Worker `ce76680b1a02f1cfc6a48381b9957a17d53a1471`、前端
`baa1924e25dc596e05bedc762fd00bc73b572914`、生产端 `3ad1dd889e82f6b561d0c49f3fff4552ef973d0d`。
两个独立 loader 小包与 57,554,661 字节的原版游戏包均保留原 SHA。全包有 145 种语言并使用实际七片中断及续传。
三个真实浏览器流程分别通过独立审核，实际 Worker 各得一条消息和一次 ACK，原版匿名火把配方验证了三个槽位像素。
开发客户端已产包。正式 remapped JAR 已被标准加载器识别，独立启动器入世界仍待有效会话。

实际 AI 联调采用 Next 开发服务、真实 Chromium 151、回环 PostgreSQL/Redis 和全新合成身份。只读零 PUT，
两位写者返回 200、409、200，PostgreSQL 保留两人的字段且 AI 任务计数为零。无凭据的截图与真实响应收据
分开保存。GitHub 生产构建与模拟 HTTP 的完整浏览器门另计。[复跑入口](testing-isolated-environment.md#ai-配置的真实浏览器联调)

账户链另用后端 `0ec0771`、前端 `2e14be3` 和独立的真实 PostgreSQL 子库运行 `npm run test:live`。
登录成功取得 HttpOnly Cookie，收藏夹刷新后仍存在，手机切换语言后可继续操作，确认删除后数据消失，菜单条件退出一次后 `/me` 返回 401。
用例 1 通过、0 跳过。数据库复核活跃会话、测试收藏夹和 AI 费用回执均为零。进程与专用库按所有权清理。[复跑入口](testing-isolated-environment.md#实际服务检查与测试)

在 `0ec0771` 上用回环、三套文件存储和 Go 模块固定的 NATS 2.14.3 单独运行 5 次 `-race` 验收。应用自动创建的 stream 为单副本。预置三副本的 stream 在 leader 停机后选出继任者，两个应用客户端连接存活节点，保留已确认的原始字节。重发首个事件和发布第二个事件后仍只有两条记录、两次 handler 调用、两个 ACK。三个节点共享同一宿主与测试进程，跨主机和生产网络分区仍待测。交接包含测试源文件和复跑命令。[stream 配置](queue-recovery.md#磁盘和-stream-容量)

同机同内容比较了 1,673 与 1,763 次真实游戏中的活跃 `ExportJob.tick()` 调用。p50 为 15.346→15.365 ms，
p95 为 34.991→41.465 ms，p99 为 297.748→97.869 ms，最长调用为 10,981.182→8,149.999 ms。
新最长调用发生在最后一轮实体/打包/清理。性能测量只在开发客户端的私有副本加入口/出口计时，
产包和发布 JAR 使用无测量钩子的源码。146 个语言/索引文件、13 个注册表与 8 个自然生成文件逐字节一致。
另有匹配资源图控制，两版各 3,762 张 PNG 的写入区间合计 10.478→11.590 秒，最终 ZIP 区间 6.912→5.391 秒，
整 JVM 抽样峰值 2,396,980→2,377,132 KiB。后两项是同机单次对照，不能据此估算生产吞吐。逐调用原样本和方法随交接包提供。
实际取消命令、关闭窗口和 F3+T 重载均得到取消清单。重载保留已完成的 30 个 locale，未发布 ZIP。

前端生产冷入口在相同桌面、合成账号和 Chromium 空缓存下各运行三次。外部 JS 数量均为 18，
实际编码响应体为 886,434→890,683 字节。本轮面板重构以能力和状态收敛为主，沿用现有加载方式。
分类索引相同输入的中位准备时间在 200 项为 1.677→0.067 ms、1,000 项为 18.516→0.580 ms，测量范围为数据索引。

### 第二轮发布与剩余验证

| 仓库 | GitHub Actions 对应源码 |
| --- | --- |
| backend | `def7a28f03608afd3e186708e7602b3750d1b94d` |
| frontend | `2e14be341e338d81a419df8b52c495db6667264f` |
| exporter | `452941e6b8e77f84613fabb219b2cd8209d397f6` |

后端通过门禁后追加本台账和队列恢复文档。交接包的 `versions.json` 同时记录实际主分支、门禁源提交、真实游戏生产及消费提交、两份原包与发行 JAR 的 SHA-256。

1. 本轮沿用 generation 168 及既有密文设置、公开 ID、对象和 outbox 格式。客户端用现有 manifest v1，既有包版本可以继续解码。本轮 exporter 的可选 `errors_omitted` 记录未采样数量，公开摘要与完整本地诊断分别保存。
2. 先交付后端 API 和 Worker。所有鉴权实例连接权威 PostgreSQL，按实例确认就绪和双会话撤销。现有 Redis 兼容指针在滚动期继续发布。热请求增加一次主库读取，观察连接池、错误率和延迟。需要让所有评论附件都走新事务时，先排空旧 Worker，再启新 Worker。恢复队列仍按现有租约、死信和供应商回执复核。[授权版本](AUTH_AND_PERMISSION_VERSIONING.md) · [队列恢复](queue-recovery.md)
3. 全部 API 实例提供 AI 配置版本后再开放新前端编辑。旧客户端遇无版本写返回 428，旧 API 拒绝新字段。回滚时优先回退前端或 exporter。退回旧 API 会重新引入授权水位问题，应以新鉴权实例保护入口并评估配置编辑冻结。保留数据库、原密文、OSS 文件及队列卷。[配置读写和密钥](ai-translation-reliability.md)
4. 正式 Forge 安装器已成功安装，两个干净实例的正式加载器均识别对应的 remapped 0.10.2 JAR。无有效账号会话，独立实例入世界与产出 ZIP 待验。验收时记录实际登录后启动日志、同一 JAR 的 SHA、原包哈希，再走浏览器独立审核和匿名展示。已通过的真实三仓链使用开发客户端的原包。
5. 云 OSS、实际 OAuth、付费账单、跨主机 NATS、实体 GPU 与 Windows ACL 留待相应的部署环境。使用未修改的输入分别复核云端字节绑定及清理、OAuth 登录和退出、供应商回执、真实网络故障切换不重做业务写入、驱动对配方及模型的渲染、诊断文件的实际访问权限。普通项目修订和评论附件的待验行为见 R2-REVIEW1 与 R2-LOG2。

## 第一轮交接

## 起点与工作顺序

2026-11-21 用 `git ls-remote --symref origin HEAD` 核实三个远端均以 main 为默认分支。三份原始 checkout 均在单独的干净 work 分支，与下列阅读基线一致。北京时间 11 月 22 日交接前再次读取三个远端，默认分支和提交仍与表中记录一致。

| 仓库 | 本次开始的 main |
| --- | --- |
| exporter | `c61c8f952a8833b88a4c1aefa7a976efb0149528` |
| frontend | `e9948fde232581705fcedecbbf2a23312b4be726` |
| backend | `21724a42fd0dd84935fa0b4b7cf75c123a191500` |

M0 核实三仓和七个业务域。M1 优先处理可能丢失已确认消息的配置回滚、授权有效期及供应商数据边界。M2 按导入发布和配置读取的事务/页面边界收敛。M3 用单节点实际 JetStream 和隔离 PostgreSQL 检验两实例投递、长任务与本地降级。M4 在访客、合成管理员和普通编辑者的实际浏览器界面验证。M5 核对生产 ZIP、消费投影、包校验器和维护入口。M6 在独立 checkout 复核并记录发布与恢复条件。

验证机为 Linux amd64，cpuset 允许 5 个逻辑核，cgroup CPU 配额为 4 核，内存上限 16 GiB。初始 Go 1.26.6、Node 24.19.0/npm 11.17.0、JDK 17.0.21.1/Gradle 8.8，初始 Next 16.3.8/React 19.2.4。PostgreSQL 18.6、Redis 7.4.11、NATS 2.11.17 由本次固定镜像及独立数据库启动。游戏链路使用带文件存储的 nats-server 2.14.3。原包包括历史 Fabric 样本及本次在 Xvfb、Mesa 和真实 JEI 下运行的 Fabric 和 Forge 单人游戏输出。对象存储、SMTP 和 AI 供应商使用回环替身。

| 最终双加载器、隔离账号和完整原版包浏览器验收 | 完整源码提交 |
| --- | --- |
| Go API、Worker、真实样包和验收脚本 | `374ab58866010af4f28a027250aad7fc098c8e27` |
| Next 应用与 Chromium 测试 | `8c80944b99a8efad494eab8f9afbddbf01be43de` |
| 真实 Fabric / Forge 产包、0.10.1 构建和契约校验 | `b8c1b06a574ed3ac3bade52ba2661c0e444606e0` |

同一组源码完成了两种加载器的小样、账号菜单退出和 Minecraft 原版的单命名空间大包。大包是 57,547,904 字节的真实 Fabric 导出，SHA-256 为 `5dd343fb919848cafa4173b29c709a5c05ba39444ad973b27ffcad7b56ca4217`。浏览器断点续传，经真实 Worker 入库，由另一账号独立批准。数据库记录一个导入任务和一次审核，JetStream 的导入消息得到一次确认，零重投。匿名页面验证煤或木炭加木棍得到四个火把。火把 57 个实绘像素全部落在 32×32 的输出命中格内。实际公开的资源、配方图片及标牌网格可用交接包 `evidence/final-vanilla-game.json` 核对。大包只保留摘要与脱敏收据，两份可再分发的小样及输入随源码交付。

三次先前完整走通的小样组合为 `b777ad8 / 77b1ff5 / 0856ee5`、`b5586dc / 8d9e882 / 0856ee5`、`a39c175 / 8d9e882 / 1108a8e`，依次为后端、前端、生产端。首轮以直接注销请求验证撤销，后两轮实际操作菜单。真实点击只收发一次条件退出，响应无 Set-Cookie，随后 `/me` 为 401，访问收藏页要求登录。旧 1108a8e 大包的 SHA-256 为 `3706abc91269f686e69c16e79ee2a2222ac6db0354841556281e52560e55d0dc`，其资源、配方、像素内容和网格数值通过，火把在页面上的位置检查失败。原截图、旧断言及原因保存在 `evidence/before-jei-geometry/`。复核任一步都可通过源提交还原。

## 发现与证据

### 仍需核验外部条件或存量

| 编号 | 当轮状态与影响 |
|---|---|
| [Q2](#issue-q2) | P1 已复现，长任务重投及本地阻塞 |
| [A2](#issue-a2) | P1 数据最小化 |
| [A3](#issue-a3) | P1 已核实，异步翻译权限和可见性变化 |
| [D1](#issue-d1) | P1 依赖/CI |
| [Q4](#issue-q4) | P1 配置/容量 |
| [I6](#issue-i6) | P1 已复现，冷语言包写入后不可读 |
| [E4](#issue-e4) | P1 已复现，真实 JEI 图片落在错误槽位 |

### 已有处置或复验记录

| 编号 | 当轮状态与影响 |
|---|---|
| [Q1](#issue-q1) | P0 已复现，共享 stream 数据丢失 |
| [I1](#issue-i1) | P1 已复现，重复批准重写目录 |
| [I2](#issue-i2) | P1 已复现，公开配方图片不显示 |
| [A1](#issue-a1) | P1 已复现，到期权限缓存 |
| [U1](#issue-u1) | P1 已复现，后台局部故障及配置保护 |
| [U2](#issue-u2) | P2 已核实，搜索/资料文案及概率 |
| [E1](#issue-e1) | P1 契约门禁缺陷 |
| [E2](#issue-e2) | P1 诊断隐私，P2 打包 I/O |
| [I3](#issue-i3) | P1 独立复核，排队审核的现时授权 |
| [F1](#issue-f1) | P1 已复现，历史文件清理停滞 |
| [U3](#issue-u3) | P1 已复现，编辑邮件设置开启已关闭的 SMTP |
| [T1](#issue-t1) | 验证隔离 |
| [T2](#issue-t2) | 验证夹具授权发布 |
| [Q3](#issue-q3) | P1 配送状态与重复邮件 |
| [U4](#issue-u4) | P1 已复现，退出未确认 |
| [U5](#issue-u5) | P1 已复现，已知配置项显式为 null |
| [U6](#issue-u6) | P1 已复现，后台不同字段相互覆盖 |
| [U7](#issue-u7) | P1 已复现，跨标签页退出重试绑定 |
| [S1](#issue-s1) | P1 已复现，图表草稿外发 |
| [PERF1](#issue-perf1) | P2 已测，后台项目稀有词检索 |
| [H1](#issue-h1) | 维护性 |
| [E3](#issue-e3) | P1 已复现，特定原版方块实体模型缺项 |
| [I4](#issue-i4) | P1 已复现，支持版本的原版资料导入被拒 |
| [I5](#issue-i5) | P1 已复现，原生模型与网格被拒 |
| [T4](#issue-t4) | 验证夹具授权发布 |
| [T3](#issue-t3) | 可选大包测试事务 |

### 按编号查看处置证据

<a id="issue-q1"></a>
#### Q1 · P0 已复现，共享 stream 数据丢失

**证据**　候选 NATS 配置创建 stream。其他客户端收到 PubAck 后，候选配置保存失败会删除整个 stream。两个真实客户端在固定故障窗口观察到 stream 消失。

**处置与复验**　配置回滚只释放该候选连接和订阅。用原消息字节验证保留，检查旧配置仍工作。[队列恢复](queue-recovery.md)

<a id="issue-q2"></a>
#### Q2 · P1 已复现，长任务重投及本地阻塞

**证据**　300ms AckWait + 900ms 合成工作观察到两次业务入口。原 `DispatchBatch` 预领 64 项串行执行，本地路径忽略任务 deadline/开关。

**处置与复验**　比较正常长任务入口次数、续期、死信、本地任务开关、两 dispatcher 和不同 attempt 的租约。在持久化端维持业务幂等，供应商计费仍有独立窗口。

<a id="issue-i1"></a>
#### I1 · P1 已复现，重复批准重写目录

**证据**　同一修订连续两次普通批准，第二次目录代数由 2 变 3。HTTP、ZIP 和嵌入图标 Worker 分别实现替代和投影。

**处置与复验**　`publishCatalogRevisionsTx`，首次批准更新投影，重复请求只返回已发布状态。由 HTTP/PG 校验单次决策、目录代数、两种工作模式、归档及竞争。

<a id="issue-i2"></a>
#### I2 · P1 已复现，公开配方图片不显示

**证据**　浏览器直接访问 API 的 PNG 307 带 `same-site`，审核已经成功，图像请求被 Chromium 拦截。

**处置与复验**　复用 `anonymousPublicRasterRedirect`，只对确认可匿名读取的栅格图成功重定向设置跨源嵌入，签名重定向维持私有缓存。审核者预览和错误沿原规则。

<a id="issue-a1"></a>
#### A1 · P1 已复现，到期权限缓存

**证据**　无变更事件的自然到期不使固定 120s 权限快照失效。真实 PG/Redis 两实例读取角色、继承授权以及直接 allow/deny。

**处置与复验**　[权限及到期策略](AUTH_AND_PERMISSION_VERSIONING.md)。

<a id="issue-a2"></a>
#### A2 · P1 数据最小化

**证据**　翻译请求已有文本字段投影却序列化整份 job，正文又写入排队日志。

**处置与复验**　供应商边界按任务投影文本，持久任务专用于交付，排队日志不重复正文。合成请求及本地 TLS 供应商验证。[翻译与预算](ai-translation-reliability.md)

<a id="issue-u1"></a>
#### U1 · P1 已复现，后台局部故障及配置保护

**证据**　首屏同时读取 4 个后台域。dashboard 的独立 503 卸载全局编辑界面。Markdown、profile 及值为 JSON null 的站点品牌可将读取失败转成 200 默认值。

**处置与复验**　面板按需获取、仅在成功后挂载表单。配置管理器区分缺行和不可读行，更新在事务内复核。正常身份、故障和恢复用真实浏览器或 HTTP/PG 验证。

<a id="issue-u2"></a>
#### U2 · P2 已核实，搜索/资料文案及概率

**证据**　首页原来只向 mods 传 q。不同配方卡的候选字段和比较符处理有差异。

**处置与复验**　复用分类查询与展示组件。验证范围、未知/零概率、上限、输出数量、页面重试和多语言。

<a id="issue-e1"></a>
#### E1 · P1 契约门禁缺陷

**证据**　Go 样例测试要求 v6、非空模型和非零配方。当前 v7 真实包以及合法 templates_only 样本会被误拒。Python 某些检查在优化模式失效。

**处置与复验**　复用 exporter schema 与两份带出处的真实数据。保留按能力校验的历史解析器、几何、数量和绑定断言。

<a id="issue-e2"></a>
#### E2 · P1 诊断隐私，P2 打包 I/O

**证据**　Java 异常正文/文件系统绝对路径可写入 ZIP 诊断。ZIP 输出存在大量小写调用。

**处置与复验**　保留阶段、对象与异常类型，用回归核对私有路径。相同归档输入比较输出 bytes 和 write 系统调用。

<a id="issue-i3"></a>
#### I3 · P1 独立复核，排队审核的现时授权

**证据**　已认证的人工审核请求会等待目录版本锁。早期实现只在等待之前判断权限。事务开始时的 PostgreSQL 时间也可早于授权到期。

**处置与复验**　`catalogReviewerAllowedTx` 拿到目标锁后在同一连接读取会话、主体和有效角色/项目授权。撤销、自然到期、自审、重复决定与归档走同一检查。

<a id="issue-f1"></a>
#### F1 · P1 已复现，历史文件清理停滞

**证据**　过期文件的历史记录缺 endpoint/region 时，维护任务用仅含 db 的临时 Server 读取加密配置，正常配置恢复后仍留下 active 行。

**处置与复验**　五个临时 Server 调用改用已配置的维护入口。已记录的 bucket 优先。设置无法解密就回滚。相同测试在旧提交为 active，在 `c3f4dea` 及后续为 deleted 且只有一个待办。实际 PG＋本地 OSS 协议另测举报证据保留。

<a id="issue-a3"></a>
#### A3 · P1 已核实，异步翻译权限和可见性变化

**证据**　消费者取得任务后到预留费用/落库之间，发起人的权限和来源所有者、接收人或可见状态均可能变化。

**处置与复验**　`authorizeAITaskExecutionTx` 在两个边界重新读取当前事实。真实 PG＋本地 TLS 服务覆盖撤稿、收回授权、皮肤可见性与通知接收者变化，保留已预留但未知的供应商用量。

<a id="issue-u3"></a>
#### U3 · P1 已复现，编辑邮件设置开启已关闭的 SMTP

**证据**　正常编辑 SMTP 主机时旧客户端会提交 enabled:true。

**处置与复验**　表单保留服务器已读状态，使用模拟 API 的浏览器验收禁用仍为 false，本次验证无外发。

<a id="issue-t1"></a>
#### T1 · 验证隔离

**证据**　专用 PostgreSQL schema 的 HTTP fixture 共用 Redis 命名空间，独立测试在回环 IP 相互消费额度，整组运行中观察到 429。

**处置与复验**　为每组 fixture 划分 Redis namespace。保留真实限流。在 `f83a417` 重跑 11 个顶层回归及其子例通过（172.7 秒）。

<a id="issue-t2"></a>
#### T2 · 验证夹具授权发布

**证据**　审核角色矩阵直接改库赋权，两个刚完成上传的身份仍命中旧的 Redis 快照。旧运行的范围自审和全站自审两例未达到预期。

**处置与复验**　创建者获得测试授权后沿既有版本刷新入口发布。12 种角色在真实 PostgreSQL 和 Redis 中重新通过，耗时 50.69 秒。权限判断与自审断言保持原样。

<a id="issue-d1"></a>
#### D1 · P1 依赖/CI

**证据**　Go 旧编译器的调用图有标准库公告命中。JSON 扫描模式返回 0，让旧 CI 忽略命中。前端官方 npm audit 命中实际自托管 Next 与 sharp 依赖。

**处置与复验**　Go 1.26.11 与 CI 解析扫描结果。前端兼容版本门禁与剩余低危公告以各仓说明为准。库或函数可达并不能说明生产环境已遭利用。

<a id="issue-q3"></a>
#### Q3 · P1 配送状态与重复邮件

**证据**　Core-only 实例可能同时收到其他实例的 durable 任务。SMTP 在 DATA 后已受理，旧客户端会把后续 QUIT 失败也当作重试。

**处置与复验**　Core 用于广播、任务沿 durable 或数据库领取。既有 `processed_events` 登记邮件交付事实，未知 DATA 结果进入人工核对。回环 SMTP、两实例、PG＋NATS 有独立回归。

<a id="issue-q4"></a>
#### Q4 · P1 配置/容量

**证据**　旧启动可忽略已存 NATS 配置的解密失败。既有 stream 无容量水位报告。

**处置与复验**　已存配置不可读时沿启动就绪重试。新 stream 按字节限额拒收，保留旧消息。full 时 PG 意图不消耗常规失败预算。已有 stream 不受自动改配。[NATS 管理](nats-settings.md)

<a id="issue-u4"></a>
#### U4 · P1 已复现，退出未确认

**证据**　原客户端把 503 显示为已退出，重载可恢复旧会话。陈旧的 OAuth 回调或资料保存亦可能迟到。

**处置与复验**　[前端会话恢复](https://github.com/mcmods-cn/mcmods-cn-frontend)复用现有认证写入顺序，区别撤销已提交和仍待确认。根页及后台均可重试。

<a id="issue-u5"></a>
#### U5 · P1 已复现，已知配置项显式为 null

**证据**　在冻结源码用真实管理员 GET 含 `{"signatureMaxBytes":null}` 的设置，收到了 200 和默认值 256。Markdown 开关及站点名称的标准 JSON 解码同样吞掉了字段类型差异。

**处置与复验**　复用 `decodeOptionalSetting` 和写事务内的原记录检查拒收非可空字段的 null。读取时保留缺项默认、false 和声明可空的值，未知扩展字段沿用宽容解码。三种设置分别走正常 GET/PUT 和真实 PG，得到 503，原记录均保留。

<a id="issue-u6"></a>
#### U6 · P1 已复现，后台不同字段相互覆盖

**证据**　同一 OAuth 提供商内，编辑客户端 ID 的旧表单会把另一个管理员刚停用的开关再次启用。两名正常管理员在真实 PG 上依次提交旧 PUT，停用值由 false 变回 true。

**处置与复验**　`PATCH /api/v1/admin/config/oauth` 在现有事务锁内只合并实际更改的字段。兼容 PUT 共用保存入口。加密行中已知提供商或四种标量若为 null，GET/PUT/PATCH 均返回 503 且密文原样保留。不同字段并行保存、合法历史缺字段和扩展数值均已实测。前端在旧节点 405 或暂时 503 时保留草稿。

<a id="issue-u7"></a>
#### U7 · P1 已复现，跨标签页退出重试绑定

**证据**　在 Chromium 禁用 localStorage，A 标签的退出遇 503 后，B 标签新登录。A 随后的重试携带 B 的新 Cookie。同一页面可拒绝迟到回调，完整导航会丢失仅存在内存中的意图。

**处置与复验**　`POST /api/v1/auth/logout/if-current` 在撤销前核对原会话的不透明标记。更换账号或同账号重新登录返回 409，已匹配则撤销该会话和 Presence，延迟响应不清新 Cookie。真实 HTTP/PG 的八项回归在常规及 race 模式通过，含提交前及提交后 503。[会话回收与版本兼容](session-revocation.md)

<a id="issue-s1"></a>
#### S1 · P1 已复现，图表草稿外发

**证据**　Markdown 首次渲染 draw.io 块时即建立第三方 iframe，并发出图表 XML。

**处置与复验**　八种语言给出按图表预览的明确操作。草稿变动需重新选择，保留源码。真实 Chromium 与本地拦截的服务验证了同意前、更新后无 iframe。[安全索引](security-review-2026-11.md)

<a id="issue-perf1"></a>
#### PERF1 · P2 已测，后台项目稀有词检索

**证据**　百万条目中只有 100 条低热度命中，原计划为返回 41 个项目，用热度索引过滤了 999,360 条。原门耗时 4.10 秒，预算为 2 秒。

**处置与复验**　按同一过滤条件先取至多 256 个候选键。样本已满就沿原有热度/更新时间/ID 键集分页。保持精确 ID、类型、游标和并列顺序，数据与索引无需迁移。

<a id="issue-h1"></a>
#### H1 · 维护性

**证据**　历史计划给出过期代际和清库步骤，根目录审计 ZIP 完整重复历史文档。

**处置与复验**　README 分流运行与历史入口。旧报告及实测失败保持可追溯。[归档明细](../archive/history/README.md)

<a id="issue-e3"></a>
#### E3 · P1 已复现，特定原版方块实体模型缺项

**证据**　真实 `minecraft` 包有三次对象错误。信标、折跃门和刷怪笼的 renderer 读取已放置实体的世界状态，目录阶段构造的临时对象没有该状态。

**处置与复验**　exporter `1108a8e` 对这三种原版 renderer 保留索引身份、既有来源值和不可用空模型。Fabric 重导出由 159 个目录项、3 项错误变为 162 个目录项、零错误。Forge 的真实目标模块也得到 162 项。保留的 135 种模型变体、270 份 mesh/OBJ 在前后两个 Fabric 包中逐字节相同。

<a id="issue-i4"></a>
#### I4 · P1 已复现，支持版本的原版资料导入被拒

**证据**　57 MB 游戏包中，旧消费端拒绝了世界生成放置规则、带定制物品图标的进度、超平坦世界的结构列表及掉落池的合法字段。

**处置与复验**　在既有用途注册表按字段解析。新原包在 `d628165` 按数据库里的 16 种模板逐条投影，3.46 秒，未发现字段拒绝。235 个自然生成条目中 231 个含放置规则。1,091 个规范化掉落池、1,053 个已有原始定义逐值相等。进度图标只记录物品、数量、已有兼容字段及运行时栈标签是否存在，原始 SNBT 留在私有来源。

<a id="issue-i5"></a>
#### I5 · P1 已复现，原生模型与网格被拒

**证据**　36 份 Minecraft 模型含建模工具说明或分组，135 份网格使用 exporter 的 v1 面及 UV 坐标。旧的 `buildExportAssetPlan` 对这些真实输入返回未登记。

**处置与复验**　同一入口校验格式并投影渲染所需字段。两个全量包分别有 159 和 162 个方块实体，均含 135 种变体和 2,928 个面。与原数据逐项核对坐标、方向、UV 和边界，只省略与展示无关的编辑器字段。

<a id="issue-i6"></a>
#### I6 · P1 已复现，冷语言包写入后不可读

**证据**　16 MiB 加一字节的合成词典经正常上传形成修订，既有冷读入口随后报无效。

**处置与复验**　压缩前按 `encoding/json` 的实际编码和末尾换行计量，和读端共用 16 MiB 限额。在隔离 PostgreSQL 及回环 OSS，16,777,216 字节经独立审核后能冷读，多一字节则任务明确失败，原活动修订和词典仍可读取。存量检查与替换方法见[资产手册](import-asset-registry.md)。

<a id="issue-e4"></a>
#### E4 · P1 已复现，真实 JEI 图片落在错误槽位

**证据**　0.10.0 原包的火把输出命中格为 (99,23,16,16)，输出绘制框为 (-1,-1,116,40)。灰阶模板背景、独立图像和按钮数量均正确，但实际公开截图中火把出现在工作台中央。之前的 RGBA 检查只验证图片内容。

**处置与复验**　0.10.1（`b8c1b06`）从 JEI 材料原点及渲染器声明尺寸记录绘制框，底板与覆盖层保留在模板背景。在生产前端及回环 API 中重放新旧真包，旧火焰样本 50/50 个精确颜色像素在输出格外，新包 8/8 个在格内。实际宽槽、单独偏移的小绘图区及点击边界另测。旧来源恢复见[资产与审核说明](import-asset-registry.md)。

<a id="issue-t4"></a>
#### T4 · 验证夹具授权发布

**证据**　AuditOSS001 用 SQL 设置创作者头像授权，已缓存的旧权限让 11 个场景在上传时得到 403。

**处置与复验**　夹具沿现有授权版本发布入口创建或撤销权限。真实 API 的授予后上传为 201，撤销后为 403。19 个定向顶层测试通过。

<a id="issue-t3"></a>
#### T3 · 可选大包测试事务

**证据**　57,560,823 字节原版包包含 145 种语言、1,273,209 个词条字段。旧测试在写事务内解析并压缩所有语言，触发其 15 秒事务空闲限制。

**处置与复验**　实际 Worker 先在事务外准备语言，之后用独立事务持久化。在保持原限额的 `b29e7c6` 测试修正中，旧大包完整写库和重建 329.98 秒通过，含 2,084 个配方、14,933 个槽、18,239 个候选、145 种语言和 1,091 个掉落表。

## 已实测的主要入口

[游戏生成与消费](#recheck-1) · [浏览器至公开目录](#recheck-2) · [审核、配置与文件](#recheck-3) · [队列、缓存与邮件](#recheck-4) · [搜索、权限与供应商](#recheck-5) · [前端](#recheck-6) · [exporter 构建与契约](#recheck-7) · [后端运行镜像](#recheck-8) · [JEI 材料位置](#recheck-9) · [后端普通门与并发](#recheck-10)

<a id="recheck-1"></a>
### 游戏生成与消费

[双加载器真实样包与输入 SHA](../../../internal/httpapi/testdata/game-20261121/provenance.json)。Fabric 0.16.14、Forge 47.4.21、JEI 15.20.0.133，先前运行 `0856ee5` 和方块实体修复 `1108a8e`。0.10.1 在两种开发客户端用相同输入重新产包。几何修正后治理样本的背景像素及候选、数量和绑定保持一致。Fabric 检查创建失败自动重试、打包失败后恢复、客户端关闭和资源重载。Forge 检查手动取消、退出世界和客户端关闭。四个内置真实包（含历史 templates-only）走实际 Go 解码。产物可用 `go test ./internal/httpapi -run 'TestExportersForSupportedLoadersMatchRecordedPackages|TestExporterSamplePackageContracts' -count=1` 复查。

在对应仓库和上述提交上复查。

```sh
go test ./internal/httpapi -run 'TestExportersForSupportedLoadersMatchRecordedPackages|TestExporterSamplePackageContracts' -count=1
```

<a id="recheck-2"></a>
### 浏览器至公开目录

历史带来源的 Fabric 包及本次原样 Fabric、Forge 包均走过普通浏览器上传、202、持久 JetStream、独立批准和匿名展示。本次两包各自使用专用 schema，各产生一个导入、一个独立批准、一条配方、三个媒体、零项项目资源。两次都只有一次投递和 ACK。核对加载器、输入、输出、空槽和未知概率，496×248 PNG 与原图解码后逐像素相同。[复跑步骤](testing-isolated-environment.md#真实游戏包经浏览器和-jetstream-的验证)

<a id="recheck-3"></a>
### 审核、配置与文件

真实 HTTP/PG 测试覆盖审批重试、竞争审核、归档/退出、事务性目录失效和独立配置表单。在旧加密 OSS 设置恢复后，历史文件只产生一项删除意图。独立的 GR001 专项实际等待 600 秒签名到期，在两个 Worker 和原有 15 秒轮询下，在早一轮用时 620.68 秒、b5586dc 用时 619.56 秒、a39c175 用时 619.44 秒，均确认原始、封存、存储三种对象返回 404，原始删除一次、审计身份保留。分片完成与中断恢复另用真实数据库和本地 OSS 协议验证。15 KiB 的两份游戏包均为单 PUT。57,560,823 字节的早期原版包和 57,547,904 字节的最终 0.10.1 原版包均用普通浏览器实际验证分片。存储收到第 1、3 片后中断，恢复原上传 ID，仅补第 2、4、5、6、7 片。首次完成 201，重复完成 200。只绑定一个文件，前后端哈希一致，源和存储配额各计一次，预留归零。

<a id="recheck-4"></a>
### 队列、缓存与邮件

独立干净 `5a96d5c` 专项 `-race` 共通过 122 个顶层测试，零跳过。queue、querycache、app、config、mailer 全包，数据库与 HTTP 定向。含 PG、两实例、真实 Redis、文件持久化 JetStream、回环 SMTP，正常 ACK、重启、死信和容量拒发。该次 Go 版本为 1.26.6。修复版工具链的验证按最终源码另计。

<a id="recheck-5"></a>
### 搜索、权限与供应商

实际 Typesense 29.0 与 PG 验证重建、过期索引条目回库校验及多语言。最终 `374ab58` 在原装 Redis 7.4.11 用 `-race` 单独运行双实例 SSE 断连、冷启动及可选依赖的就绪/额度保护，两条回归均通过。AI 的供应商账单边界以本地 TLS 替身测，OAuth 及图表预览不联系真实外站。[八类信任边界复核](security-review-2026-11.md)

<a id="recheck-6"></a>
### 前端

`npm ci`、`npm run check`、`npm test`、`npm run build` 和 `npm run test:browser` 在冻结源码通过。最终检出 `8c80944` 的 npm 锁文件与已执行 `npm ci` 的 `8d9e882` 逐字节相同。在 409 项单元全部通过后，Chromium 默认门发现 291 项，290 项通过，1 项因缺少外部 ZIP 条件跳过。显式指定最终真实原版包后，对应像素文件 2/2、零跳过。全部九组原生 WebGL 场景使用 SwiftShader。早前 `8d9e882` 的 289/289 默认门收据也保留。真实 `npm run test:live` 另验登录、收藏、刷新、移动端换语言和退出，结束时数据库中剩余会话及本次收藏均为零。Docker 构建后的容器以 UID 1001 运行。[前端维护入口](https://github.com/mcmods-cn/mcmods-cn-frontend)

在对应仓库和上述提交上复查。

```sh
npm ci
npm run check
npm test
npm run build
npm run test:browser
npm run test:live
```

<a id="recheck-7"></a>
### exporter 构建与契约

JDK 17、wrapper 8.8 执行 `./gradlew --no-daemon --max-workers=1 --no-parallel --no-build-cache clean :common:test build`，34 项 Gradle 任务完成，60 项 JUnit 通过、零跳过。两个新加载器样本、三份历史包和完整原版包分别通过 47/47 条契约，合成样本 39/39，旧诊断回归 2/2。实际游戏为开发映射的 Fabric 及 Forge 客户端。分发 JAR 另行构建，独立启动器入世界及实体 GPU 未验收。

在对应仓库和上述提交上复查。

```sh
./gradlew --no-daemon --max-workers=1 --no-parallel --no-build-cache clean :common:test build
```

<a id="recheck-8"></a>
### 后端运行镜像

受管构建出口最初在 `go mod download` 因 x509 停止。官方 Go 镜像构建阶段现可通过可选的 BuildKit secret `proxy_ca` 临时追加组织 CA。未更改 TLS 验证或模块校验。独立提交 `bb40410` 的 Dockerfile 与治理分支 `1908a66` 相同。distroless 运行进程 UID 65532，`/ready`、`/api/v1/site/config` 均返回 200，真实 PG/Redis/NATS 就绪。逐项核对最终镜像，没有本次提供的 CA 和临时挂载文件。

<a id="recheck-9"></a>
### JEI 材料位置

两份 0.10.1 小样均有 10 个槽，同一真实输入的点击位置、候选、数量、顺序和绑定均与上一版相同。全部原版包按类别与配方 ID 核对了 2,084 个配方、70 个模板和 2,088 个模板槽；92 个绘制框得到修正。模板指纹按现有规则更新，部分合成配方的包内枚举序号也随游戏运行顺序变化。旧包继续按源修订访问。

<a id="recheck-10"></a>
### 后端普通门与并发

对最终检出 `374ab58` 运行 `go test -mod=readonly -p 2 -json ./... -count=1`、`go vet -mod=readonly -p 1 ./...` 及 `go build -mod=readonly -p 1 ./...` 均通过。Go 1.26.11 普通门顶层 1,423 项通过、826 项条件跳过，子项 1,058 项通过、368 项条件跳过。使用 `-race -p 1 -parallel 1 -count=1`、真实 PostgreSQL、Redis、JetStream 复核 HTTP/资料契约 18 项，队列、缓存、邮件分别 48、29、10 项。共 105 项通过、零跳过。隔离的旧代际库另验评论热度、日志脱敏和数据库函数的前向修复。

在对应仓库和上述提交上复查。

```sh
go test -mod=readonly -p 2 -json ./... -count=1
go vet -mod=readonly -p 1 ./...
go build -mod=readonly -p 1 ./...
```

外部只读检查在 `374ab58` 使用正常客户端。Modrinth 元数据与本地 `.mrpack` 生成通过。Minecraft 版本清单以及 Forge、NeoForge、Fabric、LiteLoader 来源通过。官方 NATS 发布包的 GitHub CDN 直连在建立 TCP 连接时被环境拒绝，该次测试失败，制品校验未执行。每次结果保存在交接包 `evidence/cross-repo-verification.json`。

全仓数据库门同时检查每个顶层用例和每个 Go 子项。`b5586dc` 启动全部 2,235 个顶层条目，93 组。2,192 个通过、32 个条件跳过、11 个失败，子项 1,893 个通过、14 个失败。11 个顶层失败均属于已闭环的 OSS001 授权夹具，原输出保留。随后在 `a39c175` 用真实 PostgreSQL、Redis、JetStream、Typesense、上一版原版游戏包和真实 JEI 按键映射跑完 93 批。发现并调用 2,249 个顶层测试，2,216 个通过、32 个条件跳过、1 个失败。子项 1,954 个通过。第 62 批的作者目录游标测试在启动服务前因缺少 `MCMODS_TEST_TYPESENSE_BINARY` 停止，另 29 项通过。补齐与官方 29.0 镜像字节一致的可执行文件后，在相同 `a39c175`、同一数据库以相同次序重跑原 30 项，顶层 30/30、子项 14/14 全部通过，耗时 120.998 秒。原失败用例用时 5.67 秒，在最终 `374ab58` 的独立 `-race` 运行用时 6.09 秒。首轮退出码 1、整批复跑退出码 0 分别保留。

`go list -mod=readonly -test -json ./...` 核对了 `a39c175` 与最终 `374ab58` 的 48 个本地包，1,519 个被跟踪的 Go、原生编译输入和模块文件逐字节相同。运行期读取的两个游戏 ZIP 已更新。`374ab58` 用 0.10.1 原版包另外执行删除后重建目录，耗时 266.01 秒，核对 145 种语言的 1,273,209 项词值、1,091 个掉落表、2,084 个配方、14,933 个槽位绑定和 18,239 个候选。两种加载器的新小包分别完成了前述浏览器和真实服务验收。逐例结果、条件跳过及单独复跑见交接包 `evidence/backend-gate-cases.json.gz`。

## 同条件测量

- 首页的首条模组标题位置（桌面 1365×840、手机 390×844）分别由 701→471 和 908→449 CSS 像素。后台总览初始管理请求由 4 个降至 1 个。两次都是同一组合成响应和生产版 Chromium 页面。原图、概念图与改后实拍见 frontend 的 `docs/ui/README.md`。
- PostgreSQL 18.6 的相同会话中建立 PERF036 的百万项目数据。按交替顺序对每个查询各跑三次 EXPLAIN ANALYZE。以毫秒计，数据库执行时间中位数为稀有词 2437.155→2.269，精确 ID 3302.275→1.400，普遍命中词 0.164→0.647，无结果 6.261→5.298。广泛命中需要额外的小样本探测。本机合成数据的结果不用于估算线上时延。
- 后台翻译管理在 5,103 个词条下，单页编辑框由 5,103 降至 50。同一 Chromium 的三个新页面从点击到可编辑分别用时 6061/8169/5238→650/123/124 毫秒。现有分页组件保留筛选、人工草稿与批量翻译范围。
- 70 个长导入排在通知前。基线 3.5 秒内未开始通知。相同合成负载的修订版一次用时 801 毫秒，首项导入仍在执行，其余 69 项保留待办。持久 JetStream 的 300ms ACK 窗口覆盖 900ms 工作时，正常续约将入口执行由两次降为一次。[队列设计、任务表与测量](OUTBOX_JETSTREAM_DESIGN.md)
- 同一真实 Fabric 世界与资料输入，世界生成由一次 620 毫秒的步骤拆为 694 步，最终实测最长 98.792 毫秒，阶段墙钟 650 毫秒。37 个非 manifest 成员逐字节一致。12 毫秒为软预算，单对象 codec 与其余需要游戏上下文的步骤仍可超时。
- 相同真实导出归档输入经缓冲后，ZIP 写系统调用从 3,937 降为 13。Forge 同样得到 694 步，但另一次 Forge 运行的最长步骤为 403.420 毫秒。两个加载器的运行条件不同，不能用来比较它们的性能。
- 评分重建的旧基线全套并发运行在准备千万条数据时超时。相同旧代码独立运行时 10 万、100 万、1000 万行的查询分别为 89.7 毫秒、632.0 毫秒、9.761 秒，且开发者评分的排除结果正确。本次未据此修改生产评分 SQL。

## 保留的边界

- Go 1.26.11 的 `govulncheck` 结果为零符号命中，另有五个模块层公告。Next 16.4.6、sharp 0.35.5 更新后，npm audit 仍报告四条低危依赖路径，来自同一 KaTeX 公告。exporter 查询了 52 个坐标，Minecraft 1.20.1 的十个宿主库共匹配 24 个公告。本次未在发布 JAR 中建立这些公告的直接可达路径。另七个直接依赖坐标在本轮查询无匹配。[安全审查](security-review-2026-11.md)
- 浏览器验证使用真实 Chromium 及桌面和手机视口。有头 Chromium 正常连续打开原版火把资料和配方，55 次媒体请求对应 55 个不同资源。默认无头 Chromium 被识别为爬虫，收到 429 后按响应的 Retry-After 等待再打开同一配方，像素检查通过。OAuth 同一字段的两次显式提交按数据库锁的提交顺序生效。云 OSS、真实 OAuth 和付费供应商账单、实体手机/显卡及多节点 NATS 集群属于部署环境的验证范围。
- 历史超限冷词典仍须在有权限的对象存储连接中核对解压字节，有本地原包的编辑者可重新上传并走原审核流程。JEI 类别重组和部分资料标准化也仍在数据库事务中，实际耗时依输入而定。普通站内目录、可编辑的八种语言和冷语言读取需要分别核算。
- 发行 JAR 单独核对 SHA。Fabric 在独立标准加载器中发现 exporter 与 JEI。该预检停在图形初始化。标准启动器没有已授权的离线会话，Forge 离线安装器缺少启动器配置及其清单的 13 个安装依赖和一个运行库。两种发行 JAR 的独立启动器入世界验收仍开放。
- 此批变更沿用 PostgreSQL generation 168、既有公开 ID 和导出协议。历史原包、人工资料和上线运行中的任务仍由原有归属及版本规则处理。已有 JetStream 使用运维设置，新建 stream 采用 256 MiB 且满时拒收。若主流与死信均满，应依恢复手册释放容量并核对事件、任务和供应商回执。

## 里程碑与维护入口

| 阶段 | 接手时可核对的结果 |
| --- | --- |
| M0 系统地图 | [七个业务域、实体、路由和权限](system-map.md)连接生产端、前端与后端权威入口。各仓 README 给出独立启动方法。 |
| M1 安全与契约 | Q1、A1–A3、I1–I3、S1 与 U5–U7 的证据见上表。两种加载器原包都有来源、哈希、真实浏览器、数据库和消息确认记录。 |
| M2 业务复用 | 增加资料来源先看 `publishCatalogRevisionsTx` 与目录来源投影。文件维护使用已配置服务的退休与补偿入口。新增管理项以其权限和读取成功状态确定可编辑条件。 |
| M3 队列与性能 | [八类任务及事务边界](OUTBOX_JETSTREAM_DESIGN.md)、[死信和交付恢复](queue-recovery.md)、[缓存键与失效](CACHE_KEYS_AND_INVALIDATION.md)对应真实服务验证。数据库、队列公平性及导出耗时保留原条件测量。 |
| M4 前端 | frontend 的 `docs/ui/README.md` 收录首页、后台、用户中心与导入进度的实拍和桌面/手机概念。另见 `docs/frontend-state-recovery.md` 的会话、草稿和重试边界。 |
| M5 exporter 和遗留资料 | exporter 的 `docs/contract-validation.md` 说明运行游戏、构建和契约回放。后端[归档索引](../archive/history/README.md)列出迁移或删除的历史报告、原提交及保留理由。分发 JAR 的独立启动器入世界仍待验。 |
| M6 组合验证 | 以本页最终三元组重放，在交接包 `versions.json` 查看三仓分支头及哈希。脱敏结果分开记录浏览器模拟 API、真实服务、真实游戏和未执行门禁。 |

## 发布、回滚与恢复

以下保留当轮步骤。当前操作使用[发布手册](../../../deploy/README.md)。

1. 记录当前的应用镜像、Go/Node/JDK 版本、数据库 generation、加密密钥版本、三方公开 origin，以及管理面板显示的 stream 及未交付/死信数。备份 PostgreSQL，用独立实例试恢复。保留对象桶、NATS 持久卷、账号和进行中的任务。工作分支上的提交供评审后发布。
2. 先发布后端与 Worker，使用 go.mod 指定的修订版编译器。先核实 /ready、公开目录、各管理配置的授权读取及无权账号的 403。旧前端仍能按原聚合接口读取设置。确认新版鉴权节点均能返回会话标记、接受条件退出及 OAuth 字段 PATCH 后，再发布前端。更新全部提供认证的 API 副本后，时间限定权限的缓存修复才全面生效。如需在更新期间维持严格的到期边界，把流量集中到新版鉴权副本。核对 outbox 最老未交付年龄、重试、stream 空间及死信，再恢复日常任务流量。
3. 用相匹配的前后端 origin 构建并发布前端，检查一次真实分类搜索、退出、后台单面板重试和公开 PNG 重定向。失败的私有配置应显示重试。使用两个身份验证独立审核，公开浏览器验证图片像素与目录。成功上传的 ZIP 在状态页应能区分导入和审核。
4. exporter 分发可独立进行。保留支持的 v1 manifest、v7 JEI 和历史包兼容规则，记录新包 SHA-256、生产提交及加载器。按两个加载器分别登记最终构建、真实产包与公开展示结果。
5. 回滚时优先回退前端或客户端 Mod。遇到后端问题先把流量收回到验证过的副本，保留 DB、WAL、队列与对象。全面回退至旧 API 会恢复旧权限、图片和队列行为，需要运维评估后执行。服务端暂时停用消费者须保留数据库发件箱。NATS 断开时先确认现有本地配送与数据库租约，当目标状态不明，先定位 event_id/任务/供应商交付记录，再通过权限受控的恢复入口重试。[队列恢复手册](queue-recovery.md)
6. 配置读取失败先检查部署时的设置加密密钥、连接和真实存储内容。保留原密文并用相应密钥恢复。在隔离副本验证后再处理遗留设置。已被业务事务墓碑标记的原包需等待签名到期、引用检查和对象删除任务。未知计费或邮件交付需要核对供应商记录，再决定人工恢复。[文件字节绑定](audit-oss-byte-binding-upgrade.md) · [翻译结算](ai-translation-reliability.md)

环境私密文件、浏览器 cookie、预签 URL 和原始调试日志不随发布物分发。
