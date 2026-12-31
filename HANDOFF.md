# HANDOFF — `go-refactor` (`mailcom-outlook-sync`)

> **Last updated**: 2026-12-30  
> **Branch**: `go-refactor` (branched from `main` at `1214f84`, Node.js `v0.5.0`)  
> **Status**: **Code & tests pushed — NOT yet compiled or executed** (`go.sum` missing; `.github/workflows/docker-publish.yml` still on Node.js workflow)  
> **Target**: Cut over `mailcom-outlook-sync` from Node.js 22 (~100–130 MB image) to a single static Go binary on `FROM scratch` while preserving `./data` compatibility.

This file is the canonical handoff state for desktop/Remote SSH agents (e.g., Antigravity, `gemini-cli`, `agy-cli`). Update (overwrite) this file at the end of each session so the next agent can resume cleanly.

---

## 1. Non-Negotiable Compatibility & Security Contracts

Do **not** break any of the following while finishing the refactor:

1. **Existing `./data` compatibility (no forced re-auth, no duplicate imports)**:
   - `state.json`: `version: 1`, `lastPollAt`, `lastPollByKind`, `folders`, `items` (`isRead: false` must serialize explicitly), prune non-`active` items above `5000` records by oldest `updatedAt`.
   - `outlook-session.json`: `accessToken`, `refreshToken`, `expiresAt`, `scope`, `updatedAt`.
   - `mailcom-session/`: `acct-<sha256(lowercaseTrim(email))[:12]>-<timestampMs>.json`, dir `0700`, file `0600`, atomic temp-file + `fsync` + `rename`, `accountEmail` binding check.
   - Optional `/data/.env` auto-load without overriding already-set environment variables (including explicitly empty values).
2. **MAPI single-value extended property IDs (exact verbatim strings)**:
   - `Integer 0x0E07` (`"0"` unread / `"1"` read non-draft received flag)
   - `SystemTime 0x0E06` (original delivery timestamp ISO-8601 UTC millis)
   - `String {a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d} Name mailcom_id` (used by full-folder scan on ID rotation)
3. **Protocol & auth constraints**:
   - Never call `HEAD https://mobsi.mail.com/rest/MobSI/UserData`; validate tokens via read-only `GET /folders?absoluteURI=false`.
   - Keep strict `*.mail.com` HTTPS redirect allowlist (`redirect: manual` equivalent) during Android OAuth login.
   - Keep single-flight `refresh_token` locking for both `mail.com` and Microsoft Graph.
   - Keep Graph `$batch` chunk size `<= 20` and map responses by `id` (never assume array order).
   - Keep ECMA-262 `encodeURIComponent` encoding for Graph OData filters and Message IDs.
   - Only delete local `mail.com` session files on explicit OAuth rejections (`400`/`401`/`403` `*AuthError`), never on network errors or `5xx`/`429`.
4. **Network, container & privacy invariants**:
   - Zero inbound ports; pure-Go IPv4-only DNS (`ip4` / `A` lookups only, no `AAAA`), 5-minute TTL cache, `singleflight`.
   - `FROM scratch` + `ca-certificates.crt` + `USER 1000:1000`, `read_only: true`, `cap_drop: ALL`, `no-new-privileges: true`.
   - Structured JSON logs (`ts`, `level`, `event`, `version`) must **never** print message bodies, subjects, email addresses, passwords, tokens, or unredacted query strings.
   - Never commit `.env`, `./data`, real tokens, or secrets.

---

## 2. Current Progress & Commit Map (`go-refactor`)

### Completed & Pushed

| Commit | Summary |
| :--- | :--- |
| `7d062aa` | `go.mod`, `cmd/mailcom-sync/main.go`, `internal/config/`, `internal/netx/` (with tests), `internal/state/` (with tests) |
| `12feaf9` | `internal/mailcom/` (`constants.go`, `id.go`, `sse.go`, `session.go`, `client.go`, `auth.go`, `mailcom_test.go`, `auth_test.go`) |
| `d20b7ad` | `internal/graph/` (`address.go`, `oauth.go`, `client.go`, `graph_test.go`) |
| `ebb64f3` | `internal/syncer/` (`engine.go`, `runner.go`, `engine_test.go`), `internal/cli/` (`setup_mailcom.go`, `setup_outlook.go`, `cli_test.go`), `Dockerfile`, `compose.yaml`, `.dockerignore`, `.gitignore` |
| *(this commit)* | Updated bilingual `README.md` for Go single binary & subcommands; added root `HANDOFF.md` |

