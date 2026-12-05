# ShareO 用户使用指南

这是一份面向日常使用者的本机运行说明。项目默认使用 macOS 宿主机服务，不会由 `make up` 自动启动 Docker 或 Colima。默认 Go/AI 端口为 `8080`/`8000`。

## 第一次运行

先准备 Go `1.26.11`、Python 3.12、`uv`、Homebrew PostgreSQL 17（含 pgvector）、Redis 和 MinIO。Go 服务使用 Chi v5 路由、pgx v5 / pgxpool 和 sqlc。然后在项目根目录执行：

```bash
brew install postgresql@17 pgvector redis minio
brew services start postgresql@17
brew services start redis
cp config.yaml.example config.yaml
cp .env.example .env
```

在执行 `make bootstrap-postgres` 前，先在本机 `.env` 中填写并核对数据库配置：

- 为 `SHAREO_DB_PASSWORD`（Go 应用角色）和 `SHAREO_AI_DB_PASSWORD`（AI 角色）分别生成并填写独立随机密码，例如各运行一次 `openssl rand -hex 24`。
- 用 `SHAREO_PG_HOST`、`SHAREO_PG_PORT` 和 `SHAREO_PG_DATABASE` 指定要初始化的本机实例与库名。Go 的 `config.yaml` 中数据库地址、端口、库名和用户名应与 `.env` 及 `SHAREO_DB_USER` 一致，密码留在 `.env`。如果显式设置 `SHAREO_AI_DATABASE_URL`，它也应连接同一实例与库名，并使用 `SHAREO_AI_DB_USER` 和对应密码。修改默认地址或端口时，需同步设置该 AI 连接串。
- 管理员默认使用当前系统用户名。若本机数据库要求显式指定管理员或密码，填写 `SHAREO_PG_ADMIN_USER` 或 `SHAREO_PG_ADMIN_PASSWORD`。

确认配置后执行：

```bash
make bootstrap-postgres
```

至少检查以下配置：

- `config.yaml` 中的 PostgreSQL、MinIO 和 JWT 配置是否适合当前本机环境；
- 用 `.env` 中的 `SHAREO_APP_PORT`、`SHAREO_AI_PORT` 修改脚本启动端口，已显式配置的 `SHAREO_AI_BASE_URL`、`SHAREO_AI_GO_BASE_URL` 要同步更新。直接启动 Go 时，进程环境中的 `SHAREO_APP_PORT` 优先，未设置则使用 YAML 端口；
- `.env` 中的 `SHAREO_INTERNAL_TOKEN` 如果已填写，必须是 Go 和 Python 共用的随机值；留空或保留示例占位符时，本机启动脚本会生成随机令牌并以 `0600` 权限保存到 `${SHAREO_LOCAL_STATE_DIR:-/tmp/shareo-local}/internal-token`。Go/Python 内部接口也会拒绝已知占位符，即使绕过启动脚本直接运行服务也不会把占位符当作有效凭证；
- 需要使用 RAG、Agent 或真实模型评测时，再填写 `SHAREO_AI_LLM_API_KEY` 等 Provider 配置。

不要把 `.env`、API Key、Token、个人图片或模型权重提交到 Git。

