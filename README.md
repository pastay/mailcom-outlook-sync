# mailcom-outlook-sync

轻量级 `mail.com`（移动端 API）↔ 个人 Outlook（Microsoft Graph API）双向同步服务。

- **收件（含 Alias）**：每 15s 增量拉取 `mail.com` `INBOX`（可选自定义子文件夹），直接写入 Outlook `mailcom` 文件夹（保留原始发件人、Alias 收件人、HTML 正文、≤3MB 附件）
- **删除同步**：Outlook 移入「已删除邮件」→ `mail.com` 同步移入回收站（`moveToTrash`，可逆）
- **归档同步**：Outlook 移入「归档」→ `mail.com` 同步移入 `Archive` 文件夹（双端各留一份）
- **已读同步**：双向同步已读 / 未读状态
- **安全加固**：零入站端口、`read_only: true`、`cap_drop: ALL`、`no-new-privileges: true`、接入现有 `docker` 自定义网桥、OAuth 会话仅存 `/opt/mailcom-outlook-sync/data`（`0700`/`0600`）

## 1. 一次性准备 Entra ID 应用（个人 Outlook）

1. 打开 [Microsoft Entra 应用注册](https://entra.microsoft.com/#view/Microsoft_AAD_RegisteredApps/ApplicationsListBlade) → **新注册**
2. 名称：`mailcom-outlook-sync`
3. 受支持的帐户类型：**仅限个人 Microsoft 帐户**（Personal Microsoft accounts only）
4. 重定向 URI：留空 → **注册**
5. **身份验证** → 高级设置 → **允许公共客户端流 = 是** → 保存
6. **API 权限** → 添加权限 → **Microsoft Graph → 委托的权限**：勾选 `Mail.ReadWrite`、`offline_access`、`User.Read`
7. 复制 **应用程序(客户端) ID**（非机密，不需要 Client Secret）

## 2. 推送到 GitHub 私有仓库触发云端构建

本仓库已内置 `.github/workflows/docker-publish.yml`，推送到 `main` 后自动运行测试并构建推送至：

```
ghcr.io/pastay/mailcom-outlook-sync:latest
```

> 若设为私有包，请在本机 `docker login ghcr.io`（或在 Portainer → Registries 添加 GHCR 只读 PAT `read:packages`）。

## 3. 创建本机持久化目录与本地 `.env`

```bash
mkdir -p /opt/mailcom-outlook-sync/data
chmod 700 /opt/mailcom-outlook-sync/data
cp .env.example /opt/mailcom-outlook-sync/.env
chmod 600 /opt/mailcom-outlook-sync/.env
# 编辑 .env，填入 MAILCOM_EMAIL 与 OUTLOOK_CLIENT_ID
```

## 4. 一次性完成双端 OAuth 授权（密码不落盘）

```bash
# 1) 授权 mail.com（交互输入主密码 + 6 位 TOTP）
docker run --rm -it \
  --user 1000:1000 \
  --env-file /opt/mailcom-outlook-sync/.env \
  -e DATA_DIR=/data \
  -v /opt/mailcom-outlook-sync/data:/data \
  ghcr.io/pastay/mailcom-outlook-sync:latest \
  node bin/setup-mailcom.mjs

# 2) 授权 Outlook（按提示在浏览器输入 Device Code 完成授权）
docker run --rm -it \
  --user 1000:1000 \
  --env-file /opt/mailcom-outlook-sync/.env \
  -e DATA_DIR=/data \
  -v /opt/mailcom-outlook-sync/data:/data \
  ghcr.io/pastay/mailcom-outlook-sync:latest \
  node bin/setup-outlook.mjs
```

## 5. 使用 Portainer 统一管理部署

1. 在 Portainer → **Stacks** → **Add stack**，名称填 `mailcom-outlook-sync`。
2. 粘贴本仓库 `compose.yaml` 内容。
3. 在 **Environment variables** 中导入/填写 `/opt/mailcom-outlook-sync/.env` 中的变量（仅在本地 Portainer 保存，不入 Git）。
4. 点击 **Deploy the stack**。

## 6. 日常检查与维护

- 查看日志：`docker logs -f --tail 50 mailcom-outlook-sync`（仅输出结构化事件，不打印邮件正文/凭据）。
- OAuth 失效或收到告警 Webhook 后，重新执行第 4 步对应授权命令，再在 Portainer 重启 Stack 即可。
- 手机 Outlook App 提醒：自定义子文件夹 `mailcom` 的新邮件通知需在 App 设置中单独确认开启。
