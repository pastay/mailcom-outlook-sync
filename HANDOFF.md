# HANDOFF — `go-refactor` 分支项目进度与接手清单

> 本文档作为 `pastay/mailcom-outlook-sync` **`go-refactor`** 分支的单一交接事实源（Single Source of Truth），供桌面端 Agent / 本地开发环境（如 Antigravity Remote SSH 或 CLI）直接接手收尾。每完成一个里程碑后请**直接覆写更新**本文档状态。

- **仓库**：`pastay/mailcom-outlook-sync`
- **目标分支**：`go-refactor`（基于 `main@1214f84` 创建，不影响线上 `main` 与 `:latest` 镜像）
- **当前技术栈**：Go `1.24`（`CGO_ENABLED=0` 单一静态二进制 + `FROM scratch` 多阶段镜像），仅依赖 3 个 `golang.org/x/*` 扩展包
- **更新日期**：`2026-12-30`
- **当前阶段**：**已完成 `go mod tidy`、`go.sum` 生成、`go vet ./...`、`go test -race -count=1 ./...`（全绿）及 `CGO_ENABLED=0` 静态构建验证；待更新 CI 工作流、`scratch` 镜像构建与 `./data` 灰度验证**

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
| `go.mod` / `go.sum` | `module mailcom-outlook-sync`，`go 1.24`，声明 `x/net v0.33.0`、`x/sync v0.10.0`、`x/term v0.27.0`（`go mod tidy` 补入 `x/sys v0.28.0 // indirect`） | — | 已生成 `go.sum`（待提交） |
| `cmd/mailcom-sync/main.go` | 单一二进制入口、子命令分发、`umask(0o077)`、`SIGINT`/`SIGTERM` 处理（`setup mailcom` 前调用 `stop()` 恢复 `Ctrl+C`） | — | 静态构建通过 |
| `internal/config/` | `config.go`、`envfile.go`（`/data/.env` 不覆盖已有 env）、`jsonio.go`（原子写）、`logger.go`（`slog` JSON 分流） | `config_test.go` | 已通过 (`-race`, 1.033s) |
| `internal/netx/` | `ipv4_cache.go`（纯 Go `ip4` 查询、5m TTL、`singleflight`、失败自愈重查、`ForceAttemptHTTP2`、拦截 IPv6 字面量） | `ipv4_cache_test.go` | 已通过 (`-race`, 1.080s) |
| `internal/state/` | `store.go`（兼容 `v0.5.0` `state.json`、`lastPollByKind`、`Override` 置 `0`、`5000` 条已关闭裁剪、`flexInt64`） | `store_test.go` | 已通过 (`-race`, 1.276s) |
| `internal/mailcom/` | `constants.go`、`id.go`、`sse.go`、`session.go`（兼容 `FileSessionStore`）、`client.go`（Trinity REST、401 锁防抖、`GET folders` 探测）、`auth.go`（PKCE、`CookieJar`、`*.mail.com` 白名单、`x/net/html` TOTP 解析） | `mailcom_test.go`、`auth_test.go` | 已通过 (`-race`, 1.169s) |
| `internal/graph/` | `address.go`、`oauth.go`（Device Code Flow）、`client.go`（单飞刷新、ECMA-262 `encodeURIComponent`、`$batch(20)`、`ScanTaggedMessagesByFolders`、MAPI 扩展属性） | `graph_test.go` | 已通过 (`-race`, 1.185s) |
| `internal/syncer/` | `engine.go`（`Outbox` 代发 → Outlook 回写/ID 轮换自愈 → mail.com 拉取）、`runner.go`（指数退避+抖动、可中断 `sleep`、IPv4 Alert Webhook） | `engine_test.go` | 已通过 (`-race`, 1.098s) |
| `internal/cli/` | `setup_mailcom.go`（`browser` / `cli` + `x/term.ReadPassword`）、`setup_outlook.go` | `cli_test.go` | 已通过 (`-race`, 3.052s) |
| `Dockerfile` | 多阶段 `FROM --platform=$BUILDPLATFORM golang:1.24-alpine` → `FROM scratch`（含 CA 证书、`USER 1000:1000`） | — | 待构建验证 |
| `compose.yaml` | 暂指向 `:go-refactor`；移除 `tmpfs: [/tmp]`，新增 `GOMEMLIMIT=96MiB`、`mem_limit: 128m`、`stop_grace_period: 15s`、`json-file` 日志轮转 | — | 待灰度验证 |
| `.dockerignore` / `.gitignore` | 已排除 `src`、`bin`、`test`、`*_test.go` 及构建产物 `mailcom-sync` | — | 已完成 |
| `README.md` | 已更新为 Go `go-refactor` 中英双语文档 | — | 已完成 |
| `.github/workflows/docker-publish.yml` | **仍为旧 Node.js 工作流**（因原 MCP 授权缺 `workflow` scope，推送返回 403 被跳过） | — | **待手动替换** |
| `src/`、`bin/`、`test/`、`package.json`、`package-lock.json` | 旧 Node.js `v0.5.0` 文件，暂留作对照参考 | — | 待合入前清理 |

