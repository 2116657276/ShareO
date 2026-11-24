# 会话列表在线状态批量查询 A/B/A 复测

本轮只评估普通私聊列表的在线状态读取，不改变公开 HTTP API。候选 B 把逐会话
`EXISTS` 改为对未命中本地 Hub 的对端执行一次 `MGET`；HTTP 响应字段、排序和
Redis 故障时的 fail-soft 语义保持不变。

## 结论

值得作为独立的小 PR 提交，但只应声明 Redis 命令数和应用层往返减少，不应声明
延迟改善。A1、B、A2 每组正式请求均为 HTTP 200，返回数量和会话顺序正确；
A 的 `EXISTS` 次数随会话数线性增长，B 在三个规模都固定为每请求一次 `MGET`。
延迟样本没有呈现跨规模稳定改善，100 会话的中位数下降但 p95 基本持平，不能
据此写延迟收益。

## 环境

- 日期：2026-11-24；Apple Silicon，OrbStack `linux/arm64`。
- 基线 A：`698307b03b544a3350edb6a333e662488b1ba0fa`。
- 候选 B：`b3b5f949deeb36107e5b12f528dac50655c03b18`，只改 presence 相关
  5 个文件，未带入原型分支的其他文档或脚本回退。
- 采样改造：`91fc13798b87531cc7e71a610c0d8c0b87b3148e`；本记录初版：
  `5d7df346c68bfbcd5c5345bfee0b79b0e4b863d7`。
- A 镜像：`shareo-presence-ab-20261124-app:a-698307b`，
  `sha256:de82ae91c08f6c22bd912efa4fd12bc165c143fbe4504c24de2ec5690bf1c79d`，
  创建于 `2026-11-23T22:16:13+08:00`。
- B 镜像：`shareo-presence-ab-20261124-app:b-b3b5f94`，
  `sha256:ae3d682a0af0e5426496ccbe1a30ff618c7a60c2f310e2ac7051ae432e319f4c`，
  创建于 `2026-11-24T13:11:10+08:00`。
- Compose 项目：`shareo-orbstack-presence-ab-20261124`；Go 发布
  `127.0.0.1:18093 -> 8080`。
- 实际卷：`shareo-orbstack-presence-ab-20261124-{postgres-data,redis-data,minio-data}`。
- 启动服务：`postgres`、`postgres-init`、`redis`、`minio`、`app`；未启动
  `ai-service`、`llm-fixture` 或 `ai-warmup`，因此未创建模型缓存卷，也未调用
  任何 LLM。
- 复用镜像：PostgreSQL `pgvector/pgvector:pg17`
  `sha256:ea96e1a928194d1e68177f53a4d05cf972ce6bbf2eeff6d7e94b447b95c6395c`；
  Redis `redis:7-alpine`
  `sha256:eab78b9649d5ca8b91192621c91136c9c1465a81338fb686fbc02bac4dd851ae`；
  MinIO `shareo-orbstack-minio:latest`
  `sha256:8745ee86781985a0ee7a6b9a9d92a5c6b73fa5f8a02bb65816365c8b7b0b930f`。
  A/B 两个 Go 镜像为新打标签并重建二进制；B 复用了 Go 依赖层缓存，A 的
  `go mod download` 在本轮重新执行。
- 旧 `shareo-orbstack` 栈继续运行在 `127.0.0.1:18080`；原工作区的 `TASK.md`、
  `docs/eval/README.md` 本地修改和 Homebrew 服务未被触碰。

启动前用 `docker compose config --format json` 核对项目名、发布端口和四个渲染
卷名；启动后核对容器标签、实际挂载和 app 镜像 ID。切换 app 时 PostgreSQL 与
Redis 容器 ID 均未变化。

## 数据与采样

三组 owner 只在 A 上 seed 一次：