### Go Package Inventory

- `cmd/mailcom-sync/main.go`: `syscall.Umask(0o077)`, signal handling, subcommands (`run` default, `setup mailcom browser|cli`, `setup outlook`, `version`), restores default `SIGINT` before interactive `setup mailcom`.
- `internal/config/`: `config.go` (env parsing, `FolderLookback`, validation), `envfile.go` (`.env` parser aligned with Node 22 `process.loadEnvFile`), `jsonio.go` (atomic JSON write), `logger.go` (`slog` JSON split stdout/stderr), `config_test.go`.
- `internal/netx/`: `ipv4_cache.go` (IPv4-only `net.Resolver{PreferGo: true}`, 5-min TTL, `singleflight`, dial-failure refresh, HTTP/2 enabled, IPv6 literal blocked, proxy env honored), `ipv4_cache_test.go`.
- `internal/state/`: `store.go` (compatible `state.json` v1, `lastPollByKind`, `OverrideLastPollAtForKind`, 5000-item closed pruning, concurrent-safe save), `store_test.go`.
- `internal/mailcom/`:
  - `constants.go`: extracted from `tanu360/maildotcom-sdk` v2.0.0 (`AndroidClientID`, `AndroidRedirectURI`, `AndroidOAuthBasicAuth`, Trinity MIME types).
  - `id.go`: `NormalizeMailID` / `AttachmentID` / `FolderID`, `MailURI`, `FolderURI` (`url.PathUnescape` preserves `+`).
  - `sse.go`: `ParseSSE`, `ParseMailSubmissionResult` (`error` / `success` events).
  - `session.go`: `FileSessionStore` (compatible with SDK v2.0.0) & `MemorySessionStore`.
  - `client.go`: `Login`, `Refresh`, `ValidateToken`, `ListFolders`, `CreateFolder`, `ListByFolder`, `GetBody` (no auto-markRead), `DownloadAttachment` (path-traversal-safe filename), `Send` (SSE, 25 MB limit), `MarkRead`/`Unread`/`Spam`/`NotSpam`, `MoveToTrash`, `MoveToFolder`, `DeletePermanent`, `AssertBatchSuccess`, `BatchItemNotFound`, concurrent 401 refresh debounce.
  - `auth.go`: `mailHTTPS` allowlist, `CookieJar`, `BuildAndroidAuthorizeRequest`, `ExtractAuthCode`, `ParseTotpForm` (`x/net/html`), `ObtainAndroidTokens`, `ExchangeAndroidAuthCode`, `postAndroidOAuthToken`, `SaveMailcomTokenSession`.
- `internal/graph/`: `address.go`, `oauth.go` (Device Code Flow), `client.go` (folders, Outbox, attachments, MAPI props, 20-item `$batch`, `ScanTaggedMessagesByFolders`, single-flight `refresh_token`), `graph_test.go`.
- `internal/syncer/`: `engine.go` (`Outbox` relay → `syncFromOutlook` with `mailcom_id` scan & ID rotation self-heal → `syncFromMailcom` with per-folder lookback), `runner.go` (backoff + jitter, 5-min custom folder refresh, IPv4-only Alert Webhook, interruptible `sleepWithContext`), `engine_test.go`.
- `internal/cli/`: `setup_mailcom.go` (`term.ReadPassword`, no `stty`), `setup_outlook.go`, `cli_test.go`.

### Legacy Node.js Files Still Present (Intentionally Kept for Side-by-Side Reference)

- `src/`, `bin/`, `test/`, `package.json`, `package-lock.json` (already excluded from Docker build context via `.dockerignore`).
- `.github/workflows/docker-publish.yml` (still points to Node.js — see Step 3 below).

---

## 3. Known Caveats & Audit Items to Verify First

