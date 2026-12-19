# onenav-chat

OneNav 聊天室的独立后端：OAuth 2.1 风格授权（含 PKCE）、匿名访客凭邀请码进入、`/api/v1` 聊天接口、SQLite 持久化。单二进制，无外部依赖。

契约与 OneNav 的 `ChatBackend` 对齐：契约原文见 agent-todo `tasks/2026/12/task-019/api-spec.md`。

## 快速开始

```bash
export OAUTH_JWT_SECRET="$(openssl rand -base64 48)"
export OAUTH_ISSUER="http://localhost:8080"
export SEED_ADMIN_USER="admin"
export SEED_ADMIN_PASSWORD="change-me"
go run ./cmd/server
```

启动后会：

- 建库并建表（默认 `./data/onenav-chat.db`）
- 注册 OAuth 客户端 `onenav-chat`
- 建种子房间「山间小路」，邀请码默认 `bsp6vhdg`（可用 `SEED_INVITE_CODE` 改）
- 若给了 `SEED_ADMIN_USER` + `SEED_ADMIN_PASSWORD`，建一个可用于登录的账号

OneNav 的聊天设置里填 `baseUrl = http://localhost:8080`，后端选 `guest-chat-oidc`，访客输入邀请码即可进房。**账号登录**要求 `redirect_uri` 在注册白名单里（见 `OAUTH_REDIRECT_URIS`）。

## 环境变量

| 变量 | 必填 | 默认 | 说明 |
| --- | --- | --- | --- |
| `OAUTH_JWT_SECRET` | 是 | — | HS256 密钥，≥32 字节；缺失时拒绝启动 |
| `OAUTH_ISSUER` | 否 | `http://localhost:<PORT>` | JWT `iss`，也是对外地址 |
| `OAUTH_BASE_URL` | 否 | 同 issuer | 发现文档里的 endpoint 前缀 |
| `PORT` | 否 | `8080` | 监听端口 |
| `DB_PATH` | 否 | `./data/onenav-chat.db` | SQLite 文件 |
| `ALLOWED_ORIGINS` | 否 | localhost 三个端口 | CORS 精确白名单，逗号分隔 |
| `OAUTH_CLIENT_ID` | 否 | `onenav-chat` | 注册的客户端 id |
| `OAUTH_CLIENT_NAME` | 否 | `OneNav 聊天` | 客户端展示名 |
| `OAUTH_REDIRECT_URIS` | 否 | 若干 localhost | `redirect_uri` 精确白名单 |
| `OAUTH_CODE_TTL` | 否 | `60` 秒 | 授权码有效期 |
| `OAUTH_ACCESS_TTL` | 否 | `900` 秒 | 用户 access token 有效期 |
| `OAUTH_REFRESH_TTL` | 否 | `2592000` 秒 | refresh token 有效期 |
| `OAUTH_GUEST_ACCESS_TTL` | 否 | `43200` 秒 | 访客 access token 有效期 |
| `SEED_ROOM_NAME` | 否 | `山间小路` | 种子房间名 |
| `SEED_INVITE_CODE` | 否 | `bsp6vhdg` | 种子房间邀请码 |
| `SEED_ADMIN_USER` | 否 | 空 | 种子管理员用户名 |
| `SEED_ADMIN_PASSWORD` | 否 | 空 | 种子管理员密码 |

