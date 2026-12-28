# 本地隔离实验

使用 Python 3.10+、Git、OpenSSL、Docker、kind 和 kubectl。`python -B local-lab/lab.py render` 只生成 Kubernetes List，不创建资源或访问外部服务。`deploy/overlays/local-dev` 用于离线检查，镜像标签 working-tree、网关 VIP 和证书由运行脚本在真实实验中替换。实验在本机创建带随机后缀的专用 mcmods-audit 集群，仅向回环映射 8443。不得将这套脚本用于共享集群。

从仓库根运行一次完整演练。`up` 完成首次冒烟，每场结束后的冒烟和 SQL 检查同时作为下一场的基线。路由、就绪边界、五种依赖中断、滚动、重复交付、Worker 终止、分片、代际共十二场。任一失败即停止，`observations.jsonl` 记录开始、结果和恢复点。

```sh
python -B local-lab/chaos.py suite
```

默认自动核对归属并清理，`suite --keep` 保留现场。按需用 `chaos.py routes`、`chaos.py outage nats` 等重跑单场，结束后用同一账号执行 `lab.py down`。状态目录 `~/.mcmods-audit-kind` 含专用 kubeconfig、访问凭据和 CA，禁止归档，只有去敏的观测结果可共享。创建中断且 UID 文件尚未写入时可运行 `python -B local-lab/lab.py recover`。核对创建意图、配置摘要、Docker 节点标签与独立配置读取的 kube-system UID，无法确认时拒删。

静态清单由 `python -B local-lab/lab.py snapshot` 生成，需 PyYAML。部署测试逐对象比对渲染结果。站点默认请求体上限 12 MiB，Logo 路径 8 MiB，合成 S3 使用独立域名。验证时分别发送等于上限和多一个字节的请求，后者应在网关返回 413。八个任务消费者和两个死信消费者必须逐一匹配流、名称、过滤主题和显式 ACK。

默认使用当前后端构建输入的 SHA-256、固定前端提交和 MinIO 源码提交。可用 `--api-sha` 或 `--web-sha` 指定固定的 40 位提交。前端已支持 `/api/live`、`/api/ready` 后，给 up 同时传 `--target --web-sha <提交>`。默认旧版 web 使用 TCP 探针。3 个 web、2 个 api、2 个 worker 使用各自角色，Worker 无业务 Service，安装和校验使用同一后端镜像。主库校验使用 generation 184 (upgrade from 172, 173, 174, 175, 176, 177, 178, 179, 180, 181, 182, 183)。

- smoke 对每个 API 校验搜索可用，检查强依赖、任务和死信流、所有后端的私有指标、单一有效快照、网关隔离、对象读回和只读 SQL 对账。outage typesense 还要求逐个 API 观察降级和独立恢复。boundaries 通过测试 sidecar 只改变 Ready，核对零端点的 503 和健康实例重启数。
- kill 在通知事务阻塞时仅强制终止自有 Worker。duplicate 用私有端口转发发送不同流序号的同一事件。generation 将逻辑备份恢复到随机命名的新库，负向代际修改只作用于副本，保留在一次性集群内供核查。
- 合成数据只使用 mcmods-lab 桶和专用名称。S3 驱动必须显式传 enabled=True，只有实验命令和单测创建实例。multipart 验证带签名的分片、断线后查询、条件复制、整包 SHA-256、按本轮摘要分别核对并清理源、目标和未完成上传。仅 `retry-` 前缀的一天内自动中止规则可覆盖测试上传。失败后保留私有清单，下次 multipart 先重试清理。MinIO 的 S3 兼容性不覆盖阿里云 OSS SDK 的签名、禁止覆盖和生命周期语义。继续独立运行 OSS 协议夹具及真实供应商隔离桶验收。任何临时 URL 或密钥都不写入观测记录。
