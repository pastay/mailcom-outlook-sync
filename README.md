# mailcom-outlook-sync (`v0.2.0`)

Lightweight bidirectional sync between **mail.com** (mobile API) and personal **Outlook** (Microsoft Graph API).

[English](#english) | [中文说明](#中文说明)

---

## English

### Features

- **Parallel folder layout under Outlook `mailcom/`**:
  - `mailcom/Inbox` ↔ `mail.com` `INBOX` (preserves original sender, alias recipients, HTML body, and attachments up to 3 MB)
  - `mailcom/Spam` ↔ `mail.com` `SPAM` (moving between `mailcom/Inbox` and `mailcom/Spam` triggers `markSpam` / `markNotSpam`)
  - `mailcom/Archive` ↔ `mail.com` `Archive` (**archived mail never stays in Outlook's built-in `Archive`**; if you click Outlook's Archive button, it is automatically moved into `mailcom/Archive` and archived on `mail.com`)
- **Delete sync**: Deleting a message in Outlook (`Deleted Items` or hard delete) moves it to `Trash` on `mail.com` (reversible).
- **Read state**: Bidirectional read/unread synchronization across `Inbox`, `Spam`, and `Archive`.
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

### Notes

- To build locally instead of pulling from GHCR, replace `image:` with `build: .` in `compose.yaml` and run `docker compose up -d --build`.
- Mobile Outlook apps may require enabling notifications for custom subfolders (`mailcom/Inbox`).
- Unofficial project: `mail.com` mobile API and login pages can change over time; if re-authentication is needed, re-run step 3 and restart the container.

---

## 中文说明

轻量级 **`mail.com`（移动端 API）↔ 个人 Outlook（Microsoft Graph API）** 双向同步服务。

### 功能特性

- **Outlook `mailcom/` 下并列子文件夹结构**：
  - `mailcom/Inbox` ↔ `mail.com` `INBOX`（保留原始发件人、Alias 收件人、HTML 正文与 ≤3 MB 附件）
  - `mailcom/Spam` ↔ `mail.com` `SPAM`（在 `Inbox` 与 `Spam` 间拖动自动同步 `markSpam` / `markNotSpam`）
  - `mailcom/Archive` ↔ `mail.com` `Archive`（**归档邮件不会留在 Outlook 内置 `Archive`**；即使点击 Outlook 归档按钮，也会自动迁入 `mailcom/Archive` 并同步归档到 `mail.com`）
- **删除同步**：在 Outlook 中删除邮件（移入「已删除邮件」或彻底删除）后，`mail.com` 侧同步移入回收站（可逆）。
- **双向已读**：`Inbox`、`Spam`、`Archive` 均支持已读/未读状态双向同步。
- **网络与安全加固**：零入站端口、纯 IPv4 DNS（`AF_INET`，零 `AAAA` 查询）+ 5 分钟内存缓存、`read_only: true`、`cap_drop: ALL`、`no-new-privileges: true`、非 root `USER node`（`1000:1000`），多阶段 Alpine 运行镜像剔除了 `npm`/`yarn`/`corepack`。

### 快速部署

1. **创建 Microsoft Entra ID 公开客户端应用**（仅个人 Microsoft 帐户，开启「允许公共客户端流」，授权 `Mail.ReadWrite`、`offline_access`、`User.Read`，无需 Client Secret，复制 Client ID）。
2. **准备目录与 `.env`**（详见 `.env.example` 内完整中英注释）：
   ```bash
   mkdir -p data && chmod 700 data
   cp .env.example .env && chmod 600 .env
   # 编辑 .env 填入 MAILCOM_EMAIL 与 OUTLOOK_CLIENT_ID
   ```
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

### 使用提示

- 若需本地构建镜像而非拉取 GHCR，将 `compose.yaml` 中的 `image:` 替换为 `build: .` 后执行 `docker compose up -d --build`。
- 手机端 Outlook App 如需新邮件通知，请在 App 设置中单独开启自定义子文件夹（`mailcom/Inbox`）提醒。
- 本项目为非官方实现；若 `mail.com` 登录页或接口变动导致会话失效，重跑第 3 步并重启容器即可。
- 许可证：MIT
