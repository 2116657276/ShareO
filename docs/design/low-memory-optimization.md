# ShareO 低内存与性能深度优化设计（方案 A+）

> 关联决策：[ADR-010](../adr/ADR-010-low-memory-performance-architecture.md) · 基线分支：`deploy/vps-low-memory`（`991f1ae`）· 更新日期：2026-12-09
> 当前进度：**Stage 0 静态磁盘基线已完成**（运行态 k6 压测待装 `k6` 补采）；**Stage 1、Stage 2、Stage 3 与 Stage 4（4A 图像塔 `120s` 空闲卸载默认启用、4B `bge-small-zh-v1.5` 动态 INT8 离线量化与同容器 A/B 实测、4C `pgvector` `halfvec` 表达 HNSW 索引迁移 `011` 与原精度二阶段重排）及全栈最终验收（Go 13 包 `-race` + PG17/Redis7 集成全绿、Python 196 单测 + 9 集成全绿、低内存栈 `test_api.sh` 48/48 + `test_api_ai.sh` 15/15 全通、四核心服务镜像 `883 MB` / 卸载稳态 `377.74 MiB`）均已完成**；仅余外部条件项（在线 LLM 凭据四套评测、`k6`/`sqlc`、`clip_cn_rn50.pt`）待后续按需补齐。
> 本文同时作为实施蓝图与阶段进度台账；所有性能、内存与磁盘收益均以同硬件同配额实测对照为准。

## 一、目标与不可逾越的边界

### 1.1 优化目标（相对基线 `991f1ae`）

| 维度 | 基线现状 | 方案 A+ 目标（同硬件/同配额/同功能） | 验收口径 |
|---|---|---|---|
| **核心 API 吞吐（20 VU）** | `1,244 RPS` / P95 `26.3 ms`（PG 2 vCPU 节流 `94.5%`） | 冷穿透 **4×–6×**（`5,000–7,500 RPS`）；热 L1 **10×–16×**（`12,000–20,000+ RPS`） | k6 三轮 A/B/A 对照，冷热分开报告 |
| **图片代理读与上传** | `HEAD+GET` 双读 + 残留 `NoCache` + `.webp` 实时 Gzip + 250 MB 上传峰值堆 | 读取吞吐 **10×–50×**；上传速度 **4×–6×**、峰值堆 **-70%** | 核对 R2 请求数、配额写次数、304/缓存头与内存峰值 |
| **语义检索与 Bot 吞吐** | FP32 定长 52 padding 无缓存；Bot 串行 `batch=1` | 检索冷 **3×–5×** / 热 **20×–50×**；多会话 Bot **5×–8×** | 固定 fixture 测工程吞吐 + 四套评测集质量零退化 |
| **整栈稳态内存 RSS（不含 MinIO）** | 估算 ~850 MB–1.2 GB（待 Stage 0 实测冻结） | **~280–420 MB**（降低 **60%–68%**） | 区分冷启、预热稳态、混跑峰值、停压回落与 cgroup 内存 |
| **运行镜像总磁盘（不含 MinIO）** | **1.90 GB**（实测：AI `1.33 GB` + Go `42.3 MB` + PG `485 MB` + Redis `39.9 MB`） | **~550–680 MB**（降低 **64%–71%**） | `docker images` 实测，备份与回退镜像另列 |
| **长期磁盘增长（模型/向量/WAL/日志/对象）** | 导出模型 RN50 `294 MB`（`image` 146 MB + `text` 148 MB）+ `vector` + 1 GB WAL + 日志无上限 + 孤儿对象无重试 | 模型/向量/WAL/日志 **-65%～-75%**；对象存储 **-25%～-40%** | `du -sh` 分类统计，验证长时压测无无界增长 |

### 1.2 功能、安全与架构硬约束

1. **完整功能保留**：社区全部功能（注册/登录/资料/发帖/审核/Feed/点赞/关注/评论/通知/私人收藏）、WebSocket 一对一私聊（落库/未读/断线补偿/Bot 推送）、图片上传与回收、混合搜贴、中文语义搜图、默认固定 RAG Bot 与显式只读 4 工具 Agent 均不得降级或删减语义。
2. **数据所有权不变**：Go 独占 PostgreSQL `public` schema 写入与对象存储凭据；Python 仅写 `ai` schema 派生表，经 Go 内部 API 读取业务载荷与图片。
3. **可见性与权限底线**：公开帖子、图片代理与 Bot 引用最终由 Go 复核 `approved AND is_deleted=0`；任何缓存命中均不得绕过可见性或鉴权校验。
4. **安全与故障语义**：保留 PostgreSQL `session_version` 持久化吊销真源与 Redis 不可用时的受保护接口 fail-closed；保留 outbox、至少一次投递、所有权心跳、重领、回复幂等与 R2 配额上限拒绝语义。
5. **诚实验收**：不通过提前 ACK、缩短历史上下文、削减搜索候选、放宽质量阈值、增加 429/503 或依赖 swap 制造虚假收益；不增加 Uvicorn worker 复制模型。

---

## 二、分阶段实施路线与当前进度

| 阶段 | 范围 | 当前状态 | 关键产出 / 待补项 |
|---|---|---|---|
| **Stage 0** | 洁净基线快照与剖析门禁 | **部分完成**（静态体积已采集） | 镜像总计 `1.90 GB`、RN50 模型 `294 MB`、卷体积已入账；**运行态内存曲线、20 VU k6、Go `pprof`、PG `EXPLAIN` 待启栈补采** |
| **Stage 1** | 正确性修复、低风险速赢与资源止血 | **已完成（含 PG17/Redis 7 集成测试）** | 迁移 `007`/`008`、切块/指纹对账、单 `GET`、图片中间件修复、持久清理队列、安全 `XTRIM MINID`、日志/PG/Redis 封顶已落地；`go test -race -tags=integration ./...` 与 `pytest` 全绿 |
| **Stage 2** | Go / PostgreSQL 5×+ 吞吐重构与极简容器化 | **已完成（含审计修复、容器与 `EXPLAIN` 验收）** | 迁移 `009`、物化未读 + 统一锁序、四层代数防脏写 L1 缓存、并发上传孤儿清理、`FROM scratch` 实测 `24 MB`（空闲 `10.54 MiB`）、4 条热点 SQL 全部命中预期索引、`test_api.sh` Go 接口全过；`k6`/`sqlc` 未装暂记未测项 |
| **Stage 3** | AI 运行态激进瘦身、推理加速与 Bot 有界并发 | **已完成（含动态轴实测与低内存栈 E2E；在线 LLM 四套评测待凭据）** | 镜像 `1.33 GB → 334 MB`（-74.9%，冷启 `60.88 MiB`）；真实 `bge-small-zh-v1.5` 对齐 `min_cos=1.00000000`；动态轴 `vit-int8-onnx` 导出通过（`min_image_cos=0.981821`、`min_text_cos=0.983855`），短中文查询相对定长 52 提速 **3.88×–9.71×**（2/4/10 字分别 `9.71×`/`5.37×`/`3.88×`）；低内存栈 + `llm-fixture` 实跑 `test_api.sh` **48/48**、`test_api_ai.sh` **15/15**（4 服务冷启 `105.75 MiB`、三塔全载后 `546.7 MiB`）；`rn50-onnx` 动态轴重导出与在线 LLM 四套评测集待补 checkpoint/凭据 |
| **Stage 4** | 实验驱动的激进压缩与按需存储演进 | **已完成 4A/4B/4C 与全栈终验** | 4A 图像塔 `120s` 空闲卸载默认启用（净省 `~182 MiB` RSS，四服务稳态 `377.74 MiB`）；4B `bge-small-zh-v1.5` 动态 INT8 脚本与 A/B 实测完成（体积 `-74.8%`、延迟 `2.6×–3.1×`、默认维持 FP32 待在线评测）；4C 迁移 `011` `halfvec` 表达 HNSW 索引（`-49.9%～-66.6%` 体积）+ 原精度重排落地；暂不实施项（`rn50` 量化、R2 批量预扣、`pg_trgm`、去重、`LocalFS`）已入账 |