1. **Uncompiled / untested push**: The previous environment had no Go toolchain. Expect to fix minor compile/lint issues on the first `go test -race` pass if any exist.
2. **Speculative dependency versions & missing `go.sum`**: `go.mod` currently specifies `go 1.24`, `golang.org/x/net v0.33.0`, `golang.org/x/sync v0.10.0`, `golang.org/x/term v0.27.0`. Run `go mod tidy` (and verify against installed Go version) and commit `go.sum`.
3. **CI workflow permission gap**: Updating `.github/workflows/docker-publish.yml` via MCP failed with HTTP `403` (token lacked `workflow` scope). It must be updated locally or in the GitHub UI.
4. **Known parity limitations (matching Node.js `v0.5.0`)**:
   - `ScanTaggedMessagesByFolders` fetches `$top=100` per folder without following `@odata.nextLink` pagination.
   - `failedOutboxIDs` in `internal/syncer/engine.go` is in-memory only (cleared on restart; bounced drafts normally land in `mailcom/Drafts`).
5. **Minor code checks worth reviewing**:
   - In `cmd/mailcom-sync/main.go`, `stop()` is called before `setup mailcom`; verify Ctrl+C behavior during `setup outlook` as well (currently uses `ctx`).
   - `internal/mailcom/client.go` uses `postAndroidOAuthToken` from `auth.go` (valid in same package); double-check `oauthToken` error handling for both `Login` and `ExchangeAndroidAuthCode`.
   - `internal/cli/setup_mailcom.go` uses `os.Stdin.Fd()` cast to `int` for `term.IsTerminal` / `term.ReadPassword` (fine on Linux/macOS).
   - Check `internal/mailcom/constants.go` against `tanu360/maildotcom-sdk` v2.0.0 if live `mail.com` calls return unexpected HTTP `400`/`406`/`415`.
   - Note: `TestSetupOutlookFlowAndValidation` takes ~2 seconds due to the 2s minimum Device Code poll interval.

---

## 4. Pending Wrap-Up Checklist (Ordered)

- [ ] **Step 1 — Sync branch & generate `go.sum`**
  ```bash
  git fetch origin && git checkout go-refactor
  go version
  go mod tidy
  # Optional: bump patch versions if needed
  # go get -u golang.org/x/net golang.org/x/sync golang.org/x/term && go mod tidy
  ```
- [ ] **Step 2 — Static analysis & race-detector tests**
  ```bash
  CGO_ENABLED=1 go vet ./...
  CGO_ENABLED=1 go test -race -count=1 -v ./...
  ```
  Fix any compile/vet/test issues and verify `go test` passes cleanly.
- [ ] **Step 3 — Replace `.github/workflows/docker-publish.yml`** (see template in Section 5 below). Commit `go.sum` and workflow together, then verify GitHub Actions builds and pushes `ghcr.io/pastay/mailcom-outlook-sync:go-refactor` for `linux/amd64` and `linux/arm64`.
- [ ] **Step 4 — Local `scratch` Docker build & smoke check**
  ```bash
  docker build --build-arg APP_VERSION=0.5.0-go -t mailcom-outlook-sync:go-test .
  docker image ls mailcom-outlook-sync:go-test
  docker run --rm mailcom-outlook-sync:go-test version
  ```
  Once `go.sum` is committed, simplify `Dockerfile` and CI by removing the `if [ ! -f go.sum ]; then go mod tidy; fi` fallback.
- [ ] **Step 5 — Staging migration test with a *copy* of production `./data`**
  - Stop or avoid running two instances concurrently against the same mailbox/refresh tokens!
  - Back up `./data` (`cp -a ./data ./data.bak`).
  - Run `:go-refactor` container with `./data` and monitor logs (`docker compose logs -f`).
  - Verify:
    - No re-authorization required (`state.json`, `outlook-session.json`, `mailcom-session/` loaded cleanly).
    - Zero duplicate message imports into `mailcom/Inbox`.
    - DNS check: only IPv4 `A` queries (no `AAAA`) via AdGuard Home query log or packet capture.
    - Round-trip actions: read/unread sync, Archive redirect to `mailcom/Archive`, delete redirect to `mailcom/Trash`, permanent delete from `mailcom/Trash`, Spam/Not-Spam, restore to `Inbox`, `Drafts → Outbox` send (with attachment if used).
    - Record actual image size & RSS (`docker stats`) to update `README.md` if desired.
