# ShareO 运行手册

日常启动、关闭和常用 Make 命令请先看[用户使用指南](../USER_GUIDE.md)。本手册保留本机与 Docker Compose 运行、索引维护和故障排查；历史评测结果见 [Final Freeze 证据归档](../evidence/final-freeze/README.md)。

## 环境与配置

本机运行需要 Go `1.26.11`、Python 3.12、uv、Homebrew PostgreSQL 17（pgvector）、Redis 和 MinIO。Go 服务采用 Chi v5、pgx v5 / pgxpool 和 sqlc。pgxpool 使用 `database.max_open_conns` 限制连接总数，并自行回收空闲连接。旧配置中的 `database.max_idle_conns` 已弃用，可从配置中移除。AI 评测还需要当前配置的真实 Provider 及本机 47 条图片语料。复制 [`config.yaml.example`](../../config.yaml.example) 为 `config.yaml`，敏感配置只放在未提交的 `.env` 或环境变量中。默认 Go/AI 端口为 `8080`/`8000`。改变端口时，检查显式配置的跨服务 base URL 是否与生效端口一致。Compose env 模板将 Bot 最小重领空闲时间设为 `35000` 毫秒，故障注入时可显式覆盖 `SHAREO_AI_BOT_MIN_IDLE_TIME_MS`。

```bash
cp config.yaml.example config.yaml
cp .env.example .env
brew install postgresql@17 pgvector redis minio
brew services start postgresql@17
brew services start redis
make bootstrap-postgres
export SHAREO_INTERNAL_TOKEN="$(openssl rand -hex 32)"
```

不要把 API Key、Token、Cookie、Authorization header、代理凭证、个人照片、模型权重或原始 Provider 响应写入仓库。

## 本机启动

推荐使用宿主机 Go/Python 和本机依赖，启动顺序如下：

```bash
make local-doctor
make local-infra-up
SHAREO_OPEN_BROWSER=0 make up
```

`make up` 会加载当前 Go/AI 源码，按需启动由 ShareO 管理的进程，完成模型预热并等待 `/healthz` 和三个 capability readiness。`/readyz/rag` 与 `/readyz/agent` 均检查 `index_post` 和 `bot_tasks` consumer。单条 Bot 任务的进度可从 Redis Streams、outbox 和 AI 日志确认。停止项目进程可执行以下命令。

```bash
make down
make local-infra-down
```

常用排查：

```bash
make doctor
make logs
set -a; . ./.env; set +a
curl --fail "http://127.0.0.1:${SHAREO_APP_PORT:-8080}/healthz"
curl --fail "http://127.0.0.1:${SHAREO_AI_PORT:-8000}/healthz"
curl --fail -H "X-Internal-Token: $SHAREO_INTERNAL_TOKEN" \
  "http://127.0.0.1:${SHAREO_AI_PORT:-8000}/readyz/agent"
```

没有 LLM 配置时，RAG 和 Agent readiness 返回不可用属于受控降级；在 PostgreSQL、Redis 和 Go 会话校验正常的前提下，社区、普通私聊和非 LLM 搜索仍可用，不应把 AI readiness 失败误判为整个站点失败。

## 当前本机语料

本机图片不进入 Git。已有本机数据需要重建时，执行：

```bash
make local-photo-seed CONFIRM=YES
make prepare-search-eval
make prepare-current-ai-eval VERSION=v2
```

这会根据本机图片和 manifest 建立当前帖子、索引及评测输入；不会生成已退役的旧 Demo 数据。操作前确认当前数据库和对象存储属于 ShareO 本机环境。

## 检查与回归

```bash
make check
go test -race ./...
make test-integration-auto
make test-api
```

`make check` 默认检查公开文档、Git 工作树中的内部文档和危险私人路径。依赖本机 47 张私有图片语料与 Final Freeze 运行号的检查默认关闭，确需核验时执行 `SHAREO_ENABLE_PRIVATE_EVIDENCE=1 python3 scripts/check_docs.py`。

`make test-integration` 用于已经准备好的独立测试 DSN；它要求 `SHAREO_TEST_POSTGRES_DSN`、`SHAREO_TEST_AI_DATABASE_URL` 和 `SHAREO_TEST_REDIS_URL`，不会把跳过集成测试算作通过。`make test-integration-auto` 会创建一个带 `_test` 后缀的临时 PostgreSQL 数据库，测试结束后保留以便检查。`make test-api` 只通过 HTTP API 创建临时用户、帖子和合成图片，并在退出时清理测试对象，不重置业务数据。