```text
Stage 0: 洁净基线快照与剖析门禁          [静态体积 ✓ | 运行态剖析 待补采]
   │
   ▼
Stage 1: 正确性修复、低风险速赢与资源止血  [代码/单测/PG17+Redis7 集成 ✓]
   │
   ▼
Stage 2: Go / PostgreSQL 5×+ 吞吐重构与极简容器化  [代码/单测/容器/EXPLAIN ✓ | k6 压测 待补]
   │
   ▼
Stage 3: AI 运行态激进瘦身、推理加速与 Bot 有界并发  [镜像/对齐/动态轴/低内存栈 E2E ✓ | 在线 LLM 四套评测 待凭据]
   │
   ▼
Stage 4: 实验驱动的激进压缩与按需存储演进（4A/4B/4C） [4A 120s / 4B INT8 实验 / 4C halfvec 迁移 011 / 全栈终验 ✓]
```

---

## 三、各阶段详细内容与验收门禁

### Stage 0：洁净基线快照与剖析门禁（开发前置 · 静态体积已完成，运行态待补采）

**目标**：建立与后续改造同硬件、同配额、同数据集的不可篡改基线，避免“拍脑袋优化”或无法归因。

- **已采集基线（2026-12-08，`991f1ae` 只读快照）**：
  - **运行镜像体积（不含 MinIO 合计 `1.90 GB`）**：AI `1.33 GB`、Go `42.3 MB`、`pgvector/pgvector:pg17` `485 MB`、`redis:7-alpine` `39.9 MB`（对照：MinIO `150 MB`）。
  - **离线导出模型目录**：`rn50` `294 MB`（`image.onnx` 146 MB + `text.onnx` 148 MB + `tokenizer.json` 428 KB）；`vit-int8` `232 MB`。
  - **既有 Docker 数据卷对照**：AI 模型缓存卷 `1.602 GB`、PostgreSQL 数据卷 `49.69–67.25 MB`、Redis 数据卷 `<20 KB`。
- **尚未采集项（须在启动目标运行栈后补齐）**：
  1. 容器内存曲线：冷启动、单塔/双塔首次加载、完整预热稳态、混跑压测峰值、停压回落后的 `docker stats` 与 cgroup 内存（采集时本机无运行中 ShareO 容器）。
  2. 性能与热点：20 VU k6 三轮基线（本机尚未安装 `k6`）、Go `pprof` CPU/Alloc 火焰图、PostgreSQL 热点 SQL 的 `EXPLAIN (ANALYZE, BUFFERS)`（重点覆盖会话列表、未读统计、`IsApprovedImage`、混合搜贴）。
- **放行标准**：在 Stage 2 宣称任何吞吐/内存倍数前，必须补齐上述运行态基线并明确当前 Go vs PG 真实耗时占比。

---

### Stage 1：正确性修复、低风险速赢与资源止血（第一阶段 · 已完成代码与单测）

**目标**：先消除高浪费 Bug、双倍对象存储请求与长期磁盘泄露，在不引入高风险重构的前提下快速止血并夯实后续提速地基。

#### 1.1 正文切块 Bug 修复与索引版本指纹
- **修复病理性重复切块**：修改 [chunking.py](../../ai-service/app/rag/chunking.py)，除首块外仅选择严格大于 `previous_end` 的新句界；触达全文末尾时直接覆盖末尾，确保 `end` 严格前进、不遗漏规范化正文、不按字符串内容误去重（消除 500 字“早句界 + 长尾”文本切出 82 个退化 chunk 的问题）。补充该病理模式及覆盖不变量回归单测。
- **文本编码批大小显式化**：修改 [rag/embedding.py](../../ai-service/app/rag/embedding.py)，将受控 `batch_size` 显式传入 `passage_embed`（避免大文档列表一次性无界编码拉高瞬时内存）。
- **索引内容/版本指纹与安全对账**：升级 [reconcile_index.py](../../ai-service/app/commands/reconcile_index.py) 及文本向量元数据，拆分识别源内容 hash、切块参数/版本、模型 revision 与完成状态；对账改按 `post_id` 游标分页，避免全库加载 `desired`/`inventory`；重建时按帖事务替换，保持 `post_id:chunk_no` 历史引用格式兼容，确保“正文改写但 chunk 数不变”可被准确识别与修复。

#### 1.2 图片读取、代理中间件与上传止血
- **单次 GET 替代 `HEAD + GET`**：重构 [minio.go](../../internal/pkg/upload/minio.go) 的 `GetImage`，复用现有已配置客户端构造 `minio.Core{Client: Client}.GetObject`，1 次 `GET` 直接返回 `io.ReadCloser` 与 `ObjectInfo`（`ContentType`/`Size`/`ETag`），继续经过 R2 quota `RoundTripper`；透传 `r.Context()`，并在 [upload_handler.go](../../internal/handler/upload_handler.go) 输出 `Content-Length`、`ETag`、支持 `If-None-Match -> 304`，下游 `Write` 失败立即停止上游读取。
- **修复图片代理中间件缺陷**：修改 [http.go](../../internal/router/http.go)，将 `/api/v1/images/*` 移出 `middleware.NoCache()` 与 `gzipResponse`，消除响应残留 `Pragma: no-cache` / `Expires: 0` 以及 `.webp` 图片被 CPU 实时 Level-6 Gzip 压缩的问题。
- **优化 `IsApprovedImage` 查询与索引**：调换 [posts.sql](../../db/queries/posts.sql) 中两个 `EXISTS` 顺序（先查具备唯一索引的 `upload_artifacts.object_key`，再查 `post_images`），新增增量迁移补齐覆盖索引 `idx_post_images_url ON post_images(image_url) INCLUDE (post_id)`。
- **上传准入前置与持久对象回收**：
  - 在 [upload_handler.go](../../internal/handler/upload_handler.go) 的 `r.FormFile` 之前增加可取消的有界准入控制（区分接收并发与解码并发），复用可寻址文件取消整块 `io.ReadAll` 内存副本；
  - 改造 [upload_artifact_repo.go](../../internal/repository/upload_artifact_repo.go) 与后台回收任务：在同一数据库事务中将过期未绑定键写入持久清理任务/状态机（与发帖绑定互斥），仅在对象删除成功或确认不存在后完结，失败保留退避；覆盖“PUT 成功但未 `Register` 崩溃”的孤儿清理窗口（独立短超时清理上下文 + 受控维护对账），保持 R2 累计额度不因删除而退还的既有语义。

