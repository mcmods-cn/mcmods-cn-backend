# 后端共享密钥与轮换

同一登录和写入域内的 API、Worker、滚动替换进程和所有区域都应指向同一版本的 Secret。配置变更通过重启生效。进程能校验本机加载的材料和数据库中的设置密文，跨实例 Secret 版本一致性由部署方核对。切换前检查每个存活进程的 Secret 版本，包含尚未排空的旧进程。

`APP_SHARED_MODE=true`、`APP_REPLICA_COUNT>1` 或拆分角色都会开启共享校验。仅开发或测试环境的单进程 `all` 模式允许开发默认值和临时 RSA 签名密钥。启用 Yggdrasil 时，共享模式和 staging、production 都需要持久签名密钥。关闭反滥用功能后，匿名在线状态仍使用独立 HMAC 密钥。

| 用途 | 当前写入和读取 | 额外读取 |
|---|---|---|
| 会话和站点 Logo 委派 | `JWT_SECRET` | `JWT_SECRET_PREVIOUS` |
| 设置加密 | `SETTINGS_ENCRYPTION_KEY` | `SETTINGS_ENCRYPTION_KEY_PREVIOUS` |
| 验证码、匿名身份 | `ANTI_ABUSE_HMAC_SECRET` | `ANTI_ABUSE_HMAC_SECRET_PREVIOUS` |
| 表单、网络和设备指纹 | `ANTI_ABUSE_IP_HASH_SECRET` | `ANTI_ABUSE_IP_HASH_SECRET_PREVIOUS` |
| Yggdrasil 属性签名 | `YGGDRASIL_PRIVATE_KEY_BASE64` | `YGGDRASIL_PUBLIC_KEY_BASE64_PREVIOUS` |

每个变量也可加 `_FILE` 后缀传入挂载文件路径，例如 `JWT_SECRET_PREVIOUS_FILE`。每把钥仅选一种来源。文件内容与环境变量格式相同，大小上限 64 KiB，加载时去除首尾空白。对称密钥分别用独立随机值，建议各取至少 32 个随机字节并以十六进制表示。禁止在命令行、日志、工单或版本库中记录密钥。

## 滚动步骤

1. 保持 A 为当前写钥，在额外读取位置预置 B。逐进程滚动，确认所有读者均可读 A、B。测试跨副本会话、撤销、表单和已有设置读取。旧版本程序若不支持双读，先完成程序升级。
2. 交换两个位置，B 为写钥，A 只读。等待所有仍用 A 写入的实例和在途任务退出。反滥用固定窗口按两个来源累计使用量，匿名在线身份随新钥更新，旧在线记录按 TTL 过期。数据库会话、撤销与权限版本仍在每次认证时复查。
3. 轮换设置加密密钥时，按下节重封旧密文。其他用途分别等待旧签发会话、委派、挑战、表单、计数窗口和内容指纹过期。历史 IP 与设备哈希无法在没有原始标识的情况下直接换钥，有效限制须到期或由授权管理员完成替换，永久限制未处理前应保留旧读取密钥。
4. 验收通过后撤除 A 并再次滚动。在所有旧读取依赖解除前勿开始下一轮。需要回退时让所有读者继续接受 A、B，恢复 A 写入后反向重封设置，确认 B 写入的记录均已处理再安排撤钥。若密钥泄漏，优先阻止已泄漏凭据继续认证，并根据影响范围撤销会话。

## 设置密文清点与重封

通过同一数据库目标和设置密钥启动维护命令。它使用维护连接预算，不启动服务。先备份并核对目标，在旧写者退出后执行。

```sh
go run ./cmd/settings-rekey
go run ./cmd/settings-rekey --apply
```

默认模式只读检查，输出 `encrypted` 和 `previous_before`。显式应用时在同一事务中复核 schema，短暂阻止 `system_settings` 并发写入，只重封仍由旧钥保护的文档，再用当前钥校验全部密文。任何文档认证失败都会中止操作。默认超时一分钟，可用 `--timeout` 调整。更新后配置修订值会改变，管理员应刷新后再保存。

用仅含 B 的维护环境再次运行只读命令，确认文档数符合预期且 `previous_before=0`。若提交阶段连接中断，重新清点后再决定是否重复应用。不可改写的审计证据和历史备份仍依赖生成时的密钥，按保留期离线保存并演练恢复。

## Yggdrasil

当前密钥为至少 2048 位的 RSA 私钥，采用 PKCS#1 或 PKCS#8 PEM，再做 Base64 编码。额外读取位置只接受同样经过 Base64 编码的 PKIX 公钥 PEM。部署管理的签名密钥按上述步骤轮换，预置阶段仅分发 B 的公钥。标准元数据 `signaturePublickey` 始终给出当前公钥。重叠期间扩展字段 `signaturePublickeys` 顺序提供当前和备用公钥。仅支持单公钥的客户端应在切换时刷新元数据，必要时安排兼容窗口。

通过 `/api/v1/admin/config/yggdrasil` 的普通保存会保留原密钥来源。显式设置 `rotatePrivateKey` 或提交新私钥后由加密数据库文档管理签名，所有实例按数据库修订值加载。轮换会保留上一个公钥，确认客户端完成切换后单独提交带最新修订值和完整可写配置的 `retirePreviousKey=true` 更新。部署管理的备用公钥通过移除相应 Secret 引用退役。

## 跨区只读验收

每轮预置、换写和撤旧前后保存各自的发布档案和 UID 回执。以本轮可信摘要复查全部区域、控制器和实际 Pod。

```sh
python3 -B deploy/release/review-release.py current.json --archive-sha256 "$SHA" --context "$CTX" --environment multi-zone --journal rollout.jsonl --dependencies key-check.json
```

核对每区四个角色的 Secret 名称、UID、resourceVersion、Ready 数量与未退出写者，检查锁和每个 Job 的 UID、终态。各区同一逻辑版本的对象 UID 可以不同，必须与各自档案一致。签发系统还要独立核对材料版本和授权对应关系，脚本不读取密钥值。

由值班人员对照会话与任务存量、最长有效期、永久限制、外部写入清单和密文只读检查，在私有 `key-check.json` 填入 `clusterUID`、`changeId`、`observedAt`（最近 300 秒内的 Unix 秒）及与档案 `secrets` 匹配的 `secretVersions`。按实际剩余数量填写 `oldSessions`、`delegations`、`challenges`、`forms`、`rateLimits`、`fingerprints`、`permanentRestrictions`、`previousCiphertexts`、`externalWriters`。未知项保留为空，禁止假填零。任一依赖未清或证据缺失均阻止撤旧。完成跨副本登录、撤销、旧数据读取、新写入重读和回退演练，人工复核后再决定切换。只读检查不修改 Secret、锁或流量。
