# HANDOFF — `go-refactor` 分支项目进度与接手清单

> 本文档作为 `pastay/mailcom-outlook-sync` **`go-refactor`** 分支的单一交接事实源（Single Source of Truth），供桌面端 Agent / 本地开发环境（如 Antigravity Remote SSH 或 CLI）直接接手收尾。每完成一个里程碑后请**直接覆写更新**本文档状态。

- **仓库**：`pastay/mailcom-outlook-sync`
- **目标分支**：`go-refactor`（基于 `main@1214f84` 创建，不影响线上 `main` 与 `:latest` 镜像）
- **当前技术栈**：Go `1.24`（`CGO_ENABLED=0` 单一静态二进制 + `FROM scratch` 多阶段镜像），仅依赖 3 个 `golang.org/x/*` 扩展包
- **更新日期**：`2026-12-30`
- **当前阶段**：**代码与文档已全部推送，但尚未在真实 Go 工具链下编译、生成 `go.sum` 或执行测试与容器构建**

---

## 1. 重构目标与兼容红线

### 目标
- 将镜像体积从 Alpine + Node.js 22 的约 **100–130 MB** 压缩至 `FROM scratch` 静态二进制的约 **10–15 MB**。
- 常驻轮询内存从几十 MB 降至约 **10–15 MB**（`compose.yaml` 默认 `mem_limit: 128m` + `GOMEMLIMIT=96MiB` 为 Outbox 代发大附件预留峰值）。
- 合并原 `src/index.mjs` + 3 个 `bin/setup-*.mjs` 为单一二进制 `mailcom-sync`（支持 `run` / `setup mailcom browser` / `setup mailcom cli` / `setup outlook` / `version`）。

### 非破坏兼容红线（合并前必须验证）
1. **无需重授权 / 不重复导入历史邮件**：
   - `state.json`：`version: 1`、`lastPollAt`、`lastPollByKind`、`folders`、`items`（`isRead: false` 显式序列化），超过 `5000` 条时仅按 `updatedAt` 升序裁剪非 `active` 条目。
   - `outlook-session.json`：`accessToken` / `refreshToken` / `expiresAt` / `scope` / `updatedAt`。
   - `mailcom-session/`：文件名 `acct-<sha256(lowercaseTrim(email))[:12]>-<timestampMs>.json`，绑定校验 `accountEmail`。
2. **MAPI 扩展属性原字一致**（`internal/graph/client.go`）：
   - `String {a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d} Name mailcom_id`
   - `Integer 0x0E07`（`"0"` 未读 / `"1"` 已读，非草稿）
   - `SystemTime 0x0E06`（UTC ISO 毫秒时间戳）
3. **安全与网络契约**：
   - 原子写入（同目录临时文件 + `fsync` + `chmod 0600` + `rename`），目录权限 `0700`，进程启动 `syscall.Umask(0o077)`。
   - 容器以 `USER 1000:1000`、`read_only: true`、`cap_drop: ALL`、`no-new-privileges: true` 运行，零入站端口。
   - 所有出站 HTTP（含 `ALERT_WEBHOOK_URL`）统一走 `internal/netx` 纯 IPv4 解析（`ip4` / `tcp4`，零 `AAAA` 查询）+ 5 分钟 TTL 内存缓存。
   - 隐私日志：仅输出结构化 JSON 事件（含 `ts` / `level` / `event` / `version` 与 ID 前 8 位），绝不输出主题、正文、地址、密码、Token 或 OAuth query string。
4. **范围边界**：本分支**不包含**任何云部署（如 Azure VM / Functions）相关改造。

---

## 2. 已完成进度

### 提交记录（`main@1214f84` 之上）
| Commit | 变更摘要 |
| :--- | :--- |
| `7d062aa` | 新增 `go.mod`、`cmd/mailcom-sync/main.go`、`internal/config`、`internal/netx`（含单测）、`internal/state` |
| `12feaf9` | 新增 `internal/mailcom`（`constants` / `id` / `sse` / `session` / `client` / `auth` 及测试） |
| `d20b7ad` | 新增 `internal/graph`（`address` / `oauth` / `client` 及测试） |
| `ebb64f3` | 新增 `internal/syncer`、`internal/cli`、`Dockerfile`（`scratch`）、`compose.yaml`、更新 `.dockerignore` 与 `.gitignore` |
| *(本提交)* | 更新 `README.md` 为 Go 版中英双语说明，并新增根级 `HANDOFF.md` |