#### 1.3 运维、数据库与 Redis 容量止血
- **日志与运行级别收口**：生产/Compose 配置（[config.orbstack.yaml](../../deploy/config.orbstack.yaml)、[router.go](../../internal/router/router.go)）默认使用 `info` 日志级别并支持关闭同步 ANSI 访问日志；[compose.orbstack.yaml](../../deploy/compose.orbstack.yaml) 所有服务统一配置 `logging: driver: json-file (max-size: 10m, max-file: 3)`。
- **连接池与 PostgreSQL 低内存/低 WAL 参数**：[config.go](../../internal/config/config.go) 补齐 `SHAREO_DB_MAX_OPEN_CONNS` / `SHAREO_REDIS_POOL_SIZE` 环境变量覆写；[compose.low-memory.yaml](../../deploy/compose.low-memory.yaml) 注入 PG 低内存与 WAL 封顶参数（`shared_buffers=64MB~128MB`、`effective_cache_size=256MB`、`work_mem=2MB`、`maintenance_work_mem=32MB`、`max_connections=25`、`max_wal_size=256MB`、`min_wal_size=64MB`、`wal_compression=lz4`）；补齐 `PostService.Update` 漏清 Feed 缓存的钩子；[ai_bridge.go](../../internal/service/ai_bridge.go) 空闲轮询放宽至 `10–15s`（保留 `Notify()` 即时唤醒）。
- **Redis 安全裁剪与 AOF 封顶**：实现兼容 Redis 7 的消费组安全 `XTRIM MINID` 定期维护（按所有消费组的 Pending 与未投递位点取安全下界，组状态未知时跳过裁剪，绝不静默丢失未处理消息）；在低内存部署启用 `--maxmemory 48mb --maxmemory-policy volatile-lru`（仅淘汰带 TTL 缓存键，保护无 TTL 的 Streams）与 `--aof-use-rdb-preamble yes --auto-aof-rewrite-percentage 100 --auto-aof-rewrite-min-size 16mb --activedefrag yes`。

#### Stage 1 落地清单与验证状态
- **新增迁移**：[007_text_chunk_fingerprints.sql](../../migrations/postgres/007_text_chunk_fingerprints.sql)（`ai.post_chunk_embeddings` 增 `source_content_hash`/`chunk_version`/`model_revision`/`chunk_count`）、[008_stage1_upload_and_image_indexes.sql](../../migrations/postgres/008_stage1_upload_and_image_indexes.sql)（`idx_post_images_url` 覆盖索引与 `upload_cleanup_tasks` 持久清理队列表），已同步纳入 [bootstrap_postgres.sh](../../scripts/bootstrap_postgres.sh)。
- **新增/更新配置项**：`SHAREO_DB_MAX_OPEN_CONNS`（低内存默认 `10`）、`SHAREO_REDIS_POOL_SIZE`（低内存默认 `8`）、`SHAREO_LOG_LEVEL`（默认 `info`）、`SHAREO_DISABLE_ACCESS_LOG`（低内存默认 `true`）；`compose.low-memory.yaml` 已写入 PG 低内存/低 WAL（`shared_buffers=96MB`、`max_connections=25`、`max_wal_size=256MB`、`wal_compression=lz4`）与 Redis 48 MB `volatile-lru` + AOF 重写配置。
- **已完成验证（2026-12-08～2026-12-09）**：
  - `go test -race -count=1 ./...`：全部含测包通过（含 `minio_test.go` 单次 `GET`、`upload_handler_test.go` 准入与 `304`/写错误中止、`router_test.go` 无 `NoCache`/`.webp` 无 Gzip、`config_test.go`、`queue_test.go` 安全 `XTRIM MINID`、`upload_cleanup_test.go` 持久清理退避）；
  - 临时真实 `pgvector/pgvector:pg17`（加载 Stage 1.3 低内存/WAL 参数）+ `redis:7-alpine`（加载 `48mb` `volatile-lru` 与 AOF 参数）上完成 `scripts/bootstrap_postgres.sh` 与 `go test -race -count=1 -tags=integration ./...`（含 `upload_cleanup_integration_test.go`、`queue_integration_test.go`）全绿；
  - `cd ai-service && uv run --frozen pytest -m "not integration" -q`：**164 passed, 2 skipped, 7 deselected**（新增病理切块 `82 → 3`、同 chunk 数内容指纹对账、`embed_documents` 显式 `batch_size` 单测均通过）；真实 PG17 上 `uv run --frozen pytest -m integration`：**7 passed**；
  - `python3 scripts/check_docs.py`：通过。
- **待补项**：本地未安装 `sqlc` CLI，建议在具备 `sqlc` 的环境执行一次 `sqlc generate` 核验零 diff。

---

### Stage 2：Go / PostgreSQL 5×+ 吞吐重构与极简容器化（第二阶段）

**目标**：同时打穿 PostgreSQL CPU 墙与 Go 序列化/Gzip/验签二阶 CPU 墙，将核心 API 吞吐推至基线 5×–15×，并大幅压低 Go 运行镜像与上传内存峰值。

#### 2.1 会话列表、未读计数与打破 Go CPU 墙
- **冷路径编译级减负**：引入 `go.mod` 已有的 `klauspost/compress/gzip`（`BestSpeed`）+ `sync.Pool` 复用压缩器与缓冲（仅压缩 `>=1KB` 文本响应）；将前置 `redirectTrailingSlash` 移至 `NotFound`；会话列表改窄字段单 SQL（sqlc 静态扫描，去 `RowToStructByNameLax` 反射及 `password_hash` 等冗余列）。
- **物化 `last_message_id` 与 `unread_count`（强事务一致性）**：
  - 增量迁移：`conversations` 增 `last_message_id BIGINT`；`conversation_members` 增 `unread_count INTEGER NOT NULL DEFAULT 0`；
  - **统一全局锁序（防死锁）**：所有写入路径（普通发消息、Bot 回复回调、读标记推进）遵循固定顺序：**用户 pending 配额锁 → 会话行锁 → 源消息/引用帖子/成员行锁（同类多行按 ID 升序）**；先获会话锁再分配消息 ID，杜绝序列号与提交顺序倒置；
  - `MarkRead` 使用 `max(old, new)`：若 `new_last_read >= last_message_id` 则 O(1) 归零，否则精确扣减区间内对端消息，防止旧读标记重放导致计数变负；`GetUnreadCount` 与单会话未读统一读物化计数；
  - 安全灰度：加列 → 统一写路径 → 按会话加锁回填 → 影子对照校验 → 切换读（回退直接切回旧 `COUNT` 读取，不活跃删列）。
- **预序列化 + 预压缩 L1 缓存**：在 `ws.Hub` 维护原子 `OnlineEpoch()`（单机模式跳过 `RedisPresenceStore.IsOnlineMany`）；有界 L1 缓存（2,048 活跃用户，<32 MB）以 `(userID, OnlineEpoch)` 缓存预序列化 JSON 与预压缩 Gzip 字节，由发消息/已读/建 DM/关注/改资料/审删帖事件精准失效，命中时零 Marshal、零 Gzip。

#### 2.2 鉴权热路径优化（守住强吊销与兼容底线）
- 保持 Redis `auth:login:<uid>` 现有值格式不变（保跨版本存量会话与回退兼容）。
- 进程内增有界 L1 缓存（`token -> {claims, session_version, last_refreshed_at}`，4,096 条 <2 MB，短 TTL 15–30s），命中时跳过 HS256 验签、Redis `GET` 与 PG `session_version` 查询。
- **吊销强一致与 fail-closed**：登录/登出/改密/封禁/解封（补齐解封路径清 Redis）同步清本地 L1 与 Redis（多机走 Pub/Sub）；Redis 删除失败则标记短周期强制回源 PG；保留 Redis 不可用时的 fail-closed 行为；滑动续期改为距上次续期 `> TTL/3` 才发 `EXPIRE`，削减 ~99% Redis 写入与 AOF 膨胀。