- [ ] **Step 6 — Remove legacy Node.js files on `go-refactor`** (after Step 5 passes):
  ```bash
  git rm -r src bin test package.json package-lock.json
  ```
  Update `.dockerignore` and `.gitignore` to remove obsolete Node entries (`node_modules`, `src`, `bin`, `test`) and update `README.md` to remove the "branch in progress" notice.
- [ ] **Step 7 — Merge & release**
  - Switch `compose.yaml` image tag from `:go-refactor` back to `:latest`.
  - Remove `[go-refactor]` from CI `branches:` (or keep PR checks only).
  - Open PR `go-refactor` → `main` (squash merge recommended), tag release (e.g. `v0.6.0` or `v1.0.0`), and verify `:latest` & semver tags in GHCR.
  - Decide whether to keep `HANDOFF.md` updated or remove it upon merge.

---

## 5. Target `.github/workflows/docker-publish.yml`

```yaml
name: Build and Publish Docker Image

on:
  push:
    branches: [main, go-refactor]
    tags: ["v*"]
  pull_request:
    branches: [main]
  workflow_dispatch:

concurrency:
  group: ${{ github.workflow }}-${{ github.ref }}
  cancel-in-progress: true

permissions:
  contents: read
  packages: write

jobs:
  build-and-push:
    runs-on: ubuntu-latest
    timeout-minutes: 15
    steps:
      - name: Checkout
        uses: actions/checkout@v7

      - name: Setup Go
        uses: actions/setup-go@v5
        with:
          go-version-file: go.mod
          cache: true

      - name: Vet and run tests (with race detector)
        env:
          CGO_ENABLED: "1"
        run: |
          go vet ./...
          go test -race -count=1 ./...

      - name: Set up Docker Buildx
        uses: docker/setup-buildx-action@v4

      - name: Log in to GHCR
        if: github.event_name != 'pull_request'
        uses: docker/login-action@v4
        with:
          registry: ghcr.io
          username: ${{ github.actor }}
          password: ${{ secrets.GITHUB_TOKEN }}

      - name: Extract Docker metadata
        id: meta
        uses: docker/metadata-action@v6
        with:
          images: ghcr.io/${{ github.repository }}
          tags: |
            type=ref,event=branch
            type=ref,event=pr
            type=semver,pattern={{version}}
            type=sha,prefix=sha-
            type=raw,value=latest,enable={{is_default_branch}}

      - name: Resolve APP_VERSION
        id: app_version
        env:
          META_VERSION: ${{ steps.meta.outputs.version }}
          REF_TYPE: ${{ github.ref_type }}
          REF_NAME: ${{ github.ref_name }}
          SHA: ${{ github.sha }}
        run: |
          if [ "$REF_TYPE" = "tag" ]; then
            echo "version=${REF_NAME#v}" >> "$GITHUB_OUTPUT"
          elif [ -n "$META_VERSION" ]; then
            safe_ver="${META_VERSION//\//-}"
            echo "version=${safe_ver}-${SHA::7}" >> "$GITHUB_OUTPUT"
          else
            echo "version=sha-${SHA::7}" >> "$GITHUB_OUTPUT"
          fi

      - name: Build and push
        uses: docker/build-push-action@v7
        with:
          context: .
          platforms: linux/amd64,linux/arm64
          push: ${{ github.event_name != 'pull_request' }}
          tags: ${{ steps.meta.outputs.tags }}
          labels: ${{ steps.meta.outputs.labels }}
          build-args: |
            APP_VERSION=${{ steps.app_version.outputs.version }}
          cache-from: type=gha
          cache-to: ${{ github.event_name != 'pull_request' && 'type=gha,mode=max' || '' }}
```

> Note: Confirm whether `actions/setup-go@v5` matches your pinned Action version policy (the rest of the repo uses `@v7`/`@v6`/`@v4`).

---

## 6. Quick Start Prompt for Desktop Agent

```text
@HANDOFF.md 请先阅读仓库根目录的 HANDOFF.md，当前位于 go-refactor 分支。
请依次执行 Step 1 和 Step 2（go mod tidy、go vet ./...、go test -race -count=1 ./...），
汇报编译/测试结果并修复发现的问题；暂不删除旧 Node.js 文件，也不要改动 main 分支。
完成后更新 HANDOFF.md 的进度和实际测试结果。
```