### 文件与模块清单
| 路径 | 职责说明 | 对应单元测试 | 状态 |
| :--- | :--- | :--- | :---: |
| `go.mod` | `module mailcom-outlook-sync`，`go 1.24`，声明 `x/net v0.33.0`、`x/sync v0.10.0`、`x/term v0.27.0` | — | 缺 `go.sum` |
| `cmd/mailcom-sync/main.go` | 单一二进制入口、子命令分发、`umask(0o077)`、`SIGINT`/`SIGTERM` 处理（`setup mailcom` 前调用 `stop()` 恢复 `Ctrl+C`） | — | 待编译验证 |
| `internal/config/` | `config.go`、`envfile.go`（`/data/.env` 不覆盖已有 env）、`jsonio.go`（原子写）、`logger.go`（`slog` JSON 分流） | `config_test.go` | 待跑测 |
| `internal/netx/` | `ipv4_cache.go`（纯 Go `ip4` 查询、5m TTL、`singleflight`、失败自愈重查、`ForceAttemptHTTP2`、拦截 IPv6 字面量） | `ipv4_cache_test.go` | 待跑测 |
| `internal/state/` | `store.go`（兼容 `v0.5.0` `state.json`、`lastPollByKind`、`Override` 置 `0`、`5000` 条已关闭裁剪、`flexInt64`） | `store_test.go` | 待跑测 |
| `internal/mailcom/` | `constants.go`、`id.go`、`sse.go`、`session.go`（兼容 `FileSessionStore`）、`client.go`（Trinity REST、401 锁防抖、`GET folders` 探测）、`auth.go`（PKCE、`CookieJar`、`*.mail.com` 白名单、`x/net/html` TOTP 解析） | `mailcom_test.go`、`auth_test.go` | 待跑测 |
| `internal/graph/` | `address.go`、`oauth.go`（Device Code Flow）、`client.go`（单飞刷新、ECMA-262 `encodeURIComponent`、`$batch(20)`、`ScanTaggedMessagesByFolders`、MAPI 扩展属性） | `graph_test.go` | 待跑测 |
| `internal/syncer/` | `engine.go`（`Outbox` 代发 → Outlook 回写/ID 轮换自愈 → mail.com 拉取）、`runner.go`（指数退避+抖动、可中断 `sleep`、IPv4 Alert Webhook） | `engine_test.go` | 待跑测 |
| `internal/cli/` | `setup_mailcom.go`（`browser` / `cli` + `x/term.ReadPassword`）、`setup_outlook.go` | `cli_test.go` | 待跑测 |
| `Dockerfile` | 多阶段 `FROM --platform=$BUILDPLATFORM golang:1.24-alpine` → `FROM scratch`（含 CA 证书、`USER 1000:1000`） | — | 待构建验证 |
| `compose.yaml` | 暂指向 `:go-refactor`；移除 `tmpfs: [/tmp]`，新增 `GOMEMLIMIT=96MiB`、`mem_limit: 128m`、`stop_grace_period: 15s`、`json-file` 日志轮转 | — | 待灰度验证 |
| `.dockerignore` / `.gitignore` | 已排除 `src`、`bin`、`test`、`*_test.go` 及构建产物 `mailcom-sync` | — | 已完成 |
| `README.md` | 已更新为 Go `go-refactor` 中英双语文档 | — | 已完成 |
| `.github/workflows/docker-publish.yml` | **仍为旧 Node.js 工作流**（因原 MCP 授权缺 `workflow` scope，推送返回 403 被跳过） | — | **待手动替换** |
| `src/`、`bin/`、`test/`、`package.json`、`package-lock.json` | 旧 Node.js `v0.5.0` 文件，暂留作对照参考 | — | 待合入前清理 |

---

## 3. 待收尾工作（按优先级执行）

### P0 — 编译、补齐 `go.sum` 并跑通全量测试
在本地检出 `go-refactor` 后执行：
```bash
git fetch origin && git checkout go-refactor
go mod tidy
go vet ./...
go test -race -count=1 ./...
CGO_ENABLED=0 go build -trimpath -o mailcom-sync ./cmd/mailcom-sync
./mailcom-sync version
```
- **验收标准**：`go vet` 零告警、`go test -race -count=1 ./...` 全绿、生成并提交 `go.sum`。
- **注意检查**：
  - 本地 Go 版本是否满足 `go 1.24`；如需升级 `golang.org/x/*` 依赖补丁版，确认后一并提交 `go.mod` 与 `go.sum`。
  - `internal/cli/cli_test.go` 中 `TestSetupOutlookFlowAndValidation` 会走最小 `2s` 轮询间隔，单测耗时约 2s 属正常。
  - 若编译报任何小语法/导入/类型问题，直接修复并在提交中说明。

### P0 — 更新 `.github/workflows/docker-publish.yml`
因之前 GitHub MCP 缺少 `workflow` 权限，该文件仍是 Node.js 版本。请用以下内容覆盖推送至 `go-refactor`（确认 CI 在 `go-refactor` 上绿灯且推送出 `:go-refactor` 多架构镜像）：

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
          if [ ! -f go.sum ]; then
            go mod tidy
          fi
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

### P1 — `scratch` 多架构镜像构建验证
```bash
docker build --build-arg APP_VERSION=0.5.0-go-test -t mailcom-outlook-sync:go-test .
docker images mailcom-outlook-sync:go-test
docker run --rm mailcom-outlook-sync:go-test version
```
- **验收标准**：镜像体积预期在 ~10–15 MB 量级；`version` 输出 `mailcom-outlook-sync 0.5.0-go-test`；确认无 `sh` / `libc` 残留且 `USER` 为 `1000:1000`。