运行 `make test-browser-smoke` 前，请准备 Playwright CLI 和 Chromium，使 `playwright-cli` 可从 PATH 找到，或通过 `PLAYWRIGHT_CLI` 指定 CLI 的可执行路径。使用试跑栈的回环地址及合成测试管理员运行。

## 当前评测与证据

单独运行评测：

```bash
make eval-post-search DATASET=.local/shareo/eval/post_search_v1.jsonl
make eval-image-search-local DATASET=.local/shareo/eval/image_search_local_v1.jsonl
SHAREO_RAG_DATASET=.local/shareo/eval/rag_qa_current_v2.jsonl make eval-ai MACHINE_ONLY=1
SHAREO_AGENT_DATASET=.local/shareo/eval/agent_tasks_current_v2.jsonl make eval-agent MACHINE_ONLY=1
```

统一运行并归档：

```bash
make final-evidence
```

当前代码默认评测集合为 38 条搜图（含 8 条 no-match）、32 条搜贴、30 条 v2 RAG 和 36 条 v2 Agent；证据目录的最新报告仍使用 v1 RAG/Agent 输入，不能混用两套指标。统一入口记录运行号、Git SHA、dirty 状态、Provider、模型 revision、数据集 SHA256、命令状态、质量指标和可取得的延迟；AI judge 另记录模型、Prompt SHA、双轮分数和人工复核条目。完整原始日志只留在 `.local/shareo/final-freeze/<run_id>/`；仓库中的 [`docs/evidence/final-freeze/`](../evidence/final-freeze/) 只保存脱敏汇总。

队列等待、回调、工具步骤等字段只有在现有日志能可靠取得时才记录；无法取得时标记 `unavailable`，不通过估算补齐。单条命令失败只执行一次，状态统一为 `pass`、`fail`、`blocked`、`needs_human_review` 或 `not_run`。

## Docker Compose 隔离试跑

根目录 `compose.yaml` 引入 `deploy/compose.orbstack.yaml`，组成 PostgreSQL 17/pgvector、Redis、MinIO、Go 和 Python AI 的标准 Docker Compose 栈。浏览器入口默认为 `http://127.0.0.1:18080`，其他服务只使用项目内网络。在仓库根目录执行以下命令，并按 [`deploy/env.orbstack.example`](../../deploy/env.orbstack.example) 填入独立随机凭据。

```bash
mkdir -p .local/shareo/compose
if [ ! -e .local/shareo/compose/.env ]; then
  install -m 0600 deploy/env.orbstack.example .local/shareo/compose/.env
fi
```

```bash
shareo_compose() {
  docker compose --project-name shareo-orbstack \
    --env-file .local/shareo/compose/.env -f compose.yaml "$@"
}

shareo_compose config --quiet
shareo_compose up --detach --build --wait
shareo_compose ps --all
curl --noproxy '*' --fail http://127.0.0.1:18080/healthz
```

`shareo_compose ps --all` 应显示 `postgres-init` 以退出码 `0` 完成，五个长驻服务处于 `healthy`。模型缓存使用独立命名卷，首次加载需要下载模型权重。可用 `shareo_compose --profile warmup run --rm ai-warmup` 先填充该卷。LLM 地址和密钥默认留空，此时 Bot 提示 Provider 不可用，RAG 和 Agent readiness 为降级。做固定响应验证时，将 LLM 地址指向同一试跑网络内的测试服务。

Go、AI 和 MinIO 镜像的运行身份为 UID/GID `10001:10001`，运行日志由 Compose 收集，Go 的静态文件从镜像读取。新空卷从镜像初始化目录权限。沿用旧镜像以 root 写入过的模型卷或 MinIO 数据卷时，先停栈并备份，再在离线迁移中赋予 UID/GID `10001:10001` 对 `/models`、`/data` 及其现有内容的读写权限。

需要与已有试跑并行验收时，使用隔离参数：`SHAREO_ORBSTACK_APP_PORT` 指定不同宿主机端口，`SHAREO_ORBSTACK_VOLUME_PREFIX` 指定独立卷前缀，`SHAREO_ORBSTACK_APP_IMAGE`/`SHAREO_ORBSTACK_AI_IMAGE`/`SHAREO_ORBSTACK_MINIO_IMAGE` 指定独立镜像标签。`--profile fixture` 会启动不发宿主端口的 `llm-fixture` 服务；将 `SHAREO_AI_LLM_BASE_URL` 设为 `http://llm-fixture:8000/v1` 即可走本地固定响应。完整隔离试跑、验收结果和 3 分钟演示见 [隔离演示](orbstack-demo.md)。