#### 2.3 图片热缓存、Feed、混合搜索与写路径减锁
- **图片两层有界缓存**：① 可见性 LRU（审帖/删帖/编辑精准失效，确保撤审源站毫秒级 404）；② 不可变热图缓存（16–32 MB 内存或 128–256 MB 本地盘 LRU，上传成功时预热 `medium`，使审核建索引实现 **0 次 R2 回源读**）。
- **Feed 与热门排序**：进程内整页 + 精选评论缓存（`singleflight` + 事件失效）；[post_repo.go](../../internal/repository/post_repo.go) 公开热门查询拆分字面量 `status = 'approved'` 分支以命中表达式部分索引 `((like_count*3+comment_count*2+view_count) DESC, created_at DESC) WHERE status='approved' AND is_deleted=0`。
- **混合搜索并行与两段式回表**：[post_search.go](../../internal/service/post_search.go) 关键词与语义独立并发召回（一方失败不取消另一方，透传 `ctx`）；候选阶段仅查 `id, content, created_at` 完成可见性过滤、融合打分与分页，仅对最终 12 条加载作者与图片；将 `normalizeSearchText(query)` 移出循环；把搜索结果/向量缓存与 `singleflight` 移至 [ai_gate.go](../../internal/service/ai_gate.go) 4 并发闸门之前。
- **写路径减锁**：`SendMessage` 去除重复的 `requireMember` 和事务外冗余 `CountPendingBotTasks`（单次少 3–4 次 PG 查询）；`RecordView` 内存聚合每 5–10s 批量落库（仅改 `view_count` 不触碰 `updated_at`）；点赞/评论改原子 `+/-1` 替代全表 `COUNT(*)`；`bot_task_outbox` 增 `sender_id` 与部分索引。

#### 2.4 图片级联并发上传与 Go 极简镜像（42 MB → ~18–22 MB）
- **级联缩放 + 零拷贝裁剪 + 并发上传**：[thumbnail.go](../../internal/pkg/upload/thumbnail.go) 先从原图生成 `medium`（≤1200px）并立即释放原图引用，再用 `SubImage` 零拷贝视图从 `medium` 生成 `thumb`，`errgroup` 并发上传 3 变体（峰值堆 ~250 MB → ~80–100 MB，速度 4×–6×）；保持 `CGO_ENABLED=0`，下调 JPEG 质量（`medium 90→80`、`thumb 82→72`，省 25%–40% 存储，原图字节级保留）。
- **Go 极简镜像**：`web/static` 与 `web/templates` 采用 `//go:embed` + 预压缩 `.gz`；编译加 `-ldflags="-s -w"`；内嵌 `import _ "time/tzdata"`、新增内置 `-healthcheck` 子命令替换 Compose 中 `wget` 健康检查、仅拷贝 `ca-certificates.crt` 后切 `distroless/static` 或 `scratch`，并配 `GOMEMLIMIT=96MiB~128MiB`。

#### Stage 2 落地清单与验证状态
- **新增迁移**：[009_stage2_chat_and_hot_indexes.sql](../../migrations/postgres/009_stage2_chat_and_hot_indexes.sql)（`conversations.last_message_id`、`conversation_members.unread_count` 及保护历史 `updated_at` 的条件触发器回填、`idx_posts_approved_hot_score`、`bot_task_outbox.sender_id` 与 `idx_bot_outbox_sender_active`、`trg_posts_updated_at` 条件触发器），已同步纳入 [bootstrap_postgres.sh](../../scripts/bootstrap_postgres.sh)。
- **核心代码落地**：会话窄字段查询与统一锁序物化未读计数、会话/鉴权/图片可见性/Feed 四层带代数 CAS 防脏写的 L1 缓存、图片热图缓存与级联并发上传、混合搜索并行两段回表与浏览量批量聚合、`web/embed.go` 内嵌静态资源 + `FROM scratch`（带 `1777` `/tmp` 与 `-healthcheck`）。
- **已完成验证（2026-12-09）**：
  - `go test -race -count=1 ./...`：全部 13 个含测包全绿（含鉴权 L1 并发吊销与 Pub/Sub 断线重连清 L1、`FeedService` 失效顺序与低帖数缓存命中、搜贴/搜图代数防脏写失效与双路失败透传 `ErrAISearchBusy`、批量浏览升序防死锁、会话缓存 per-user generation 与 `sync.Pool` Gzip 复用、原图上传失败无条件清理已尝试变体等回归测试）；
  - 真实 `pgvector/pgvector:pg17` + `redis:7-alpine` 集成测试：完成 `scripts/bootstrap_postgres.sh`（`001`–`009` 迁移幂等）与 `go test -race -count=1 -tags=integration ./...` 全绿（含 `TestAuthRevokeSubscriberReconnectsAndClearsL1`、`TestFeedServiceLowPostCountHitsRedisCacheAndInvalidationOrder`、`TestMaterializedUnreadConsistencyAndDeadlockFreedom`、`comment_integration_test.go`、`upload_cleanup_integration_test.go`、`queue_integration_test.go`）；
  - `docker build` `FROM scratch` Go 运行镜像实测：**24 MB**（相对基线 `42.3 MB` 下降 **43.3%**）；容器内验证 `/app/shareo -healthcheck`（exit 0）、`Asia/Shanghai` 时区（`+08:00`）、`ca-certificates.crt` HTTPS/TLS 校验通过、`>32 MiB`（34 MiB）认证 multipart 上传落盘 `/tmp`（`1777`）无权限错误、空闲容器内存 **10.54 MiB**；
  - 容器栈运行 `scripts/test_api.sh`：**47/48 PASS**（唯一失败为未启动 AI 服务时的 `语义搜图 API`，待 Stage 3 整栈联调补齐 `test_api_ai.sh`）；
  - 热点 SQL `EXPLAIN (ANALYZE, BUFFERS)`（PG17 低内存参数，2000 帖 / 100 会话 / 800 消息 / 800 outbox）：`IsApprovedImage` 命中 `upload_artifacts_object_key_key` + `Index Only Scan` `idx_post_images_url`（`0.042 ms`）；公开 `hot` Feed 命中 `idx_posts_approved_hot_score` 无排序（`0.027 ms`）；`CountPendingBotTasks` 命中 `idx_bot_outbox_sender_active`（`0.084 ms`）；`ListConversationPreviews` 经 `c.last_message_id -> messages_pkey` 与 `uk_conversation_members_pair` 完成（`0.543 ms`，零 `COUNT(*)` 子查询）；
  - `python3 scripts/check_docs.py`：通过。
- **未测项（工具未安装，如实保留）**：
  - 本机未安装 `sqlc`（待具备 `sqlc` 环境核验 `sqlc generate` 零 diff）；
  - 本机未安装 `k6`（20 VU k6 三轮 A/B/A 吞吐与大图上传 `pprof` 待装工具后补采）。

---

### Stage 3：AI 运行态激进瘦身、推理加速与 Bot 有界并发（第三阶段）

**目标**：将 AI 运行镜像压缩 **75%–85%**（`1.33 GB → ~260–340 MB`），消除低效推理开销，并在严格守住排序与故障恢复契约的前提下将 Bot 多会话吞吐提升 **5×–8×**。

