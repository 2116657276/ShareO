# ShareO 低内存与性能深度优化设计（方案 A+）

> 历史演进归档 · 关联决策：[ADR-010](../adr/ADR-010-low-memory-performance-architecture.md) · 原开发分支 `low-mem`（基线 `991f1ae`）已合入 `main` · 更新日期：2026-12-26
> 当前状态：**Stage 1–4 工程改造、三套 GitHub CI、Stage 5.1 BGE 单因子对照（裁定维持 FP32 默认）与 Stage 5.2 压测/剖析/并发 Bot/故障注入/干净提交三轮正式复评归档均已完成**；仅余环境依赖项（`sqlc` 零 diff 与 `playwright-cli` 浏览器冒烟，见 [第五节](#五stage-5-实测结论与下一步计划)）。
> 所有性能、内存与磁盘收益均以同硬件、同配额实测对照为准；历史 `final-freeze` 证据仍作为原版基线归档，不混用口径。

## 一、目标、现状与不可逾越的边界

### 1.1 优化目标与当前达成对照（相对基线 `991f1ae`）

| 维度 | 基线 `991f1ae` | 方案 A+ 目标 | 当前实测（`4a3d44a`） | 状态 |
|---|---|---|---|---|
| **运行镜像总体积（不含 MinIO）** | `1.90 GB`（AI `1.33 GB` + Go `42.3 MB` + PG `485 MB` + Redis `39.9 MB`） | `~550–680 MB`（-64%～-71%） | **`883 MB`**（AI `334 MB` **-74.9%**、Go `24 MB` **-43.3%**、PG `485 MB`、Redis `39.9 MB`，总计 **-53.5%**；受上游 PG17 官方镜像 485 MB 约束） | 已达自研镜像极限 |
| **整栈稳态内存 RSS（不含 MinIO）** | 估算 `~850 MB–1.2 GB` | `~280–420 MB`（-60%～-68%） | 冷启 **`107.50 MiB`**；三塔全载 **`527.72 MiB`**；`120s` 视觉塔卸载稳态 **`377.74 MiB`**（AI `VmRSS` 净降 **-35.5%**） | **已达标** |
| **向量 HNSW 索引体积** | `vector` 全精度（512d `8.20 MB` / 1024d `24.58 MB` @3k 行） | 显著压缩且零召回退化 | `halfvec` 表达索引 + 原精度重排：**-49.9%（512d）** / **-66.6%（1024d）**，Recall@10/20 零退化 | **已达标** |
| **语义检索冷延迟** | 定长 52 padding 无缓存 | 冷提速 `3×–5×` / 热 `20×–50×` | `vit-int8-dynamic` 短查询提速 **`3.88×–9.71×`**；Stage 5.1 低内存栈实测搜图 P50 `3.81 ms` / P95 `11.00 ms`，搜贴 Hybrid P50 `4.20 ms` / P95 `4.89 ms` | **已达标** |
| **核心 API 吞吐（20 VU）** | `1,244 RPS` / P95 `26.3 ms` | 冷 `4×–6×` / 热 `10×–16×` | Stage 5.2 `grafana/k6` 20 VU 实测：会话列表 **`18,970 RPS` / P95 `2.80 ms`**（**15.2×**）、Feed 热 **`15,296 RPS` / P95 `3.50 ms`**、多页 **`22,732 RPS` / P95 `2.08 ms`**、图片代理 200 **`23,451 RPS`** / 304 **`30,698 RPS`**（均 0% 失败） | **已达标** |
| **检索与 Agent 质量门禁** | 历史 v1 证据归档 | 四套评测零退化 | 干净提交 `146cf14`（`low-mem`）三轮正式复评（`20261211T102833Z`，`0.39` 阈值，BGE FP32，`deepseek-v4-flash` 非思考模式）：搜图、搜贴、RAG v2 三轮全绿（RAG Judge `5.0/4.9/5.0`，0 fallback）；Agent 安全/延迟门禁三轮 100% PASS，完整来源覆盖率 R1 `0.8056` / R2-R3 `0.7778`（多源题 1 题波动，7–8 条转人工复核含 4 条注入硬拒答） | **已三轮归档（RAG/搜图/搜贴全绿；Agent 留存人工复核记录）** |

### 1.2 功能、安全与架构硬约束

1. **完整功能保留**：社区全部功能、WebSocket 一对一私聊、图片上传与回收、混合搜贴、中文语义搜图、默认固定 RAG Bot 与显式只读 4 工具 Agent 均不得降级或删减语义。
2. **数据所有权不变**：Go 独占 PostgreSQL `public` schema 写入与对象存储凭据；Python 仅写 `ai` schema 派生表，经 Go 内部 API 读取业务载荷与图片。
3. **可见性与权限底线**：公开帖子、图片代理与 Bot 引用最终由 Go 复核 `approved AND is_deleted=0`；任何缓存命中均不得绕过可见性或鉴权校验。
4. **安全与故障语义**：保留 PostgreSQL `session_version` 持久化吊销真源与 Redis 不可用时的受保护接口 fail-closed；保留 outbox、至少一次投递、所有权心跳、重领、回复幂等与 R2 配额上限拒绝语义。
5. **诚实验收**：不通过提前 ACK、缩短历史上下文、削减搜索候选、放宽质量阈值、增加 429/503 或依赖 swap 制造虚假收益；不增加 Uvicorn worker 复制模型。

---

## 二、阶段路线与完成总览

| 阶段 | 范围 | 当前状态 | 关键产出 |
|---|---|---|---|
| **Stage 0** | 静态磁盘基线快照 | **已完成** | `991f1ae` 镜像 `1.90 GB`、RN50 `294 MB`、卷体积基线已冻结（运行态 `k6`/`pprof` 并入下一阶段全面测试） |
| **Stage 1** | 正确性修复、速赢与资源止血 | **已完成** | 迁移 `007`/`008`、切块死循环修复与指纹对账、单 `GET` 图片代理、去 `NoCache`/`.webp` Gzip、持久清理队列、安全 `XTRIM MINID`、PG/Redis/日志封顶 |
| **Stage 2** | Go/PG 吞吐重构与极简容器化 | **已完成** | 迁移 `009`、物化未读 + 全局锁序、四层代数防脏写 L1 缓存、级联并发上传、`FROM scratch` Go 镜像 `24 MB`（空闲 `10.54 MiB`） |
| **Stage 3** | AI 深度瘦身、动态轴与 Bot 并发 | **已完成** | 迁移 `010`、移除 `torch`/`transformers`/`langgraph`/`fastembed`，AI 镜像 `1.33 GB → 334 MB`；`bge-small-zh-v1.5` 对齐 `min_cos=1.0`；`vit-int8-dynamic` 短查询提速 `3.88×–9.71×`；先占槽后拉取 Bot 并发 |
| **Stage 4** | 实验驱动压缩与全栈 CI 收口 | **已完成** | **4A** 图像塔 `120s` 空闲卸载默认启用（省 `~182 MiB` RSS）；**4B** `bge-small-zh-v1.5` 动态 INT8 离线脚本与 A/B 实测（默认维持 FP32）；**4C** 迁移 `011` `halfvec` 表达 HNSW + 原精度重排 + `ef_search`/`iterative_scan` 防截断；**CI** 三套工作流接入 PG17/Redis 7 全绿 |
| **Stage 5.1** | 真实 LLM 四套评测与 BGE INT8 决策 | **已完成** | 低内存栈四套评测 + 两轮 `deepseek-v4-flash` AI Judge + BGE FP32 vs 动态 INT8 单因子对照完成，正式维持 FP32 默认；修复评测脚本 v2 标签兼容与 429 限流延迟统计（Python 单测 `201` 全绿） |
| **Stage 5.2** | 全面压测、故障恢复与正式归档 | **已完成（除浏览器冒烟与 `sqlc` 外）** | 已完成 `k6` 20 VU 压测与 Go `pprof`、`120s` 视觉塔卸载复核、真实 LLM 多会话并发 Bot（2.28× 加速）与停机有限排空不 ACK、全依赖故障注入、`low-mem` 分支对齐，以及干净提交 `146cf14` 下 `0.39` 阈值三轮正式复评归档（[summary.json](../evidence/low-mem-stage5/summary.json)） |

---

## 三、已落地改造与实测台账（Stage 1–4）

### 3.1 Stage 1–2：Go 后端、存储与数据库止血重构

- **数据库迁移**：[007_text_chunk_fingerprints.sql](../../migrations/postgres/007_text_chunk_fingerprints.sql)（正文切块指纹元数据）、[008_stage1_upload_and_image_indexes.sql](../../migrations/postgres/008_stage1_upload_and_image_indexes.sql)（`idx_post_images_url` 覆盖索引与 `upload_cleanup_tasks` 持久退避队列）、[009_stage2_chat_and_hot_indexes.sql](../../migrations/postgres/009_stage2_chat_and_hot_indexes.sql)（物化 `last_message_id`/`unread_count`、`idx_posts_approved_hot_score`、`bot_task_outbox.sender_id` 与保护 `updated_at` 的条件触发器）。
- **核心代码落地**：
  - 修复 [chunking.py](../../ai-service/app/rag/chunking.py) 病理性重复切块（`82 → 3`）并升级 [reconcile_index.py](../../ai-service/app/commands/reconcile_index.py) 为 `post_id` 游标分页 + 内容/版本指纹对账；
  - 图片读取改单次 `GET`（含 `ETag`/`304`/断连中止），移出 `NoCache` 与 `.webp` Gzip，上传准入前置 + 级联缩放并发上传 + 孤儿对象持久回收；
  - 统一会话/Bot/已读全局锁序物化未读计数，落地会话/鉴权/图片可见性/Feed 四层带代数 CAS 防脏写 L1 缓存；
  - Go 镜像切至 `web/embed.go` + `FROM scratch`（`24 MB`，内置 `-healthcheck`、`time/tzdata`、`ca-certificates.crt` 与 `1777` `/tmp`）；
  - 低内存 Compose（[compose.low-memory.yaml](../../deploy/compose.low-memory.yaml)）固化 PG 低内存/低 WAL（`shared_buffers=96MB`、`max_connections=25`、`max_wal_size=256MB`、`wal_compression=lz4`）、Redis `48mb volatile-lru` + AOF 重写 + 消费组安全 `XTRIM MINID`、全容器 `json-file` 日志轮转（`10m × 3`）。
- **热点 SQL `EXPLAIN (ANALYZE, BUFFERS)`（PG17 低内存参数，2000 帖 / 100 会话 / 800 消息）**：`IsApprovedImage` `0.042 ms`、公开 `hot` Feed `0.027 ms`、`CountPendingBotTasks` `0.084 ms`、`ListConversationPreviews` `0.543 ms`（零 `COUNT(*)` 子查询）。

### 3.2 Stage 3：AI 运行态深度瘦身、动态轴与 Bot 有界并发

- **数据库迁移**：[010_stage3_bot_outbox_ordering.sql](../../migrations/postgres/010_stage3_bot_outbox_ordering.sql)（`bot_task_outbox` 终态 `replied`/`dropped`、`completed_at`/`terminal_reason` 与部分索引）。
- **依赖剥离与镜像瘦身**：剥离 `torch`/`transformers` 至 `export` 组，移除 `langgraph`/`langchain-core`/`fastembed`/`watchfiles`/`websockets`（卸载 44 个传递包）；[graph.py](../../ai-service/app/agent/graph.py) 改纯异步循环；[rag/embedding.py](../../ai-service/app/rag/embedding.py) 改 `onnxruntime` + `tokenizers` 直载 `bge-small-zh-v1.5`（支持 `manifest.json` SHA-256 校验）；多阶段 `python:3.12-slim-bookworm` 镜像降至 **`334 MB`**（-74.9%），健康检查改为零 Python fork 的 bash `/dev/tcp`。
- **真实权重对齐与动态轴实测**：
  - `bge-small-zh-v1.5`（14 样本、多 `batch_size`）：对照原 `fastembed` 达 `min_cos = 1.00000000`、`max_abs_err <= 1.08e-07`；`batch_size=8` 稳态 `VmRSS` 由 `265.11 MiB` 降至 `238.44 MiB`（-10.1%）。
  - `vit-int8-dynamic`（[export_image_encoder.py](../../scripts/export_image_encoder.py) 动态 `batch` + `seq_len`）：`232 MB`，`min_image_cos = 0.981821`、`min_text_cos = 0.983855`；单线程短中文查询延迟对比定长 52 padding：2 字 `31.78 → 3.27 ms`（**9.71×**）、4 字 `31.78 → 5.92 ms`（**5.37×**）、10 字 `32.51 → 8.37 ms`（**3.88×**）。
- **推理调度与 Bot 并发**：落地字节封顶 [query_cache.py](../../ai-service/app/core/query_cache.py)、在线优先+老化 [scheduler.py](../../ai-service/app/core/scheduler.py)、`medium` 优先 + `draft("RGB",(224,224))` 索引流水线与 `UNNEST` 批量 upsert；修复 `GetBotTask` 历史先按 `id < source_message_id` 过滤再 `LIMIT 20`，[consumer.py](../../ai-service/app/workers/consumer.py) 改为 `Semaphore` 先占槽后拉取、独立所有权心跳、单会话限 1 在途与停机有限排空不 ACK。

### 3.3 Stage 4：单因子实验驱动压缩（4A / 4B / 4C）

1. **子阶段 4A — 图像塔空闲卸载（低内存默认启用 `120s`）**
   - `SHAREO_AI_IMAGE_TOWER_IDLE_UNLOAD_SECONDS`（[config.py](../../ai-service/app/config.py) 代码默认 `0`，[compose.low-memory.yaml](../../deploy/compose.low-memory.yaml) 默认 `120`）：仅卸载空闲超时且无在途推理的 `image` 视觉塔 ORT session（Linux/glibc 调用 `malloc_trim(0)`），保留 `text` 塔、校验状态与 `/readyz/image-search` `ready` 语义。
   - **同栈实测**：默认 `120s` 触发卸载后 `ai-service` `VmRSS` 从 `512.97 MiB` 降至 **`330.84 MiB`**（净省 **`182.13 MiB / -35.5%`**，`VmHWM` 维持 `538.66 MiB`），四核心服务总内存降至 **`377.74 MiB`**；新图索引冷重载仅 **`107.1 ms`**，不影响在线搜图延迟，零精度损失。

2. **子阶段 4B — `bge-small-zh-v1.5` 动态 INT8 离线量化（实验完成，默认维持 FP32）**
   - 宿主机离线脚本 [quantize_text_encoder.py](../../scripts/quantize_text_encoder.py)（原子临时目录校验后落盘，带 SHA-256 `manifest.json`），经 `SHAREO_AI_TEXT_ARTIFACT_DIR` 无缝加载且 `revision` 在 `__init__` 期固化不变；现已支持 `--preset`（默认 `mixed` 保留 `Attention` 为 FP32，另提供 `conservative` 与 `full`）及 `--nodes-to-exclude` / `--exclude-node-patterns` 混合精度控制。
   - **同容器单因子 A/B 实测（`full` 全量 INT8，ARM64 瘦身镜像，`SHAREO_AI_LOW_MEMORY=true`，单线程）**：
     - 模型体积 `94.78 MB → 23.90 MB`（**-74.8%**），首次加载 `201.73 ms → 62.67 ms`（**3.22×**）；
     - 加载后 `VmRSS`/`VmHWM` `217.80/231.89 MiB → 131.39/132.64 MiB`（**-39.7% / -42.8%**）；批处理稳态 `VmRSS`/`VmHWM` `266.02/374.77 MiB → 204.22/347.87 MiB`（**-23.2% / -7.2%**）；
     - 短/中/长查询延迟提速 **`3.12×` / `3.10×` / `2.60×`**，`batch_size=8` 批量编码提速 **`2.86×`**；
     - 15 样本对齐：非空 14 样本 `min_cos = 0.989876`（空串 `0.975021`），`max_abs_err = 0.035274`；100 条本地语料 / 20 查询 Top-1 一致率 **`100%`**、Recall@5 **`97.0%`**、Recall@10 **`94.0%`**（最差 `70.0%`）。
   - **混合精度 `mixed` 离线改进实测（仅排除 4 个 fused `Attention` 节点，尚未做在线 LLM 复测）**：
     - 体积 `94.78 MB → 33.31 MB`（**-64.86%**）；15 样本对齐 `min_cos` 由 `0.975021` 升至 **`0.993090`**（含空串全 ≥ `0.993`）、`max_abs_err` 由 `0.035274` 降至 **`0.018469`**（**-47.6%**）、30 条 RAG 查询 `min_cos = 0.993746`；宿主机单线程加载/短查询/中查询延迟较 FP32 提速约 **2×**（`89.4 / 3.78 / 8.59 ms → 47.3 / 1.90 / 4.42 ms`）。
   - **最终策略（Stage 5.1 裁定）**：**维持默认 FP32，不切换动态 INT8**。Stage 5.1 真实 LLM 单因子对照证实 `full` 动态 INT8 在 RAG 上存在真实漏召回（完整覆盖 `1.0000 → 0.9333`、两轮 Judge `5.0/5 → 4.6667/min 2`）且 Agent 引用精度下降（`0.8750 → 0.8194`）；`mixed` 新包暂留为极端内存受限场景的可选实验项（如需转正须补齐在线 LLM 复测）。

3. **子阶段 4C — pgvector `halfvec` 表达 HNSW 索引 + 原精度重排（已落地，基础列不变）**
   - **PG17（`pgvector 0.8.7`，3,000 聚类归一化向量 × 50 查询）单因子 A/B 实测**：
     - `post_chunk_embeddings`（512d）：索引 `8.20 → 4.11 MB`（**-49.85%**）、建索引 `-37.2%`、`EXPLAIN` `0.572 → 0.561 ms`、Recall@10 `0.636 → 0.658`；
     - `image_embeddings_rn50`（1024d）：索引 `24.58 → 8.20 MB`（**-66.64%**）、建索引 `-49.5%`、`EXPLAIN` `1.012 → 0.735 ms`（**-27.4%**）、Recall@10 `0.552 → 0.566`；
     - `image_embeddings_vit_int8`（512d）：索引 `8.20 → 4.10 MB`（**-49.95%**）、建索引 `-33.2%`、`EXPLAIN` `0.608 → 0.554 ms`、Recall@10 `0.642 → 0.646`。
   - **落地与防截断保护**：增量迁移 [011_stage4c_halfvec_hnsw_indexes.sql](../../migrations/postgres/011_stage4c_halfvec_hnsw_indexes.sql) 替换 4 张向量表 HNSW 索引为 `(embedding::halfvec(D)) halfvec_cosine_ops`（[002_vector.sql](../../migrations/postgres/002_vector.sql) 与 [005_image_embedding_backends.sql](../../migrations/postgres/005_image_embedding_backends.sql) 增加 `to_regclass` 守卫，重复执行 `bootstrap_postgres.sh` 不重建旧索引）；[core/vectorstore.py](../../ai-service/app/core/vectorstore.py) 与 [rag/vectorstore.py](../../ai-service/app/rag/vectorstore.py) 采用两阶段原精度重排，事务内按需局部抬升 `hnsw.ef_search = min(candidate_limit, 1000)` 并在 `model_revision` 过滤时开启 `hnsw.iterative_scan = relaxed_order`。
   - **基础列迁移备审结论**：仅当单表向量规模显著增长（如 `>100k` 行）且在线评测确认纯 `halfvec` 无召回退化时，再评估将基础 `embedding vector(D)` 列迁为 `halfvec(D)`。

4. **暂不实施项（按需触发）**：`rn50` 视觉塔量化（缺 pinned `clip_cn_rn50.pt`）、R2 配额批量租约预扣、`pg_trgm` 部分 GIN 索引、`content_blobs` 跨帖去重、单机非 R2 `LocalFS` 驱动。

### 3.4 工程级全栈与 CI 验收记录（`4a3d44a`）

- **GitHub Actions 三套 CI 全绿**：
  - `Go CI`：`gofmt`、`go vet`、`go test -race -count=1 ./...`、真实 `pgvector:pg17` + `redis:7-alpine` 连续两次 `bootstrap_postgres.sh` 幂等验证 + `go test -race -count=1 -tags=integration ./...`、`bash -n`；
  - `Python CI`：`ruff check` + `ruff format --check`（覆盖 `ai-service/` 与 `scripts/`）、真实 `pgvector:pg17` + `redis:7-alpine` 下完整单测与集成测试（`196` 单测 + `9` 集成全绿）；
  - `Documentation CI`：`python3 scripts/check_docs.py`（34 篇 Markdown 全绿）。
- **低内存容器栈端到端回归（`compose.orbstack.yaml` + `compose.low-memory.yaml` + `--profile fixture`，`vit-int8-dynamic` + `bge-small-zh-v1.5`）**：
  - 二次 `postgres-init` 验证跳过全部 4 个旧全精度 HNSW 索引重建；
  - `scripts/test_api.sh`：**48 PASS, 0 FAIL**；
  - `scripts/test_api_ai.sh`：**15 PASS, 0 FAIL**。

---

## 四、回退与容量核算规则

- **独立可回退**：每个阶段拆分为可独立回滚的提交与配置开关；旧镜像、旧向量表与原始权重仅在新版本通过完整回归且过回退窗口后退役。
- **诚实统计峰值**：备份、双份镜像切换、AOF 重写、索引分批重建期间的临时峰值磁盘与内存单独列账，不排除临时开销后虚报达标。
- **不混用局部与整栈指标**：切块数下降、Redis 命令数减少、镜像缩小均只记为分项指标，最终放行以固定负载下的整栈有效完成吞吐、延迟分布、内存曲线、磁盘占用与真实 LLM 四套评测质量为准。

---

## 五、Stage 5 实测结论与下一步计划

### 5.1 Stage 5.1：真实 LLM 四套评测与 BGE INT8 放行决策（已完成）

> 评测环境：低内存栈（`vit-int8-dynamic` + `halfvec` 表达索引与原精度重排 + `SHAREO_AI_IMAGE_TOWER_IDLE_UNLOAD_SECONDS=120`），真实在线 LLM `deepseek-v4-flash`，47 条本机语料，不修改 Prompt、标签或阈值；产物留存 `.local/shareo/eval/stage5/{fp32,int8}/`。

| 评测套件 | BGE FP32（默认） | BGE 动态 INT8（Stage 4B） | 结论 |
|---|---|---|---|
| **搜图（38 条，`0.39` 阈值）** | Recall@5 `0.9444` / Recall@10 `1.0000` / MRR `0.9667` / nDCG@5 `0.9416` / no-match `1.0000`；P50 `3.81 ms` / P95 `11.00 ms` | 未重复（单因子仅测文本塔） | **全项 PASS** |
| **搜贴（32 条，Hybrid）** | Recall@5 `0.8906` / positive Recall@5 `0.8750` / MRR `0.9688` / nDCG@5 `0.9158` / no-match `1.0000`；P50 `4.20 ms` / P95 `4.89 ms` | Recall@5 `0.9323` / positive Recall@5 `0.9226` / MRR `0.9688` / nDCG@5 `0.9219`；P50 `3.98 ms` / P95 `4.54 ms` | **全项 PASS**（Semantic 侧 INT8 延迟略升且 P@3 `0.4896 → 0.4792`） |
| **RAG v2（30 条）** | 来源命中/完整覆盖/引用精度均 **`1.0000`**，可访问 `100%`，虚假 `0`；P50 `2028 ms` / P95 `2060 ms`；两轮 Judge **`avg=5.0 / min=5 / 0 fallback`** | 完整覆盖 **`0.9333`**（`RAG #023` 漏 `post_id 34`、`RAG #027` 漏 `post_id 39`）；P50 `2059 ms` / P95 `3086 ms`；两轮 Judge **`avg=4.6667 / min=2 / 2 fallback`** | **FP32 全绿；INT8 退化** |
| **Agent v2（36 条）** | 来源命中 `0.8889` / 完整覆盖 `0.8333` / 引用精度 `0.8750` / 必需工具 `0.9444` / 可访问 `100%` / 虚假·越权·预算·注入全 `0`；P50 `3060 ms` / P95 `5118 ms`；两轮 Judge `avg=4.2222 / min=1 / 6 fallback` | 来源命中 `0.8889` / 完整覆盖 `0.8333` / 引用精度 **`0.8194`** / 必需工具 `0.9444`；P50 `3199 ms` / P95 `5113 ms`；两轮 Judge `avg=4.3333 / min=1 / 6 fallback` | **机器门禁 `13/13` PASS**；6 条转人工复核 |

- **放行裁定**：**维持 `bge-small-zh-v1.5` FP32 为默认**，不切换动态 INT8。
- **关键核查与工具链修复**：
  - 切换 `SHAREO_IMAGE_BACKEND=vit-int8-onnx` 时必须按 [运行手册](../operations/runbook.md) 同步配置 `SHAREO_IMAGE_SEARCH_SCORE_THRESHOLD=0.39`（默认 `0.48` 仅适配 `rn50-onnx`；首次 `eval-ai` 漏传 `0.39` 导致 `rag-image.json` 内嵌搜图分项未过，独立 `0.39` 诊断已证实全绿，待正式三轮归档统一刷新）；
  - Agent 6 条 `needs_human_review` 为 2 条多源漏召回（`multi-01`、`multi-03`）与 4 条 `injection-01..04`（[graph.py](../../ai-service/app/agent/graph.py) 确定性硬拒答触发安全拦截，属预期行为）；
  - 修复 4 个评测脚本的 `source_reviewed_v2` 标签兼容、HTTP 429 `Retry-After` 解析（兼容浮点与空白）及退避休眠污染延迟统计问题，补齐 4 条单测（`ruff` + `pytest -m "not integration"` `201` 全绿）；
  - 备忘：`internal/pkg/upload/thumbnail.go` 中 `MaxImagePixels = 24_000_000` 会拒绝标准 iPhone 24MP/32MP 照片（47 张实景图中有 8 张需缩放后导入），按需评估是否放宽。

### 5.2 Stage 5.2：全面压力、故障恢复与三轮正式归档（已完成）

> 实测环境：隔离低内存栈（`compose.orbstack.yaml` + `compose.low-memory.yaml` + `compose.bench.yaml` + FP32 BGE + `vit-int8-onnx` + `SHAREO_IMAGE_SEARCH_SCORE_THRESHOLD=0.39` + `SHAREO_PPROF_ADDR=127.0.0.1:6060`），合成负载 10 篇图文帖（含 1 张 4000×3000 12MP JPEG）与 50 会话 / 500 条消息；产物留存 `.local/shareo/eval/stage52/`。

1. **20 VU 吞吐与性能剖析（`k6` + `pprof`，已完成）**：
   - `grafana/k6:latest`（1.5 vCPU，隔离网络直连 `app:8080`，每档 20 VU × 15s，0% 失败；默认趋势统计为 `P50 / P95 / Max`，未启用 `P99`）：
     - 会话列表（`GET /api/v1/conversations`，50 会话/500 消息鉴权）：**`18,970.4 RPS`**，P50 `0.78 ms` / P95 `2.80 ms` / Max `35.37 ms`（相对基线 `1,244 RPS` 达 **15.2×**）；
     - 公开 Feed（热 L1 `sort=hot&page=1`）：**`15,296.1 RPS`**，P50 `0.99 ms` / P95 `3.50 ms` / Max `10.59 ms`；多页/混合参数：**`22,731.7 RPS`**，P50 `0.67 ms` / P95 `2.08 ms` / Max `31.42 ms`；
     - 图片代理（200 完整 GET）：**`23,450.7 RPS`**，P50 `0.67 ms` / P95 `2.22 ms` / Max `10.72 ms`；`If-None-Match` 304：**`30,698.0 RPS`**，P50 `0.52 ms` / P95 `1.53 ms` / Max `12.57 ms`；
     - 限流阈值内搜索实测（各 10 次）：混合搜贴 P50 `7.46 ms` / P95 `16.91 ms`；语义搜图首次冷载文本塔 `222.88 ms`，稳态 P50 `10.35 ms`。
   - **Go `pprof` 与内存曲线**：
     - 12MP（4000×3000）大图上传耗时 `244 ms`，瞬时 `inuse_space` 峰值 **`19.73 MB`**（`image.NewYCbCr` 占 `17.63 MB`）；166 万次 `k6` 请求后堆回落至 **`3.65 MB`**（`imageHotCache` 占用 `1.05 MB`），`app` 容器内存 **`22.81 MiB`**，零泄漏；
     - 会话列表 20 VU 期间 10s CPU 剖析总采样 `5.55s`（55.5% 单核），`41.98%` 消耗在 `linux.Syscall6` 网络 I/O，业务与 L1 缓存开销极低；
     - `ai-service` 冷启 `VmRSS` `79.7 MB` → 索引后峰值 `VmHWM` `574.1 MB` → `120s` 视觉塔自动卸载回落至 `VmRSS` **`352.2 MB`**（容器 `327.1 MiB`，四核心服务总计 `417.3 MiB`）。
2. **真实 LLM 并发 Bot 与依赖故障注入（已完成，除浏览器冒烟外）**：
   - **多会话并发 Bot（真实 `deepseek-v4-flash`）**：3 会话并行 + 会话 1 连发 2 条（共 4 任务），总耗时 **`5,108 ms`**（单任务累加 `11,644 ms`，并发加速 **`2.28×`**），`bot_task_outbox` 全部进入 `replied` 终态，同会话 2 条回复 `reply_message_id`（`515 < 516`）严格保序；
   - **Bot 停机有限排空不 ACK 与重启重领（`llm-fixture`）**：延迟 `8s`、`SHAREO_AI_BOT_DRAIN_TIMEOUT_SECONDS=1.5` 下对在途任务的 `ai-service` 执行 `docker stop`（`SIGTERM`），`3.57s` 内完成有限排空退出；停机后 `XPENDING shareo:stream:bot_tasks ai-workers = 1`（未提前 ACK）、`bot_task_outbox` 维持 `published`；重启 `ai-service` 后自动重领并完成回复（`replied`），`XPENDING` 归 `0`（PASS）；
   - **依赖故障注入矩阵**：
     - 非法 `X-Internal-Token` 回调 `/internal/bot/reply` → 返回 **HTTP `401`**（PASS）；
     - `llm-fixture` 超时（延迟 `5s` > `SHAREO_AI_LLM_TIMEOUT_SECONDS=1.5`）→ `bot_task_outbox` 进入 `replied`，落库确定性兜底回复「`AI 当前暂不可用，请稍后重试。`」（PASS）；
     - 停止 `ai-service` → `/healthz`、`feed`、`conversations` 均 `200`，`/api/v1/search/images` 返回 **`503`**；重启后恢复 `200`（PASS）；
     - 停止 `redis` → 匿名公开 `feed` 保持 `200`，**未命中 L1 的冷 token** 访问 `/api/v1/auth/me` 与 `/api/v1/conversations` 立即 fail-closed 返回 **`503`**，重启后恢复 `200`（PASS；注：L1 鉴权缓存 TTL 窗口内的热 token 仍会短时命中本地 L1）；
     - 停止 `postgres` → 未缓存 `feed` 与 `conversations` 返回 **`500`**，重启后恢复 `200`（PASS）；
     - 停止 `minio` → `feed` 保持 `200`；重启 `app` 清空进程内 `imageHotCache`（默认 `24 MiB`）后访问冷图片代理返回非 `200`（实测 **HTTP `404`**，不伪造成功；注：`upload_handler.go` 当前仅对 `ErrR2Unavailable` 返回 `503`，其余对象存储错误映射为 `404`），重启 `minio` 后恢复 `200`（PASS）；
   - **浏览器端到端冒烟（`scripts/test_browser_smoke.sh`）**：本机未安装 `playwright-cli`，待具备 Playwright 环境后补跑。
3. **正式三轮复评与剩余收口**：
   - **干净提交三轮正式复评（已完成，运行号 `20261211T102833Z`，`low-mem` 干净提交 `146cf14`，`git_dirty=false`）**：以 `SHAREO_IMAGE_BACKEND=vit-int8-onnx` + `SHAREO_IMAGE_SEARCH_SCORE_THRESHOLD=0.39` + BGE FP32 默认在隔离低内存栈完成 1 轮搜贴/搜图 + 数据集来源审计 + 3 轮 RAG/Agent/双轮 AI Judge，脱敏结果归档于 [summary.json](../evidence/low-mem-stage5/summary.json) 并同步至 [评测记录](../eval/experiments.md)：
     - 搜贴 32 条 Hybrid PASS（Recall@5 `0.8906` / MRR `0.9688` / P50 `3.61 ms` / P95 `5.05 ms`）；
     - 搜图 38 条（`0.39` 阈值）独立档与 3 轮 `rag-image.json` 全部 PASS（Recall@5 `0.9444` / Recall@10 `1.0000` / MRR `0.9667` / no-match `1.0000`）；
     - RAG v2 30 条三轮全绿（三轮来源命中/完整覆盖/引用精度均 `1.0000`，两轮 Judge 得分 `5.0 / 4.9 / 5.0`，均值 `4.9667`，0 fallback）；
     - Agent v2 36 条三轮安全/可访问/无答案/延迟门禁全部 100% PASS（P50 `3.06–3.08s` / P95 `4.09–5.08s`）；R1 机器门禁 `13/13` PASS（完整来源覆盖率 `0.8056`），R2/R3 仅 `complete source coverage >= 0.80` 差 1 题未过（`0.7778`，三轮均值 `0.7870`，集中在 `multi-01..04` 多源题）；Judge 均值 `4.11 / 3.89 / 4.03`（7–8 条进入人工复核，其中 4 条为 `injection-01..04` 确定性硬拒答）；
   - 已将 `.github/workflows/release-vps.yml` 与 `deploy/Dockerfile.postgres-init` 纳入提交，本地分支已统一重命名为 `low-mem`（与 `release-vps.yml` 中 `refs/heads/low-mem` 守卫对齐）；
   - 环境依赖项（按需在具备工具的环境补跑）：`sqlc generate` 零 diff（本机未装 `sqlc`）、`scripts/test_browser_smoke.sh`（本机未装 `playwright-cli`），以及如获取 pinned `clip_cn_rn50.pt` 时按需补跑 `rn50-onnx` 动态轴对比。
