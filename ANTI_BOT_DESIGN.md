# MCMods 分层反机器人与反滥用设计

## 架构与调用链

所有需要登录的写请求统一经过 `requireAuth / requirePermission -> serveProtectedMutation -> 业务处理器`。风控中间件负责动作分类、可信客户端 IP、账户状态、多维限流、表单令牌、挑战、内容指纹和统一结果；控制器只读取“强制审核”上下文，不重复计算风险。

公开 GET/HEAD 先经过 `botTraffic`。只读爬虫与写请求使用完全独立的预算，搜索引擎身份不会带来写权限。

主要服务集中在 `internal/antiabuse`：

- `Service`：统一风险评分、账户可信度、限制、审核额度和结果映射。
- `querycache.Cache`：Redis Lua 原子固定窗口计数；单实例开发环境使用有界、并发安全的本地降级。
- `NormalizeContent / SimHash`：精确与近似内容检测。
- 一次性表单令牌与可插拔挑战：内置可访问的算术验证，生产可切 Turnstile。
- `ClassifyCrawler`：UA 只用于候选分类；搜索引擎必须反向 DNS 后再正向解析回原 IP。
- 有界风险事件队列：HTTP 请求不等待风险日志落库；队列 2048 条，重复阻断事件按秒采样详情、按日聚合保留真实计数。

## 受保护动作

动作白名单包括评论/回复/编辑、私聊、举报、上传、点赞、收藏、关注、社区内容提交、Mod/整合包/插件/地图/服务器/蓝图/皮肤/作者/目录编辑与审核提交。未知写接口进入 `write.generic`，不会绕开保护。模组资料版本的新建、修改和删除仍属于 `review.submit`，但分别使用独立的限流作用域，避免其他审核写操作提前耗尽资料版本的交互额度。

评论使用数据库唯一幂等键和 PostgreSQL advisory lock；相同幂等键的并发请求只能创建一次。原评论处理器中“查询最近一分钟评论并硬编码 20 次”的旧数据库限流已删除，评论频率只由统一多维原子限流判定，避免重复规则和写事务内的额外计数查询。审核任务继续复用 `change_requests` 的“同对象仅一个 pending”唯一约束，避免重复队列项。

## 风险信号与结果

信号包括账户年龄、邮箱验证、等级、人工可信标记、历史风险分、活动限制、IP/网段/Session/设备、动作与对象频率、异常 UA、爬虫写入、蜜罐、表单过快/过期/重放、待审核数量、精确重复与 SimHash 近似重复。

统一结果：`allow`、`allow_with_log`、`moderation`、`challenge`、`delay`、`temp_block`、`deny`、`account_review`。默认阈值依次为 20/40/60/80/100，可由后台配置但必须保持有序。

高等级只放宽额度，不会取消权限、内容安全、重复检测或最大限流。放宽额度复用权限系统的数值变量：全局 `security.anti-abuse.rate_multiplier.<num>` 和 `review.submit` 专项 `security.anti-abuse.rate_multiplier.review_submit.<num>`。等级角色轨道可以为不同等级角色配置不同百分比，风控中间件从已经解析并缓存的 RBAC claims 读取，不增加数据库查询。可信用户不再由风控代码硬编码双倍额度，向上放宽统一由变量权限决定；新用户和高风险用户仍保留安全收紧。额度百分比仅作用于 burst/hour/day/object 计数，pending 审核上限保持独立。管理员避免被普通风险阈值锁出后台，但合法爬虫、白名单机器人和监控机器人始终只读。

## 内容检测

规范化顺序为 Unicode NFKC、HTML 实体、零宽/控制字符、大小写、URL 跟踪参数与片段、HTML/Markdown 标记、空白压缩。精确摘要为 SHA-256；近似摘要为三字符特征 SimHash，阈值以 0–1000 表示。

查询只查看有限时间窗口和最近 200 个候选，并使用用户/动作、对象和时间索引。并发精确重复先用 Redis/本地原子 claim 关闭“两次同时查不到指纹”的竞争；评论幂等请求由数据库约束负责，挑战重试不会被该 claim 误伤。

## 挑战、蜜罐与降级

表单令牌绑定用户、Session、动作、对象、IP、签发/过期时间，并在数据库中只保存哈希；消费是原子更新，只能成功一次。蜜罐字段名每次随机，屏幕阅读器不可见。挑战也绑定相同作用域且一次性消费。

Turnstile 网络故障或挑战签发故障时，高风险内容降级为人工审核，不会永久关闭全部写接口。仅单副本开发且关闭 fail closed 时可退到有界本地计数。共享模式、独立 API 或 Worker 强制 Redis 共享限流，运行故障返回 503 和退避提示，已确认超额返回 429。见[限流故障策略](CACHE_KEYS_AND_INVALIDATION.md#限流故障策略)。

## 合法爬虫

分类为 `verified_search_engine`、`allowed_bot`、`monitoring_bot`、`unknown_crawler`、`suspicious_bot`、`blocked_bot`。Google/Bing/Baidu/Yandex 候选必须通过带超时、缓存的反向及正向 DNS 交叉验证；失败降为可疑，不自动信任。管理员机器人使用至少 16 字符 Token（仅保存 SHA-256）并可限定 UA/IP。IP/CIDR 白名单和黑名单由后台管理。

`robots.ts` 和 `sitemap.ts` 允许公共目录，禁止后台、登录、私聊、用户设置、API 和无限筛选组合。robots.txt 仅是合作协议，实际安全仍由后端完成。

## 审核队列与限制

`review.submit` 和 `community.submit` 按可信度限制瞬时、小时、每日、对象次数及同时 pending 数。原有 change request 唯一 pending 约束负责合并竞争请求。`moderation` 结果会把评论和主要内容创建/编辑强制设为 pending。

管理员可配置动作冷却、强制挑战、强制审核、禁止评论/审核/上传、只读、临时/永久封禁；限制不能通过刷新 Session 绕过。自动处置优先 30 分钟可恢复冷却。

## 隐私与保留

IP、网段、设备、Session 都使用独立服务器秘密进行 HMAC；不存 Cookie、Token、完整请求头或原始 UA。内容指纹只存摘要和 SimHash，不复制正文。普通风控管理员只看到截断哈希，完整哈希需要 `security.anti-abuse.sensitive`。

事件、指纹和挑战与普通用户操作日志分表。默认事件保留 180 天、指纹 30 天；每 6 小时最多触发一次分批清理，每批 1000 条。按日聚合在原始事件删除后继续保留。
