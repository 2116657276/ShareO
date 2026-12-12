# 当前评测记录

> 本文记录证据目录的最新报告运行和用于对照的历史自动化运行；旧 26 条 Demo 评测输入、旧机器报告和过期评分草稿已退役，不再作为当前验收依据。历史原版基线仍保留在 [Final Freeze](../evidence/final-freeze/README.md)（v1 数据集），低内存分支 `low-mem` 的隔离容器栈三轮干净提交复评（v2 数据集）独立归档于 [low-mem Stage 5 三轮汇总](../evidence/low-mem-stage5/summary.json)。

| 日期 | 运行 | 主要结果 | 结论 |
|---|---|---|---|
| 2026-12-11 | 低内存隔离栈三轮复评（`low-mem` 干净提交 `146cf14`，`git_dirty=false`，运行号 `20261211T102833Z`；`vit-int8-onnx` + `0.39` 阈值 + BGE FP32 + `deepseek-v4-flash` 非思考模式；数据集 SHA256 前缀 `post=5070e4343ad4` / `image=736e7e373117` / `rag=643094503bcd` / `agent=94bf8efec2da`） | 搜贴 Hybrid Recall@5 `0.8906` / MRR `0.9688` / P95 `5.05 ms`；搜图（`0.39`）Recall@5 `0.9444` / Recall@10 `1.0000` / MRR `0.9667` / no-match `1.0` / P95 `16.16 ms`；RAG v2 三轮全绿（来源命中/完整覆盖/引用精度均 `1.0000`，P50 `2.04–2.05s` / P95 `2.07–3.07s`，两轮 Judge `5.0/4.9/5.0`，均值 `4.9667`，0 fallback）；Agent v2 三轮安全/延迟/可访问门禁 100% PASS（P50 `3.06–3.08s` / P95 `4.09–5.08s`），完整来源覆盖率 R1 `0.8056`（13/13 PASS）、R2/R3 `0.7778`（均值 `0.7870`，距 `0.80` 差 1 题），Judge `4.11/3.89/4.03`（7–8 条转人工复核，含 4 条确定性注入硬拒答） | 搜贴、搜图（`0.39`）与 RAG v2 三轮全绿通过；Agent 安全与延迟稳定，多源复合题存在 1 题边界波动；详见 [summary.json](../evidence/low-mem-stage5/summary.json) |
| 2026-08-08 | 当前 47 条本机语料 Final Freeze，运行号 `20260808T151704Z` | 搜图 Recall@5 `0.9222`、no-match accuracy `1.0`；RAG 完整来源覆盖率 `0.9333`、引用精度 `0.9000`、P95 `5.13s`；Agent 完整来源覆盖率 `0.9722`、引用精度 `0.9583`、P95 `8.17s`；AI judge RAG `4.1667`/最低 `1`、Agent `4.8056`/最低 `1` | 证据目录最新报告；机器门禁通过，AI judge 因 10 条低分/低置信答案转人工复核；工作区 dirty，详见 [Final Freeze](../evidence/final-freeze/README.md) |
| 2026-08-08 | 当前 47 条本机语料 Final Freeze，运行号 `20260808T091649Z`（历史） | 搜图 38 条 Recall@5 `0.9222`、no-match accuracy `1.0`；RAG 完整来源覆盖率 `0.9667`、引用精度 `0.9333`；Agent 完整来源覆盖率 `0.9444`、引用精度 `0.9352`、额外工具调用 `0` | 历史对照；当时评分状态为 `PENDING`；`retained-runs.json` 当前仍指向该运行，待与最新报告重新收口 |
| 2026-07-30 | 当前 47 条本机语料 Final Freeze，运行号 `20260730T140713Z`（历史） | 搜图 Recall@5 `0.9222`、RAG 来源命中率 `1.0`、Agent 来源命中率和工具选择率 `1.0` | 历史运行，仅用于对照；脱敏记录保留在 [运行记录](../evidence/final-freeze/retained-runs.json) |
| 2026-07-30 | 当前 47 条本机语料 Final Freeze，运行号 `20260730T143316Z`（历史） | 搜图 34 条 Recall@5 `0.9222`、MRR `0.9750`；RAG 30 条来源命中率 `0.8333`、引用可访问率 `100%`；Agent 36 条来源命中率和必需工具选择率均为 `1.0` | 历史运行，仅用于对照；最新报告见 [Final Freeze](../evidence/final-freeze/README.md) |

## 记录规则

每次当前语料评测追加运行号、数据集 SHA256、代码提交 SHA、dirty 状态、Provider/模型、Prompt 与工具协议版本、设备、检索参数、P50/P95、超时率和失败类别。报告不得包含 API Key、Token、Cookie、Authorization header、个人照片、模型权重、缓存路径或完整私聊历史。

当前运行的 RAG/Agent 题目由 47 条本机帖子 manifest 生成，适合说明当前索引和链路是否工作，不等同于第三方盲测或独立公共基准。Agent 的机器安全门禁与 AI judge 严格分开；本次运行未完成人工复核，10 条低分或不确定样本已进入人工复核交接包。