试跑仅使用合成账号、合成图片和试跑卷。暂停时执行 `shareo_compose --profile fixture stop`，保留卷以便继续验证。恢复时执行 `shareo_compose --profile fixture up --detach --wait`。

## 低内存 VPS 部署

> 分阶段性能与激进资源优化计划（方案 A+）见 [低内存与性能深度优化设计](../design/low-memory-optimization.md) 与 [ADR-010](../adr/ADR-010-low-memory-performance-architecture.md)。当前 **Stage 0–4 与 Stage 5.1 真实 LLM 评测已完成**：
> - `deploy/compose.low-memory.yaml` 默认使用平衡配置。PostgreSQL 使用 `shared_buffers=128MB`、`effective_cache_size=512MB`、`work_mem=4MB`、`maintenance_work_mem=64MB`、`max_connections=35`、`max_wal_size=384MB` 和 `wal_compression=lz4`。Redis 使用 `--maxmemory 128mb`、`volatile-lru` 和 AOF 重写。Go 应用使用 `GOMEMLIMIT=256MiB`、`SHAREO_DB_MAX_OPEN_CONNS=16`、`SHAREO_REDIS_POOL_SIZE=12`、`SHAREO_LOG_LEVEL=info` 和 `SHAREO_DISABLE_ACCESS_LOG=true`。AI 图像塔空闲卸载时间为 `SHAREO_AI_IMAGE_TOWER_IDLE_UNLOAD_SECONDS=300`。全部容器统一启用 `json-file` 日志轮转（`10m × 3`）。
> - 低内存部署为 Go 和 AI 各保留 30 秒停止宽限。Go 同时解码和缩放的源图合计最多 2400 万像素，等待期间取消请求会释放排队名额。该预算不限制进程 RSS，发布验收仍需记录并发上传、模型冷启动和同机可用内存。
> - 对象清理改由 `upload_cleanup_tasks` 持久重试；Redis Streams 由后台执行消费组安全 `XTRIM MINID` 裁剪；会话未读计数、Bot outbox 终态索引与 `halfvec` HNSW 表达索引由 `009`–`011` 维护（`002`/`005` 已在检测到 `*_halfvec` 索引存在时跳过旧全精度 HNSW 重建）。
> - 文本编码器按 Stage 5.1 真实 LLM 评测裁定**维持 FP32 `bge-small-zh-v1.5` 默认**；如需在极端内存受限环境试验混合精度动态 INT8 离线包，可在宿主机 `export` 环境执行 `scripts/quantize_text_encoder.py`（默认 `--preset mixed` 保留 `Attention` 为 FP32，亦支持 `conservative`/`full` 与 `--exclude-node-patterns`）并通过 `SHAREO_AI_TEXT_ARTIFACT_DIR` 挂载。
> - Go 运行镜像已切换为内嵌静态资源的 `FROM scratch`（内置 `-healthcheck` 与可写 `/tmp`）；多实例水平扩展时须显式配置 `SHAREO_MULTI_NODE_PRESENCE=true`。

低内存配置保留原有 Web、Bot、正文检索及语义搜图。建议先用 RN50，并在新部署前测量整栈
峰值。原版 Compose 命令继续使用原 ViT；两种图片模型各有独立的 pgvector 表。
在开发机的独立 Python 3.12 环境准备导出依赖，沿用 `ai-service/uv.lock` 的运行依赖，
另装 `onnx==1.21.0`。导出 RN50 还需要 `cn-clip==1.6.0` 与适配开发机 PyTorch 的
`torchvision`。将生成的目录传到 VPS，模型产物无需放入 Git。

```bash
PYTHONPATH=ai-service python scripts/export_image_encoder.py rn50-onnx /absolute/path/rn50
export SHAREO_IMAGE_ARTIFACTS=/absolute/path/rn50

shareo_lowmem() {
  docker compose --project-name shareo-lowmem --env-file .local/shareo/compose/.env \
    -f deploy/compose.orbstack.yaml -f deploy/compose.low-memory.yaml "$@"
}

shareo_lowmem config --quiet
shareo_lowmem up --detach --build --wait
shareo_lowmem exec -T ai-service python -m app.commands.reconcile_index
shareo_lowmem exec -T ai-service python -m app.commands.reconcile_index --apply
```

