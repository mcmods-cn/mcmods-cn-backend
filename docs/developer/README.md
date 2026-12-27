# 开发者文档

[仓库首页](../../README.md) · [用户使用文档](../user-guide/README.md) · [当前版本与验收](design-notes/governance.md#当前版本与验收)

## 开始工作

| 目标 | 阅读顺序 |
| --- | --- |
| 在本机跑通一次请求 | [本地开发](local-development.md) → [环境变量样例](../../.env.example) |
| 找到要改的代码 | [架构与数据流](architecture.md) → [系统与权限地图](design-notes/system-map.md) |
| 提交前复查 | [测试与 CI](testing-and-ci.md) → [隔离实库测试](design-notes/testing-isolated-environment.md) |
| 发布或恢复 | [配置与部署](configuration-and-deployment.md) → [部署操作手册](../../deploy/README.md) |

## 专项设计索引

按问题查找设计依据、代码入口和复现步骤。涉及旧代际的说明保留当时适用范围，当前数据库操作从[安装与恢复](configuration-and-deployment.md#数据库安装发布和恢复)开始。

### 架构与基础设施

| 主题 | 专项说明 |
| --- | --- |
| 系统边界 | [系统与权限地图](design-notes/system-map.md) · [兼容边界](design-notes/COMPATIBILITY_BOUNDARIES.md) · [双 ID 架构](design-notes/dual-id-architecture.md) · [三仓验收台账](design-notes/governance.md) |
| 数据库 | [命名约定](design-notes/database-naming.md) · [派生函数修复](design-notes/database-function-repair.md) · [第 177 代记录](design-notes/database-177.md) |
| 查询 | [缓存键与失效](design-notes/CACHE_KEYS_AND_INVALIDATION.md) · [Typesense 搜索](design-notes/typesense-search.md) · [标签前缀索引](design-notes/catalog-tag-prefix-index.md) |
| 消息 | [发件箱与 JetStream](design-notes/OUTBOX_JETSTREAM_DESIGN.md) · [NATS 设置](design-notes/nats-settings.md) · [队列监控与恢复](design-notes/queue-recovery.md) |
| 存储和维护 | [对象布局](design-notes/oss-object-layout.md) · [密钥轮换](design-notes/key-rotation.md) · [操作日志保留](design-notes/OPERATION_LOG_RETENTION.md) · [服务器探测](design-notes/minecraft-server-probing.md) |

### 账号、权限与社区治理

| 主题 | 专项说明 |
| --- | --- |
| 身份 | [认证响应](design-notes/authentication-response-generation.md) · [第三方登录](design-notes/oauth-settings.md) · [会话撤销](design-notes/session-revocation.md) · [启动器会话](design-notes/YGGDRASIL_SESSION_SECURITY.md) |
| 授权 | [认证与权限版本](design-notes/AUTH_AND_PERMISSION_VERSIONING.md) · [项目权限](design-notes/PROJECT_PERMISSION_MODEL.md) · [角色分配审计](design-notes/PROJECT_ROLE_ASSIGNMENT_AUDIT.md) · [作者认领](design-notes/creator-identity-claims.md) |
| 反滥用 | [设计](design-notes/ANTI_BOT_DESIGN.md) · [配置](design-notes/ANTI_BOT_CONFIGURATION.md) · [内容提取](design-notes/anti-abuse-content-canonicalization.md) · [管理错误](design-notes/anti-abuse-administration.md) · [共享限流](design-notes/redis-rate-limiting.md) |
| 站务 | [后台信息架构](design-notes/ADMIN_INFORMATION_ARCHITECTURE.md) · [站务内容](design-notes/SITE_AFFAIRS_DESIGN.md) · [举报处置](design-notes/REPORT_AND_MODERATION_DESIGN.md) · [封禁与小黑屋](design-notes/BAN_AND_BLACKROOM_DESIGN.md) |
| 安全 | [项目内容保护](design-notes/CONTENT_PROJECT_SECURITY.md) · [信任边界复核](design-notes/security-review-2026-11.md) · [日志分享保护](design-notes/LOG_SHARE_SECURITY.md) · [用户屏蔽](design-notes/USER_BLOCKING.md) |

### 投稿、资料与自动维护

| 主题 | 专项说明 |
| --- | --- |
| 项目编辑 | [元数据导入](design-notes/project-metadata-imports.md) · [模组标识校验](design-notes/MOD_IMPORT_MODID_VALIDATION.md) · [审核预览](design-notes/project-reviews.md) · [资料与编辑权限错误](design-notes/profile-and-editor-errors.md) |
| 目录资料 | [公开来源](design-notes/public-catalog-source-policy.md) · [游戏包审核范围](design-notes/game-import-review-scope.md) · [资产登记](design-notes/import-asset-registry.md) · [导入结果通知](design-notes/import-result-notification-atomicity.md) |
| 版本管理 | [配方与资料版本](design-notes/RECIPE_VERSION_BINDING_DESIGN.md) · [更新日志](design-notes/project-changelogs.md) · [更新查找错误](design-notes/changelog-update-errors.md) |
| 自动化 | [项目自动更新](design-notes/PROJECT_AUTO_UPDATE_DESIGN.md) · [初始收录](design-notes/SEED_CRAWLER_DESIGN.md) · [任务租约](design-notes/seed-crawler-leases.md) · [AI 翻译与预算](design-notes/ai-translation-reliability.md) |

### 互动、通知与成长

| 主题 | 专项说明 |
| --- | --- |
| 评论 | [楼层分配](design-notes/COMMENT_FLOOR_DESIGN.md) · [Markdown 与附件](design-notes/COMMENT_MARKDOWN_EDITOR.md) · [蓝图与评论生命周期](design-notes/blueprint-and-comment-lifecycle.md) · [表情包](design-notes/STICKER_SYSTEM_DESIGN.md) |
| 收藏和消息 | [收藏夹](design-notes/favorites.md) · [整合包导出](design-notes/FAVORITE_MODPACK_EXPORT.md) · [项目关注](design-notes/PROJECT_FOLLOW_NOTIFICATIONS.md) · [在线与未读](design-notes/PRESENCE_AND_UNREAD_DESIGN.md) · [通知本地化](design-notes/SYSTEM_NOTIFICATION_LOCALIZATION.md) |
| 活动与奖励 | [玩家动作摄取](design-notes/ACTIVITY_INGESTION.md) · [用户统计](design-notes/USER_STATISTICS_DESIGN.md) · [任务奖励](design-notes/task-configuration.md) · [货币转账](design-notes/economy-transfers.md) |

### 测试、诊断与历史升级说明

| 主题 | 专项说明 |
| --- | --- |
| 测试工具 | [隔离环境](design-notes/testing-isolated-environment.md) · [数据库批次](design-notes/db-suite.md) · [分片上传恢复](design-notes/export-multipart.md) · [本地集群演练](design-notes/local-lab.md) |
| 负载 | [压测门禁](design-notes/load-testing.md) · [数据库观察器](design-notes/load-observer.md) |
| 数据检查 | [历史数据诊断](design-notes/audit-known-data-diagnosis.md) · [头像草稿](design-notes/audit-creator-avatar-drafts.md) · [对象字节维护](design-notes/audit-oss-byte-maintenance.md) |
| 资料审计 | [配方目录验收](design-notes/audit-recipe-catalog.md) · [配方归属](design-notes/audit-jei-recipe-ownership.md) · [翻译活动](design-notes/audit-catalog-translation-activity.md) · [本地化可见性](design-notes/audit-gr-r02-localization-risk.md) · [导入通知](design-notes/audit-import-notifications.md) |
| 旧版迁移 | [导入策略](design-notes/audit-catalog-import-policy-upgrade.md) · [标识与对象](design-notes/audit-identity-oss-upgrade.md) · [上传字节绑定](design-notes/audit-oss-byte-binding-upgrade.md) · [消息可见性](design-notes/audit-messaging-visibility-upgrade.md) · [日志脱敏](design-notes/log-redaction-upgrade.md) |

## 代码目录中的操作说明

- [部署与恢复](../../deploy/README.md)涵盖集群准备、资源预算、发布、告警和备份对账。
- [审核结果通知候选诊断](../../cmd/diagnose-review-result-intents/README.md)用于核对审核结果与通知记录。
- [供应商导入历史结果盘点](../../cmd/import-source-privacy-audit/README.md)用于检查旧导入结果中的隐私风险。

## 历史归档

| 要查的证据 | 入口 |
| --- | --- |
| 某次审计覆盖了哪些功能 | [全部审计记录](archive/audit/) · [全项目摘要](archive/audit/full-project-audit/00_EXECUTIVE_SUMMARY.md) · [问题登记表](archive/audit/full-project-audit/11_FINDINGS_REGISTER.md) |
| 某项整改当时如何验收 | [整改计划](archive/remediation/full-audit-remediation/00_MASTER_PLAN.md) · [逐项台账](archive/remediation/full-audit-remediation/01_FINDING_STATUS.md) · [最终报告](archive/remediation/full-audit-remediation/07_FINAL_REMEDIATION_REPORT.md) |
| 某个阶段实际跑过什么 | [十月复核](archive/audit/20261002/SUMMARY.md) · [续验记录](archive/audit/20261003/ACCEPTANCE.md) · [早期版本与路径沿革](archive/history/README.md) |

归档保留原有的提交、文件名、样本和命令，回看时请结合当时的版本。当前执行步骤以本页顶部的开发、测试和部署指南为准。
