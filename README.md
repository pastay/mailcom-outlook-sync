# mailcom-outlook-sync

Lightweight bidirectional sync between **mail.com** (mobile API) and personal **Outlook** (Microsoft Graph API).

- **Incoming (including aliases)**: Polls `mail.com` `INBOX`, `SPAM`, and `Archive` (optional custom folders) and delivers messages directly into Outlook `mailcom`, `mailcom/Spam`, and `mailcom/Archive` folders while preserving original sender, alias recipients, HTML body, and attachments (up to 3 MB).
- **Delete sync**: Deleting a message in Outlook (`Deleted Items` or hard delete) moves it to `Trash` on `mail.com` (reversible).
- **Archive sync**: Moving a message to Outlook's `Archive` or `mailcom/Archive` archives it on both sides.
- **Spam sync**: Moving messages between `mailcom` and `mailcom/Spam` triggers `markSpam` / `markNotSpam` on `mail.com`.
- **Read state**: Bidirectional read/unread synchronization across all monitored folders.
- **Network & hardening**: Zero inbound ports, IPv4-only DNS (`AF_INET`) with 5-minute in-memory cache, `read_only: true`, `cap_drop: ALL`, `no-new-privileges: true`, non-root `node` user (`1000:1000`), and multi-stage Alpine runtime image without `npm`/`yarn`/`corepack`.

## 1. Create a Microsoft Entra ID Public Client App

1. Open [Microsoft Entra App Registrations](https://entra.microsoft.com/#view/Microsoft_AAD_RegisteredApps/ApplicationsListBlade) → **New registration**.
2. Name: `mailcom-outlook-sync`.
3. Supported account types: **Personal Microsoft accounts only**.
4. Redirect URI: leave empty → **Register**.
5. **Authentication** → Advanced settings → **Allow public client flows = Yes** → **Save**.
6. **API permissions** → Add a permission → **Microsoft Graph → Delegated permissions**: `Mail.ReadWrite`, `offline_access`, `User.Read`.
7. Copy the **Application (client) ID** (not a secret).

## 2. Prepare Local Data and Environment

```bash
mkdir -p data && chmod 700 data
cp .env.example .env && chmod 600 .env
# Edit .env and set MAILCOM_EMAIL and OUTLOOK_CLIENT_ID
```

> The container runs as UID/GID `1000:1000` (`USER node` in `Dockerfile`). If your host directory uses a different owner, `chown` `./data` or override `user:` in `compose.yaml`.

## 3. One-Time OAuth Authorization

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

## 4. Start the Service

```bash
docker compose up -d
docker compose logs -f --tail 30
```

Logs emit structured JSON events only and never print message bodies, subjects, passwords, or tokens.

## Notes

- To build locally instead of pulling from GHCR, replace `image:` with `build: .` in `compose.yaml` and run `docker compose up -d --build`.
- Mobile Outlook apps may require enabling notifications for custom subfolders (`mailcom`).
- Unofficial project: `mail.com` mobile API and login pages can change over time; if re-authentication is needed, re-run step 3 and restart the container.
- License: MIT