已有数据库从原版切入时，在 `up` 前运行一次同项目的
`shareo_lowmem run --rm postgres-init`，应用增量迁移。首次部署由 Compose 启动初始化服务。
等待对账中的图片补建队列排空，再重复 dry-run 确认差异清零。RN50 默认阈值为 `0.48`，
来自项目开发集的本地对照。使用备用 ViT INT8 时，以 `vit-int8-onnx` 重新导出模型目录，并
设置 `SHAREO_IMAGE_BACKEND=vit-int8-onnx` 与 `SHAREO_IMAGE_SEARCH_SCORE_THRESHOLD=0.39`。
保留 PyTorch 但启用单路推理时，设 `SHAREO_IMAGE_BACKEND=torch` 和阈值 `0.39`，
模型目录可指向已有 RN50 产物，PyTorch 路径不会读取该目录。
回到原版时在同一 Compose 项目只传基础配置，重建 app/AI 容器，再运行索引对账补齐期间变更。
短测完使用该项目的 `stop`，保留卷供检查。

### 发布镜像与上线核对

从 `main` 手动运行 [ShareO VPS release](../../.github/workflows/release-vps.yml)，指定图像后端及图像、BGE 模型清单的 SHA-256。工作流构建 Linux amd64 镜像，并上传 `shareo-vps-<commit>` 产物。使用其中的 `release.json` 核对提交、镜像摘要、后端、阈值及模型清单；按 `compose.orbstack.yaml`、`compose.low-memory.yaml`、`compose.r2.yaml`、`compose.release.yaml` 的顺序叠加配置，最后一层固定镜像摘要。环境文件与模型包单独保管。

在 VPS 上使用该部署的项目名和配置文件检查 `docker compose ps --all`。确认 PostgreSQL 初始化退出码为 0、长驻服务健康、实际容器镜像与清单匹配、挂载的两份模型清单哈希一致。Go 的 `/healthz` 从宿主机的回环端口检查。AI 的 `/readyz` 从容器内检查，预期 Redis 和 PostgreSQL 均为 `connected`。若使用私有 HTTPS 代理，用配置的主机名和受信任证书验证首页及 `/healthz`。

低内存发布明确设置 `SHAREO_AUTH_L1_TTL_SEC=0`。验收时用同一会话验证 REST、WebSocket 以及登录到期后的拒绝访问。用测试帖检查 WebP 各尺寸、带 ETag 的 304 和撤帖后的 404。旧版返回的图片可能仍在客户端缓存一天。

旧库升级前先在副本上验证备份还原与写入暂停时间。初始化脚本在建库后用一个事务执行角色变更、001–011 和授权，单次等锁超过 5 秒就回滚。新建的空库会保留。回填和索引构建期间可能一直持锁，应在维护窗口执行。

仅更新应用且数据库结构兼容时，先保留上一版四层配置、镜像摘要、模型清单和环境文件引用，核对回退镜像在本机可用。沿用原项目名、数据卷和私有 R2 配置，仅对变更服务执行 `up -d --no-deps --no-build`。回退时切回上一版的四层配置与模型目录，对同一组服务重复操作，复查实际镜像、登录、图搜、Bot 和图片读取。不要启动初始化服务或切换到开发版 MinIO。

2026-12-12 的 VPS 核对覆盖 `82c79cb`。五个服务的镜像匹配发布清单，图像后端为 `vit-int8-onnx`、搜图阈值为 `0.39`，文本编码器为 FP32 BGE。两份已挂载的模型清单哈希匹配。Go、AI 和私有 HTTPS 探针通过。浏览器 WebP 上传和缩略图、搜索、Bot、外部 LLM、R2 读写、负载下的内存峰值与搜索 P95 仍待业务验收。

### 使用私有 R2 桶

先创建独立的 R2 Standard 私有桶，生成仅限该桶读写的 S3 凭据。将下列变量写入
`.local/shareo/compose/r2.env`，权限设为 `0600`。端点填 S3 主机名，例如
`account-id.r2.cloudflarestorage.com`，省略协议和路径。

- `SHAREO_R2_ENDPOINT` 与 `SHAREO_R2_BUCKET`
- `SHAREO_MINIO_ACCESS_KEY` 与 `SHAREO_MINIO_SECRET_KEY`，值分别为 R2 的 Access Key ID 与 Secret Access Key

