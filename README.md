# mailcom-outlook-sync (`v0.5.0`)

Use a personal **Outlook** mailbox (Microsoft Graph API) as a relay to deliver near-real-time **mail.com** email notifications and inbox actions for free accounts.

[English](#english) | [中文说明](#中文说明)

---

## English

### Background & Purpose

`mail.com` recently restricted **IMAP, POP3, SMTP, and automatic forwarding** to paid Premium accounts only (see the community discussion on [Reddit — r/degoogle](https://www.reddit.com/r/degoogle/comments/1yo4drr/mailcom_imap_access_is_for_premium_accounts_only/)).

This project is **not** intended to be a full general-purpose bidirectional mail sync client. Its goal is much simpler: **use a free personal Outlook mailbox as a push relay for `mail.com`**, so incoming mail (including aliases) arrives promptly in Outlook while everyday actions (delete, archive, spam/not-spam, read state) are cleanly reflected back to `mail.com`.

### Features

- **Parallel folder layout under Outlook `mailcom/`**:
  - `mailcom/Inbox` ← `mail.com` `INBOX` (preserves original sender, alias recipients, HTML body, and attachments up to 3 MB)
  - `mailcom/Sent` ← `mail.com` `SENT` (sent message copies from `mail.com`)
  - `mailcom/Drafts` & `mailcom/Outbox` (optional **zero-extra-permission** sending: write drafts safely in `mailcom/Drafts`; move a draft into `mailcom/Outbox` only when ready to send via `mail.com` API; failed or recipient-less items move back to `Drafts`)
  - `mailcom/Spam` ↔ `mail.com` `SPAM` (moving between `mailcom/Inbox` and `mailcom/Spam` triggers `markSpam` / `markNotSpam`)
  - `mailcom/Archive` ↔ `mail.com` `Archive` (**archived mail never stays in Outlook's built-in `Archive`**; clicking Outlook's Archive button automatically moves the message into `mailcom/Archive` and archives it on `mail.com`)
  - `mailcom/Trash` ↔ `mail.com` `TRASH` (**deleted mail never stays in Outlook's built-in `Deleted Items`**; deleting from any `mailcom/*` folder redirects the message into `mailcom/Trash` and moves it to `mail.com` Trash; deleting it **again** from `mailcom/Trash` permanently deletes it from **both** Outlook and `mail.com`)
- **Read state**: Reflects read/unread changes between Outlook and `mail.com` across `Inbox`, `Sent`, `Spam`, `Archive`, and `Trash`.
- **Network & security hardening**: Zero inbound ports, IPv4-only DNS (`AF_INET`, zero `AAAA` queries) with 5-minute in-memory cache, `read_only: true`, `cap_drop: ALL`, `no-new-privileges: true`, non-root `USER node` (`1000:1000`), and multi-stage Alpine runtime image without `npm`/`yarn`/`corepack`.

### 1. Create a Microsoft Entra ID Public Client App

1. Open [Microsoft Entra App Registrations](https://entra.microsoft.com/#view/Microsoft_AAD_RegisteredApps/ApplicationsListBlade) → **New registration**.
2. Name: `mailcom-outlook-sync`.
3. Supported account types: **Personal Microsoft accounts only**.
4. Redirect URI: leave empty → **Register**.
5. **Authentication** → Advanced settings → **Allow public client flows = Yes** → **Save**.
6. **API permissions** → Add a permission → **Microsoft Graph → Delegated permissions**: `Mail.ReadWrite`, `offline_access`, `User.Read`.
7. Copy the **Application (client) ID** (not a secret).

### 2. Prepare Local Data and `.env`

```bash
mkdir -p data && chmod 700 data
cp .env.example .env && chmod 600 .env
# Edit .env and set MAILCOM_EMAIL and OUTLOOK_CLIENT_ID
```

> The container runs as UID/GID `1000:1000`. If your host directory uses a different owner, `chown` `./data` or override `user:` in `compose.yaml`.  
> In addition to `env_file: .env`, the app also auto-loads `/data/.env` on startup if mounted (via Node.js 22 native `process.loadEnvFile`, without overriding explicit environment variables).

### 3. One-Time OAuth Authorization

Passwords are never stored; only refreshable OAuth sessions are written under `./data` (`0700`/`0600`).

```bash
# 1) mail.com (recommended: browser PKCE flow, works with password managers and 2FA)
docker run --rm -it --env-file .env -v ./data:/data \
  ghcr.io/pastay/mailcom-outlook-sync:latest node bin/setup-mailcom-browser.mjs

# (Alternative password + TOTP CLI flow)
# docker run --rm -it --env-file .env -v ./data:/data \
#   ghcr.io/pastay/mailcom-outlook-sync:latest node bin/setup-mailcom.mjs

# 2) Outlook (Device Code Flow; Incognito window recommended at https://login.microsoft.com/device)
docker run --rm -it --env-file .env -v ./data:/data \
  ghcr.io/pastay/mailcom-outlook-sync:latest node bin/setup-outlook.mjs
```

### 4. Start the Service

```bash
docker compose up -d
docker compose logs -f --tail 30
```

Logs emit structured JSON events only (including `version`) and never print message bodies, subjects, passwords, or tokens.

### Sending Mail (`mailcom/Drafts` → `mailcom/Outbox`)

No extra Outlook `Mail.Send` permission is required — sending uses your existing `Mail.ReadWrite` grant plus the `mail.com` mobile API:

1. **Compose safely in `mailcom/Drafts`**: Create or edit your draft (recipients in `To`/`Cc`/`Bcc`, subject, HTML/plain body, and file attachments) and save it in `mailcom/Drafts`. Nothing is sent while it stays there.
2. **Trigger send via `mailcom/Outbox`**: When you are ready to send, move the draft from `mailcom/Drafts` into **`mailcom/Outbox`**.
3. **Automatic relay (within `SYNC_INTERVAL_SEC`)**:
   - **On success**: The temporary item in `mailcom/Outbox` is deleted, and `mail.com`'s official sent copy appears in **`mailcom/Sent`** on the next sync.
   - **On error / missing recipients**: The draft is automatically moved back to **`mailcom/Drafts`** and recorded in an in-memory skip list so it will not retry-spam `mail.com`. Check container logs (`outbox-send-failed` / `outbox-skipped-no-recipient`) before moving it back to `Outbox`.
   - **Sender address**: Messages are sent using your primary `MAILCOM_EMAIL` address.

### Notes

- To build locally instead of pulling from GHCR, replace `image:` with `build: .` in `compose.yaml` and run `docker compose up -d --build`.
- Mobile Outlook apps may require enabling notifications for custom subfolders (`mailcom/Inbox`).
- Unofficial project: `mail.com` mobile API and login pages can change over time; if re-authentication is needed, re-run step 3 and restart the container.

### Acknowledgements

- [`Delitants/mailcom-bridge`](https://github.com/Delitants/mailcom-bridge) — reference for the `mail.com` Android OAuth login flow, strict `*.mail.com` HTTPS validation, and the `HEAD UserData` compatibility workaround.
- [`tanu360/maildotcom-sdk`](https://github.com/tanu360/maildotcom-sdk) — the underlying `mail.com` mobile API SDK used by this project.

---

## 中文说明

### 项目背景与定位

`mail.com` 已收回免费用户的 **IMAP / POP3 / SMTP** 使用权限，且不开放自动转发（相关社区讨论见 [Reddit — r/degoogle](https://www.reddit.com/r/degoogle/comments/1yo4drr/mailcom_imap_access_is_for_premium_accounts_only/)）。

本项目**并非**通用的“双向邮件同步”客户端，核心目的是：**借助个人 Outlook 邮箱（Microsoft Graph API）作为中继，为免费 `mail.com` 账号实现准实时邮件推送与集中收阅**，并顺带将日常操作（删除、归档、垃圾邮件标记、已读状态）回写到 `mail.com`。

### 功能特性

- **Outlook `mailcom/` 下并列子文件夹结构**：
  - `mailcom/Inbox` ← `mail.com` `INBOX`（保留原始发件人、Alias 收件人、HTML 正文与 ≤3 MB 附件）
  - `mailcom/Sent` ← `mail.com` `SENT`（同步 `mail.com` 已发送邮件副本）
  - `mailcom/Drafts` 与 `mailcom/Outbox`（**无需额外 `Mail.Send` 权限**的安全代发：在 `Drafts` 安心写草稿不会误发；确认发送时将其移入 `Outbox`，容器即通过 `mail.com` API 代发并清空 `Outbox`；无收件人或发送失败会自动退回 `Drafts`）
  - `mailcom/Spam` ↔ `mail.com` `SPAM`（在 `Inbox` 与 `Spam` 间拖动自动回写 `markSpam` / `markNotSpam`）
  - `mailcom/Archive` ↔ `mail.com` `Archive`（**归档邮件不会留在 Outlook 内置 `Archive`**；即使点击 Outlook 归档按钮，也会自动迁入 `mailcom/Archive` 并同步归档到 `mail.com`）
  - `mailcom/Trash` ↔ `mail.com` `TRASH`（**删除邮件不会留在 Outlook 内置「已删除邮件」**；首次删除自动迁入 `mailcom/Trash` 并移入 `mail.com` 回收站；从 `mailcom/Trash` 再次删除或 Shift+Delete，则同步从 Outlook 与 `mail.com` 彻底删除；拖回 `Inbox` 可还原）
- **已读回写**：`Inbox`、`Sent`、`Spam`、`Archive`、`Trash` 均支持已读/未读状态同步。
- **网络与安全加固**：零入站端口、纯 IPv4 DNS（`AF_INET`，零 `AAAA` 查询）+ 5 分钟内存缓存、`read_only: true`、`cap_drop: ALL`、`no-new-privileges: true`、非 root `USER node`（`1000:1000`），多阶段 Alpine 运行镜像剔除了 `npm`/`yarn`/`corepack`。

### 快速部署

1. **创建 Microsoft Entra ID 公开客户端应用**（仅个人 Microsoft 帐户，开启「允许公共客户端流」，授权 `Mail.ReadWrite`、`offline_access`、`User.Read`，无需 Client Secret，复制 Client ID）。
2. **准备目录与 `.env`**（详见 `.env.example` 内完整中英注释）：
   ```bash
   mkdir -p data && chmod 700 data
   cp .env.example .env && chmod 600 .env
   # 编辑 .env 填入 MAILCOM_EMAIL 与 OUTLOOK_CLIENT_ID
   ```
   > 除 `env_file: .env` 外，程序启动时也会自动检测并读取 `/data/.env`（基于 Node.js 22 原生 `process.loadEnvFile`，不覆盖已显式设置的环境变量）。
3. **一次性双端 OAuth 授权**（主密码不落盘，仅保存可刷新的 OAuth 会话至 `./data`）：
   ```bash
   # mail.com（推荐浏览器 PKCE 方式，可用密码管理器并兼容 2FA/风控页）
   docker run --rm -it --env-file .env -v ./data:/data \
     ghcr.io/pastay/mailcom-outlook-sync:latest node bin/setup-mailcom-browser.mjs

   # Outlook（建议无痕窗口打开 https://login.microsoft.com/device 输入短码）
   docker run --rm -it --env-file .env -v ./data:/data \
     ghcr.io/pastay/mailcom-outlook-sync:latest node bin/setup-outlook.mjs
   ```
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
   - **无收件人 / 发送失败**：自动退回 **`mailcom/Drafts`** 并加入内存跳过列表，避免循环重试。查看日志中的 `outbox-send-failed` / `outbox-skipped-no-recipient`，修正后可再次移入 `Outbox` 重试。
   - **发件人地址**：代发默认使用主邮箱地址 `MAILCOM_EMAIL`。

### 使用提示

- 若需本地构建镜像而非拉取 GHCR，将 `compose.yaml` 中的 `image:` 替换为 `build: .` 后执行 `docker compose up -d --build`。
- 手机端 Outlook App 如需新邮件通知，请在 App 设置中单独开启自定义子文件夹（`mailcom/Inbox`）提醒。
- 本项目为非官方实现；若 `mail.com` 登录页或接口变动导致会话失效，重跑第 3 步并重启容器即可。

### 鸣谢与参考项目

- [`Delitants/mailcom-bridge`](https://github.com/Delitants/mailcom-bridge) — 借鉴其 `mail.com` Android OAuth 登录流程、严格的 `*.mail.com` HTTPS 域名白名单及 `HEAD UserData` 兼容层思路。
- [`tanu360/maildotcom-sdk`](https://github.com/tanu360/maildotcom-sdk) — 本项目直接依赖的 `mail.com` 移动端 API SDK。

### 许可证

MIT — 详见 [LICENSE](LICENSE)。
