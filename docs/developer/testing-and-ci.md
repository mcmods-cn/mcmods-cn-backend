# 测试与 CI

[开发者导航](README.md) · [准备隔离环境](local-development.md) · [CI 工作流](../../.github/workflows/ci.yml)

在后端仓库根目录执行命令。小范围单元测试可直接运行。全仓测试、竞态检测和 PostgreSQL 集成测试均应使用当前任务拥有的独立环境，部分 HTTP 用例会创建子库。

## 日常检查

```sh
go test -count=1 ./internal/config ./internal/database ./internal/security
go vet ./...
go build ./...
```

非 Linux 开发机可在单条命令前加 `GOOS=linux GOARCH=amd64 CGO_ENABLED=0` 验证 Linux 构建。运行测试要使用可执行目标二进制的系统。竞态检测另需支持的本机 C 工具链和 CGO。

## 基础测试与竞态检测

先按[本地开发](local-development.md)创建隔离环境。用子 shell 临时关闭需要额外授权的实库与负载用例，让应用 `DATABASE_URL` 仍指向专用回环库。

```sh
. .audit-test-environment/activate.sh
(
  set -e
  unset MCMODS_TEST_DATABASE_URL
  export MCMODS_RUN_DB_INTEGRATION=0 MCMODS_RUN_ACTIVITY_LOAD=0
  go test -mod=readonly ./... -count=1 -coverprofile=coverage.out
  go tool cover -func=coverage.out
  CGO_ENABLED=1 go test -race -p 1 ./internal/queue ./internal/querycache -count=1
)
```

上例最后一条用于局部复查。复现完整竞态门时在同一个子 shell 中运行 `CGO_ENABLED=1 go test -race ./... -count=1`。CI 为该任务单独创建和初始化 PostgreSQL。

## PostgreSQL 隔离集成测试

```sh
python3 -B tools/testing/isolated_environment.py verify
python3 -B tools/testing/isolated_environment.py run -- go run ./tools/testing/db_suite
python3 -B tools/testing/isolated_environment.py run -- go run ./tools/testing/db_suite -race
```

- [隔离脚本](../../tools/testing/isolated_environment.py)提供 `APP_ENV=test`、相同的 `DATABASE_URL` 和 `MCMODS_TEST_DATABASE_URL`，并开启 `MCMODS_RUN_DB_INTEGRATION=1`、`MCMODS_RUN_ACTIVITY_LOAD=1`。批次工具还检查目标文件、所有者标记和数据库身份。遇到不匹配先核对环境归属。
- [批次工具](design-notes/db-suite.md)按包发现用例并分批运行。按日志中的选择、启动和终态数核对结果。`SKIP` 须记录原因，选中却无终态时检查超时或中断。失败时可直接使用对应批次给出的重跑命令。
- CI 分别使用四个独立 PostgreSQL 18.6 服务，分片编号 0 至 3。复现某个分片时，保持同一提交和历史权重文件，例如 `go run ./tools/testing/db_suite -race -batch-size 5 -shards 4 -shard 0 -history tools/testing/db_suite/history.json`。一个批次中的所有子用例共享超时时间。
- 真实 Redis、JetStream、Typesense、浏览器和游戏包有各自的准备条件。需要具体样本、可执行文件或额外开关时，查阅[隔离验证手册](design-notes/testing-isolated-environment.md)。测试结束后按[清理步骤](local-development.md#结束本次开发)回收环境。

## 文档与辅助工具

更改路径时先搜索 Go、Python、Node、SQL、配置和工作流中的引用。安装基线、负载观察器、负载脚本和审计台账均有读取文档的检查。以下命令可单独复核这些约定。

```sh
python3 -B deploy/release/baseline.py
go test -count=1 ./cmd/load-observer ./tools/remediation/verify_findings ./tools/audit/database_inventory ./tools/audit/static_inventory
go run ./tools/remediation/verify_findings
node --test scripts/load-test-cli.test.mjs scripts/load-test-contract.test.mjs
python3 -B -m unittest discover -s tools/audit -p 'test_*.py'
```

打开 Markdown 预览时检查相对链接、目标标题、大小写和每幅 Mermaid 图。历史材料中的当时命令需结合原提交解释，当前执行入口以本页和[开发者索引](README.md)为准。

## 合并和发布前核对

| 工作流 | 通过条件 |
| --- | --- |
| [Backend CI](../../.github/workflows/ci.yml) | 工具与部署清单检查、`go mod tidy` 后模块文件无变化、全仓测试总覆盖率至少 27%、vet、build 和生产镜像构建。 |
| [数据库初始化](../../.github/actions/initialize-test-database/action.yml)与 CI 实库任务 | 仅对作业专属服务登记归属、安装结构。检查逻辑备份还原后的系统身份，重建并校验基线，核对升级用例与四个实库分片。另有独立的 Linux 全仓竞态任务。 |
| [真实服务](../../.github/workflows/real-services.yml) · [依赖审计](../../.github/workflows/dependency-audit.yml) | 专项检查依赖服务行为，`govulncheck` 核对可达漏洞并留存报告。 |
| [容器发布](../../.github/workflows/release-container.yml) | `v*` 标签或手动触发，先核对该提交的 CI、依赖审计和真实服务任务，再构建、扫描和签署对应镜像。 |

交付记录应写明提交、工具链、数据库代际、实际执行范围和未验证项。跨仓验收另附配套前端与导出工具提交、样本摘要及恢复证据。参见[验收台账](design-notes/governance.md#当前版本与验收)。
