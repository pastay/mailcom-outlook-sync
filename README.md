# mailcom-outlook-sync (`go-refactor` · Go port of `v0.5.0`)

Use a personal **Outlook** mailbox (Microsoft Graph API) as a relay to deliver near-real-time **mail.com** email notifications and inbox actions for free accounts.

> **Branch status (`go-refactor`)**: This branch ports `main` (`v0.5.0`, Node.js 22) to a single static **Go** binary packaged in a `FROM scratch` container image (~10–15 MB target vs. ~100–130 MB Alpine + Node.js). It is drop-in compatible with existing `./data` directories. Build/test verification and CI workflow migration are tracked in [`HANDOFF.md`](./HANDOFF.md); production `:latest` remains on `main` until canary validation completes.

[English](#english) | [中文说明](#中文说明)

---

## English

### Background & Purpose

`mail.com` restricted **IMAP, POP3, SMTP, and automatic forwarding** to paid Premium accounts only (see the community discussion on [Reddit — r/degoogle](https://www.reddit.com/r/degoogle/comments/1yo4drr/mailcom_imap_access_is_for_premium_accounts_only/)).

This project is **not** intended to be a full general-purpose bidirectional mail sync client. Its goal is simpler: **use a free personal Outlook mailbox as a push relay for `mail.com`**, so incoming mail (including aliases) arrives promptly in Outlook while everyday actions (delete, archive, spam/not-spam, read state, and Outbox relay sending) are reflected back to `mail.com`.

### Features

- **Parallel folder layout under Outlook `mailcom/`**:
  - `mailcom/Inbox` ← `mail.com` `INBOX` (preserves original sender, alias recipients, HTML body, and attachments up to 3 MB)
  - `mailcom/Sent` ← `mail.com` `SENT` (sent message copies from `mail.com`)
  - `mailcom/Drafts` & `mailcom/Outbox` (optional **zero-extra-permission** sending: write drafts safely in `mailcom/Drafts`; move a draft into `mailcom/Outbox` only when ready to send via `mail.com` API; failed or recipient-less items move back to `Drafts`)
  - `mailcom/Spam` ↔ `mail.com` `SPAM` (moving between `mailcom/Inbox` and `mailcom/Spam` triggers `markSpam` / `markNotSpam`)
  - `mailcom/Archive` ↔ `mail.com` `Archive` (**archived mail never stays in Outlook's built-in `Archive`**; clicking Outlook's Archive button automatically moves the message into `mailcom/Archive` and archives it on `mail.com`)
  - `mailcom/Trash` ↔ `mail.com` `TRASH` (**deleted mail never stays in Outlook's built-in `Deleted Items`**; deleting from any `mailcom/*` folder redirects the message into `mailcom/Trash` and moves it to `mail.com` Trash; deleting it **again** from `mailcom/Trash` permanently deletes it from **both** Outlook and `mail.com`; dragging back to `Inbox` restores it)
- **ID-rotation resilience**: Scans Outlook folders by the `mailcom_id` MAPI extended property so messages moved or deleted in Outlook survive Message ID rotation without false `deleted` marks.
- **Per-folder lookback**: Optional independent sync windows in days (`SENT_LOOKBACK_DAYS`, `ARCHIVE_LOOKBACK_DAYS`, `SPAM_LOOKBACK_DAYS`, `TRASH_LOOKBACK_DAYS`).
- **Read state**: Reflects read/unread changes between Outlook and `mail.com` across `Inbox`, `Sent`, `Spam`, `Archive`, and `Trash`.
- **Single-binary Go architecture & hardening**:
  - Single static Go binary (`CGO_ENABLED=0`, `-trimpath`, `-ldflags="-s -w"`) with embedded CA root certificates on **`FROM scratch`** (no shell, libc, or package manager).
  - Pure-Go IPv4-only DNS (`ip4` / `tcp4`, zero `AAAA` queries) with 5-minute TTL memory cache and `singleflight` coalescing.
  - Zero inbound ports, `read_only: true`, `cap_drop: ALL`, `no-new-privileges: true`, non-root `USER 1000:1000`, `GOMEMLIMIT=96MiB` (`mem_limit: 128m`), `stop_grace_period: 15s`, and rotated `json-file` logs.
  - Graceful `SIGINT`/`SIGTERM` shutdown that interrupts backoff sleep immediately and saves `state.json`.

### 1. Create a Microsoft Entra ID Public Client App

1. Open [Microsoft Entra App Registrations](https://entra.microsoft.com/#view/Microsoft_AAD_RegisteredApps/ApplicationsListBlade) → **New registration**.
2. Name: `mailcom-outlook-sync`.
3. Supported account types: **Personal Microsoft accounts only**.
4. Redirect URI: leave empty → **Register**.
5. **Authentication** → Advanced settings → **Allow public client flows = Yes** → **Save**.
6. **API permissions** → Add a permission → **Microsoft Graph → Delegated permissions**: `Mail.ReadWrite`, `offline_access`, `User.Read` (no `Mail.Send` required).
7. Copy the **Application (client) ID** (not a secret).

### 2. Prepare Local Data and `.env`

```bash
mkdir -p data && chmod 700 data
cp .env.example .env && chmod 600 .env
# Edit .env and set MAILCOM_EMAIL and OUTLOOK_CLIENT_ID
```

> The container runs as UID/GID `1000:1000` (numeric `USER 1000:1000` in `Dockerfile`). If your host directory uses a different owner, `chown` `./data` or override `user:` in `compose.yaml`.  
> In addition to `env_file: .env`, the binary auto-loads `/data/.env` on startup if mounted (without overriding already-set environment variables).  
> **Upgrading from Node.js `v0.5.0`?** Reuse your existing `./data` directory directly — `state.json` (`version: 1`), `outlook-session.json`, and `mailcom-session/acct-*.json` are kept compatible, so no re-authorization is needed.

### 3. One-Time OAuth Authorization (Go Subcommands)

Passwords are never stored; only refreshable OAuth sessions are written atomically under `./data` (`0700`/`0600`).

```bash
# 1) mail.com (recommended: browser PKCE flow, works with password managers and 2FA)
docker run --rm -it --env-file .env -v ./data:/data \
  ghcr.io/pastay/mailcom-outlook-sync:go-refactor setup mailcom browser

# (Alternative password + TOTP CLI flow; uses native term.ReadPassword without stty)
# docker run --rm -it --env-file .env -v ./data:/data \
#   ghcr.io/pastay/mailcom-outlook-sync:go-refactor setup mailcom cli

# 2) Outlook (Device Code Flow; Incognito window recommended at https://login.microsoft.com/device)
docker run --rm -it --env-file .env -v ./data:/data \
  ghcr.io/pastay/mailcom-outlook-sync:go-refactor setup outlook
```

Check the embedded binary version at any time:

```bash
docker run --rm ghcr.io/pastay/mailcom-outlook-sync:go-refactor version
```

### 4. Start the Service

```bash
docker compose up -d
docker compose logs -f --tail 30
```

Logs emit structured JSON events (`ts`, `level`, `event`, `version`) only — `info`/`warn` go to `stdout` and `error` to `stderr`. Message bodies, subjects, addresses, passwords, tokens, and OAuth query strings are never logged.

### Sending Mail (`mailcom/Drafts` → `mailcom/Outbox`)

No extra Outlook `Mail.Send` permission is required — sending uses your existing `Mail.ReadWrite` grant plus the `mail.com` mobile API:

1. **Compose safely in `mailcom/Drafts`**: Create or edit your draft (recipients in `To`/`Cc`/`Bcc`, subject, HTML/plain body, and file attachments) and save it in `mailcom/Drafts`. Nothing is sent while it stays there.
2. **Trigger send via `mailcom/Outbox`**: When ready to send, move the draft from `mailcom/Drafts` into **`mailcom/Outbox`**.
3. **Automatic relay (within `SYNC_INTERVAL_SEC`)**:
   - **On success**: The temporary item in `mailcom/Outbox` is deleted, and `mail.com`'s official sent copy appears in **`mailcom/Sent`** on the next sync.
   - **On error / missing recipients**: The draft is automatically moved back to **`mailcom/Drafts`** and recorded in an in-memory skip list so it will not retry-spam `mail.com`. Check container logs (`outbox-send-failed` / `outbox-skipped-no-recipient`) before moving it back to `Outbox`.
   - **Sender address**: Messages are sent using your primary `MAILCOM_EMAIL` address.

### Configuration Reference

| Variable | Default | Description |
| :--- | :--- | :--- |
| `MAILCOM_EMAIL` | *(required)* | Primary `mail.com` login address (aliases arrive in the same mailbox) |
| `OUTLOOK_CLIENT_ID` | *(required)* | Entra ID public client Application (client) ID |
| `OUTLOOK_FOLDER_NAME` | `mailcom` | Root Outlook folder holding the 7 subfolders |
| `MAILCOM_ARCHIVE_FOLDER_NAME` | `Archive` | Archive folder name on `mail.com` (auto-created if missing) |
| `SYNC_INTERVAL_SEC` | `15` (min `10`) | Polling interval in seconds |
| `LOOKBACK_SEC` | `120` (min `30`) | Overlap window in seconds to tolerate clock skew |
| `INITIAL_LOOKBACK_HOURS` | `24` | First-run sync window in hours (`0` = no cutoff) |
| `SENT_LOOKBACK_DAYS` | *(unset)* | Optional override for `Sent` in days (`0` = no cutoff, latest 50) |
| `ARCHIVE_LOOKBACK_DAYS` | *(unset)* | Optional override for `Archive` in days |
| `SPAM_LOOKBACK_DAYS` | *(unset)* | Optional override for `Spam` in days |
| `TRASH_LOOKBACK_DAYS` | *(unset)* | Optional override for `Trash` in days |
| `INCLUDE_CUSTOM_FOLDERS` | `0` | Set `1` to also monitor custom `mail.com` folders |
| `TRASH_ON_OUTLOOK_HARD_DELETE` | `1` | Set `0` to ignore permanent 404 deletes in Outlook |
| `ALERT_WEBHOOK_URL` | *(empty)* | Optional `http(s)://` webhook (POST JSON) for failure/recovery alerts |
| `DATA_DIR` | `/data` | Persistent data directory (`state.json`, OAuth sessions, optional `.env`) |

### Local Build & Testing (Go 1.24+)

```bash
go mod tidy
go vet ./...
go test -race -count=1 ./...

# Local Docker image build (replace `image:` with `build: .` in compose.yaml or run directly)
docker build --build-arg APP_VERSION=dev -t mailcom-outlook-sync:local .
```

### Subcommands & Project Layout

| Command | Purpose |
| :--- | :--- |
| `mailcom-sync` / `mailcom-sync run` | Start the sync daemon (default container `CMD`) |
| `mailcom-sync setup mailcom browser` | One-time `mail.com` browser PKCE setup |
| `mailcom-sync setup mailcom cli` | One-time `mail.com` CLI password + 6-digit TOTP setup |
| `mailcom-sync setup outlook` | One-time Outlook Device Code setup |
| `mailcom-sync version` | Print injected version string |

```text
cmd/mailcom-sync/main.go   # Single-binary entrypoint, subcommand dispatch, umask(0077), signals
internal/config/           # Env parsing, optional /data/.env loader, atomic JSON I/O, slog JSON logger
internal/netx/             # Pure-Go IPv4-only DNS cache (5m TTL, singleflight) & HTTP client factory
internal/state/            # Compatible v1 state.json store (lastPollByKind, 5000-record closed pruning)
internal/mailcom/          # mail.com Android OAuth/PKCE, CookieJar, TOTP parser, Trinity REST & SSE client
internal/graph/            # Microsoft Graph v1.0 client, Device Code, single-flight refresh, $batch(20), MAPI props
internal/syncer/           # Sync state machine, Outbox relay, mailcom_id scan healing, backoff & webhook alerts
internal/cli/              # Interactive setup subcommands (uses golang.org/x/term for silent password input)
```

Dependencies are minimal: standard library + `golang.org/x/net`, `golang.org/x/sync`, and `golang.org/x/term`.

### Notes

- Mobile Outlook apps may require enabling notifications separately for custom subfolders (`mailcom/Inbox`).
- `Outbox` attachments follow the `mail.com` API cap of 25 MB total; incoming attachments copied into Outlook use simple upload (≤3 MB).
- Unofficial project: `mail.com` mobile API and login pages can change over time; if re-authentication is needed, re-run step 3 and restart the container.
- Legacy Node.js files (`src/`, `bin/`, `test/`, `package.json`, `package-lock.json`) are temporarily retained on `go-refactor` for side-by-side review and excluded from Docker builds via `.dockerignore`. See [`HANDOFF.md`](./HANDOFF.md) for the remaining cleanup and merge checklist.

### Acknowledgements

- [`Delitants/mailcom-bridge`](https://github.com/Delitants/mailcom-bridge) — reference for the `mail.com` Android OAuth login flow, strict `*.mail.com` HTTPS validation, and the `HEAD UserData` compatibility workaround.
- [`tanu360/maildotcom-sdk`](https://github.com/tanu360/maildotcom-sdk) — protocol reference for the `mail.com` mobile API constants, MIME types, SSE submission format, and session storage layout implemented in Go.

### License

MIT — see [LICENSE](LICENSE).

---

## 中文说明

### 项目背景与定位

`mail.com` 已收回免费用户的 **IMAP / POP3 / SMTP** 使用权限，且不开放自动转发（相关社区讨论见 [Reddit — r/degoogle](https://www.reddit.com/r/degoogle/comments/1yo4drr/mailcom_imap_access_is_for_premium_accounts_only/)）。

本项目**并非**通用的“双向邮件同步”客户端，核心目的是：**借助个人 Outlook 邮箱（Microsoft Graph API）作为中继，为免费 `mail.com` 账号实现准实时邮件推送与集中收阅**，并顺带将日常操作（删除、归档、垃圾邮件标记、已读状态与 `Outbox` 代发）回写到 `mail.com`。

> **当前分支说明（`go-refactor`）**：本分支是将 `main`（Node.js 22 `v0.5.0`）重构为 **Go 单一静态二进制 + `FROM scratch` 极简容器镜像**的分支（预计镜像体积约 10–15 MB，常驻内存约 10–15 MB），与现有 `./data` 目录保持兼容。待收尾与验证清单见 [`HANDOFF.md`](./HANDOFF.md)。

### 功能特性

- **Outlook `mailcom/` 下并列子文件夹结构**：
  - `mailcom/Inbox` ← `mail.com` `INBOX`（保留原始发件人、Alias 收件人、HTML 正文与 ≤3 MB 附件）
  - `mailcom/Sent` ← `mail.com` `SENT`（同步 `mail.com` 已发送邮件副本）
  - `mailcom/Drafts` 与 `mailcom/Outbox`（**无需额外 `Mail.Send` 权限**的安全代发：在 `Drafts` 安心写草稿不会误发；确认发送时将其移入 `Outbox`，程序即通过 `mail.com` API 代发并清空 `Outbox`；无收件人或发送失败会自动退回 `Drafts`）
  - `mailcom/Spam` ↔ `mail.com` `SPAM`（在 `Inbox` 与 `Spam` 间拖动自动回写 `markSpam` / `markNotSpam`）
  - `mailcom/Archive` ↔ `mail.com` `Archive`（**归档邮件不会留在 Outlook 内置 `Archive`**；即使点击 Outlook 归档按钮，也会自动迁入 `mailcom/Archive` 并同步归档到 `mail.com`）
  - `mailcom/Trash` ↔ `mail.com` `TRASH`（**删除邮件不会留在 Outlook 内置「已删除邮件」**；首次删除自动迁入 `mailcom/Trash` 并移入 `mail.com` 回收站；从 `mailcom/Trash` 再次删除或 Shift+Delete，则同步从 Outlook 与 `mail.com` 彻底删除；拖回 `Inbox` 可还原）
- **抗 ID 轮换扫描**：每轮按 MAPI 扩展属性 `mailcom_id` 扫描 Outlook 相关文件夹，解决移动/删除触发 Message ID 轮换导致的失联与误标 `deleted`。
- **按目录独立回溯**：可选配置 `SENT_LOOKBACK_DAYS`、`ARCHIVE_LOOKBACK_DAYS`、`SPAM_LOOKBACK_DAYS`、`TRASH_LOOKBACK_DAYS`（设为 `0` 不按时间过滤）。
- **已读回写**：`Inbox`、`Sent`、`Spam`、`Archive`、`Trash` 均支持已读/未读状态同步。
- **Go 静态镜像与安全加固**：
  - `CGO_ENABLED=0` 全静态链接 + `-trimpath -ldflags="-s -w"`，运行层基于完全空的 **`FROM scratch`**（仅含二进制与 CA 根证书）。
  - 纯 Go 纯 IPv4 DNS 解析（`ip4` / `tcp4`，零 `AAAA` 查询）+ 5 分钟 TTL 内存缓存 + `singleflight` 并发合并。
  - 零入站端口、`read_only: true`、`cap_drop: ALL`、`no-new-privileges: true`、非 root `USER 1000:1000`、`GOMEMLIMIT=96MiB`（`mem_limit: 128m`）、`stop_grace_period: 15s` 与 `json-file` 日志轮转。
  - `SIGINT`/`SIGTERM` 可中断退避等待并立即触发退出前 `state.json` 保存。

### 快速部署

1. **创建 Microsoft Entra ID 公开客户端应用**：仅限个人 Microsoft 帐户，开启「允许公共客户端流」，授权委托权限 `Mail.ReadWrite`、`offline_access`、`User.Read`（无需 Client Secret，也无需 `Mail.Send`），复制 Client ID。
2. **准备目录与 `.env`**（详见 `.env.example` 内完整中英注释）：
   ```bash
   mkdir -p data && chmod 700 data
   cp .env.example .env && chmod 600 .env
   # 编辑 .env 填入 MAILCOM_EMAIL 与 OUTLOOK_CLIENT_ID
   ```
   > 除 `env_file: .env` 外，程序启动时也会自动检测并读取 `/data/.env`（不覆盖已显式设置的环境变量）。  
   > **从 Node.js `v0.5.0` 平滑切换**：直接复用原有 `./data` 目录即可（`state.json`、`outlook-session.json`、`mailcom-session/acct-*.json` 格式保持兼容），无需重新授权。
3. **一次性双端 OAuth 授权**（主密码不落盘，仅以原子写入方式保存可刷新会话至 `./data`，权限 `0700`/`0600`）：
   ```bash
   # mail.com（推荐浏览器 PKCE 方式，可用密码管理器并兼容 2FA/风控页）
   docker run --rm -it --env-file .env -v ./data:/data \
     ghcr.io/pastay/mailcom-outlook-sync:go-refactor setup mailcom browser

   # （备选：CLI 密码 + 6 位 TOTP，内置 term.ReadPassword 静默输入，无需 stty）
   # docker run --rm -it --env-file .env -v ./data:/data \
   #   ghcr.io/pastay/mailcom-outlook-sync:go-refactor setup mailcom cli

   # Outlook（建议无痕窗口打开 https://login.microsoft.com/device 输入短码）
   docker run --rm -it --env-file .env -v ./data:/data \
     ghcr.io/pastay/mailcom-outlook-sync:go-refactor setup outlook
   ```
4. **启动容器**：
   ```bash
   docker compose up -d
   docker compose logs -f --tail 30
   ```
   查看构建版本：`docker run --rm ghcr.io/pastay/mailcom-outlook-sync:go-refactor version`。

### 使用 `Drafts → Outbox` 代发邮件

无需额外给 Entra ID 应用添加 `Mail.Send` 权限（沿用现有 `Mail.ReadWrite` 授权，实际通过 `mail.com` 移动端 API 发出）：

1. **在 `mailcom/Drafts` 安心写草稿**：填写收件人（`To` / `Cc` / `Bcc`）、主题、正文与附件并保存至 `mailcom/Drafts`。停留在此文件夹期间**绝不会自动发送**。
2. **移入 `mailcom/Outbox` 触发发送**：确认无误后，将该草稿从 `mailcom/Drafts` **移动至 `mailcom/Outbox`**。
3. **自动代发与结果处理**（下一轮轮询内完成，默认 ≤15 秒）：
   - **发送成功**：自动清理 `mailcom/Outbox` 中的临时草稿；`mail.com` 生成的正式已发送副本随后自动出现在 **`mailcom/Sent`**。
   - **无收件人 / 发送失败**：自动退回 **`mailcom/Drafts`** 并加入内存跳过列表，避免循环重试。查看日志中的 `outbox-send-failed` / `outbox-skipped-no-recipient`，修正后可再次移入 `Outbox` 重试。
   - **发件人地址**：代发默认使用主邮箱地址 `MAILCOM_EMAIL`。

### 本地编译与测试（Go 1.24+）

```bash
go mod tidy
go vet ./...
go test -race -count=1 ./...

# 本地构建 scratch 镜像
docker build --build-arg APP_VERSION=dev -t mailcom-outlook-sync:local .
```

### 使用提示

- 若需在 `compose.yaml` 中改为本地构建，将 `image:` 替换为 `build: .` 后执行 `docker compose up -d --build`。
- 若仅收发小邮件（不使用 Outbox 代发接近 25 MB 的附件），可将 `compose.yaml` 中的 `mem_limit` / `GOMEMLIMIT` 进一步压低至 `64m` / `48MiB`。
- 手机端 Outlook App 如需新邮件通知，请在 App 设置中单独开启自定义子文件夹（`mailcom/Inbox`）提醒。
- 本项目为非官方实现；若 `mail.com` 登录页或接口变动导致会话失效，重跑授权子命令并重启容器即可。
- 原 Node.js 文件（`src/`、`bin/`、`test/`、`package.json`、`package-lock.json`）暂保留在本分支供对照审阅（已通过 `.dockerignore` 排除出构建上下文），待灰度通过后统一清理，详见 [`HANDOFF.md`](./HANDOFF.md)。

### 鸣谢与参考项目

- [`Delitants/mailcom-bridge`](https://github.com/Delitants/mailcom-bridge) — 借鉴其 `mail.com` Android OAuth 登录流程、严格的 `*.mail.com` HTTPS 域名白名单及 `HEAD UserData` 兼容层思路。
- [`tanu360/maildotcom-sdk`](https://github.com/tanu360/maildotcom-sdk) — 本项目 Go 版私有协议实现所参考的 `mail.com` 移动端 API 常量、MIME 类型、SSE 发件格式及会话存储规范。

### 许可证

MIT — 详见 [LICENSE](LICENSE)。
