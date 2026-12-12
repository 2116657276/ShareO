# ShareO：AI 原生社区后端与多模态 RAG

ShareO 是一个 Go 主导的 AI 原生社区后端与多模态 RAG 项目。它把图文社区、一对一实时私聊、中文搜贴、中文语义搜图、带可访问引用的固定 RAG Bot 和显式开启的只读深度分析能力收在同一套业务链路中，重点展示事务、异步恢复、权限复核和检索评测，而不是把 Agent 框架作为主角。

项目由两人协作完成。我在其中负责 Go 后端，包括一对一私聊、Bot 回复与异步任务链路、帖子与图片检索接口及可见性校验，并负责检索参数和性能调优。日常启动、关闭和 Make 用法见 [用户使用指南](docs/USER_GUIDE.md)，部署与故障排查见 [运行手册](docs/operations/runbook.md)，脱敏评测结果见 [Final Freeze 证据归档](docs/evidence/final-freeze/README.md)。项目不宣称通用 Agent、多 Agent、生产级高并发、线上 SLA 或公共克隆一键复现完整图片质量评测。

## 项目范围

已实现的业务能力包括：

- 注册登录、资料、图文发布、管理员审核、Feed、点赞、关注、评论、通知和私人收藏。
- WebSocket 一对一私聊，支持消息落库、未读、断线补偿和 Bot 回复推送。
- JWT 使用 PostgreSQL 持久化 `session_version` 做注销、改密和封禁撤销；Redis 保存当前登录令牌并参与每次受保护请求的会话校验，但不是真正的撤销事实源。Redis 不可用时，受保护 REST 和 WebSocket 握手会 fail-closed 并返回受控错误。
- 图片上传记录 owner、批次和过期时间，发帖在同一事务内绑定对象；未绑定对象由本机定时任务有界回收。
- 正文混合搜贴：BGE/pgvector 语义召回与 PostgreSQL `LIKE` 关键词召回独立融合。
- Chinese-CLIP + pgvector 中文语义搜图，公开结果由 Go 做最终可见性复核。
- 默认私聊 Bot 固定走可预测的 RAG 管线；只有用户显式开启深度分析后，才进入受控只读 Agent 循环。Agent 是增强能力，不是默认主链路。
- Agent 仅有语义检索、关键词检索、帖子读取和图片检索四类工具，不具备写入、外部调用、长期记忆或多 Agent 能力。

转帖、话题、群聊、写入型 Agent、外部工具、独立 Bot 页面、音视频和生产级多租户不在范围内。

## 架构

Go 侧使用 Go `1.26.11`、Chi v5、pgx v5 / pgxpool 和 sqlc，数据库为 PostgreSQL 17（含 pgvector）。

```text
浏览器
  → Go 服务 → PostgreSQL / Redis / MinIO / WebSocket
          → 内部 HTTP + Token → Python FastAPI
                                  → Chinese-CLIP / BGE (ONNX Runtime + tokenizers)
                                  → PostgreSQL `ai` schema / pgvector
                                  → RAG / 受控只读 Agent / LLM
```

Go 是业务数据和 PostgreSQL `public` schema 的唯一写者，负责认证、权限、审核、社区、聊天和 Bot 回复；Python 只写同一实例 `ai` schema 的 pgvector 派生表，负责 embedding、向量检索、RAG、Agent 和 Redis Streams consumer。MinIO 凭证只由 Go 持有，Python 通过 Go 图片代理读取图片。所有公开帖子和引用最终都必须满足 `approved AND is_deleted=0`。

关键链路如下：

```text
发布 → 审核 → index_post → Redis Streams → 图片/正文索引 → pgvector → 搜索 → Go 可见性复核
私聊 → PostgreSQL 消息 + outbox 同事务 → outbox 重试发布 bot_tasks → RAG → 引用白名单 → Go 二次校验 → Bot 落库 → WebSocket
ai_mode=agent → 受控只读 Agent 循环 → 四类只读工具 → 脱敏轨迹 → 引用复核 → 回复展示
```

## 工程重点

- Go 是 `public` 业务数据和权限的唯一写者，Python 只负责 `ai` schema 的派生向量；跨服务返回的帖子和引用由 Go 再做 `approved AND is_deleted=0` 可见性复核。
- 私聊 Bot 使用 PostgreSQL 事务 outbox、Redis Streams 的 at-least-once 消费和 `source_message_id` 幂等，能解释故障重试、重领、兜底和重复回调。
- Bot pending 准入在 PostgreSQL 事务内按用户 advisory lock 原子执行；语义搜贴和搜图共享有限并发闸门，避免模型请求无界放大。
- Agent 只有四类只读工具，工具参数、调用次数、观察长度、总时限和引用格式都有边界；默认私聊仍是 RAG，不把受限 Agent 宣称为通用或多 Agent 平台。
- 检索质量同时记录 Recall/MRR/nDCG、no-match、引用精度、来源覆盖、工具选择、注入拒答和延迟，并明确区分本机诊断结果与线上保证。

