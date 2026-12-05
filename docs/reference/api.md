# API 参考

> 路由事实源：`internal/router/router.go` 与 `ai-service/app/main.py`。本文件只维护稳定接口契约；评测证据见 [Final Freeze 证据归档](../evidence/final-freeze/README.md)。

本文件描述已存在的 HTTP 接口及稳定网页入口。接口审计以本文件和代码路由为对照；接口验证统一使用 curl、Go/Python 集成测试和页面内 fetch，不把浏览器直接打开 JSON 时的 `ERR_BLOCKED_BY_CLIENT` 当作应用路由错误。

## 通用约定

Go JSON API 成功响应为：

```json
{"code":0,"message":"success","data":{}}
```

业务错误码：`1001` 参数错误、`1002` 未登录、`1003` 禁止、`1004` 不存在、`1005` 内部错误、`1006` 限流、`1007` 冲突。HTTP状态仍分别使用 400、401、403、404、500、429、409。

浏览器登录态使用 JWT Cookie 和 Redis 当前令牌缓存；受保护请求当前必须先通过 Redis 会话校验，再用 JWT 中的版本与 PostgreSQL `users.session_version` 比对。Redis 不是撤销事实源，但 Redis 基础设施不可用时受保护 REST 和 WebSocket 握手都会 fail-closed；REST 返回 503，WebSocket 握手当前统一按 401 处理。注销、改密和封禁通过持久化版本撤销旧令牌。API 也可使用 Bearer。浏览器写操作受同源保护。Go ↔ AI 内部接口要求 `X-Internal-Token`，不得暴露给浏览器。

除业务错误码外，依赖不可用使用 HTTP 503，并沿用内部错误码 `1005`；客户端不能把 503 当作“未登录”或空列表处理。

注册已创建账户但会话写入失败时，仍返回 HTTP 503 和 `1005`，提示“账号已创建，登录服务暂不可用，请稍后直接登录”。此响应不携带 token 或登录 Cookie。

## 稳定网页入口

| 路径 | 访问要求 | 用途 |
|---|---|---|
| `/home` | 需要登录 | Feed、最新/热门切换和单列/双列展示 |
| `/following` | 需要登录 | 前 6 个关注对象头像及其 approved 动态 |
| `/search/images` | 需要登录 | 统一搜索工作台；`mode=posts` 是正文混合搜贴，`mode=images` 是跨模态语义搜图，默认保持搜图兼容行为 |
| `/user/:id`、`/settings`、`/notifications` | 按现有登录和资源权限 | 个人空间、账号设置与通知 |
| `/chat` | 需要登录 | 普通私聊、RAG 和显式 Agent 的统一工作台 |
| `/admin` | 需要管理员角色 | 审核、用户和日志管理 |

`/following` 只是网页入口，数据来自既有关注列表和关注动态接口。统一搜索工作台分别复用正文混合搜贴和图片向量搜图；“问问小O”通过既有聊天会话进入 Agent 模式，不新增公开 RAG/Agent JSON API。`GET /api/v1/search` 融合 BGE/pgvector 正文语义候选与 PostgreSQL `LIKE` 关键词候选；AI/pgvector 不可用时保持关键词 HTTP 200 降级。

