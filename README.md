# MCMods-cn 社区后端与平台概览

MCMods-cn 帮助 Minecraft 玩家找到适合自己版本的资源、查询配方、加入服务器，也让创作者与社区一起补充资料。这个仓库负责账号与权限、资源检索、投稿审核、社区互动和后台任务。

| 文档入口 | 适用场景 |
| --- | --- |
| [📘 用户使用文档](docs/user-guide/README.md) | 玩家、创作者与站点管理员的图解操作指南 |
| [🛠️ 开发者文档](docs/developer/README.md) | 架构、本地启动、配置部署与测试规范 |

## 本地启动

在后端仓库根目录，用 Linux shell、[Go 1.26.12](go.mod)、Python 3.9+ 和本机 Docker 启动独立的 PostgreSQL、Redis 与 NATS。首次运行需要拉取镜像。

```sh
python3 -B tools/testing/isolated_environment.py --go "$(command -v go)" up
. .audit-test-environment/activate.sh
APP_ADDR=127.0.0.1:8081 FRONTEND_ORIGIN=http://127.0.0.1:3001 go run .
```

另开终端运行 `curl -fsS http://127.0.0.1:8081/ready`。结束时先按 Ctrl+C 停服，再运行 `python3 -B tools/testing/isolated_environment.py down`。[已有环境与手动初始化](docs/developer/local-development.md) · [测试与 CI](docs/developer/testing-and-ci.md)

## 仓库结构

| 位置 | 职责 |
| --- | --- |
| [main.go](main.go) · [internal/](internal/) | 启动服务，处理请求、持久化数据和执行后台任务 |
| [cmd/](cmd/) | 初始化数据库、诊断问题与维护数据 |
| [tools/](tools/) · [scripts/](scripts/) · [local-lab/](local-lab/) | 隔离测试、压测、审计与本地演练 |
| [deploy/](deploy/README.md) · [.github/workflows/](.github/workflows/) | 部署、恢复、持续集成与镜像发布 |

[数据库安装与恢复](docs/developer/configuration-and-deployment.md#数据库安装发布和恢复)使用 PostgreSQL 18.6，当前基线为 generation 184 (upgrade from 172, 173, 174, 175, 176, 177, 178, 179, 180, 181, 182, 183)。

配套仓库有 [社区前端](https://github.com/mcmods-cn/mcmods-cn-frontend) 和 [游戏资料导出工具](https://github.com/mcmods-cn/mcmods_exporter)。