### P1 — 使用现有 `./data` 备份做灰度验证
> 务必先备份线上 `./data` 到临时目录，且确保同一时刻**只运行一个实例**（避免并发刷新轮换 Refresh Token）。

逐项核对：
- [ ] 启动直接加载既有 `outlook-session.json` 与 `mailcom-session/acct-*.json`，**无需重新授权**。
- [ ] `state.json` 正常加载，历史邮件**不重复导入**。
- [ ] 新邮件到达（含 Alias 收件人、HTML 正文、≤3 MB 附件）正常写入 `mailcom/Inbox`。
- [ ] Outlook 中操作已读/未读、标垃圾/取消垃圾、内置归档重定向、首次删除重定向至 `mailcom/Trash`、回收站再次删除双端彻底删除、拖回 `Inbox` 还原均正常。
- [ ] 模拟/验证 `mailcom/Drafts` → `mailcom/Outbox` 代发（含附件、无收件人退回 `Drafts`）。
- [ ] 通过 DNS 日志或抓包确认运行期间**零 `AAAA` 查询**，且 5 分钟内不会高频重复查询同一域名。
- [ ] 执行 `docker stop` 验证能在 `stop_grace_period: 15s` 内打印 `shutdown-complete` 优雅退出。
- [ ] 用 `docker stats` 观察空闲常驻内存（预期约 10–15 MB）。

### P2 — 合并至 `main` 前清理与发布
- [ ] 删除旧 Node.js 文件：`src/`、`bin/`、`test/`、`package.json`、`package-lock.json`。
- [ ] 将 `compose.yaml` 中镜像标签从 `:go-refactor` 切回 `:latest`。
- [ ] 清理 `.dockerignore` 中的 `src`、`bin`、`test` 及 `.gitignore` 中的 `node_modules/`。
- [ ] 将 `Dockerfile` 中 `if [ ! -f go.sum ]; then go mod tidy; fi` 和 CI 中同类兜底移除（改为强制依赖已提交的 `go.sum`，保障可复现构建）。
- [ ] 更新 `README.md`：移除 `go-refactor` 预览提示与旧文件保留说明，将授权命令镜像标签改为 `:latest`，并将标题与 `internal/config/config.go` 默认版本调整为拟发布版本号（如 `v0.6.0`）。
- [ ] 提 PR 合并至 `main`（推荐 Squash Merge），打 Git Tag（如 `v0.6.0`）触发正式多架构 `:latest` 与 `:0.6.0` 发布。

### P2 — 可选增强项（不阻塞本轮重构合入）
- `internal/graph/client.go` 的 `ScanTaggedMessagesByFolders` 当前对齐 `v0.5.0` 仅取 `$top=100`；若单目录邮件经常超过 100 封，可后续补上 `@odata.nextLink` 分页。
- `internal/syncer/engine.go` 的 `failedOutboxIDs` 目前仅存内存，重启后若失败草稿未能移回 `Drafts` 可能会重试一次；后续可持久化进 `state.json`。
- `internal/mailcom/auth.go` 中 `ExchangeAndroidAuthCode` 与 `client.go` 中 `(*Client).ExchangeAuthCode` 功能重叠，可按需收敛。

---

## 4. 关键实现细节备忘（供排查参考）

- **`mail.com` 会话探测**：未沿用原 SDK 的 `HEAD mobsi.mail.com/rest/MobSI/UserData`，改为只读 `GET .../folders?absoluteURI=false`。
- **`mail.com` OAuth 错误分级**：`postAndroidOAuthToken` 仅将 HTTP `400`/`401`/`403` 归类为 `*AuthError`（触发清除本地会话）；`429`、`5xx` 与网络错误保留磁盘 `refreshToken`。
- **ID 解码与编码**：`mail.com` ID 规范化使用 `url.PathUnescape`（避免 `+` 被转为空格）；Microsoft Graph OData `$filter` / `$expand` / 含特殊字符 Message ID 使用等价 ECMA-262 的 `encodeURIComponent`（空格编为 `%20`）。
- **并发防抖与防级联取消**：`internal/graph/client.go` 的 `doRefresh` 与 `internal/netx/ipv4_cache.go` 的 `singleflight.DoChan` 均使用独立超时 / `context.WithoutCancel`，防止单个请求取消打断同航班的其他等待者；Graph 刷新后先更新内存态再原子写盘，避免磁盘异常丢失轮换后的 `refreshToken`。
- **附件大小限制**：发送（Outbox）校验总上限 `25 MB`；接收同步至 Outlook 简单上传上限 `3 MB`（`MailAttachment.ByteSize()` 优先读 `estimatedSize`，兜底 `size` / `attachmentSize`）。
- **JSON 数字兼容**：`state.json` 与 `mailcom` 响应结构体均通过 `flexInt64` / `FlexInt64` 兼容数字与数字字符串。

---

## 5. 接手记录（更新处）

- `2026-12-30`：完成 Go 源码、单测、`Dockerfile`、`compose.yaml`、`README.md` 与 `HANDOFF.md` 推送至 `go-refactor`；等待桌面端执行 `go mod tidy`、跑测、替换 CI 工作流与灰度验证。
