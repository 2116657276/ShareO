# ShareO：图文社区与实时私聊后端

ShareO 是一个以 Go 模块化单体为主导的图文社区与实时私聊后端（Go `1.26.11` / Chi v5 / `pgxpool` / `sqlc` / PostgreSQL 17 / Redis / WebSocket）。核心业务覆盖社区帖子审核与内容可见性控制、HTTP 落库 + WebSocket 推送的一对一私聊及断线补拉、多实例在线状态批量查询与降级；仓库同时保留早期探索的 Python AI 语义检索、固定 RAG Bot 与只读 Agent 扩展模块。

日常启动与配置见 [用户使用指南](docs/USER_GUIDE.md)，部署与故障排查见 [运行手册](docs/operations/runbook.md)。

## Go 核心业务后端与源码导航

| 核心模块 | 实现机制 | 关键源码路径 |
| --- | --- | --- |
| **社区审核与内容可见性** | 帖子发布、审核、撤审与删除；写入帖子引用前在事务内以 `SELECT ... FOR SHARE` 锁定帖子校验可见性，历史读取复核审核与删除状态 | [post_service.go](internal/service/post_service.go)、[posts.sql](db/queries/posts.sql)、[posts.sql.go](internal/repository/sqlcgen/posts.sql.go) |
| **实时私聊与断线补拉** | HTTP 接收并持久化消息、维护未读计数；WebSocket 仅负责下行推送，独立读写协程管理心跳、推送与断线注销；重连后以 `after_id` 增量补拉 | [chat_service.go](internal/service/chat_service.go)、[chat_handler.go](internal/handler/chat_handler.go)、[client.go](internal/ws/client.go)、[hub.go](internal/ws/hub.go) |
| **在线状态批量查询与降级** | 多实例模式下优先查本地 Hub，对其余对端批量执行单次 Redis `MGET`（100 会话场景每请求在线状态查询命令 `100 → 1`）；`MGET` 失败时降级保留本地判定与列表顺序 | [chat_service.go](internal/service/chat_service.go)、[presence.go](internal/repository/presence.go) |

## 架构与所有权边界

```text
浏览器
  → Go 服务（Chi / pgxpool / sqlc）
      ├── PostgreSQL 17（public schema：社区、私聊、审核、上传等业务真相）
      ├── Redis（缓存、会话令牌校验、多实例在线状态、Streams）
      ├── MinIO（图片对象存储）
      └── 内部 HTTP + Token → Python FastAPI（扩展模块：ai schema / pgvector / RAG / 只读 Agent）
```

- Go 是 PostgreSQL `public` schema 业务数据、权限与对象存储凭据的唯一写者；所有公开帖子与历史引用均由 Go 复核 `approved AND is_deleted=0`。
- JWT 结合 PostgreSQL `session_version` 实现注销、改密与封禁的持久化撤销；Redis 保存当前会话令牌并用于受保护请求校验，Redis 不可用时受保护 REST 与 WebSocket 握手 fail-closed。
- 私聊发送经 REST 落库 PostgreSQL，WebSocket 仅承担在线推送与心跳；客户端重连后按 `after_id` 增量补拉。

## 扩展模块（AI 检索与只读 Agent）

仓库同时保留了社区之外的实验性扩展能力，不作为核心 Go 业务主链路的运行前提：

- **图文混合检索**：BGE + pgvector 正文语义召回与 PostgreSQL `LIKE` 关键词召回融合，Chinese-CLIP + pgvector 中文语义搜图；结果统一由 Go 做最终可见性过滤。
- **异步 Bot 与只读 Agent**：固定 `shareo_bot` 私聊通过 PostgreSQL `bot_task_outbox` + Redis Streams 异步消费；显式开启深度分析时进入四工具只读 Agent 循环，无写权限。
- **非目标**：转帖、话题、群聊、写入型 Agent、音视频与生产级多租户不在范围内。

## 快速开始与验证

### 1. 本机原生启动（Homebrew PostgreSQL 17 / Redis / MinIO）

```bash
cp config.yaml.example config.yaml
cp .env.example .env
# 在 .env 中填写独立随机密码后初始化并启动
make bootstrap-postgres
make up
```

默认 Go 端口 `8080`、Python 扩展服务端口 `8000`；不自动打开浏览器可设 `SHAREO_OPEN_BROWSER=0 make up`。

### 2. Docker Compose 隔离试跑

```bash
mkdir -p .local/shareo/compose
install -m 0600 deploy/env.orbstack.example .local/shareo/compose/.env
# 将示例凭据替换为本机随机值
docker compose --env-file .local/shareo/compose/.env up --detach --build --wait
docker compose --env-file .local/shareo/compose/.env ps
```

### 3. 测试与文档门禁

```bash
make check
make test-integration-auto
make test-api
```

`make check` 校验公开文档链接、退役引用与工作树安全边界。

## 文档导航

### 核心设计文档
- [架构说明](docs/architecture.md) · [功能矩阵](docs/features.md) · [一对一私聊设计](docs/design/im.md)
- [API 参考](docs/reference/api.md) · [数据模型参考](docs/reference/data-model.md)
- [用户使用指南](docs/USER_GUIDE.md) · [运行手册](docs/operations/runbook.md) · [架构决策记录（ADR）](docs/adr/)

### 历史实测与阶段归档
- [在线状态批量查询 A/B 实测](docs/operations/chat-presence-batch-ab-20261124.md)：100 会话 × 20 次请求，Redis 在线状态命令 `2,000 → 20`（单请求 `100 → 1`）。
- [OrbStack 实测（2026-11-29）](docs/operations/shareo-evidence-20261129.md) · [定点修复专项实测（2026-11-30）](docs/operations/shareo-evidence-20261130.md#洁净环境-k6-aba-验收)
- [低内存与性能演进记录（已合入 main）](docs/design/low-memory-optimization.md) · [ADR-010](docs/adr/ADR-010-low-memory-performance-architecture.md)
- [Final Freeze 历史证据归档](docs/evidence/final-freeze/README.md) · [AI 评测规范](docs/eval/README.md) · [历史评测记录](docs/eval/experiments.md)
- [MIT License](LICENSE)