#### 3.1 依赖剥离与多阶段瘦身（两步推进）
- **Step 3a（低风险快切）**：拆分 [pyproject.toml](../../ai-service/pyproject.toml) 的导出/Torch 依赖与 ONNX 运行依赖组（显式声明 `onnxruntime`、`tokenizers`，锁定 `uv.lock`）；[ai-service/Dockerfile](../../ai-service/Dockerfile) 改多阶段构建（builder 用 `uv`，runtime 基于 `debian:bookworm-slim` + `libgomp1`，移除 `uv` 二进制与 `uvicorn[standard]` 中的 `watchfiles`/`websockets`）；轻量化健康检查消除每 10s fork Python 进程造成的 ~30 MB 周期毛刺。
- **Step 3b（去框架深度瘦身）**：用 ~30 行纯异步 `while` 循环替换 [graph.py](../../ai-service/app/agent/graph.py) 的两节点 `StateGraph`，移除 `langgraph` + `langchain-core`；仿照 [onnx_image.py](../../ai-service/app/core/onnx_image.py) 用 `onnxruntime` + `tokenizers` 直载离线校验的 `bge-small-zh-v1.5` ONNX 包，移除 `fastembed` 及 `huggingface-hub`/`tqdm`/`loguru` 等传递依赖。

#### 3.2 动态形状重导出、推理调度与索引流水线
- **ONNX 动态轴重导出**：更新 [export_image_encoder.py](../../scripts/export_image_encoder.py) 开启 `dynamic_axes`（batch 维 + 文本 `seq_len` 维），同步适配 [onnx_image.py](../../ai-service/app/core/onnx_image.py) 批量返回；文本塔取消 52 token 固定 padding 改动态长度（4–10 字中文查询无损提速 **3×–5×**），扩展导出验证集覆盖真实长宽比、灰度/透明图、长文截断与无匹配样本。
- **ORT 会话调优与查询向量缓存**：开启 `ORT_ENABLE_ALL`、`kSameAsRequested` arena 策略与环境变量化 `intra_op_num_threads`；增加按字节封顶的 Query Embedding LRU 缓存（2,048 条 ≈ 6 MB，键含 `backend + revision + preprocess_ver + norm_query`，仅缓向量不缓鉴权或跨用户回答）。
- **异步有界公平调度**：在进入线程池与解码图片前建立异步有界准入（分离排队数、执行数与待处理字节预算）；在线查询优先并配等待老化防后台索引饥饿；取消请求后须等待底层线程实际结束再释放执行槽。
- **索引流水线提速**：[indexer.py](../../ai-service/app/workers/indexer.py) 优先拉 `medium`（命中 Go 热缓存免 R2 读，保留原宽高比），JPEG 解码启用 `draft("RGB", (224, 224))`，异步下载/推理流水线 + micro-batch（`batch=2~4`）+ `UNNEST` 批量 upsert。

#### 3.3 Bot 有界跨会话并发（严格可恢复排序）
- **先修复既有上下文边界**：修改 `GetBotTask` 历史查询，在 SQL 中先按 `id < source_message_id` 过滤再 `LIMIT 20`（保持 20 条及长度限制不变）。
- **持久状态与同会话顺序**：扩展 `bot_task_outbox` 终态表达（覆盖成功回复、永久无效/最终丢弃终态），以已提交源消息与持久任务状态建立前序约束，防止退避重发或重启导致同会话乱序；同步维护历史 outbox 清理任务（须确认终态与恢复窗口，绝不误删 `bot_replies` 幂等记录）。
- **先占槽后拉取并发模型**：改造 [consumer.py](../../ai-service/app/workers/consumer.py) 与 [runtime.py](../../ai-service/app/workers/runtime.py)，采用 `Semaphore(4~6)` 先占槽再按需拉取并立即启动独立所有权心跳（杜绝囤积无心跳消息导致误重领）；限制单会话最大在途占槽保障跨会话公平；仅 ~10 ms 本地 ONNX 推理保留串行互斥；停机时停止领取并有限排空，未完成任务不 ACK。

#### Stage 3 落地清单与验证状态
- **新增迁移**：[010_stage3_bot_outbox_ordering.sql](../../migrations/postgres/010_stage3_bot_outbox_ordering.sql)（扩展 `bot_task_outbox.status` 终态 `replied`/`dropped`、增 `completed_at`/`terminal_reason` 与部分索引 `idx_bot_outbox_conv_active`、`idx_bot_outbox_terminal_completed`），已纳入 [bootstrap_postgres.sh](../../scripts/bootstrap_postgres.sh) 并验证连续两次执行幂等。
- **核心代码落地**：
  - **3.1**：剥离 `torch`/`transformers` 至 `export` 依赖组，移除 `langgraph`/`langchain-core`/`fastembed`/`watchfiles`/`websockets`（卸载 44 个传递包）；[graph.py](../../ai-service/app/agent/graph.py) 改为纯异步循环；[rag/embedding.py](../../ai-service/app/rag/embedding.py) 改为 `onnxruntime` + `tokenizers` 直载并支持 `manifest.json` SHA-256 校验；[ai-service/Dockerfile](../../ai-service/Dockerfile) 改为多阶段 `python:3.12-slim-bookworm`（`UV_PYTHON_PREFERENCE=only-system` 复用基础镜像 Python 3.12，免拷 `/opt/uv/python`）+ `libgomp1`，并清理 `.venv` 中 `tests`/`test`/`testing`、离线无用 `hf_xet`（11 MB）、`numpy/f2py`、`onnxruntime/{quantization,tools,datasets}` 与 `*.c`/`*.h`/`*.pxd`/`*.pyi`/`*.a`；[compose.orbstack.yaml](../../deploy/compose.orbstack.yaml) 改为零 Python fork 的 bash `/dev/tcp` 健康检查。
  - **3.2**：[export_image_encoder.py](../../scripts/export_image_encoder.py) 与 [onnx_image.py](../../ai-service/app/core/onnx_image.py) 适配 `dynamic_axes`（batch + 动态 `seq_len`）与 `ORT_ENABLE_ALL`/`kSameAsRequested`/环境变量 `SHAREO_AI_ONNX_INTRA_OP_THREADS`；新增 [query_cache.py](../../ai-service/app/core/query_cache.py) 按字节封顶 LRU 与 [scheduler.py](../../ai-service/app/core/scheduler.py) 在线优先+老化公平调度（取消等待底层线程退出再释槽）；[indexer.py](../../ai-service/app/workers/indexer.py) 实现 `medium` 优先拉取、JPEG `draft("RGB", (224, 224))`、下载/推理流水线；[core/vectorstore.py](../../ai-service/app/core/vectorstore.py) 与 [rag/vectorstore.py](../../ai-service/app/rag/vectorstore.py) 改为 `UNNEST` 批量 upsert。
  - **3.3**：[chat_repo.go](../../internal/repository/chat_repo.go) 与 [chat_service.go](../../internal/service/chat_service.go) 修复 `GetBotTask` 历史查询先按 `id < source_message_id` 过滤再 `LIMIT 20`，补齐 `HasPendingEarlierBotTask` 同会话前序约束、`MarkBotTaskDropped` 与不碰 `bot_replies` 的 `CleanupTerminalBotOutbox`；[consumer.py](../../ai-service/app/workers/consumer.py) 与 [runtime.py](../../ai-service/app/workers/runtime.py) 改为 `Semaphore(bot_concurrency)` 先占槽后拉取、立即启动所有权心跳、单会话限 1 在途、停机有限排空且未完成不 ACK。