## 公开与登录态读取 API

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/api/v1/auth/register` | 注册 |
| POST | `/api/v1/auth/login` | 登录 |
| GET | `/api/v1/feed` | approved Feed |
| GET | `/api/v1/feed/following?page=&page_size=` | 当前登录用户关注对象的 approved 动态；需要登录，按发布时间倒序 |
| GET | `/api/v1/search` | 正文语义与关键词混合检索；AI/pgvector 不可用时降级为 `LIKE` |
| GET | `/api/v1/search/images?q=&limit=` | 中文语义搜图 API；AI/pgvector 不可用时503；页面可复用此接口 |
| GET | `/api/v1/posts/:id` | 可见帖子详情 |
| POST | `/api/v1/posts/:id/view` | 显式记录浏览 |
| GET | `/api/v1/posts/:id/comments` | 可见评论 |
| GET | `/api/v1/users/:id/following` | 关注列表；列表项使用公共用户字段并增加 `followed_at` |
| GET | `/api/v1/users/:id/followers` | 粉丝列表 |
| GET | `/api/v1/users/:id/likes` | 用户点赞帖子 |
| GET | `/api/v1/favorites?page=&page_size=` | 当前登录用户的私人收藏；只返回 approved、未删除帖子，不提供他人收藏查询 |
| GET/HEAD | `/api/v1/images/*objectName` | Go图片代理 |

## 登录 API

| 域 | 接口 |
|---|---|
| 账号 | `GET /auth/me`、`POST /auth/logout`、`PUT /auth/profile`、`PUT /auth/password` |
| 帖子 | `POST /posts`、`PUT /posts/:id`、`DELETE /posts/:id` |
| 互动 | `POST /posts/:id/like`、`GET /likes`、`PUT/DELETE /posts/:id/favorite`、`GET /favorites`、`POST /posts/:id/comments`、`POST /comments/:cid/like`、`DELETE /comments/:cid`、`POST /users/:id/follow` |
| 上传 | `POST /upload`；响应中的 `urls.upload_id` 用于追踪本次对象批次，发帖时只能提交当前用户上传且尚未过期的内部图片 URL |
| 用户搜索 | `GET /users/search?q=&limit=`，返回正常用户并排除调用者；固定Bot可被搜索 |
| 通知 | `GET /notifications`、`PUT /notifications/:id/read`、`PUT /notifications/read-all`、`GET /notifications/unread-count`；列表只含关注、点赞、评论，未读响应含兼容字段 `count` 与评论专用 `comment_count` |
| 私聊 | `GET/POST /conversations`、`GET/POST /conversations/:id/messages`、`PUT /conversations/:id/read`、`GET /conversations/unread-count` |

以上路径均位于 `/api/v1`。创建会话只接受目标 `user_id`；群组字段和群组路由不存在。消息 trim 后为 1–2000字符；`before_id` 与 `after_id` 不能同时出现。

收藏 PUT/DELETE 均为幂等操作。收藏不产生通知，不公开数量，也不参与热门排序；不可见帖子可以保留收藏关系，但不会出现在收藏列表或公开帖子详情中。

WebSocket 使用 `GET /ws`。握手复用登录校验，下行新消息包含稳定 message ID，客户端必须用该 ID去重。Bot 消息的 `meta.citations[]` 在 Go 对外返回时可附带 `preview`，其中只包含已审核、未删除帖子的首张图片、作者和正文摘要；该字段不写回 AI 的原始引用元数据。

社区公开读接口的用户对象统一只包含 `id`、`username`、`avatar_url`、`bio`、可选 `is_bot` 和关系场景下的 `followed_at`；不会包含邮箱、角色、封禁状态、密码哈希或 ORM 关联。`/auth/me`、登录/注册响应使用独立的认证资料对象，不能把认证对象当作公共用户对象复用。

私聊列表、消息 REST 接口和 WebSocket `new_message` 事件也使用安全读模型：会话保留标题、成员、未读数、在线状态和最后消息，消息保留内容、时间、`meta`、发送者 ID 与公共用户字段；不会返回 `dm_key`、邮箱、角色、账号状态或密码相关字段。

`GET /api/v1/conversations/unread-count` 的稳定响应为 `data.total`，例如 `{"code":0,"data":{"total":1}}`；页面导航徽标直接使用该字段。Bot outbox 是 Go/PostgreSQL 内部结构，不暴露给前端或公开 API。

## 管理员 API

所有路径位于 `/api/v1/admin`，同时要求登录和管理员角色：

- `GET /stats`
- `GET /pending-posts`
- `POST /posts/:id/approve`
- `POST /posts/:id/reject`
- `DELETE /posts/:id`
- `GET /users`
- `PUT /users/:id/status`
- `GET /logs`

## Go 内部 API

| 方法 | 路径 | 用途 |
|---|---|---|
| GET | `/internal/health` | 内部Go状态 |
| GET | `/internal/posts/index-payloads` | 分页获取可索引帖子 |
| GET | `/internal/posts/:id/index-payload` | 获取单帖正文与图片载荷 |
| GET | `/internal/bot/tasks/:message_id` | 获取严格校验的Bot上下文 |
| POST | `/internal/bot/reply` | 幂等写入 Bot 回复与引用 |
| GET | `/internal/posts/agent/search` | Agent 关键词/语义帖子检索，内部 Token |
| POST | `/internal/posts/agent/read` | Agent 批量读取帖子，内部 Token |

索引载荷对不存在、非 approved 或软删除帖子返回 404。Bot 回复接口再次验证 DM、固定 Bot 身份、来源消息和帖子可见性。

## AI 内部 API

| 方法 | 路径 | 用途 |
|---|---|---|
| GET | `/healthz` | 进程存活 |
| GET | `/readyz` | Redis/PostgreSQL pgvector 基础就绪 |
| GET | `/readyz/image-search` | 图片模型、pgvector 表和 `index_post` consumer 就绪 |
| GET | `/readyz/rag` | 文本模型、pgvector 表、`index_post` consumer 和 LLM 配置就绪；当前不检查 `bot_tasks` consumer |
| GET | `/readyz/agent` | Agent 开关、LLM 配置和向量存储元数据可用；当前不检查两个 Streams consumer 或模型加载状态 |
| GET | `/v1/meta/image-search` | 模型、revision、device和collection信息 |
| POST | `/v1/search/images` | 文本编码与图片KNN |
| POST | `/v1/search/posts` | BGE 查询编码与 `post_chunks` KNN；仅供 Go 混合搜贴调用 |
| POST | `/v1/rag/answer` | 受限RAG回答 |

除 `/healthz` 和基础 `/readyz` 外，能力接口要求内部 token。RAG问题为1–500字符，历史最多20条，`top_k` 为1–20。AI 接口不直接对浏览器公开；Go 负责公开 API、权限和引用最终校验。`/readyz/*` 的 200 只表示该 endpoint 当前检查到的条件满足，不能替代 Bot consumer 运行状态审计。

## API 契约审计与测试边界

API 阶段必须覆盖每条公开、管理员、Go 内部和 AI 内部接口的成功路径、非法参数、未登录、越权、资源不存在、依赖不可用和敏感信息不泄露。公开语义搜图保持 `GET /api/v1/search/images`，Go 内部调用 AI 的 `POST /v1/search/images`；除非测试证明现有路径、方法或响应与本文件不一致，否则不重命名、不迁移、不增加公开 RAG/Agent 路由。

`make test-api` 是内部开发验证入口，使用本机服务、唯一测试用户、临时合成图片和本轮可回收数据，不重置现有 Demo 数据。页面展示层另由模板解析、路由契约和静态安全检查验证；浏览器人工体验不替代接口门禁。