采用独立项目、应用端口和卷前缀试跑，避免测试数据库中的图片路径指向已有 MinIO 项目。
第二个环境文件使 R2 的凭据覆盖同名的本地 MinIO 凭据。

```bash
shareo_r2() {
  SHAREO_ORBSTACK_APP_PORT=18081 SHAREO_ORBSTACK_VOLUME_PREFIX=shareo-r2-test \
  docker compose --project-name shareo-r2-test \
    --env-file .local/shareo/compose/.env --env-file "${SHAREO_R2_ENV_FILE:-.local/shareo/compose/r2.env}" \
    -f deploy/compose.orbstack.yaml -f deploy/compose.low-memory.yaml \
    -f deploy/compose.r2.yaml "$@"
}

shareo_r2 config --services
shareo_r2 up --detach --build --wait
```

服务清单应包含 Go、AI、Redis、PostgreSQL 和初始化服务。通过 ShareO 上传并审核合成图片，
验证原图、缩略图和搜图索引。使用 `shareo_r2 stop` 暂停试跑。
ShareO 将 R2 请求和上传字节记在 PostgreSQL 中。每个端点和桶累计最多
20,000 次 A 类请求、200,000 次 B 类请求、2 GB 上传数据，并限制同时打开的 R2 连接数。
额度跨重启保留，达到上限或计数不可用时拒绝访问，删除与中止分片上传仍可用于清理。
Go 日志中的 `R2 quota threshold` 按 A 类、B 类和上传字节分别报告 80%、95%、100% 档位和剩余额度。每个进程只报告新达到的最高档位，首次额度拒绝另记 `R2 quota rejected request`。计数包含已预留的失败请求，不随账期重置。
保留该数据库及计数表，同一个桶只交给一个 ShareO 数据库控制。控制台、其他客户端和
其他桶产生的用量须另行核对。

替换已有部署的对象存储前，先迁移对象并核对对象键，再停止旧项目的 MinIO。

## 索引运维

```bash
make backfill-index
make reconcile-index
make reconcile-index APPLY=1
```

`reconcile-index` 默认只读检查；确认差异及目标环境后才使用 `APPLY=1`。图片对象是否存在、帖子是否可见和 pgvector 派生索引是否一致，分别以 Go、MinIO 和 AI 对账结果为准。

## 常见故障

| 现象 | 首查 | 处理 |
|---|---|---|
| 页面或图片 404 | Go 日志、MinIO health、对象键 | 确认 MinIO 和 Go 图片代理；数据库记录不等于对象可读 |
| 语义搜图 503 | `/readyz/image-search`、PostgreSQL pgvector | 等待模型预热，确认 pgvector 表和 index consumer |
| Bot 不回复 | `/readyz/rag`、AI 日志、`bot_tasks`、`bot_task_outbox` | 核对 LLM、Go 与 AI 的内部令牌、队列待处理记录和 outbox。Go 会重扫未发布任务，每两分钟复查未完成的已发布任务，队列记录丢失时补发。Worker 会重领未 ACK 的任务。 |
| Agent 不可用 | `/readyz/agent`、LLM 配置、两个 consumer 状态 | 先确认默认 RAG 和普通私聊仍可用，再核对 Agent 开关、模型、向量存储与内部接口。 |
| 普通消息已落库但无实时推送 | Redis、WebSocket、`after_id` | REST 数据仍是真相；恢复 Redis 后重新连接并补偿 |
| 评论提交或点赞报 `like_count` 不存在 | `comments.like_count`、`comment_likes` | 确认使用 `migrations/postgres/001_schema.sql` 初始化的全新 PostgreSQL 数据库；应用启动不会自动迁移 |
| Bot 消息已落库但任务未发布 | `bot_task_outbox.status`、`next_attempt_at` | 确认 PostgreSQL schema 已初始化，检查 Go publisher 日志；不直接手工重复发送消息 |
| 向量数量不一致 | `make reconcile-index` | 先 dry-run，确认后再 `APPLY=1` |

全新本机数据集使用 `CONFIRM=YES make local-photo-seed`。它会先校验 PostgreSQL 业务库仅含固定 Bot/测试用户、快照并清空指定 MinIO bucket，再上传 47 张图片、创建已审核帖子、发布索引任务并校验代理与语义搜图；不会自动删除已有业务库或猜测凭据。

恢复依赖后的行为以本手册的故障表为准，历史评测边界见 [Final Freeze 证据归档](../evidence/final-freeze/README.md)。
