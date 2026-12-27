# 认证与权限版本

## 四种版本

| 版本 | 权威存储 | 变化来源 | Session 影响 |
| --- | --- | --- | --- |
| `auth_version` | `users.auth_version` | 密码修改/重置、封禁、停用、强制退出等安全事件 | 撤销旧 Session |
| `permission_version` | `users.permission_version` | 用户角色、直接权限、编辑员 assignment、个人作者认领的生效/撤销 | Session 有效，用户权限缓存换 Key |
| `rbac_version` | `runtime_versions('rbac')` | 权限节点、角色模板、角色权限、优先级和拒绝规则变化 | 全站权限缓存换 Key |
| `project_acl` | `runtime_versions('project_acl')` | 团队成员、项目作者/团队关系和关系是否授予权限的变化 | 全站项目 ACL 缓存换 Key |

待审核或驳回且从未生效的作者认领/编辑员申请不会无意义增加用户权限版本。创建、提交或导入项目不改变任何权限版本。

## 请求如何确认当前权限

认证请求在 PostgreSQL 主库的一条语句内核对会话指纹、该会话的撤销及到期时间、账号状态和 `auth_version`，同时读取用户权限、全站 RBAC 和项目 ACL 的版本。密码重置或封禁会撤销旧令牌。单会话注销只影响该次登录。状态变更提交后才开始的请求能看到新状态。变更之前已开始的请求可能已使用旧快照，需要执行时再授权的操作仍须在业务事务中复核。

密码、邮箱和 OAuth 登录使用取得身份凭据时读到的账号版本。写入会话前，再次核对这一版本及账号启用状态。注册时在同一事务中创建账号、分配默认角色、消费验证码并写入首个会话。邮箱登录也在同一事务中消费未过期的验证码及写入会话。事务回滚后，仍然有效的验证码可再次使用。

GitHub 登录需要供应商返回有效的数值用户 ID。已有绑定按这个 ID 识别。初次绑定在用户授权读取邮箱时查询已验证地址，服务暂不可用返回 502，可保留原身份重试。未授权读取邮箱或供应商确认没有已验证地址时，可按既有站内占位地址流程开户。

浏览器从注册、密码登录和邮箱登录的 `data.user` 或 `GET /api/v1/auth/me` 的 `data` 读取 `permissionVersion`、`rbacVersion`、`projectAclVersion` 三个整数。已认证的请求同时返回可由跨域前端读取的 `X-MCMods-Permission-Version`、`X-MCMods-RBAC-Version`、`X-MCMods-Project-ACL-Version`。任一已观察版本变化时重新读取会话用户。访问仅提供前两项的旧后端时，客户端继续按这两项判断。OAuth 回调设置会话 Cookie 后重定向，浏览器随后从 `/auth/me` 获取版本。

三个授权版本和用户 ID 一起决定已解析权限的缓存键。

```text
authz:2:v{rbacVersion}:acl{projectACLVersion}:user:{userId}:p{permissionVersion}
```

稳定的权限结果可从进程缓存或 Redis 复用。权限解析合并普通角色、直接授予与拒绝及 `effective_project_access` 派生的项目角色。临时直接权限、临时角色绑定或继承的临时规则到期时没有新的数据库写入。它们的结果仅供发起这次查询的请求使用，其他并发等待者会各自重新读取。旧版本的稳定权限结果自然过期。

`REDIS_AUTH_SESSION_CACHE_ENABLED` 控制无效会话短缓存和读取后的注销标记检查。负缓存最长 5 秒，并受会话剩余时间与已配置的 `REDIS_AUTH_SESSION_TTL_SECONDS` 限制。有效登录每次均从主库核对。读取失败会区分凭据已失效（401）和存储暂不可用（503）。会话指纹用于构造缓存键，令牌原文留在认证边界内。

## 变化语义

- 编辑员通过/撤销、作者认领通过/撤销、管理员手工授予/撤销：递增相关用户 `permission_version`。
- 团队成员或项目作者/团队关系变化可能影响多人：递增 `project_acl`，所有实例下一次请求使用新 Key。
- 角色模板或角色权限定义变化：递增 `rbac_version`。
- 只有安全凭据或账号安全状态变化才递增 `auth_version`。