## 接口

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/.well-known/oauth-authorization-server` | 发现文档 |
| GET/POST | `/oauth/authorize` | 登录页 / 提交账号密码换授权码（PKCE S256） |
| POST | `/oauth/token` | `authorization_code` / `refresh_token` / `urn:guest-chat:invite` |
| GET | `/oauth/userinfo` | 用户 token 的身份 |
| POST | `/oauth/revoke` | 撤销 refresh token |
| GET | `/api/v1/me` | 当前身份（用户或访客） |
| GET | `/api/v1/rooms` | 用户：自己参与的房间；访客：当前这一间 |
| GET | `/api/v1/rooms/{id}/messages` | 历史 + `after` 游标增量（升序） |
| POST | `/api/v1/rooms/{id}/messages` | 发文字消息，发送者由 token 决定 |
| DELETE | `/api/v1/rooms/{id}/messages/{messageId}` | 撤回自己的消息 |
| POST | `/api/v1/rooms/{id}/lock` \| `/unlock` | 锁房 / 解锁（仅注册用户且为本房成员） |
| GET | `/healthz` | 健康检查 |

响应统一为 `{ "success": bool, "data": …, "error": { code, message }, "timestamp": … }`；`/oauth/token` 的错误是 OAuth 风格 `{ "error", "error_description" }`。

游标：`base64url("<created_at>|<message_id>")`，服务端按「时间升序、同毫秒用 id 打破并列」推进，保证不漏不重。

## Docker

```bash
docker build -t onenav-chat .
docker run -d --name onenav-chat \
  -p 8080:8080 \
  -e OAUTH_JWT_SECRET="$(openssl rand -base64 48)" \
  -e OAUTH_ISSUER="https://chat.example.com" \
  -e ALLOWED_ORIGINS="https://onenav.example.com" \
  -v "$PWD/data:/data" \
  ghcr.io/weijia/onenav-chat:latest
```

或用 compose：

```bash
docker compose up -d
```

### 同时托管网页（一个容器 = 后端 + 前端页面）

设置 `WEB_ROOT` 指向 OneNav 的构建产物目录（`onenav` 仓库执行 `npm run build` 后的 `dist/`），
同一个进程就会把静态页面挂在根路径，接口仍走 `/api/v1`、`/oauth/*`、`/.well-known/*`：

```bash
docker run -d --name onenav-chat \
  -p 8080:8080 \
  -e OAUTH_JWT_SECRET="$(openssl rand -base64 48)" \
  -e OAUTH_ISSUER="https://chat.example.com" \
  -e OAUTH_REDIRECT_URIS="https://chat.example.com/apps/chat/index.html" \
  -e ALLOWED_ORIGINS="https://chat.example.com" \
  -e WEB_ROOT=/web \
  -v "$PWD/data:/data" \
  -v "$PWD/onenav-dist:/web:ro" \
  ghcr.io/weijia/onenav-chat:latest
```

托管规则：命中真实文件直接返回（`/assets/*` 带内容哈希，给一年 immutable 缓存）；
目录请求回目录里的 `index.html`；其余页面路径回退到根 `index.html`（单页应用路由）；
`/api/`、`/oauth/`、`/.well-known/` 未命中一律 404，不会把接口错误伪装成网页。
不设 `WEB_ROOT` 就是纯接口后端，行为与之前一致。

## 发布

- 打 tag：`git tag v1.0.0 && git push origin v1.0.0`
- `.github/workflows/release.yml` 会构建 `linux/amd64`、`linux/arm64` 二进制 tar.gz 并挂到 Release，同时推送多架构镜像到 `ghcr.io/<owner>/<repo>`（`v1.0.0`、`1.0`、`latest`）
- `.github/workflows/ci.yml` 在每次推送/PR 跑 `go vet` + `go test -race`

## 设计要点

- **无身份也能读**：所有 `/api/v1` 都要 Bearer；访客 token 由邀请码换，带 `room_id` + `participant_id`，只能看/写自己那间房。
- **发送者不可伪造**：`POST messages` 只接受 `content`，`sender_id` 由 token 对应的 participant 决定。
- **刷新令牌轮换**：旧 refresh token 再次出现视为泄露，直接撤销该用户在該客户端下的全部会话。
- **SQLite 单文件**：WAL 模式，`busy_timeout=5000`，适合单实例部署；多副本部署请换 Postgres（`internal/store` 是唯一需要改的地方）。
- **不落 token 明文**：授权码与 refresh token 只存 SHA-256。
