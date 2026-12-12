# 数据模型参考

> 结构事实源：`migrations/postgres/001_schema.sql` 至 `011_stage4c_halfvec_hnsw_indexes.sql`（含 `005_image_embedding_backends.sql`、`006_r2_usage.sql`、`007_text_chunk_fingerprints.sql`、`008_stage1_upload_and_image_indexes.sql`、`009_stage2_chat_and_hot_indexes.sql`、`010_stage3_bot_outbox_ordering.sql`、`011_stage4c_halfvec_hnsw_indexes.sql`）

这些脚本是按文件名顺序执行的 PostgreSQL 初始化/增量脚本。当前仓库尚未提供带版本表、校验和和回滚记录的迁移执行器，因此升级、重复执行和生产变更不能仅凭本页表结构说明判断。

## PostgreSQL 17 业务表

| 表 | 用途 | 关键约束 |
|---|---|---|
| `users` | 用户、管理员和固定Bot | username唯一；`is_bot`；Bot密码不可登录；`session_version` 持久化会话撤销版本 |
| `posts` | 帖子与审核状态 | 作者级联；审核人删除置空；正文使用安全 `LIKE` 回退搜索；部分表达式索引 `idx_posts_approved_hot_score` 支持公开热门排序 |
| `post_images` | 帖子图片顺序和尺寸 | 帖子删除级联；`idx_post_images_url(image_url) INCLUDE (post_id)` 覆盖索引支持图片代理可见性回退查询 |
| `comments` | 评论与回复及热度计数 | 帖子、作者、父评论级联；回复用户删除置空；`like_count` 为评论点赞明细的同步计数 |
| `comment_likes` | 评论点赞 | `(user_id,comment_id)`唯一；评论或用户删除级联 |
| `likes` | 帖子点赞 | `(user_id,post_id)`唯一 |
| `favorites` | 私人帖子收藏 | `(user_id,post_id)`唯一；仅收藏者本人查询 |
| `follows` | 用户关注 | `(follower_id,followee_id)`唯一 |
| `notifications` | 点赞、评论、关注、审核通知 | 接收者和操作者删除级联 |
| `system_logs` | 管理审计 | 用户删除置空 |
| `conversations` | 一对一会话 | `dm_key`唯一；`last_message_id` 物化最新消息引用 |
| `conversation_members` | 两名成员与读游标 | `(conversation_id,user_id)`唯一；`unread_count` 物化未读计数；会话/用户删除级联 |
| `messages` | 文本消息和引用meta | 会话/发送者删除级联；按会话和ID索引 |
| `bot_replies` | Bot任务幂等映射 | source和reply消息ID分别唯一 |
| `bot_task_outbox` | Bot任务事务外发箱 | message唯一；pending/published 状态、退避时间与 `sender_id`（配部分索引 `idx_bot_outbox_sender_active`）；会话/消息删除级联 |
| `upload_artifacts` | 已上传但尚未绑定帖子的对象登记 | owner、批次和对象键唯一；过期未绑定记录由本机清理转入持久清理队列；帖子删除后释放绑定 |
| `upload_cleanup_tasks` | 过期或未登记对象的持久清理队列 | `object_key` 唯一；`status`/`attempts`/`next_retry_at` 支持退避重试与部分索引 `idx_upload_cleanup_tasks_due` |
| `r2_usage` | Cloudflare R2 累计配额计数 | `(endpoint, bucket)` 主键；跨重启记录 A/B 类请求数与累计上传字节 |

## 核心关系

```text
users ──< posts ──< post_images
  │         ├────< comments
  │         │       └────< comment_likes
  │         └────< likes
  │         └────< favorites
  ├────< follows >──── users
  ├────< notifications
  └────< conversation_members >──── conversations ──< messages
                                                     └─ bot_replies
                                                     └─ bot_task_outbox
  └────< upload_artifacts >──── posts (可选绑定)
```

`conversations.dm_key` 由两名用户ID排序组成。业务层必须保证一个会话恰有两个不同成员，schema唯一约束负责并发收敛。

`messages.meta` 保存Bot引用等结构化附加信息。引用不是内容真相；每次对外返回前仍需按帖子状态过滤。对外响应可为每条可见引用临时补充 `preview`（首张图片、作者和正文摘要），该字段不作为 AI 写入的持久化内容。

## 事务不变量

- 创建帖子与图片关系、互动明细与计数、消息与会话时间、Bot 消息与幂等记录必须在各自事务中完成。
- 收藏是私人关系，不写帖子计数、不产生通知；收藏列表仍执行帖子可见性过滤。
- `last_read_message_id` 只能推进到同会话真实消息，并通过最大值语义防止倒退。
- `messages` 与 `bot_task_outbox` 在同一事务中写入；发布成功后 outbox 才标记 `published`。
- `bot_replies.source_message_id` 保证一条用户来源消息最多产生一条 Bot 回复。
- 用户编辑 approved帖子后状态回到 pending，并发布图文向量删除事件。
- `upload_artifacts` 只接受上传用户本人提交的对象键；发帖与对象绑定在同一 PostgreSQL 事务中完成，未绑定记录按 TTL 有界清理。

## pgvector 派生数据

AI 账号只访问 `ai` schema。原版与低内存搜图后端各自独立建表，基础 `embedding` 列保留原精度 `vector(D)`，索引通过 `011_stage4c_halfvec_hnsw_indexes.sql` 统一采用 `(embedding::halfvec(D)) halfvec_cosine_ops` 表达 HNSW 索引配合查询时原精度 `vector(D)` 二阶段精确重排；图片帖子正文为空时不生成文本向量。

### `ai.image_embeddings`（及低内存后端表 `ai.image_embeddings_rn50`、`ai.image_embeddings_vit_int8`）

- 图片 ID、帖子 ID、对象键、模型版本和 `embedding`（原版及 `vit-int8` 为 `vector(512)`，`rn50` 为 `vector(1024)`）。
- `(post_id, image_id)` 或 `image_id` 唯一，`post_id` 建普通索引。
- 余弦距离通过 PostgreSQL `<=>` 运算符查询，upsert 和按帖子删除均幂等。

### `ai.post_chunk_embeddings`

- 文本块 ID、帖子 ID、文本、模型名、`embedding vector(512)`，以及指纹元数据 `source_content_hash`、`chunk_version`、`model_revision`、`chunk_count`（由 `007_text_chunk_fingerprints.sql` 增量追加）。
- 文本块 ID 使用 `post_id:chunk_no` 的 UUIDv5，支持帖子级事务替换和删除。
- `post_id` 建普通索引，余弦检索先经 `(embedding::halfvec(512))` HNSW `halfvec_cosine_ops` 召回候选集，再按原精度 `embedding <=> query` 精确重排。

应用启动时校验向量列维度与类型兼容，不自动覆盖不兼容 schema。全部向量表都能由 approved 帖子通过回填与游标分页对账重建。

## Redis

- `shareo:stream:index_post`：`action=upsert|delete`、`post_id`。
- `shareo:stream:bot_tasks`：来源消息任务。
- 两条 Streams 由后台维护任务执行兼容 Redis 7 的消费组安全 `XTRIM MINID`，仅裁剪严格早于所有消费组最小 Pending ID 与已投递位点的历史条目；消费组状态未知时跳过裁剪。
- 登录令牌缓存、Feed缓存和在线状态使用 TTL，不能替代 PostgreSQL 真相；受保护请求当前必须命中登录令牌缓存，Redis 不可用会 fail-closed；会话撤销以 `users.session_version` 为持久化判断。