权限事务提交后仍发布兼容提示 `auth:user-version:{publicId}`、`authz:user-version:{userId}`、`versions:rbac` 或 `versions:project-acl`，保留原有 10 秒期限与传播失败信号。在同一个仍存在的键上，Redis 原子比较十进制 bigint，较晚到达的旧发布无法降低已有水位。键到期、驱逐或 Redis 重启可能丢失水位，当前程序从 PostgreSQL 选择权限结果，任何提示的值均不会授予权限。

权限节点的创建或更新与 `permission_audit_logs` 在同一事务中提交。权限组、用户权限等事务内变更也显式检查审计写入；审计编码或存储失败返回 500 并回滚业务变更，不留下没有对应审计的授权事实。事务已成功提交后，版本指针刷新失败仍返回既有 503 和 `committed=true`，不能把该响应当作事务已经回滚。

## 部署与回滚

API 和 Worker 共用当前数据库基线。在同一套匹配的数据库结构下启动提供认证的 HTTP/SSE 实例和发布安全版本的 Worker，检查 `securityVersions.refreshFailures`。恢复 Redis 后先确认已经提交的操作在数据库中的状态，再决定是否重试。恢复或回滚时使用与二进制匹配的数据库快照。[数据库安装、发布和恢复](../configuration-and-deployment.md#数据库安装发布和恢复)

第二轮在既有数据库上切换认证读路径时，旧实例仍可能使用过期的 Redis 正值。该轮的滚动切换顺序及兼容键回收条件保留在原版本记录中。[第二轮部署记录](https://github.com/mcmods-cn/mcmods-cn-backend/blob/d14e10b4dcdeab3c7e2277dd371efa0249888eb8/AUTH_AND_PERMISSION_VERSIONING.md#部署与回滚)

## 前端同步

响应暴露 `X-MCMods-Permission-Version` 与 `X-MCMods-RBAC-Version`。统一请求层发现版本变化后刷新 `/api/v1/auth/me`，无需重新登录。

可选认证区分“没有 Session”和“携带了失效 Session”。后者即使返回公开内容，也同时发送：

```text
X-MCMods-Auth-State: invalid
```

前端统一清除内存和本地认证状态；必须登录的接口仍返回 401。

## 启动种子与后台管理

后台配置汇总需要 `admin.config.read`。只有同时具有 `ai.read` 或 `oss.read` 的账号，才会读到对应的 AI 或对象存储配置字段。专用面板可以独立读取。

首次安装时，默认角色、初始权限和系统任务身份与数据库结构在同一事务中创建。初始 `banned` 角色包含 `account.banned` 标记和通配拒绝。后续启动只校验已安装结构，角色与授权沿用数据库中的当前值。角色调整使用后台权限管理入口。

启动 HTTP 路由时会一次读取已声明权限节点。已有节点保持其权限版本、名称和翻译。新增的声明按缺失项登记，不向任何账号授予权限。

系统任务身份禁用密码登录。交互式管理员由操作员显式运行 `go run ./cmd/db-initialize --bootstrap-admin` 创建，每套安装只允许成功一次。初始凭据由服务端环境提供，操作结束后应撤掉初始密码。[首次管理员设置](../configuration-and-deployment.md#数据库安装发布和恢复)

角色目录、角色详情和变量角色模板共用同一批量权限条目读取入口。角色创建和修改在事务提交前构造返回值，读取失败会回滚该次写入。父角色缺失、继承循环和非法授权返回 400。无法读取角色图或写入授权时返回 503。提交后的版本传播错误仍按本文的已提交状态处理。

额度通配符按同一优先级与具体程度规则解析。全局授权遇到更高优先级的额度域拒绝时，仍可单独授予具体数额。每个请求分别计算单文件、每日及总容量。权限查询返回的 `data.allowed` 和 `data.value` 均可区分允许、拒绝与有限额度。