以上配置适用于原生开发入口。需要容器环境时，按 [Docker Compose 隔离试跑](operations/runbook.md#docker-compose-隔离试跑) 准备独立配置与数据。

## 日常启动与关闭

### 一键启动

```bash
make up
```

`make up` 会依次完成：

1. 检查并按需启动本机 PostgreSQL 17、Redis 和 MinIO；
2. 编译并启动 Go 服务和 Python AI 服务；
3. 预热图片模型、文本模型，并检查图片搜索、RAG、Agent readiness；
4. 通过后使用系统默认浏览器打开默认地址 `http://127.0.0.1:8080/home`；若使用非默认端口，请访问 `.env` 中 `SHAREO_APP_PORT` 对应的地址。

不希望自动打开浏览器时使用：

```bash
SHAREO_OPEN_BROWSER=0 make up
```

启动成功后也可以手动访问默认地址 <http://127.0.0.1:8080>。脚本启动的非默认端口以 `SHAREO_APP_PORT` 为准。

### 一键关闭

```bash
make down
```

默认会停止 Go、Python，以及由 ShareO 自己启动的 MinIO 进程；Homebrew 管理的 PostgreSQL、Redis、MinIO 等服务会保留运行，避免影响其他本机项目。需要同时关闭 Homebrew 服务时，明确执行：

```bash
SHAREO_STOP_BREW_SERVICES=1 make down
```

关闭不会删除 PostgreSQL、MinIO 或模型缓存中的数据。

## 常用 Make 命令

| 命令 | 作用 |
|---|---|
| `make doctor` | 检查 Go、Python、uv、本机依赖、端口、模型缓存和服务状态，不负责完整启动。 |
| `make logs` | 查看最近的 Go 和 AI 服务日志。 |
| `make local-infra-up` | 只启动 PostgreSQL、Redis 和 MinIO 等本机依赖。 |
| `make local-infra-down` | 停止由 ShareO 管理的 MinIO；Homebrew 服务默认保留。 |
| `make dev-local` | 启动本机依赖、Go 和 AI 服务，但不执行完整模型预热，也不自动打开网页。 |
| `make warm-ai` | 在服务已启动后预热模型并检查 AI readiness。 |
| `make check` | 执行 Go、Python、Shell 和公开文档检查；私有语料证据检查默认关闭。 |
| `make test-api` | 执行 HTTP API、聊天和 Agent 边界回归；测试账号和测试对象会按脚本清理。 |
| `make test-integration-auto` | 使用本机 PostgreSQL/pgvector、Redis 执行隔离集成测试，临时数据库保留供检查。 |
| `make reconcile-index` | 只读检查 PostgreSQL/MinIO 与 pgvector 派生索引是否一致。 |
| `make reconcile-index APPLY=1` | 将对账差异应用到索引；执行前先确认当前数据库和对象存储属于 ShareO。 |

## 评测与测试

日常使用只需要 `make up` 和 `make down`；修改代码或准备完整链路演示时，再按需执行：

```bash
make check
make test-api
make test-integration-auto
```

`make check` 默认检查公开文档、Git 工作树中的内部文档和危险私人路径。需要核验 47 张私有图片语料及其 Final Freeze 运行号时，执行 `SHAREO_ENABLE_PRIVATE_EVIDENCE=1 python3 scripts/check_docs.py`。

需要生成当前本机图片语料时：

```bash
make local-photo-seed CONFIRM=YES
make prepare-search-eval
make prepare-current-ai-eval VERSION=v2
```

`local-photo-seed` 会修改本机数据库、对象存储和向量索引，只在确认当前环境是 ShareO 专用环境时执行。完整 RAG/Agent 评测和 Final Freeze 证据归档属于历史评测流程，详见[评测规范](eval/README.md)和 [Final Freeze 归档](evidence/final-freeze/README.md)。

本机图片 seed 使用固定账号 `shareo_test`，密码只从 `SHAREO_TEST_PASSWORD` 读取；数据库的 `shareo_app`、`shareo_ai` 密码同样只从环境变量读取，当前本机值保存在未跟踪的 `.env`，不要复制到仓库。seed 会先快照并清空指定 MinIO bucket，再上传 `resources/static/pictures` 中的 47 张图片；完成后 bucket 只保留这批图片及其缩略图/中图派生对象，旧对象快照留在 `.local/shareo/local-photo-seed/`。

## Docker Compose

`make up` 使用 Homebrew 依赖。标准 Docker Compose 使用根目录 `compose.yaml` 和 `deploy/compose.orbstack.yaml` 引入的 PostgreSQL 17/pgvector、Redis、MinIO、Go 与 AI 服务。env 准备、启动、健康检查和停止步骤见 [Docker Compose 隔离试跑](operations/runbook.md#docker-compose-隔离试跑)。

## 常见问题

### `make up` 在 AI readiness 处失败

先执行 `make logs`，确认模型缓存、PostgreSQL/pgvector 和 LLM Provider 配置。没有可用 Provider 时，在 PostgreSQL、Redis 和 Go 会话校验正常的前提下，社区页面、普通私聊和非 LLM 搜索仍可运行，但完整 `make up` 的 RAG/Agent readiness 检查不会通过。

### 页面打不开

执行 `make doctor`，再确认 `.env` 中 `SHAREO_APP_PORT`（默认 `8080`）没有被其他程序占用。也可以对实际监听端口请求 `/healthz`。直接启动 Go 时，检查进程环境中的 `SHAREO_APP_PORT` 或 YAML 中的 `server.port`。

### Bot 没有回复

先确认 `make up` 完成、RAG readiness 为 ready，并查看 `make logs`。Bot 任务由 PostgreSQL outbox 和 Redis Streams 异步处理，重启 Go 服务后会继续补发，不要手工重复发送同一条消息。

## 项目边界

ShareO 是本地优先的项目，不提供生产级高可用、线上 SLA 或通用 Agent 能力。默认 Bot 使用 RAG；只有用户显式开启深度分析时才使用受限只读 Agent。部署与故障排查见[运行手册](operations/runbook.md)。
