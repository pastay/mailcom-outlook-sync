# mailcom-outlook-sync (`v0.5.0` · Go refactor)

Use a personal **Outlook** mailbox (Microsoft Graph API) as a relay to deliver near-real-time **mail.com** email notifications and inbox actions for free accounts.

> **Branch status (`go-refactor`)**: This branch rewrites the service as a single static **Go** binary on a `FROM scratch` image (no Node.js runtime, shell, or package manager). It is currently in staging/wrap-up—see [`HANDOFF.md`](HANDOFF.md) for current verification progress and remaining tasks before merging into `main`.

[English](#english) | [中文说明](#中文说明)

---

## English

### Background & Purpose

`mail.com` recently restricted **IMAP, POP3, SMTP, and automatic forwarding** to paid Premium accounts only (see the community discussion on [Reddit — r/degoogle](https://www.reddit.com/r/degoogle/comments/1yo4drr/mailcom_imap_access_is_for_premium_accounts_only/)).

This project is **not** intended to be a full general-purpose bidirectional mail sync client. Its goal is much simpler: **use a free personal Outlook mailbox as a push relay for `mail.com`**, so incoming mail (including aliases) arrives promptly in Outlook while everyday actions (delete, archive, spam/not-spam, read state, and optional Drafts → Outbox sending) are cleanly reflected back to `mail.com`.

### Features

- **Parallel folder layout under Outlook `mailcom/`**:
  - `mailcom/Inbox` ← `mail.com` `INBOX` (preserves original sender, alias recipients, HTML body, and attachments up to 3 MB)
  - `mailcom/Sent` ← `mail.com` `SENT` (sent message copies from `mail.com`)
  - `mailcom/Drafts` & `mailcom/Outbox` (optional **zero-extra-permission** sending: compose drafts safely in `mailcom/Drafts`; move a draft into `mailcom/Outbox` only when ready to send via `mail.com` API; failed or recipient-less items move back to `Drafts`)
  - `mailcom/Spam` ↔ `mail.com` `SPAM` (moving between `mailcom/Inbox` and `mailcom/Spam` triggers `markSpam` / `markNotSpam`)
  - `mailcom/Archive` ↔ `mail.com` `Archive` (**archived mail never stays in Outlook's built-in `Archive`**; clicking Outlook's Archive button automatically moves the message into `mailcom/Archive` and archives it on `mail.com`)
  - `mailcom/Trash` ↔ `mail.com` `TRASH` (**deleted mail never stays in Outlook's built-in `Deleted Items`**; deleting from any `mailcom/*` folder redirects the message into `mailcom/Trash` and moves it to `mail.com` Trash; deleting it **again** from `mailcom/Trash` permanently deletes it from **both** Outlook and `mail.com`; dragging back to `mailcom/Inbox` restores it)
- **ID rotation resilience**: Scans Outlook folders by the `mailcom_id` MAPI extended property (via Graph `$batch`, chunked at 20 requests) to survive Outlook Message ID rotation on move/delete and heal previously mis-marked `deleted` items.
- **Read state**: Reflects read/unread changes between Outlook and `mail.com` across `Inbox`, `Sent`, `Spam`, `Archive`, and `Trash`.
- **Single static Go binary & `scratch` image**:
  - Pure standard-library HTTP/JSON/TLS plus minimal `golang.org/x/*` packages (`net/html`, `sync/singleflight`, `term`)—no `npm`, `node`, or `maildotcom-sdk` at runtime.
  - Built with `CGO_ENABLED=0` for `linux/amd64` and `linux/arm64` onto `FROM scratch` with bundled CA certificates (typical final image size ~10–18 MB and idle RSS ~10–15 MB, pending final build benchmark).
- **Network & security hardening**: Zero inbound ports, pure-Go IPv4-only DNS (`ip4` / `A` lookups, no `AAAA` queries) with 5-minute in-memory cache and `singleflight` coalescing, `read_only: true`, `cap_drop: ALL`, `no-new-privileges: true`, non-root `USER 1000:1000`, `GOMEMLIMIT=96MiB`, and `mem_limit: 128m` (headroom for Outbox attachments up to the 25 MB API limit).

### CLI Subcommands

The single binary (`/mailcom-sync` in Docker) replaces the separate Node.js entrypoint and setup scripts:

| Command | Purpose |
| :--- | :--- |
| `mailcom-sync` / `mailcom-sync run` | Run the sync daemon (default container `CMD`) |
| `mailcom-sync setup mailcom browser` | One-time `mail.com` authorization via browser PKCE (recommended) |
| `mailcom-sync setup mailcom cli` | One-time `mail.com` authorization via terminal password + 6-digit TOTP |
| `mailcom-sync setup outlook` | One-time Outlook authorization via Microsoft Device Code Flow |
| `mailcom-sync version` | Print injected application version |

### 1. Create a Microsoft Entra ID Public Client App

1. Open [Microsoft Entra App Registrations](https://entra.microsoft.com/#view/Microsoft_AAD_RegisteredApps/ApplicationsListBlade) → **New registration**.
2. Name: `mailcom-outlook-sync`.
3. Supported account types: **Personal Microsoft accounts only**.
4. Redirect URI: leave empty → **Register**.
5. **Authentication** → Advanced settings → **Allow public client flows = Yes** → **Save**.
6. **API permissions** → Add a permission → **Microsoft Graph → Delegated permissions**: `Mail.ReadWrite`, `offline_access`, `User.Read` (no `Mail.Send` needed).
7. Copy the **Application (client) ID** (not a secret).

### 2. Prepare Local Data and `.env`

```bash
mkdir -p data && chmod 700 data
cp .env.example .env && chmod 600 .env
# Edit .env and set MAILCOM_EMAIL and OUTLOOK_CLIENT_ID
```

> The container runs as UID/GID `1000:1000`. If your host directory uses a different owner, `chown` `./data` or override `user:` in `compose.yaml`.  
> In addition to `env_file: .env`, the binary also auto-loads `/data/.env` on startup if mounted (without overriding already-set environment variables).

### 3. One-Time OAuth Authorization

Passwords are never stored; only refreshable OAuth sessions are written atomically under `./data` (`0700`/`0600`).

```bash
# 1) mail.com (recommended: browser PKCE flow, works with password managers and 2FA)
docker run --rm -it --env-file .env -v ./data:/data \
  ghcr.io/pastay/mailcom-outlook-sync:go-refactor setup mailcom browser

# (Alternative terminal password + TOTP CLI flow)
# docker run --rm -it --env-file .env -v ./data:/data \
#   ghcr.io/pastay/mailcom-outlook-sync:go-refactor setup mailcom cli

# 2) Outlook (Device Code Flow; Incognito window recommended at https://login.microsoft.com/device)
docker run --rm -it --env-file .env -v ./data:/data \
  ghcr.io/pastay/mailcom-outlook-sync:go-refactor setup outlook
```

> **Upgrading from Node.js `v0.5.0`**: The Go implementation preserves the `./data` schema (`state.json` v1 including `lastPollByKind` and 5,000-entry closed pruning, `outlook-session.json`, `mailcom-session/acct-<hash>-<ts>.json`) and MAPI extended properties (`mailcom_id`, `0x0E07`, `0x0E06`). Back up `./data` before testing the switch; re-authorization is generally not required.

### 4. Start the Service

```bash
docker compose up -d
docker compose logs -f --tail 30
```

Logs emit structured JSON events only (including `version`) and never print message bodies, subjects, passwords, or tokens.

### Sending Mail (`mailcom/Drafts` → `mailcom/Outbox`)

No extra Outlook `Mail.Send` permission is required — sending uses your existing `Mail.ReadWrite` grant plus the `mail.com` mobile API:

1. **Compose safely in `mailcom/Drafts`**: Create or edit your draft (recipients in `To`/`Cc`/`Bcc`, subject, HTML/plain body, and file attachments) and save it in `mailcom/Drafts`. Nothing is sent while it stays there.
2. **Trigger send via `mailcom/Outbox`**: When ready to send, move the draft from `mailcom/Drafts` into **`mailcom/Outbox`**.
3. **Automatic relay (within `SYNC_INTERVAL_SEC`)**:
   - **On success**: The temporary item in `mailcom/Outbox` is deleted, and `mail.com`'s official sent copy appears in **`mailcom/Sent`** on the next sync.
   - **On error / missing recipients**: The draft is automatically moved back to **`mailcom/Drafts`** and recorded in an in-memory skip set so it will not retry-spam `mail.com`. Check container logs (`outbox-send-failed` / `outbox-skipped-no-recipient`) before moving it back to `Outbox`.
   - **Sender address**: Messages are sent using your primary `MAILCOM_EMAIL` address.

### Key Environment Variables

See [`.env.example`](.env.example) for the complete annotated list:

- **Required**: `MAILCOM_EMAIL`, `OUTLOOK_CLIENT_ID`
- **Folders**: `OUTLOOK_FOLDER_NAME` (default `mailcom`), `MAILCOM_ARCHIVE_FOLDER_NAME` (default `Archive`), `INCLUDE_CUSTOM_FOLDERS` (`0` / `1`)
- **Polling & Lookback**: `SYNC_INTERVAL_SEC` (default `15`, min `10`), `LOOKBACK_SEC` (default `120`, min `30`), `INITIAL_LOOKBACK_HOURS` (default `24`, `0` = no cutoff)
- **Per-folder lookback overrides (days, optional, `0` = no cutoff)**: `SENT_LOOKBACK_DAYS`, `ARCHIVE_LOOKBACK_DAYS`, `SPAM_LOOKBACK_DAYS`, `TRASH_LOOKBACK_DAYS`
- **Delete & Alerts**: `TRASH_ON_OUTLOOK_HARD_DELETE` (default `1`), `ALERT_WEBHOOK_URL` (optional POST JSON webhook triggered after 3 consecutive failures or HTTP `401`/`403`, with recovery notice)

### Local Go Build & Test

```bash
go mod tidy
go vet ./...
go test -race -count=1 ./...

# Static Linux binary
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath \
  -ldflags="-s -w -X mailcom-outlook-sync/internal/config.Version=0.5.0-go" \
  -o mailcom-sync ./cmd/mailcom-sync

# Local scratch Docker build
docker build --build-arg APP_VERSION=0.5.0-go -t mailcom-outlook-sync:local .
```

### Notes

- To build locally instead of pulling from GHCR, replace `image:` with `build: .` in `compose.yaml` and run `docker compose up -d --build`.
- Mobile Outlook apps may require enabling notifications for custom subfolders (`mailcom/Inbox`).
- Because the runtime image is `FROM scratch`, there is no shell, `curl`, or `HEALTHCHECK CMD`; use `ALERT_WEBHOOK_URL` and `docker compose logs` for monitoring.
- Unofficial project: `mail.com` mobile API and login pages can change over time; if re-authentication is needed, re-run step 3 and restart the container.

### Acknowledgements

- [`Delitants/mailcom-bridge`](https://github.com/Delitants/mailcom-bridge) — reference for the `mail.com` Android OAuth login flow, strict `*.mail.com` HTTPS validation, and the `HEAD UserData` compatibility workaround.
- [`tanu360/maildotcom-sdk`](https://github.com/tanu360/maildotcom-sdk) — upstream reference for the `mail.com` mobile API subset reimplemented in Go (`internal/mailcom/`).

---

## 中文说明

### 项目背景与定位

`mail.com` 已收回免费用户的 **IMAP / POP3 / SMTP** 使用权限，且不开放自动转发（相关社区讨论见 [Reddit — r/degoogle](https://www.reddit.com/r/degoogle/comments/1yo4drr/mailcom_imap_access_is_for_premium_accounts_only/)）。

本项目**并非**通用的“双向邮件同步”客户端，核心目的是：**借助个人 Outlook 邮箱（Microsoft Graph API）作为中继，为免费 `mail.com` 账号实现准实时邮件推送与集中收阅**，并将日常操作（删除、归档、垃圾邮件标记、已读状态及可选的 `Drafts → Outbox` 代发）回写到 `mail.com`。

> **当前分支说明（`go-refactor`）**：本分支将服务重构为单一静态 **Go** 二进制 + `FROM scratch` 极简容器镜像。当前尚待本地构建测试与收尾合并，完整进度与接手清单见 [`HANDOFF.md`](HANDOFF.md)。

### 功能特性

- **Outlook `mailcom/` 下并列子文件夹结构**：
  - `mailcom/Inbox` ← `mail.com` `INBOX`（保留原始发件人、Alias 收件人、HTML 正文与 ≤3 MB 附件）
  - `mailcom/Sent` ← `mail.com` `SENT`（同步 `mail.com` 已发送邮件副本）
  - `mailcom/Drafts` 与 `mailcom/Outbox`（**无需额外 `Mail.Send` 权限**的安全代发：在 `Drafts` 写草稿不会误发；移入 `Outbox` 后通过 `mail.com` API 代发并清空 `Outbox`；无收件人或发送失败自动退回 `Drafts`）
  - `mailcom/Spam` ↔ `mail.com` `SPAM`（在 `Inbox` 与 `Spam` 间拖动自动回写 `markSpam` / `markNotSpam`）
  - `mailcom/Archive` ↔ `mail.com` `Archive`（**归档邮件不会留在 Outlook 内置 `Archive`**；点击 Outlook 归档按钮会自动迁入 `mailcom/Archive` 并同步归档到 `mail.com`）
  - `mailcom/Trash` ↔ `mail.com` `TRASH`（**删除邮件不会留在 Outlook 内置「已删除邮件」**；首次删除自动迁入 `mailcom/Trash` 并移入 `mail.com` 回收站；从 `mailcom/Trash` 再次删除或 Shift+Delete 则同步双端彻底删除；拖回 `mailcom/Inbox` 可还原）
- **ID 轮换自愈**：通过 Graph `$batch`（每批 20 条）按 MAPI 扩展属性 `mailcom_id` 全目录扫描，应对 Outlook 移动/删除导致的 Message ID 轮换并修复历史误标 `deleted` 条目。
- **已读回写**：`Inbox`、`Sent`、`Spam`、`Archive`、`Trash` 均支持已读/未读状态同步。
- **单一静态 Go 二进制与 `scratch` 镜像**：
  - 仅依赖标准库与少量 `golang.org/x/*` 包（`net/html`、`sync/singleflight`、`term`），剔除 Node.js、shell 与包管理器。
  - `CGO_ENABLED=0` 静态交叉编译（`linux/amd64`、`linux/arm64`），基于 `FROM scratch` 仅含二进制与 CA 根证书（镜像体积通常约 10–18 MB，空闲常驻内存约 10–15 MB，待最终构建实测确认）。
- **网络与安全加固**：零入站端口、纯 Go 仅 IPv4 DNS 解析（`ip4` / `A` 查询，不发 `AAAA`）+ 5 分钟内存缓存与 `singleflight` 合并、`read_only: true`、`cap_drop: ALL`、`no-new-privileges: true`、非 root `USER 1000:1000`、`GOMEMLIMIT=96MiB` 与 `mem_limit: 128m`（为 Outbox 代发 ≤25 MB 附件预留编解码峰值）。

### 单一二进制子命令

| 命令 | 说明 |
| :--- | :--- |
| `mailcom-sync` / `mailcom-sync run` | 启动常驻同步守护进程（容器默认 `CMD`） |
| `mailcom-sync setup mailcom browser` | `mail.com` 浏览器 PKCE 一次性授权（推荐） |
| `mailcom-sync setup mailcom cli` | `mail.com` 终端密码 + 6 位 TOTP 授权（静默输入密码，不依赖 `stty`） |
| `mailcom-sync setup outlook` | Outlook Device Code 一次性授权 |
| `mailcom-sync version` | 打印构建注入的版本号 |

### 快速部署

1. **创建 Microsoft Entra ID 公开客户端应用**（仅个人 Microsoft 帐户，开启「允许公共客户端流」，授权 `Mail.ReadWrite`、`offline_access`、`User.Read`，无需 Client Secret 与 `Mail.Send`，复制 Client ID）。
2. **准备目录与 `.env`**（完整参数见 [`.env.example`](.env.example)）：
   ```bash
   mkdir -p data && chmod 700 data
   cp .env.example .env && chmod 600 .env
   # 编辑 .env 填入 MAILCOM_EMAIL 与 OUTLOOK_CLIENT_ID
   ```
   > 除 `env_file: .env` 外，程序启动时也会自动读取 `/data/.env`（不覆盖已显式设置的环境变量）。
3. **一次性双端 OAuth 授权**（主密码不落盘，仅将可刷新的 OAuth 会话原子写入 `./data`，权限 `0700`/`0600`）：
   ```bash
   # mail.com（推荐浏览器 PKCE 方式，可用密码管理器并兼容 2FA/风控页）
   docker run --rm -it --env-file .env -v ./data:/data \
     ghcr.io/pastay/mailcom-outlook-sync:go-refactor setup mailcom browser

   # 备选终端密码 + TOTP 方式
   # docker run --rm -it --env-file .env -v ./data:/data \
   #   ghcr.io/pastay/mailcom-outlook-sync:go-refactor setup mailcom cli

   # Outlook（建议无痕窗口打开 https://login.microsoft.com/device 输入短码）
   docker run --rm -it --env-file .env -v ./data:/data \
     ghcr.io/pastay/mailcom-outlook-sync:go-refactor setup outlook
   ```
   > **从 Node.js `v0.5.0` 迁移**：Go 版保持 `./data` 下 `state.json`（含 `lastPollByKind` 与 5000 条已关闭裁剪）、`outlook-session.json`、`mailcom-session/acct-<hash>-<ts>.json` 以及 MAPI 扩展属性（`mailcom_id`、`0x0E07`、`0x0E06`）兼容。建议切换前先备份 `./data`，通常无需重新授权。
4. **启动容器**：
   ```bash
   docker compose up -d
   docker compose logs -f --tail 30
   ```

### 使用 `Drafts → Outbox` 代发邮件

无需额外给 Entra ID 应用添加 `Mail.Send` 权限（沿用现有 `Mail.ReadWrite` 授权，实际通过 `mail.com` 移动端 API 发出）：

1. **在 `mailcom/Drafts` 安心写草稿**：填写收件人（`To` / `Cc` / `Bcc`）、主题、正文与附件并保存至 `mailcom/Drafts`。停留在此文件夹期间**绝不会自动发送**。
2. **移入 `mailcom/Outbox` 触发发送**：确认无误后，将该草稿从 `mailcom/Drafts` **移动至 `mailcom/Outbox`**。
3. **自动代发与结果处理**（下一轮轮询内完成，默认 ≤15 秒）：
   - **发送成功**：自动清理 `mailcom/Outbox` 中的临时草稿；`mail.com` 生成的正式已发送副本随后自动出现在 **`mailcom/Sent`**。
   - **无收件人 / 发送失败**：自动退回 **`mailcom/Drafts`** 并加入内存跳过集合，避免循环重试。查看日志中的 `outbox-send-failed` / `outbox-skipped-no-recipient`，修正后可再次移入 `Outbox` 重试。
   - **发件人地址**：代发默认使用主邮箱地址 `MAILCOM_EMAIL`。

### 本地 Go 编译与测试

```bash
go mod tidy
go vet ./...
go test -race -count=1 ./...

# 静态编译 Linux 二进制
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath \
  -ldflags="-s -w -X mailcom-outlook-sync/internal/config.Version=0.5.0-go" \
  -o mailcom-sync ./cmd/mailcom-sync

# 本地构建 scratch 镜像
docker build --build-arg APP_VERSION=0.5.0-go -t mailcom-outlook-sync:local .
```

### 使用提示

- 若需本地构建镜像而非拉取 GHCR，将 `compose.yaml` 中的 `image:` 替换为 `build: .` 后执行 `docker compose up -d --build`。
- 手机端 Outlook App 如需新邮件通知，请在 App 设置中单独开启自定义子文件夹（`mailcom/Inbox`）提醒。
- `FROM scratch` 镜像无 shell / `curl`，不配置容器内 `HEALTHCHECK CMD`；监控请依赖 `ALERT_WEBHOOK_URL` 与结构化日志。
- 本项目为非官方实现；若 `mail.com` 登录页或接口变动导致会话失效，重跑第 3 步并重启容器即可。

### 鸣谢与参考项目

- [`Delitants/mailcom-bridge`](https://github.com/Delitants/mailcom-bridge) — 借鉴其 `mail.com` Android OAuth 登录流程、严格的 `*.mail.com` HTTPS 域名白名单及 `HEAD UserData` 兼容层思路。
- [`tanu360/maildotcom-sdk`](https://github.com/tanu360/maildotcom-sdk) — 本项目 Go 版 `internal/mailcom/` 所重构移植的 `mail.com` 移动端 API 子集参考来源。

### 许可证

MIT — 详见 [LICENSE](LICENSE)。