---

## 3. 待收尾工作（按优先级执行）

### ~~P0 — 编译、补齐 `go.sum` 并跑通全量测试~~（已于 `go1.24.3 linux/amd64` 验证通过，待提交）
已执行并通过：
```bash
go mod tidy
go vet ./...
go test -race -count=1 ./...
CGO_ENABLED=0 go build -trimpath -o mailcom-sync ./cmd/mailcom-sync
./mailcom-sync version   # 输出: mailcom-outlook-sync 0.5.0（未加 -s -w 时体积约 9.6M）
```
- **实测结果**：`go vet ./...` 零告警；全部 7 个带测试包在 `-race -count=1` 下全绿（`cli` 3.052s、`config` 1.033s、`graph` 1.185s、`mailcom` 1.169s、`netx` 1.080s、`state` 1.276s、`syncer` 1.098s）。
- **已修复问题（4 处）**：
  1. `internal/graph/oauth.go:213`：`body.ErrorDesc` → `body.ErrorDescription`（字段名拼写错误）。
  2. `internal/mailcom/mailcom_test.go:483`：`c.ListByFolder(...)` 补充缺失的 `ctx` 参数。
  3. `internal/syncer/engine_test.go:289`：`MaxSimpleAttachmentBytes + 1` 显式转为 `mailcom.FlexInt64(...)`。
  4. `internal/mailcom/id.go:12-16`：前缀正则扩展为 `^(?:\.\./|/)*.../`，修复 `"/Mail/"` 等无 ID 路径未返回 `*ValidationError` 的问题。
- **注意**：`go mod tidy` 生成了 `go.sum` 并在 `go.mod` 中补入 `golang.org/x/sys v0.28.0 // indirect`，请一并提交。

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

### P2 — 代码审阅意见与修复清单（供 Gemini 修改）
> 以下问题均已在 `go-refactor` 审阅中定位，不阻塞当前单测全绿；按建议逐项修改后请补跑 `go vet ./... && go test -race -count=1 ./...` 并勾选更新状态。

- [ ] **`FlexInt64` 缺少 `NaN`/`Inf` 校验**（`internal/mailcom/client.go:74-101`）
  - 现状：`"NaN"` / `"Inf"` 等字符串会经 `strconv.ParseFloat` 强转为 `int64`，而 `internal/state/store.go:81-83` 的 `flexInt64` 已拦截非有限浮点数。
  - 建议：在 `*v = FlexInt64(int64(f))` 前补上 `if math.IsNaN(f) || math.IsInf(f, 0)` 返回错误，与 `state.flexInt64` 行为对齐（并补一条单测）。
- [ ] **`CookieJar.Header` 路径前缀缺少 `/` 边界校验**（`internal/mailcom/auth.go:136`）
  - 现状：`strings.HasPrefix(path, c.path)` 会把 Cookie path `/foo` 误匹配到 `/foobar`。
  - 建议：改为 RFC 6265 路径匹配：`path == c.path || (strings.HasPrefix(path, c.path) && (strings.HasSuffix(c.path, "/") || path[len(c.path)] == '/'))`（可在 `auth_test.go` 补充边界用例）。
