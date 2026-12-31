# mailcom-outlook-sync

Receive and manage free **mail.com** email through a personal **Outlook** mailbox (Microsoft Graph API).

[English](#english) | [中文说明](#中文说明) · [Docker Image (GHCR)](https://github.com/pastay/mailcom-outlook-sync/pkgs/container/mailcom-outlook-sync) · [Releases / Binaries](https://github.com/pastay/mailcom-outlook-sync/releases)

---

## English

### Background & Purpose

`mail.com` limits **IMAP, POP3, SMTP, and automatic forwarding** to paid accounts (see [r/degoogle discussion](https://www.reddit.com/r/degoogle/comments/1yo4drr/mailcom_imap_access_is_for_premium_accounts_only/)).

This project uses a personal **Outlook** mailbox as a relay so free `mail.com` mail (including aliases) arrives promptly in Outlook, and everyday actions—read/unread, archive, spam, delete, restore, and sending—stay synced back to `mail.com`.

### Folder Layout

Under a root Outlook folder (default `mailcom/`):

- `Inbox` — incoming `mail.com` mail (preserves sender, alias recipients, HTML body, and attachments up to 3 MB)
- `Sent` — sent copies from `mail.com`
- `Drafts` & `Outbox` — compose in `Drafts`; move a draft into `Outbox` to send via `mail.com`
- `Spam` — move between `Inbox` and `Spam` to mark or unmark spam
- `Archive` — archiving in Outlook moves the message into `mailcom/Archive` and archives it on `mail.com`
- `Trash` — deleting in Outlook moves the message into `mailcom/Trash` and `mail.com` Trash; deleting it again from `mailcom/Trash` permanently deletes it from both sides; moving it back to `Inbox` restores it

### Quick Start

#### 1. Register a Microsoft Entra ID Public Client App

1. Open [Microsoft Entra App Registrations](https://entra.microsoft.com/#view/Microsoft_AAD_RegisteredApps/ApplicationsListBlade) → **New registration**.
2. Choose **Personal Microsoft accounts only** and leave Redirect URI empty.
3. Under **Authentication**, enable **Allow public client flows**.
4. Under **API permissions** → **Microsoft Graph → Delegated permissions**, add `Mail.ReadWrite`, `offline_access`, and `User.Read`.
5. Copy the **Application (client) ID** (no client secret is needed).

#### 2. Prepare `data/` and `.env`

```bash
mkdir -p data && chmod 700 data
cp .env.example .env && chmod 600 .env
# Edit .env and set MAILCOM_EMAIL and OUTLOOK_CLIENT_ID
```

The container runs as UID/GID `1000:1000`. If `./data` is owned by another user, adjust ownership or override `user:` in `compose.yaml`.

#### 3. Authorize Both Accounts (One-Time)

Passwords are never stored; only refreshable OAuth sessions are saved in `./data`.

```bash
# 1) mail.com (recommended: browser flow, supports password managers and 2FA)
docker run --rm -it --env-file .env -v ./data:/data \
  ghcr.io/pastay/mailcom-outlook-sync:latest setup mailcom browser

# Optional alternative: CLI password + 6-digit TOTP
# docker run --rm -it --env-file .env -v ./data:/data \
#   ghcr.io/pastay/mailcom-outlook-sync:latest setup mailcom cli

# 2) Outlook (Device Code Flow; Incognito window recommended)
docker run --rm -it --env-file .env -v ./data:/data \
  ghcr.io/pastay/mailcom-outlook-sync:latest setup outlook
```

#### 4. Start the Service

```bash
docker compose up -d
docker compose logs -f --tail 30
```

### Binary Usage (Without Docker)

Prebuilt binaries for Linux, macOS, and Windows are published on [GitHub Releases](https://github.com/pastay/mailcom-outlook-sync/releases) with each version tag (plus `SHA256SUMS.txt`).

```bash
# 1) Download and verify (example: Linux amd64)
curl -fLO https://github.com/pastay/mailcom-outlook-sync/releases/latest/download/mailcom-sync-linux-amd64
chmod +x mailcom-sync-linux-amd64

# 2) Prepare data directory and .env (same format as Docker)
mkdir -p data && chmod 700 data
cp .env.example data/.env && chmod 600 data/.env
# Edit data/.env and set MAILCOM_EMAIL and OUTLOOK_CLIENT_ID

# 3) One-time authorization
DATA_DIR=./data ./mailcom-sync-linux-amd64 setup mailcom browser
DATA_DIR=./data ./mailcom-sync-linux-amd64 setup outlook

# 4) Run directly
DATA_DIR=./data ./mailcom-sync-linux-amd64 run
```

For background execution on Linux, run it under `systemd` (example `/etc/systemd/system/mailcom-sync.service`):

```ini
[Unit]
Description=mailcom-outlook-sync
After=network-online.target

[Service]
Type=simple
User=mailcom
WorkingDirectory=/var/lib/mailcom-sync
Environment=DATA_DIR=/var/lib/mailcom-sync/data
ExecStart=/usr/local/bin/mailcom-sync run
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
```

### Sending Mail

1. Create and save a message in `mailcom/Drafts` (messages stay unsent there).
2. Move it to `mailcom/Outbox` to send via your primary `MAILCOM_EMAIL` address (attachments up to 25 MB total).
3. Sent drafts are cleared from `Outbox` and appear in `mailcom/Sent` after sync. Failed or recipient-less drafts are returned to `Drafts`.

### Configuration

| Variable | Default | Description |
| :--- | :--- | :--- |
| `MAILCOM_EMAIL` | *(required)* | Primary `mail.com` login email (aliases are synced automatically) |
| `OUTLOOK_CLIENT_ID` | *(required)* | Entra ID public client Application (client) ID |
| `OUTLOOK_FOLDER_NAME` | `mailcom` | Root Outlook folder name |
| `MAILCOM_ARCHIVE_FOLDER_NAME` | `Archive` | Archive folder name on `mail.com` |
| `SYNC_INTERVAL_SEC` | `15` (min `10`) | Polling interval in seconds |
| `LOOKBACK_SEC` | `120` (min `30`) | Overlap window in seconds to prevent missed mail |
| `INITIAL_LOOKBACK_HOURS` | `24` | First-run sync window in hours (`0` = no limit) |
| `SENT_LOOKBACK_DAYS` | *(unset)* | Optional override for `Sent` in days (`0` = no limit) |
| `ARCHIVE_LOOKBACK_DAYS` | *(unset)* | Optional override for `Archive` in days |
| `SPAM_LOOKBACK_DAYS` | *(unset)* | Optional override for `Spam` in days |
| `TRASH_LOOKBACK_DAYS` | *(unset)* | Optional override for `Trash` in days |
| `INCLUDE_CUSTOM_FOLDERS` | `0` | Set `1` to also monitor custom `mail.com` folders |
| `TRASH_ON_OUTLOOK_HARD_DELETE` | `1` | Set `0` to ignore permanent deletions made directly in Outlook |
| `ALERT_WEBHOOK_URL` | *(empty)* | Optional `http(s)://` webhook (POST JSON) for failure/recovery alerts |
| `DATA_DIR` | `/data` | Data directory inside the container (also reads `<DATA_DIR>/.env` if present) |

### Notes

- Mobile Outlook apps may require enabling notifications separately for `mailcom/Inbox`.
- Logs contain structured status events only—never message subjects, bodies, addresses, passwords, or tokens.
- If `mail.com` invalidates a session, re-run the authorization command in step 3 and restart the container.
- Unofficial project; `mail.com` login flows or APIs may change without notice.

### Acknowledgements

- [`Delitants/mailcom-bridge`](https://github.com/Delitants/mailcom-bridge)
- [`tanu360/maildotcom-sdk`](https://github.com/tanu360/maildotcom-sdk)

### License

MIT — see [LICENSE](LICENSE).

---

## 中文说明

### 项目背景与用途

`mail.com` 将 **IMAP、POP3、SMTP 和自动转发**限制为付费功能（相关讨论见 [r/degoogle](https://www.reddit.com/r/degoogle/comments/1yo4drr/mailcom_imap_access_is_for_premium_accounts_only/)）。

本项目借助个人 **Outlook** 邮箱（Microsoft Graph API）作为中继，让免费 `mail.com` 账号（含别名地址）可以在 Outlook 中及时接收邮件，并将已读/未读、归档、垃圾邮件、删除/还原和发件等操作同步回 `mail.com`。

### 文件夹结构

启动后会在 Outlook 下创建顶层目录（默认 `mailcom/`）：

- `Inbox`：接收 `mail.com` 收件箱邮件（保留原发件人、别名收件人、HTML 正文和 ≤3 MB 附件）
- `Sent`：同步 `mail.com` 已发送邮件
- `Drafts` 与 `Outbox`：在 `Drafts` 安心写草稿，移入 `Outbox` 后通过 `mail.com` 发送
- `Spam`：在 `Inbox` 与 `Spam` 间移动即可标记/取消垃圾邮件
- `Archive`：在 Outlook 归档后自动迁入 `mailcom/Archive`，并同步归档到 `mail.com`
- `Trash`：首次删除自动迁入 `mailcom/Trash` 并移至 `mail.com` 回收站；在 `mailcom/Trash` 再次删除会双端彻底删除；拖回 `Inbox` 可还原

### 快速开始

#### 1. 创建 Microsoft Entra ID 公开客户端应用

1. 打开 [Microsoft Entra App Registrations](https://entra.microsoft.com/#view/Microsoft_AAD_RegisteredApps/ApplicationsListBlade) → **新建注册**。
2. 受支持的帐户类型选择**仅限个人 Microsoft 帐户**，重定向 URI 留空。
3. 在**身份验证**中开启**允许公共客户端流**。
4. 在**API 权限** → **Microsoft Graph → 委托的权限**中添加 `Mail.ReadWrite`、`offline_access`、`User.Read`。
5. 复制**应用程序（客户端）ID**（无需 Client Secret）。

#### 2. 准备 `data/` 和 `.env`

```bash
mkdir -p data && chmod 700 data
cp .env.example .env && chmod 600 .env
# 编辑 .env，填写 MAILCOM_EMAIL 与 OUTLOOK_CLIENT_ID
```

容器以 UID/GID `1000:1000` 运行；若宿主机目录属主不同，请调整目录权限或在 `compose.yaml` 中覆盖 `user:`。

#### 3. 一次性双端授权

密码不会落盘，仅将可刷新的 OAuth 会话保存到 `./data`。

```bash
# 1) mail.com（推荐浏览器方式，兼容密码管理器与 2FA）
docker run --rm -it --env-file .env -v ./data:/data \
  ghcr.io/pastay/mailcom-outlook-sync:latest setup mailcom browser

# 可选方式：CLI 输入密码 + 6 位动态验证码
# docker run --rm -it --env-file .env -v ./data:/data \
#   ghcr.io/pastay/mailcom-outlook-sync:latest setup mailcom cli

# 2) Outlook（设备码授权，建议使用无痕窗口）
docker run --rm -it --env-file .env -v ./data:/data \
  ghcr.io/pastay/mailcom-outlook-sync:latest setup outlook
```

#### 4. 启动服务

```bash
docker compose up -d
docker compose logs -f --tail 30
```

### 二进制直接运行（无需 Docker）

每次发布版本标签时，[GitHub Releases](https://github.com/pastay/mailcom-outlook-sync/releases) 会自动提供 Linux、macOS 与 Windows 的静态二进制文件（附带 `SHA256SUMS.txt` 校验文件）。

```bash
# 1) 下载并赋予执行权限（以 Linux amd64 为例）
curl -fLO https://github.com/pastay/mailcom-outlook-sync/releases/latest/download/mailcom-sync-linux-amd64
chmod +x mailcom-sync-linux-amd64

# 2) 准备数据目录与 .env（格式与 Docker 一致）
mkdir -p data && chmod 700 data
cp .env.example data/.env && chmod 600 data/.env
# 编辑 data/.env，填写 MAILCOM_EMAIL 与 OUTLOOK_CLIENT_ID

# 3) 一次性双端授权
DATA_DIR=./data ./mailcom-sync-linux-amd64 setup mailcom browser
DATA_DIR=./data ./mailcom-sync-linux-amd64 setup outlook

# 4) 直接启动
DATA_DIR=./data ./mailcom-sync-linux-amd64 run
```

如需在 Linux 后台常驻运行，可配合 `systemd` 托管（参考 `/etc/systemd/system/mailcom-sync.service`）：

```ini
[Unit]
Description=mailcom-outlook-sync
After=network-online.target

[Service]
Type=simple
User=mailcom
WorkingDirectory=/var/lib/mailcom-sync
Environment=DATA_DIR=/var/lib/mailcom-sync/data
ExecStart=/usr/local/bin/mailcom-sync run
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
```

### 发件方法

1. 在 `mailcom/Drafts` 编写并保存草稿（停留在草稿箱不会自动发送）。
2. 确认无误后将草稿移动到 `mailcom/Outbox`，程序会使用 `MAILCOM_EMAIL` 代发（附件总上限 25 MB）。
3. 发送成功后自动清理 `Outbox`，稍后副本会出现在 `mailcom/Sent`；无收件人或发送失败会自动退回 `Drafts`。

### 使用提示

- 全部环境变量说明见 [`.env.example`](./.env.example) 与上方英文配置表；容器启动时也会自动读取 `<DATA_DIR>/.env`（不覆盖已显式设置的环境变量）。
- 手机端 Outlook 如需新邮件提醒，请单独开启 `mailcom/Inbox` 子文件夹通知。
- 日志仅输出结构化事件状态，不记录主题、正文、地址、密码或令牌。
- 若 `mail.com` 会话失效，重新执行第 3 步授权并重启容器即可。
- 本项目为非官方实现，`mail.com` 登录流程或接口可能随时调整。

### 鸣谢

- [`Delitants/mailcom-bridge`](https://github.com/Delitants/mailcom-bridge)
- [`tanu360/maildotcom-sdk`](https://github.com/tanu360/maildotcom-sdk)

### 许可证

MIT — 详见 [LICENSE](LICENSE)。
