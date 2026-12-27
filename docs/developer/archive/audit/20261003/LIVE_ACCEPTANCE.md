# 当前 Go 与 Next dev 的真实前后端联通验收

本文记录 generation 168 的历史验收。新环境使用[当前隔离验收工具](../../../design-notes/testing-isolated-environment.md)，旧范围缺少数据库创建时的所有权证明时保留供人工核对。

当时使用的 [live_acceptance.py](https://github.com/mcmods-cn/mcmods-cn-backend/blob/d14e10b4dcdeab3c7e2277dd371efa0249888eb8/tools/testing/live_acceptance.py) 编译 Go，并将
当前前端 app/components/lib/public 与运行配置（含根proxy.ts）复制到独立Next dev目录。统一输入常量同时用于拷贝和运行后校验。浏览器执行前端现有
`browser-tests/live-backend.mts`，登录、收藏和退出的项目 API 均访问真实 Go 与
完整 PostgreSQL 子库，没有替换项目 API 响应。此项与生产构建的受控 API 浏览器
夹具验收分开；Next dev 通过不能证明所有 production 页面完整联通。

## 环境与复现

要求 Linux、Python 3.10+（pidfd 支持）、Docker、项目对应 Go/Node/npm 与 Playwright
Chromium。安装与服务创建约束见[隔离环境说明](../../../design-notes/testing-isolated-environment.md)。
本次实际 Go 1.26.6、Node 24.19、Python 3.12.14；复用匹配锁文件的依赖和浏览器，
没有为该测试购买服务或使用真实供应商凭据。

以下命令在后端根目录运行。路径变量由执行者填写，均不得指向生产环境或现有用户
目录。`task_state` 必须是本工具新建或明确归属的隔离服务记录，不能用普通 DSN
替代；`live_scope` 必须不存在，位于两个仓库和 state 目录之外。

```sh
python3 -B tools/testing/isolated_environment.py --state "$task_state" up

# 新建明确可丢弃的前端副本，只复制安装输入。
mkdir "$live_copy"
cp "$frontend_repo/package.json" "$frontend_repo/package-lock.json" "$live_copy/"
npm ci --prefix "$live_copy"

GOMAXPROCS=2 python3 -B tools/testing/live_acceptance.py \
  --state "$task_state" --frontend "$frontend_repo" \
  --scope "$live_scope" --frontend-copy "$live_copy" \
  --adopt-prepared-copy all

python3 -B -m unittest discover -s tools/testing -p live_acceptance_test.py -v
```

已有本任务专属服务可复用其 state，跳过 `up`。已有匹配依赖且具正确所有者标记的
独立前端副本可复用，后续无需重复 `--adopt-prepared-copy`。不要把源仓库自身作为
副本，也不要覆盖其他任务的副本。工具不会删除未知文件；遇到 stale source、dotenv、
符号链接、锁文件/所有者不匹配会失败，需检查后选择新的专属目录。

`all` 创建随机子库、完整初始化/seed、编译、启动、执行浏览器并清理。也支持同组
参数的 `prepare`、`run`、`cleanup`，用于分阶段排查。`run` 始终重新核对持久化环境，
源码变化则重新编译；运行结束再次核对源码指纹，漂移不得算作当前版本通过。

## 安全边界、停止与恢复

父服务须有精确 owner 标签与回环映射；数据库、Redis、NATS 地址在任何启动前与
这些实际映射交叉核对。子库名、两份数据库 URL、nonce 命名空间和环境文件指纹
也重新验证，不能仅凭名字包含 test 认定可删。完整 schema 的 reset 仅作用于本次
新建的子库，不修改共享母库 schema。

生成随机合成登录密码、JWT/加密/HMAC 密钥，仅写入 0600 私有文件；目录为 0700。
清空外部供应商、SMTP 和付费入口配置，禁 dotenv，合成 schema 不含 AI/OSS 配置，
crawler 默认关闭。在 Go 启动前从当前源码提取 Minecraft 同步 advisory key，在子库
持有该租约；真实应用记录跳过竞争同步，从而本用例不会触发版本源外呼。
Next 与 Go 都只监听 127.0.0.1；浏览器只阻止外部媒体请求，项目 API 不受拦截。

OCT03-A-003 修复三个测试工具误用窗口：父缓存/队列与持久化子目标启动前校验；
已退出 npm/Docker leader 的存活后代仍按 session、nonce、starttime 和 pidfd 清理；
每次启动前原子替换 RUNNING/stopped=false 记录，最终停止凭据绑定本次 run ID。
旧成功凭据不能授权新运行清理或掩盖中断。独立交叉 probe 保留原 RED 和最终 GREEN；
15 个工具回归覆盖错误主机/owner/query override、私有环境、副本、子目标/命名空间、
旧凭据以及真实“leader 已退出、60 秒子进程仍存活”的停止行为。

正常结束向精确进程发送 TERM，必要时 KILL，再确认没有属于本次的存活成员。
失败或强杀使停止无法确认时，`cleanup` 拒绝删除资源；不得把旧结果改写成 true
绕过它。检查该私有 scope 的进程、nonce 与身份并明确停止后，重新执行相应诊断。
本工具不声称机器强杀后会在后台自动恢复。

仅清理本次 `mcmods:live_<nonce>:` Redis key、精确 subject 的独立 NATS stream 与
已记录随机 PostgreSQL 子库，确认各自不存在；不执行全局 flush，不移除父服务。
临时 Go namespace cleanup 文件写在私有 scope 内，finally 删除，不被 `go test ./...`
发现。完成全部使用后，父环境创建者可按精确 state 执行 `isolated_environment.py down`；
其他任务仍使用父服务时不运行此命令。副本/证据保留以便诊断，不递归删除未知目录。

## 实际验收与限制

本次还实际断言登录文档HTTP200、真实nonce CSP与配置的回环API origin，未输出nonce值。
本次真实用户旅程验证：匿名 me=401；登录=200 与 HttpOnly cookie；收藏创建=201，
刷新后仍存在；中文/英文切换、390px 布局；取消删除保留收藏；确认删除=204，刷新
后消失；退出=200、旧 cookie me=401，再刷新出现登录提示；浏览器 pageerror 为 0。

最终748行runner的r10整门退出0，浏览器1PASS、0SKIP、4.535秒；
runner源码SHA256为 `a79e920757a228584fab085082312a87b89b97c7be1d500fa7c80c168172c9fd`。
实际核对1211个Go源码、610个前端运行输入，运行后漂移均为空；业务提交后端
`55e6f63403fef01faaf9f0f0e16c3fd7cf57fa58`、前端`c6410b73b78b3a9ad9d60f568dda616a7f0cf894`。新副本起始只有package/lock安装输入，npm ci成功，
组件与proxy由本工具复制，没有人工预填。新二进制SHA256为
`5e362bfdf32675faea88841d3063c14bd0e854b6874b9b8348d693fa70ce0e5d`。准备阶段287 BASE TABLE和3 VIEW，最低250阈值保持。
五项旅程后计数均0；所属进程停止、子库不存在、44个Redis key和独立NATS stream清理完成。

OCT03-A-004来自全新r7副本的真实失败：登录成功后/user缺少SkinViewerCanvas模块，
收藏入口不可达；旧拷贝只枚举app/lib/public，漏了components及根proxy.ts。
旧r6浏览器通过记录保留，但606输入不证明这些额外文件与当前源码绑定。
修复后拷贝与最终校验统一610输入；7项原版文件系统回归均RED，新版GREEN，
根配置symlink和来源已移除的stale proxy拒绝，未知文件不删除。
当前精确live测试的nonce CSP/真实API旅程在全新r10通过；r9尝试跨父环境复用
副本被所有权守卫拒绝，随后新建匹配父环境副本，没有改写所有者标记。

r5浏览器曾通过，但整门因清理PermissionError失败，原stopped=false和exit1仍保留。
真实Linux内核复现：进程活跃stat与pidfd pin之后退出为未回收僵尸，environ读取被拒绝。
仅在已pin的pidfd可读、确认该精确进程退出时忽略读取错误；存活且不可读、未pin或
错误nonce仍拒绝。当时新增三项真实OS回归加原16项环境/live测试共19PASS、0SKIP；本次另加7项拷贝/指纹/拒绝回归，最终26PASS、0SKIP。
旧r5独立cleanup实际拒绝且未修改DB/namespace；最终已校验owner的父环境down
移除其剩余可丢弃资源，没有伪造旧成功凭据。早期r1–r4通过另保留版本证据。

完成所有测试后，本任务专属三个容器与精确Typesense进程已停止/删除；
原有三个服务的运行状态与启动时间不变。身份确认的临时测试凭据删除；
不满足身份条件的私有反例fixture保留，不删除未知文件。

本项不覆盖全部角色/模块、生产数据库健康、真实邮件/OSS/AI 语义或计费、长期故障、
浏览器之外的部署代理配置。不会因此将历史所有 partial 状态升级为通过。私有原始
命令、退出码、源码/二进制指纹和清理结果保留在任务证据中；秘密环境文件不提交。