| 会话数 | owner ID | 固定 fixture |
| ---: | ---: | --- |
| 1 | 2 | 1 个 peer、1 条合成消息 |
| 10 | 4 | 10 个 peer、10 条合成消息 |
| 100 | 15 | 100 个 peer、100 条合成消息 |

每个 owner 单独登录；请求为单用户、无 WebSocket、无引用预览、顺序执行。每组
先预热 1 次，预热不计入命令数和延迟窗口；随后正式请求 20 次。命令数取同一
窗口前后 `INFO commandstats` 的 `EXISTS`/`MGET` 差值。`INFO commandstats` 是
Redis 实例级统计；本轮未启动 AI worker，`EXISTS`/`MGET` 只来自 presence 路径。

命令数不是抓包 RTT。当前 Go Redis 客户端未使用 pipeline，因此一次 presence
命令对应一次应用层请求/响应；下表的“估算往返”只是按这一口径换算，不是网络
抓包测量。

## A/B/A 结果

每组 20 次正式请求；median/p95 为 HTTP 请求耗时，p95 取升序第 19 个样本。

| 运行 | 会话数 | EXISTS | MGET | 命令数 | 估算往返 | median ms | p95 ms |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| A1 | 1 | 20 | 0 | 20 | 20 | 2.246 | 4.002 |
| A1 | 10 | 200 | 0 | 200 | 200 | 2.311 | 4.906 |
| A1 | 100 | 2000 | 0 | 2000 | 2000 | 10.654 | 13.887 |
| B | 1 | 0 | 20 | 20 | 20 | 2.551 | 5.735 |
| B | 10 | 0 | 20 | 20 | 20 | 2.543 | 4.865 |
| B | 100 | 0 | 20 | 20 | 20 | 8.044 | 13.840 |
| A2 | 1 | 20 | 0 | 20 | 20 | 1.699 | 4.086 |
| A2 | 10 | 200 | 0 | 200 | 200 | 2.412 | 4.418 |
| A2 | 100 | 2000 | 0 | 2000 | 2000 | 10.418 | 13.703 |

完整逐请求记录保存在本轮 `.local/shareo/shareo-orbstack-presence-ab-20261124/presence-ab-raw-final.jsonl`
（189 条，包含 180 次正式请求和 9 条汇总），不提交本机状态。脱敏汇总见
[`chat-presence-batch-ab-20261124.csv`](chat-presence-batch-ab-20261124.csv)。

A1 与 A2 的 `EXISTS` 数完全一致：20/200/2000。A1/A2 的 median 漂移分别为
`-24.4%`、`+4.4%`、`-2.2%`，p95 漂移为 `+2.1%`、`-9.9%`、`-1.3%`，说明
单机延迟存在明显噪声。B 在 1/10 会话的 median 高于 A，在 100 会话低于 A，
但三档 p95 没有一致改善；因此不把延迟差异写成优化收益。

## 行为回归

性能采样结束后分别对 A 和 B 执行同一组场景。A 禁用 `EXISTS`，B 禁用 `MGET`；
Redis ACL 在 `finally` 中恢复。

| 场景 | A (`EXISTS`) | B (`MGET`) |
| --- | --- | --- |
| Hub 在线、Redis 在线、Redis 离线混合 | 2 次 `EXISTS`，三者状态正确 | 1 次 `MGET`，三者状态正确 |
| 全部对端命中本地 Hub | presence Redis 命令 0 | presence Redis 命令 0 |
| WebSocket 断开 | 本地在线清除，Redis 对端仍在线 | 本地在线清除，Redis 对端仍在线 |
| 禁用实际 presence 命令 | HTTP 200；Hub 对端在线，其余离线；顺序/未读数/最近消息不变 | 同左 |
| ACL 恢复 | Redis 对端恢复在线 | Redis 对端恢复在线 |

两版均验证了 HTTP 200、会话数量、顺序、`unread_count` 和 `last_message.id`。
测试只使用合成账号和会话，没有真实 LLM 调用。

## 复现

在干净的 B worktree 中：

