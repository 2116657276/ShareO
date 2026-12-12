# ADR-010：低内存部署的激进资源压榨与高性能演进路线（方案 A+）

- 日期：2026-12-08（2026-12-10 完成 Stage 5.1 真实 LLM 评测与 BGE 默认裁定）
- 状态：已接受（Stage 1–4 工程改造、三套 GitHub CI 与 Stage 5.1 真实在线 LLM 四套评测均已完成：搜图 `0.39` 阈值、搜贴、RAG 两轮 Judge `5.0/5` 与 Agent 机器门禁 `13/13` 均通过，单因子对照证实 `bge-small-zh-v1.5` 动态 INT8 在 RAG 存在漏召回，正式维持 FP32 默认；下一阶段进入 **Stage 5.2 全面压测、故障恢复与正式三轮归档**）

## 背景

`low-mem` 分支（原 `deploy/vps-low-memory`，基线 `991f1ae`）已将搜图后端切换为 `rn50-onnx`，并支持通过私有 Cloudflare R2 移除本地 MinIO 容器。但源码审计与已有压测证据表明，整栈仍存在显著的性能墙与资源浪费：

- **性能墙**：20 VU 核心会话压测在 `1,244 RPS` 时 PostgreSQL 2 vCPU 节流达 `94.5%`；卸掉数据库压力后，Go 侧每请求 60–80 KB JSON 序列化 + 标准库 Level-6 Gzip、`/api/v1/images/*` 残留 `NoCache` 头与 `.webp` 实时 Gzip、图片读取双倍 `HEAD+GET`、ONNX 文本塔固定 52 token padding、以及 Bot 串行 `batch=1` 消费会依次成为瓶颈。
- **正确性与长周期容量隐患**：正文切块器在“早句界 + 长尾”输入下会重复命中已消费句界并生成大量退化 chunk；正文对账缺少内容/版本指纹；上传限流晚于 `FormFile` 且过期清理先删记录再删对象导致孤儿泄露；Redis Streams 与容器日志缺乏安全裁剪和轮转上限。
- **内存与磁盘冗余**：AI 运行镜像仍捆绑运行时不使用的 `torch`、`transformers`、重型 `fastembed` 传递依赖及仅包裹两节点循环的 `langgraph`（镜像 ~1.33 GB）；图片上传双 Lanczos 缩放峰值堆约 250 MB；PostgreSQL 默认连接池与 WAL 未针对低配 VPS 收口。

## 决定

采用 **方案 A+（保留 Go + Python + PostgreSQL/pgvector + Redis 职责边界的渐进式深度重构）**，以完整保留既有业务功能、权限复核与故障恢复契约为前提，追求核心有效吞吐提升 **5× 以上**、整栈稳态内存降低 **60%–68%**、运行镜像与长期存储占用降低 **60%–75%**。暂不将 ONNX 推理与 Agent 合入 Go 单二进制（方案 B 保留为极小规格 VPS 的远期可选路线）。

核心架构约束如下：

1. **维持数据所有权与可见性红线**：Go 继续独占 PostgreSQL `public` 写权限与对象存储凭据；Python 仅写 `ai` schema 派生向量。所有公开帖子、图片与 Bot 引用必须继续执行 `approved AND is_deleted=0` 最终复核，任何缓存不得绕过权限检查。
2. **安全与事务正确性优先于局部速度**：
   - 保留 PostgreSQL `session_version` 持久化吊销真源和 Redis 故障时的受保护接口 fail-closed 语义；鉴权 L1 缓存必须保持 `auth:login:<uid>` 键格式兼容、短 TTL 及全路径强失效。
   - 物化 `unread_count` 必须统一所有聊天写入、Bot 回调与读标记推进的全局锁序，并通过加锁回填与影子校验切换。
   - Bot 并发必须先修复历史上下文 SQL 过滤、补齐 outbox 终态与持久同会话排序，严禁以提前 ACK 或仅靠进程内锁换吞吐。
   - Redis Streams 采用基于消费组 Pending 与未投递位点的安全 `XTRIM MINID`（兼容 Redis 7），禁止直接给 `XADD` 写死 `MAXLEN` 导致未消费消息丢失。
3. **分阶段、实验驱动放行**：先采集洁净基线（Stage 0），按正确性止血（Stage 1）→ Go/PG 5× 吞吐与极简镜像（Stage 2）→ AI 深度瘦身与有界并发（Stage 3）→ 实验驱动压缩（Stage 4）推进；量化、图像塔空闲卸载、`halfvec` 迁移及 `pg_trgm` / R2 批量预留等高变动项独立做 A/B 性能与质量复评，仅在目标硬件证实净收益且四套评测质量不退化时默认启用。
4. **纯 Go 静态构建默认延续**：Go 镜像默认维持 `CGO_ENABLED=0`（通过 JPEG 质量调优与极简镜像兼顾体积与部署简洁），不默认引入 CGO + `libwebp`；切换极简运行镜像前必须内置 `-healthcheck` 子命令、内嵌 `time/tzdata` 并携带 `ca-certificates.crt`。

## 后果

- 详细分阶段改造清单、数据库迁移与回退策略、以及各阶段验收门禁统一维护于 [低内存与性能深度优化设计](../design/low-memory-optimization.md)。
- 历史 `final-freeze` 证据继续作为原版基线归档，不混用口径；优化后的性能、内存与磁盘收益必须基于 Stage 0 采集的同硬件同配额基线做 A/B/A 对照验证。
- 实施过程中如新增数据库列、清理任务表或 outbox 终态，均以向后兼容的增量迁移交付，保留清晰回退窗口。