- [ ] **Outbox 发送成功后删草稿失败的日志/语义未区分**（`internal/syncer/engine.go:344-352, 400-414`）
  - 现状：`relayOutboxMessage` 先调 `e.mailcom.Send` 再调 `e.graph.DeleteMessage`；若发送成功但删除失败，上层会统一打 `outbox-send-failed` 并把**已发出**的邮件移回 `Drafts`（退回 `Drafts` 并加入 `failedOutboxIDs` 可避免重复发送，应保留该安全策略）。
  - 建议：区分 `Send` 失败与删草稿失败（如返回包装/哨兵错误或拆出独立日志事件 `outbox-sent-delete-failed`），方便排查避免误判为未发出。
- [ ] **`syncFromMailcom` 的 `attCount` 统计口径偏大**（`internal/syncer/engine.go:869-914`）
  - 现状：`attCount++` 位于两次 `> MaxSimpleAttachmentBytes`（3 MB）跳过判断之前，因此 `synced-new-mail` 日志里的 `attachments` 包含了未实际上传的超大附件。
  - 建议：将 `attCount++` 移至 `AddFileAttachment` 成功之后（如需保留可观测性，可另记 `attachmentsSkipped`）。
- [ ] **重复工具函数 `isAllZeroClientID`**（`internal/config/config.go:152-163` 与 `internal/cli/setup_outlook.go:65-76`）
  - 建议：将 `config.isAllZeroClientID` 导出为 `config.IsAllZeroClientID`，在 `internal/cli/setup_outlook.go` 中直接复用并删除重复实现。
- [ ] **`safePrefix` 按字节截断**（`internal/syncer/engine.go:960-965`）
  - 现状：`s[:n]` 直接切字节，虽当前 ID 多为 ASCII，但遇到多字节 UTF-8 时会截断出非法字符。
  - 建议：按 `[]rune(s)` 截断（与 `internal/mailcom/client.go` 的 `truncateRunes` 风格一致）。
- [ ] **（可选）CLI 吞掉 `.env` 读取错误**（`internal/cli/setup_mailcom.go:25, 93`、`internal/cli/setup_outlook.go:19`）
  - 现状：`_, _ = config.LoadOptionalEnvFile(dataDir)` 忽略了除 `ErrNotExist` 外的 I/O 或权限错误。
  - 建议：仅在文件不存在时静默跳过，其余错误直接返回或输出明确告警。
- [ ] **（备忘，暂不强制修改）已知边界行为**：
  - `CookieJar.Absorb`（`internal/mailcom/auth.go:160-239`）仅处理 `Max-Age<=0` 过期，未解析 `Expires=`，短期登录流程一般够用。
  - `syncFromMailcom`（`internal/syncer/engine.go:854-922`）若 `CreateReceivedMessage` 成功而 `AddFileAttachment` 失败，下一轮 `syncFromOutlook` 会通过 `mailcom_id` 扩展属性认领入库（避免重复建信），但不会补传失败的附件。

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
- `2026-12-30`（审查与单测）：在 `go1.24.3 linux/amd64` 下审阅 `go-refactor` 分支全部 Go 代码并依次执行 `go mod tidy`、`go vet ./...`、`go test -race -count=1 ./...` 及 `CGO_ENABLED=0 go build -trimpath` 验证。
  - 修复 3 处编译错误（`internal/graph/oauth.go` `ErrorDescription`、`internal/mailcom/mailcom_test.go` `ListByFolder(ctx, ...)`、`internal/syncer/engine_test.go` `mailcom.FlexInt64(...)`）及 1 处单测暴露的逻辑 bug（`internal/mailcom/id.go` 前导 `/` 前缀正则）。
  - 复测结果：`go vet ./...` 零告警；`cli` (3.052s)、`config` (1.033s)、`graph` (1.185s)、`mailcom` (1.169s)、`netx` (1.080s)、`state` (1.276s)、`syncer` (1.098s) 全部 `-race` 通过；静态二进制输出 `mailcom-outlook-sync 0.5.0`，未 strip 体积 `9.6M`。
  - 未删旧 Node.js 文件，未改动 `main` 分支；待提交本次改动（含 `go.mod`、`go.sum`），并继续推进 `.github/workflows/docker-publish.yml` 替换、`scratch` 镜像构建与 `./data` 灰度验证。
  - 代码审阅意见已整理为第 3 节「`P2 — 代码审阅意见与修复清单（供 Gemini 修改）`」，供 Gemini 后续逐项修复。