- **已完成验证（2026-12-09）**：
  - `docker build` AI 多阶段镜像二次瘦身实测：**334 MB**（由 `383 MB` 再降 `49 MB`，相对基线 `1.33 GB` 下降 **74.9%**、减重 `996 MB`，达标 `~260–340 MB`；未含 MinIO 整栈四镜像合计 `883 MB`，相对 `1.90 GB` 下降 **53.5%**）；`app.main` 容器实测冷启内存 **63–66 MiB**（`docker stats`），连续 5 次执行 `compose.orbstack.yaml` 同款 bash `/dev/tcp` 健康检查均返回 `HTTP/1.1 200 OK` 且 uvicorn 零异常报错刷屏；
  - 真实权重 `bge-small-zh-v1.5` 数值对齐与同口径 RSS 实测（挂载本机 Docker 卷 `shareo-orbstack-ai-model-cache` 中的 `models--Qdrant--bge-small-zh-v1.5`，对照旧镜像 `shareo-step2-rbnye-ai:97f81e8` 的 `fastembed` 输出，覆盖中/英/混合短句、标点空白、空串、`[CLS]/[SEP]/[PAD]/[UNK]` 特殊 token、>512 token 中/英/混合长文截断共 14 条样本及 `batch_size=1/4/8/14`）：
    - 数值一致性（直测 `OnnxTextModel` 内置 CLS 池化 + L2 归一化，无需外层二次归一化）：`passage_embed`（`batch_size=8`）与 `query_embed` 均达 `min_cos = 1.00000000`、`max_abs_err = 0.00e+00`；跨 `batch_size=1/4/14` `min_cos = 1.00000000`、`max_abs_err <= 1.08e-07`（`SHAREO_AI_LOW_MEMORY=false/true` 一致，全部远高于 `>= 0.9999` 门禁）；
    - 同 `batch_size` 进程 RSS（`/proc/self/status` `VmRSS` / `VmHWM`，12 条样本同批口径对照）：
      - `batch_size=8`（项目默认）：旧 `fastembed` 冷启 `10.65 MiB` → 加载后 `193.52 MiB`（`581.3 ms`）→ 稳态 `265.11 MiB`（HWM `265.11 MiB`）；新 `OnnxTextModel` 默认模式冷启 `13.17 MiB` → 加载后 `180.75 MiB`（`445.4 ms`）→ 稳态 **`247.34 MiB`**（HWM `247.34 MiB`，**-6.7%**）；`SHAREO_AI_LOW_MEMORY=true` 加载后 `196.21 MiB` → 稳态 **`238.44 MiB`**（**-10.1%**，峰值 HWM `288.10 MiB`）；
      - `batch_size=12`（全量同批 512-token padding 压力口径）：旧 `fastembed` 稳态 `397.97 MiB`（HWM `397.97 MiB`）；新 `OnnxTextModel` 默认模式稳态 **`379.32 MiB`**（HWM `379.32 MiB`，**-4.7%**）；`SHAREO_AI_LOW_MEMORY=true` 稳态 **`332.69 MiB`**（**-16.4%**，禁用 CPU arena 导致瞬时峰值 HWM 升至 `499.85 MiB`）；
  - 动态轴 ONNX 导出与短中文查询提速实测（使用本机 `shareo-orbstack-ai-model-cache` 中的 `OFA-Sys/chinese-clip-vit-base-patch16` 快照 `36e679e65c2a2fead755ae21162091293ad37834` 与 `export` 依赖组补齐 `onnx>=1.16` 后，运行 `scripts/export_image_encoder.py vit-int8-onnx .local/shareo/image-artifacts/vit-int8-dynamic`）：
    - 导出与校验通过（`232 MB`，`image.onnx` 85 MB + `text.onnx` 146 MB + `tokenizer.json` 429 KB，`dynamic_axes=True`，`preprocess_ver="v2"`）：`min_image_cos = 0.981821`、`min_text_cos = 0.983855`；预处理与 `ChineseCLIPProcessor` 最大绝对误差 `4.77e-07`；
    - 文本动态长度 vs 定长 52 padding 精度一致：PyTorch FP32 参照在 6 条中/长查询（4–52 token）上 `pt_dyn_vs_pad = 1.000000`；动态轴 INT8 ONNX 对照 PyTorch FP32 余弦 `0.983855–0.990641`（对照旧定长 52 bundle `0.988152–0.995274`）；
    - 短中文查询延迟加速比（`vit-int8-onnx`，单线程、禁用 Query 缓存、预热后 50 次均值）：2 字（4 tok）`31.78 ms → 3.27 ms`（**9.71×**）、4 字（6 tok）`31.78 ms → 5.92 ms`（**5.37×**）、10 字（12 tok）`32.51 ms → 8.37 ms`（**3.88×**）、20 字（22 tok）`32.05 ms → 15.41 ms`（**2.08×**）、超长（52 tok）`32.09 ms → 42.21 ms`（**0.76×**），4–10 字短查询达成 `3×–5×` 无损提速目标；
  - 低内存栈端到端回归（`compose.orbstack.yaml` + `compose.low-memory.yaml` + `--profile fixture`，挂载 `vit-int8-dynamic` 与 `bge-small-zh-v1.5`）：
    - `scripts/test_api.sh`：**48 PASS, 0 FAIL**（含动态轴 ONNX 语义搜图 API）；
    - `scripts/test_api_ai.sh`（通过 `llm-fixture`）：**15 PASS, 0 FAIL**（含内部鉴权、readiness、普通私聊隔离、默认 RAG 无轨迹、显式 Agent 受控工具轨迹与引用）；
    - 容器实测内存（`docker stats --no-stream`，4 核心服务不含 MinIO/`llm-fixture`）：冷启合计 **`105.75 MiB`**（PG `26.14` + Redis `9.88` + Go `8.85` + AI `60.88 MiB`）；完成搜图+文本索引+RAG+Agent 三塔全载后合计 **`546.7 MiB`**（PG `32.94` + Redis `7.22` + Go `15.57` + AI `491.0 MiB`，印证 Stage 4 图像塔空闲卸载与量化压缩的必要性）；
  - Go：`go vet ./...`、`go test -race -count=1 ./...` 与真实 PG17 + Redis 7 下 `go test -race -count=1 -tags=integration ./...` 全部 13 个含测包全绿（含 `TestStage33BotHistoryBeforeLimitAndOutboxOrderingCleanup`）；
  - Python：`ruff check .`、`uv run --frozen pytest -m "not integration"`（**186 passed, 4 skipped**，含 `OnnxTextModel` CLS+L2 归一化、RGBA 先转 RGB 再缩放、Agent 空候选跳过 `/internal/posts/agent/read`、1/2/4 活动会话固定 Provider fixture 吞吐对照、同会话严格串行与停机排空不 ACK）与真实 PG17 + Redis 7 下 `uv run --frozen pytest -m integration`（**8 passed**，含 `UNNEST` 批量 upsert 与双消费者断连重领/同会话乱序恢复）；
  - `python3 scripts/check_docs.py`：通过。
- **未测项（如实保留）**：
  - 本机未配置在线 LLM API 凭据（`SHAREO_AI_LLM_API_KEY` 未设置），四套在线评测集（38 搜图 / 32 搜贴 / 30 v2 RAG / 36 v2 Agent）与真实在线 LLM 联调待提供有效凭据后复评；
  - 本机无 pinned `clip_cn_rn50.pt` 原始权重与 `cn_clip` 包，`rn50-onnx` 动态轴重导出待获取原始 checkpoint 后补跑（当前动态轴导出已于 `vit-int8-onnx` 完整实测）。

---

### Stage 4：实验驱动的激进压缩与按需存储演进（第四阶段 · 单因子门禁）

本阶段各项改造相互独立，**每次仅变更单因子**，在目标硬件实测确认“净性能/空间收益成立 + 质量门禁不退化”后方可默认开启：

