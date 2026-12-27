# 本地开发

[开发者导航](README.md) · [配置与部署](configuration-and-deployment.md) · [测试与 CI](testing-and-ci.md)

以下命令均在后端仓库根目录的 Linux shell 执行。先用 `go version` 对照 [go.mod](../../go.mod) 的 `toolchain go1.26.12`。两种环境任选一种，日常开发推荐使用隔离脚本。

## 用脚本创建独立环境

准备 Python 3.9+、本机 Docker 与可用的 `/var/run/docker.sock`。首次运行需能下载 Go 模块和固定摘要的镜像。脚本在随机回环端口启动 PostgreSQL 18.6、Redis 7.4.11 和启用 JetStream 的 NATS 2.11.17。

```sh
go version
python3 -B tools/testing/isolated_environment.py --go "$(command -v go)" up
. .audit-test-environment/activate.sh
go run ./cmd/db-initialize -verify
```

[环境脚本](../../tools/testing/isolated_environment.py)先创建专用库，再分别执行安装和首次管理员初始化。它同时生成随机密钥、Redis 命名空间和队列配置，设置 `MCMODS_SKIP_DOTENV=true`。管理员凭据仅在私有环境文件中查看，请勿把文件、终端输出或截图上传到仓库。

新开终端时重新执行 `. .audit-test-environment/activate.sh` 即可。也可只为单个命令加载环境，例如 `python3 -B tools/testing/isolated_environment.py run -- go test ./internal/config`。已有状态目录时先用 `verify` 核对归属。

## 使用自己准备的服务

1. 为本次开发创建空的 PostgreSQL 数据库和专用账号。按 [.env.example](../../.env.example) 准备本地 `.env`，设置 `APP_ENV=development` 和 `DATABASE_URL`，或填写 `DB_HOST`、`DB_PORT`、`DB_NAME`、`DB_USER`、`DB_PASSWORD`。连接串优先。先确认目标主机、库名和用途。
2. 为 `JWT_SECRET`、`SETTINGS_ENCRYPTION_KEY`、`ANTI_ABUSE_HMAC_SECRET`、`ANTI_ABUSE_IP_HASH_SECRET` 分别生成独立随机值。可每次在本机单独运行 `openssl rand -hex 32`，只将结果写入私有配置。没有启动器需求时可设 `YGGDRASIL_ENABLED=false`。
3. 在本机启动 Redis，配置 `REDIS_ENABLED=true`、`REDIS_ADDR` 和独立的 `REDIS_NAMESPACE`。启动带 JetStream 的 NATS，例如在专用空目录运行 `nats-server -js`，配置 `NATS_ENABLED=true`、`NATS_JETSTREAM_ENABLED=true`、`NATS_URL`、独立的 `NATS_SUBJECT_PREFIX` 和 `NATS_JETSTREAM_STREAM`。服务有认证时一并配置凭据。
4. 使用 [db-initialize](../../cmd/db-initialize/main.go) 安装并复核空库。普通开发账号缺少建表权限时，先由专用安装账号执行，再切换至应用账号。

```sh
go run ./cmd/db-initialize
go run ./cmd/db-initialize -verify
```

如需首位管理员，在私有环境注入 `SEED_ADMIN_PASSWORD`，可选指定 `SEED_ADMIN_EMAIL`，再单独运行 `go run ./cmd/db-initialize --bootstrap-admin`。只允许在已安装并通过校验的库上成功创建一次。完成后移除初始凭据。升级或恢复既有库请按[专门流程](configuration-and-deployment.md#数据库安装发布和恢复)操作。

## 启动并验证

```sh
APP_ADDR=127.0.0.1:8081 FRONTEND_ORIGIN=http://127.0.0.1:3001 go run .
```

在另一终端检查三个层次。前端联调时将 `FRONTEND_ORIGIN` 调整为浏览器实际使用的地址，区分 `localhost` 与 `127.0.0.1`。

```sh
curl -fsS http://127.0.0.1:8081/live
curl -fsS http://127.0.0.1:8081/ready
curl -fsS http://127.0.0.1:8081/api/v1/site/config
```

| 现象 | 先查什么 |
| --- | --- |
| `/live` 不通 | 启动日志、监听地址与端口占用。 |
| 存活但 `/ready` 未就绪 | 检查依赖提示、库名与结构指纹、Redis 开关、JetStream 和账号权限。 |
| 能浏览，收不到邮件或不能登录外部平台 | 隔离环境不提供真实供应商凭据。按[功能配置](configuration-and-deployment.md)选择测试替身或单独授权的测试服务。 |

## 结束本次开发

前台进程按 Ctrl+C 停止。用脚本创建环境时，确认不再需要其中的数据，再从仓库根运行以下命令并关闭已加载环境的终端。

```sh
python3 -B tools/testing/isolated_environment.py down
```

该命令核验标签后才清理自己的资源。自管服务按创建时的方式停止。需要保留备份或重建时，先读[隔离环境与失败恢复](design-notes/testing-isolated-environment.md)。下一步可运行[单元与集成测试](testing-and-ci.md)。