## 快速开始

默认开发入口为 Homebrew 原生环境。需要容器环境时，可按 [Docker Compose 隔离试跑](docs/operations/runbook.md#docker-compose-隔离试跑) 使用独立端口、卷和合成数据。

### Homebrew 原生启动

首次配置和依赖安装见 [用户使用指南](docs/USER_GUIDE.md)。

```bash
cp config.yaml.example config.yaml
cp .env.example .env
```

先在本机 `.env` 中为 `SHAREO_DB_PASSWORD` 和 `SHAREO_AI_DB_PASSWORD` 分别填写独立的随机密码。确认 Go 和 AI 连接的数据库实例、库名及角色与初始化配置一致，再执行：

```bash
make bootstrap-postgres
make up
```

`make up` 会检测并启动本机依赖、启动 Go/AI 服务、执行 readiness 检查，并默认打开网页。不需要自动打开浏览器时使用 `SHAREO_OPEN_BROWSER=0 make up`。

默认 Go/AI 端口分别为 `8080` 和 `8000`。本机脚本把 `SHAREO_APP_PORT` 传给 Go，并用于探活和默认 AI 回调地址。直接启动 Go 时，显式 `SHAREO_APP_PORT` 优先于 `config.yaml` 的 `server.port`。若配置了显式 `SHAREO_AI_BASE_URL` 或 `SHAREO_AI_GO_BASE_URL`，请将它们与实际监听地址同步。

宿主机的全新图片数据集使用 `CONFIRM=YES make local-photo-seed`，该命令会先校验空业务库、备份并清空指定 MinIO bucket，再为本地图片目录中的 47 张图片创建固定测试用户帖子。

### Docker Compose 隔离试跑

仓库根目录的 `compose.yaml` 使用 PostgreSQL 17/pgvector、Redis、MinIO、Go 和 Python AI 服务。复制独立 env 文件后，可直接使用标准 Docker Compose 命令。完整启动、健康检查和停止步骤见 [运行手册](docs/operations/runbook.md#docker-compose-隔离试跑)。

```bash
mkdir -p .local/shareo/compose
install -m 0600 deploy/env.orbstack.example .local/shareo/compose/.env
# 编辑该文件，将示例凭据替换成只用于本机试跑的随机值。
docker compose --env-file .local/shareo/compose/.env up --detach --build --wait
docker compose --env-file .local/shareo/compose/.env ps
```

试跑覆盖空库初始化、审核检索、私聊推送和 Bot 故障恢复。100 个合成会话、20 次顺序请求的对照中，在线状态查询由 2,000 次 Redis EXISTS 降至 20 次 MGET。固定响应下，Worker 在两类重启窗口各恢复 10/10 项任务，20 项均只保存一条回复。采样条件、逐项记录和真实模型的独立语料试验见 [OrbStack 实测](docs/operations/shareo-evidence-20261129.md)。洁净 A/B/A 第二轮两档重负载严格通过 PG-1 与 PG-2，四档全量 PG-1 未通过，专项结果见 [2026-11-30 实测](docs/operations/shareo-evidence-20261130.md#洁净环境-k6-aba-验收)。

### 验证

以下 API 和集成测试使用原生环境。

```bash
make check
make test-integration-auto
make test-api
```

`make check` 默认验证公开文档的链接、退役引用、Git 工作树中的内部文档和危险私人路径。依赖本机 47 张私有图片语料及其 Final Freeze 运行的检查默认关闭，确需核验时显式执行：

```bash
SHAREO_ENABLE_PRIVATE_EVIDENCE=1 python3 scripts/check_docs.py
```

## 文档

- [用户使用指南](docs/USER_GUIDE.md)：面向日常使用者的配置、`make up`、`make down` 和常见问题。
- [Final Freeze 证据归档](docs/evidence/final-freeze/README.md)：当前报告运行与历史对照的脱敏归档入口；权威运行指针和三轮复评仍待收口。
- [架构](docs/architecture.md)、[功能矩阵](docs/features.md)、[API 参考](docs/reference/api.md)、[数据模型](docs/reference/data-model.md)。
- [当前评测规范](docs/eval/README.md)与[运行记录](docs/eval/experiments.md)。
- [运行手册](docs/operations/runbook.md)、[ADR](docs/adr/)（含 [ADR-010 低内存与性能演进](docs/adr/ADR-010-low-memory-performance-architecture.md)）。
- [低内存与性能深度优化设计](docs/design/low-memory-optimization.md)：`deploy/vps-low-memory` 分支的分阶段重构蓝图与验收门禁。
- [MIT License](LICENSE)：项目开源许可。

历史过程由 Git 提交记录追溯；当前文档只保留稳定设计、当前状态和可复核证据。