1. **双模型量化试验**：
   - **子阶段 4B（`bge-small-zh-v1.5` 动态 INT8 量化，已完成离线脚本与同容器 A/B 实测，默认维持 FP32 待在线评测确认）**：
     - 新增离线量化脚本 [quantize_text_encoder.py](../../scripts/quantize_text_encoder.py)（在宿主机 `export` 环境运行，对 `Qdrant/bge-small-zh-v1.5` 的 `model_optimized.onnx` 执行 `onnxruntime.quantization.quantize_dynamic`，`QInt8` per-channel + `DefaultTensorType=FLOAT`，生成带 SHA-256 `manifest.json` 的离线包，可直接经 `SHAREO_AI_TEXT_ARTIFACT_DIR` 加载；`TextEmbedder.revision` 在 `__init__` 阶段即以 `manifest.json` SHA-256 确定不变，`reconcile_index.py` 可准确识别 FP32→INT8 版本变更并隔离查询缓存）。
     - **同容器单因子 A/B 实测（2026-12-09，ARM64 OrbStack `shareo-ai-stage4a:local` 瘦身运行镜像，`SHAREO_AI_LOW_MEMORY=true`、单线程、`OMP/OPENBLAS/MKL_NUM_THREADS=1`）**：
       - **模型体积与加载**：`94.78 MB`（`90.39 MiB`）→ **`23.90 MB`**（`22.80 MiB`，**-74.8%**）；首次加载 `201.73 ms` → **`62.67 ms`**（**3.22×**）。
       - **内存占用（`/proc/self/status`）**：加载后 `VmRSS` `217.80 MiB` → **`131.39 MiB`**（**-86.41 MiB / -39.7%**），`VmHWM` `231.89 MiB` → **`132.64 MiB`**（**-42.8%**）；批处理稳态 `VmRSS` `266.02 MiB` → **`204.22 MiB`**（**-61.80 MiB / -23.2%**），峰值 `VmHWM` `374.77 MiB` → **`347.87 MiB`**（**-7.2%**）。
       - **推理延迟（单线程、禁用查询缓存，预热后 30 次均值）**：短查询（4 字）`3.06 ms → 0.98 ms`（**3.12×**）、中查询（36 字）`9.79 ms → 3.16 ms`（**3.10×**）、长查询（~250 字）`71.56 ms → 27.51 ms`（**2.60×**）；`batch_size=8` 批量编码（16 文档）`286.00 ms`（`17.87 ms/doc`）→ **`99.87 ms`**（`6.24 ms/doc`，**2.86×**）。
       - **精度与检索重合**：15 条多类型样本（含中/英/混排/标点空白/特殊 token/>512 截断/空串）`min_cos = 0.975021`（空串）、14 条非空样本 `min_cos = 0.989876`、`mean_cos = 0.991622`、`max_abs_err = 0.035274`；100 条本地多主题中文语料 / 20 条查询对照 FP32 基线达到 **Top-1 一致率 `100%`（20/20）**、**Recall@5 `97.0%`**、**Recall@10 `94.0%`**（最差单查询 `70.0%`）。
     - **当前策略**：**保持默认 FP32 不变**，待后续具备在线 LLM 凭据补跑四套在线评测集确认零退化后再决定是否切换默认。
   - 视觉模型（`rn50 image.onnx`，ResNet-50 `Conv` 主导）暂不实施（本机缺 pinned `clip_cn_rn50.pt` 权重与 `cn_clip` 包）。
2. **图像塔空闲卸载开关（子阶段 4A，已完成 A/B 实测并在低内存 Compose 默认启用 `120s`）**：
   - 新增配置 `SHAREO_AI_IMAGE_TOWER_IDLE_UNLOAD_SECONDS`（[config.py](../../ai-service/app/config.py) 代码默认 `0` 关闭，范围 `0..86400`；[compose.low-memory.yaml](../../deploy/compose.low-memory.yaml) 默认启用 `${SHAREO_AI_IMAGE_TOWER_IDLE_UNLOAD_SECONDS:-120}`；[onnx_image.py](../../ai-service/app/core/onnx_image.py)、[embedding.py](../../ai-service/app/core/embedding.py)、[main.py](../../ai-service/app/main.py)）：仅卸载空闲超时且无在途推理的 `image` 视觉塔 ORT session，保留 `text` 塔、`self._verified`、`self._processor`、`self._tokenizer` 与 `/readyz/image-search` 的 `ready` 语义；Linux/glibc 下容错调用 `malloc_trim(0)`；`lifespan` 启动后台定时检查并在停机时干净取消。
   - **同容器栈 A/B 实测（2026-12-09，ARM64 OrbStack 低内存栈，`vit-int8-dynamic` + `bge-small-zh-v1.5`，`scripts/test_api.sh` 均 48/48 PASS）**：
     - 基线 A（`SHAREO_AI_IMAGE_TOWER_IDLE_UNLOAD_SECONDS=0`）：三塔全载后 `ai-service` `docker stats` `484.9 MiB`（闲置 20s 后 `491.7 MiB`），`/proc/1/status` `VmRSS = 546,008 kB`（`533.21 MiB`）、`VmHWM = 582,304 kB`（`568.66 MiB`），四核心服务合计 `537.5 MiB`；
     - 实验 B（`SHAREO_AI_IMAGE_TOWER_IDLE_UNLOAD_SECONDS=15`，用于快速触发同一卸载路径）：三塔全载卸载前 `ai-service` `498.4 MiB`（`VmRSS = 560,132 kB / 547.00 MiB`，`VmHWM = 596,536 kB / 582.55 MiB`，四服务合计 `544.5 MiB`）→ 闲置 `16.9s` 卸载并 `malloc_trim=True` 后降至 **`322.7 MiB`**（净省 **`175.7 MiB / -35.3%`**，`VmRSS = 379,124 kB / 370.24 MiB` 净降 **`176.77 MiB / -32.3%`**，四服务合计降至 **`368.3 MiB`**）；卸载后 `/readyz/image-search` 仍返回 HTTP 200 `ready` 且 `/v1/search/images` 正常命中无需重载；再次触发新图索引冷重载耗时仅 **`107.1 ms`**（首次加载 `141.1 ms`，跳过 SHA-256 校验与 tokenizer 重载），重载后 `ai-service` `451.3 MiB`（`VmRSS = 510,916 kB`，`VmHWM` 维持 `596,536 kB` 未上涨）。
   - **结论**：零精度影响，稳态净省约 `176 MiB` RSS，冷重载仅 `~107 ms`（位于异步图像索引后台路径，不影响在线搜图查询延迟），已在 `deploy/compose.low-memory.yaml` 默认启用 `120` 秒（`config.py` 代码默认维持 `0`）。