```sh
STATE=.local/shareo/shareo-orbstack-presence-ab-20261124
E=$STATE/.env
dc() {
  docker --context orbstack compose \
    --project-name shareo-orbstack-presence-ab-20261124 \
    --env-file "$E" -f deploy/compose.orbstack.yaml "$@"
}

# 1. 复制 deploy/env.orbstack.example 到 $E，设置 18093、卷前缀和独立镜像标签；
#    用 openssl rand 生成凭据，保持 0600。此处不展开任何凭据值。

# 2. 启动隔离栈（保留卷）
dc up -d --wait postgres redis minio app

# 3. 只造数一次
python3 scripts/orbstack_smoke.py query-seed \
  --base-url http://127.0.0.1:18093 \
  --project-name shareo-orbstack-presence-ab-20261124

# 4. A1；需要 Python 环境已安装 httpx、Pillow、websockets
python3 scripts/orbstack_smoke.py query-sample \
  --base-url http://127.0.0.1:18093 \
  --project-name shareo-orbstack-presence-ab-20261124 \
  --presence-command EXISTS --label a1 --output $STATE/presence-ab-raw.jsonl

# 5. 只重建 app 切到 B，切回 A 后跑 A2；每次都核对 app 镜像和
#    PostgreSQL/Redis 容器 ID 未变化
export SHAREO_ORBSTACK_APP_IMAGE=shareo-presence-ab-20261124-app:b-b3b5f94
dc up -d --no-deps --force-recreate --wait app
unset SHAREO_ORBSTACK_APP_IMAGE
python3 scripts/orbstack_smoke.py query-sample \
  --base-url http://127.0.0.1:18093 \
  --project-name shareo-orbstack-presence-ab-20261124 \
  --presence-command MGET --label b --output $STATE/presence-ab-raw.jsonl

# 6. 行为回归（A 用 EXISTS，B 用 MGET）
python3 scripts/orbstack_smoke.py presence-regression \
  --base-url http://127.0.0.1:18093 \
  --project-name shareo-orbstack-presence-ab-20261124 \
  --presence-command MGET

# 7. 停止本轮服务，保留全部卷；不要执行 down -v
dc stop
```

## 验证结果与边界

- `go test ./internal/service ./internal/repository`：70 项通过。
- `python3 -m py_compile scripts/orbstack_smoke.py`：通过。
- `ruff check scripts/orbstack_smoke.py`：通过。
- `git diff --check`：通过。
- 180 次正式请求全部 HTTP 200，返回数量正确，顺序与 seed 时记录一致。
- 未做抓包，不声称实测 RTT；未做并发、多用户或超过 100 会话的压测；未验证
  生产负载、真实 LLM 质量或延迟 SLA。

## 运行备注

首次 seed 后，脚本末尾用旧的内存 state 覆盖了刚写入的密码，导致 owner 登录
失败；本轮修正为写回前重新加载 state，并把三个合成 owner 的密码哈希重置为
本地 state 中的测试密码，未重建业务数据。A2 第一次执行在第二组登录时触发
429 限流，脚本增加有界退避后写入独立输出并完整重跑；最终 A2 数据来自这次
完整重跑。

## PR 判断与简历表述

建议单独提一个只含 presence 批量代码、测试和本记录的 PR。理由是命令数和
应用层往返在 10/100 会话下分别降低 10 倍和 100 倍，行为回归通过；但延迟
没有稳定改善，PR 描述应只写命令数和测试条件。

可用于简历的已验证表述：

> 在 1/10/100 会话、每档 20 次顺序请求的受控样本中，把会话列表在线状态查询
> 从每会话一次 Redis `EXISTS` 改为每页一次 `MGET`，presence 命令数由
> 20/200/2000 降至 20/20/20，HTTP 200、排序和 Redis 故障降级语义保持不变。

本轮不推送、不更新 PR #1、不合并；原型分支 `perf/chat-presence-batch`
（`63b50d6`）及历史记录保持不变。