3. **pgvector `halfvec` 分步迁移（子阶段 4C，已完成 PG17 A/B 实测并落地表达索引 + 原精度重排，基础列暂不变）**：
   - **真实 PG17（`pgvector 0.8.7`，低内存参数 `shared_buffers=96MB` / `maintenance_work_mem=32MB`，3,000 条聚类归一化向量 × 50 查询）单因子 A/B 实测**：
     - **512 维文本（`post_chunk_embeddings`）**：索引体积 `8.20 MB → 4.11 MB`（**-49.85%**）、建索引 `1,512.2 ms → 950.4 ms`（**-37.2%**）、`EXPLAIN` 均值 `0.572 ms → 0.561 ms`（命中 `idx_*_halfvec`）、Recall@10 `0.636 → 0.658`、Recall@20 `0.605 → 0.634`（零退化且略有提升）；
     - **1024 维图像（`image_embeddings_rn50`）**：索引体积 `24.58 MB → 8.20 MB`（**-66.64%**，单 8 KB 页可容纳更多 `halfvec(1024)` 节点）、建索引 `3,102.9 ms → 1,567.6 ms`（**-49.5%**）、`EXPLAIN` 均值 `1.012 ms → 0.735 ms`（**-27.4%**）、Recall@10 `0.552 → 0.566`、Recall@20 `0.541 → 0.551`；
     - **512 维图像（`image_embeddings_vit_int8`）**：索引体积 `8.20 MB → 4.10 MB`（**-49.95%**）、建索引 `1,522.2 ms → 1,017.0 ms`（**-33.2%**）、`EXPLAIN` 均值 `0.608 ms → 0.554 ms`（**-8.9%**）、Recall@10 `0.642 → 0.646`、Recall@20 `0.622 → 0.627`；
     - **`model_revision` 后置过滤核查**：当 50% 行为旧版本时，无 `WHERE` 或显式 `WHERE model_revision = %s` 可避免 `(%s::text IS NULL OR model_revision = %s)` 干扰优化器；在 50% 过滤场景下 `pgvector 0.8.7` 支持 `SET LOCAL hnsw.iterative_scan = relaxed_order`（`vit_512` 过滤后 Recall@10 由 `0.646` 提升至 `0.880`）。
   - **已落地改造（独立可回滚，不改基础 `embedding vector(D)` 列）**：
     - 新增增量迁移 [011_stage4c_halfvec_hnsw_indexes.sql](../../migrations/postgres/011_stage4c_halfvec_hnsw_indexes.sql) 并纳入 [bootstrap_postgres.sh](../../scripts/bootstrap_postgres.sh)，将 4 张向量表 HNSW 索引替换为 `(embedding::halfvec(D)) halfvec_cosine_ops`（回滚仅需重建原 `vector_cosine_ops` 索引并删 `*_halfvec`）；
     - 更新 [core/vectorstore.py](../../ai-service/app/core/vectorstore.py) 与 [rag/vectorstore.py](../../ai-service/app/rag/vectorstore.py) 采用两阶段查询（第一阶段经 `halfvec(D)` HNSW 召回 `max(limit*3, 40)` 候选，第二阶段用基础 `vector(D)` 列精确重排），同时在 `model_revision is None` 时省略 `WHERE` 子句、非空时使用纯等值 `WHERE model_revision = %s`；当 `candidate_limit > 40` 时事务内局部抬升 `hnsw.ef_search = min(candidate_limit, 1000)`，当按 `model_revision` 过滤时局部开启 `hnsw.iterative_scan = relaxed_order`，避免默认 `ef_search=40` 导致候选截断。
   - **基础列迁移备审结论**：当前 3,000 行下堆表 `vector(512)` 约 `8.60 MB`、`vector(1024)` 约 `16.86 MB`；已通过表达索引节省 50%–67% HNSW 内存/磁盘且保留原精度重排；仅当未来单表向量规模显著增长（如 `>100k` 行）且四套在线评测确认纯 `halfvec` 无召回退化时，再评估将基础 `embedding` 列迁为 `halfvec(D)`。
4. **实测触发的专项优化（本轮暂不实施，留作按需触发项）**：
   - **R2 配额批量租约预扣**：若压测证实 R2 配额单行更新成为热点，改为内存原子预扣小批次配额（崩溃最多少用极小余额，绝不超额）；
   - **中文关键词 `pg_trgm` 部分 GIN 索引**：仅在目标数据规模与典型中文查询 `EXPLAIN` 证实净收益时启用；
   - **跨帖对象去重（引用计数）**：如需压榨对象存储，引入独立引用计数表 `content_blobs(sha256, object_key, ref_count)` 解耦物理删除，禁止直接复用 `upload_artifacts.object_key`；
   - **单机非 R2 `LocalFS` 驱动**：如存在不使用 R2 的单机低配部署需求，新增本地文件系统驱动（`sendfile(2)` 零拷贝直出）替代 MinIO 容器。

#### Stage 4 全栈最终验收汇总（2026-12-09）
- **代码级全量测试（全绿）**：
  - Go：`go vet ./...`、`go test -race -count=1 ./...`、以及真实 `pgvector/pgvector:pg17`（连续两次 `scripts/bootstrap_postgres.sh` 验 `001`–`011` 全迁移幂等）+ `redis:7-alpine` 下 `go test -race -count=1 -tags=integration ./...` 全部 13 个含测包通过；
  - Python：`cd ai-service && uv run --frozen ruff check .` 通过，`uv run --frozen pytest -m "not integration"` **196 passed, 4 skipped**，真实 PG17 + Redis 7 下 `uv run --frozen pytest -m integration` **9 passed**（含 Stage 4C `halfvec` 索引存在性与精确重排集成测试）。
- **低内存容器栈端到端终验（`compose.orbstack.yaml` + `compose.low-memory.yaml` + `--profile fixture`，`vit-int8-dynamic` + `bge-small-zh-v1.5`，确认 `SHAREO_AI_IMAGE_TOWER_IDLE_UNLOAD_SECONDS=120` 生效）**：
  - `scripts/test_api.sh`：**48 PASS, 0 FAIL**；
  - `scripts/test_api_ai.sh`：**15 PASS, 0 FAIL**；
  - **四核心镜像总体积（不含 MinIO）**：AI `334 MB` + Go `24 MB` + PG17 `485 MB` + Redis 7 `39.9 MB` = **`883 MB`**（相对基线 `1.90 GB` 下降 **53.5%**，其中 AI `-74.9%`、Go `-43.3%`）；
  - **四核心服务实测内存（`docker stats --no-stream`，不含 MinIO/`llm-fixture`）**：
    - 冷启动：**`107.50 MiB`**（PG `22.46` + Redis `8.03` + Go `16.52` + AI `60.49 MiB`，AI `VmRSS=88.37 MiB` / `VmHWM=88.37 MiB`）；
    - 三塔全载（跑完 `test_api.sh` + `test_api_ai.sh`）：**`527.72 MiB`**（PG `33.29` + Redis `7.96` + Go `9.77` + AI `476.7 MiB`，AI `VmRSS=512.97 MiB` / `VmHWM=538.66 MiB`）；
    - 默认 `120s` 视觉塔空闲卸载稳态（`idle_s=124.0`，`malloc_trim=True`，`/readyz/image-search` 保持 `ready`）：**`377.74 MiB`**（PG `33.88` + Redis `6.31` + Go `11.45` + AI `326.1 MiB`，AI `VmRSS=330.84 MiB` 净降 `182.13 MiB / -35.5%`，`VmHWM=538.66 MiB`），达标方案 A+ `~280–420 MB` 稳态目标。
- **外部条件未测项（如实保留）**：在线 LLM 四套评测集（本机未配置 `SHAREO_AI_LLM_API_KEY`）、`k6` 20 VU 吞吐压测与 `sqlc generate` 零 diff 核验（本机未装 `k6`/`sqlc`）、`rn50` 动态轴导出与视觉塔量化（缺 pinned `clip_cn_rn50.pt` 与 `cn_clip`）。

---

## 四、回退与容量核算规则

- **独立可回退**：每个阶段拆分为可独立回滚的提交与配置开关；旧镜像、旧向量表与原始权重仅在新版本通过回归且过回退窗口后退役。
- **诚实统计峰值**：备份、蓝绿切换双份镜像、AOF 重写、索引分批重建期间的临时峰值磁盘与内存单独列账，不排除临时开销后虚报达标。
- **不混用局部与整栈指标**：切块数下降、Redis 命令数减少、镜像缩小均只记为分项指标，最终放行以固定负载下的整栈有效完成吞吐、延迟分布、内存曲线与磁盘占用为准。
