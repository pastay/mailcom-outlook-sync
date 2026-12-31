# HANDOFF — `go-refactor` 分支项目进度与接手清单

> 本文档作为 `pastay/mailcom-outlook-sync` **`go-refactor`** 分支的单一交接事实源（Single Source of Truth），供桌面端 Agent / 本地开发环境（如 Antigravity Remote SSH 或 CLI）直接接手收尾。每完成一个里程碑后请**直接覆写更新**本文档状态。

- **仓库**：`pastay/mailcom-outlook-sync`
- **目标分支**：`go-refactor`（基于 `main@1214f84` 创建，不影响线上 `main` 与 `:latest` 镜像）
- **当前技术栈**：Go `1.24`（`CGO_ENABLED=0` 单一静态二进制 + `FROM scratch` 多阶段镜像），仅依赖 3 个 `golang.org/x/*` 扩展包
- **更新日期**：`2026-12-30`（UTC `2026-12-31`）
- **当前阶段**：**已完成二次审阅、`go mod tidy`（已提交 `go.mod` / `go.sum`）、`go vet ./...`、`go test -race -count=1 ./...`（全绿）及 `CGO_ENABLED=0 -ldflags="-s -w"` 静态构建验证（`6.5M`）；待更新 `.github/workflows/docker-publish.yml`、`scratch` 镜像构建与 `./data` 灰度验证**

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
| `db757c3` / `69ee4da` | 更新 `README.md` 为 Go 版中英双语文档，并新增/完善根级 `HANDOFF.md` |
| `880e56d` | Antigravity 更新 `HANDOFF.md`，记录本地 `go vet` / `-race` 跑测结果与 P2 审阅意见（当时未将代码修复与 `go.mod`/`go.sum` 推到远端） |
| `d96e415` | 补推 4 处编译/逻辑修复中的 `oauth.go`、`id.go`、`mailcom_test.go`，并修复 `FlexInt64` 非有限浮点校验与 `CookieJar` RFC 6265 路径边界匹配（含单测） |
| `7974406` | 补推 `engine_test.go` 类型转换修复，完成其余 P2 审阅项（`outbox-sent-delete-failed` 日志区分、`attachments`/`attachmentsSkipped` 统计口径、`config.IsAllZeroClientID` 复用、`safePrefix` 按 rune 截断、CLI `.env` 读取错误返回、建信后立即落盘防附件失败导致重复建信），并更新 `HANDOFF.md` |
| *(本提交)* | 提交 `go.mod` / `go.sum`，并更新 `HANDOFF.md` 记录二次审阅及全量复测结果 |

### 文件与模块清单
| 路径 | 职责说明 | 对应单元测试 | 状态 |
| :--- | :--- | :--- | :---: |
| `go.mod` / `go.sum` | `module mailcom-outlook-sync`，`go 1.24`，声明 `x/net v0.33.0`、`x/sync v0.10.0`、`x/term v0.27.0`（`go mod tidy` 补入 `x/sys v0.28.0 // indirect`） | — | 已提交 |
| `cmd/mailcom-sync/main.go` | 单一二进制入口、子命令分发、`umask(0o077)`、`SIGINT`/`SIGTERM` 处理（`setup mailcom` 前调用 `stop()` 恢复 `Ctrl+C`） | — | 静态构建通过 (`6.5M`) |
| `internal/config/` | `config.go`（含导出 `IsAllZeroClientID`）、`envfile.go`、`jsonio.go`、`logger.go` | `config_test.go` | 已通过 (`-race`, 1.031s) |
| `internal/netx/` | `ipv4_cache.go`（纯 Go `ip4` 查询、5m TTL、`singleflight`、失败自愈重查、`ForceAttemptHTTP2`、拦截 IPv6 字面量） | `ipv4_cache_test.go` | 已通过 (`-race`, 1.081s) |
| `internal/state/` | `store.go`（兼容 `v0.5.0` `state.json`、`lastPollByKind`、`Override` 置 `0`、`5000` 条已关闭裁剪、`flexInt64`） | `store_test.go` | 已通过 (`-race`, 1.264s) |
| `internal/mailcom/` | `constants.go`、`id.go`、`sse.go`、`session.go`、`client.go`（`FlexInt64` 拒 `NaN`/`Inf`）、`auth.go`（RFC 6265 `cookiePathMatch`） | `mailcom_test.go`、`auth_test.go` | 已通过 (`-race`, 1.165s) |
| `internal/graph/` | `address.go`、`oauth.go`（`ErrorDescription` 已提交修复）、`client.go` | `graph_test.go` | 已通过 (`-race`, 1.175s) |
| `internal/syncer/` | `engine.go`（`outbox-sent-delete-failed`、`attachmentsSkipped`、`safePrefix` rune 截断、建信后立即 `store.Set`）、`runner.go` | `engine_test.go` | 已通过 (`-race`, 1.118s) |
| `internal/cli/` | `setup_mailcom.go`（返回 `.env` 读取错误）、`setup_outlook.go`（复用 `config.IsAllZeroClientID` 并返回 `.env` 错误） | `cli_test.go` | 已通过 (`-race`, 3.057s) |
| `Dockerfile` | 多阶段 `FROM --platform=$BUILDPLATFORM golang:1.24-alpine` → `FROM scratch`（含 CA 证书、`USER 1000:1000`） | — | 待构建验证 |
| `compose.yaml` | 暂指向 `:go-refactor`；移除 `tmpfs: [/tmp]`，新增 `GOMEMLIMIT=96MiB`、`mem_limit: 128m`、`stop_grace_period: 15s`、`json-file` 日志轮转 | — | 待灰度验证 |
| `.dockerignore` / `.gitignore` | 已排除 `src`、`bin`、`test`、`*_test.go` 及构建产物 `mailcom-sync` | — | 已完成 |
| `README.md` | 已更新为 Go `go-refactor` 中英双语文档 | — | 已完成 |
| `.github/workflows/docker-publish.yml` | **仍为旧 Node.js 工作流**（因原 MCP 授权缺 `workflow` scope，推送返回 403 被跳过） | — | **待手动替换** |
| `src/`、`bin/`、`test/`、`package.json`、`package-lock.json` | 旧 Node.js `v0.5.0` 文件，暂留作对照参考 | — | 待合入前清理 |

---

## 3. 待收尾工作（按优先级执行）

### ~~P0 — 拉取最新修复、复跑测试并提交 `go.mod` / `go.sum`~~（已完成）
- 已快进拉取 `origin/go-refactor` 至 `7974406`（丢弃本地重复的 4 个文件改动，保留并提交 `go.mod` 与 `go.sum`）。
- 实测（`go1.24.3 linux/amd64`）：
  - `go vet ./...`：零告警通过。
  - `go test -race -count=1 ./...`：全部 7 个带测试包通过（`cli` 3.057s、`config` 1.031s、`graph` 1.175s、`mailcom` 1.165s、`netx` 1.081s、`state` 1.264s、`syncer` 1.118s）。
  - `CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o mailcom-sync ./cmd/mailcom-sync`：输出 `mailcom-outlook-sync 0.5.0`，体积 `6.5M`。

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

### P2 — 代码审阅意见与修复清单（已核实并复测通过）
- [x] **`FlexInt64` 缺少 `NaN`/`Inf` 校验**（`internal/mailcom/client.go`）：已补充 `math.IsNaN(f) || math.IsInf(f, 0)` 检查并新增 `TestFlexInt64ParsingAndNonFiniteRejection`（`d96e415`）。
- [x] **`CookieJar.Header` 路径前缀缺少 `/` 边界校验**（`internal/mailcom/auth.go`）：已抽出 RFC 6265 `cookiePathMatch`，并在 `auth_test.go` 增加精确路径、子路径与 `/loginapp/subpage` 负例（`d96e415`）。
- [x] **Outbox 发送成功后删草稿失败的日志/语义未区分**（`internal/syncer/engine.go`）：已通过 `outboxSentDeleteError` 拆分 `outbox-sent-delete-failed` 与 `outbox-send-failed`，保留退回 `Drafts` 与加入 `failedOutboxIDs` 的防重发策略，并新增 `TestOutboxSentButDeleteFailedLogsDistinctEventAndBounces`。
- [x] **`syncFromMailcom` 的 `attCount` 统计口径偏大**（`internal/syncer/engine.go`）：已将 `attCount++` 移至 `AddFileAttachment` 成功后，并新增 `attSkipped`（日志字段 `attachmentsSkipped`），在 `TestSyncNewMailcomMessagePreservesAliasAndFiltersAttachments` 中解析校验 JSON 日志。
- [x] **重复工具函数 `isAllZeroClientID`**（`internal/config/config.go`、`internal/cli/setup_outlook.go`）：已导出 `config.IsAllZeroClientID` 并在 `setup_outlook.go` 中直接复用。
- [x] **`safePrefix` 按字节截断**（`internal/syncer/engine.go`）：已改为按 `[]rune(s)` 截断（含 `n <= 0` 保护），并新增 `TestSafePrefixUTF8`。
- [x] **CLI 吞掉 `.env` 读取错误**（`internal/cli/setup_mailcom.go`、`internal/cli/setup_outlook.go`）：`SetupMailcomBrowser`、`SetupMailcomCLI`、`SetupOutlook` 现均返回非 `ErrNotExist` 的 `.env` 读取错误。
- [x] **备忘核实并顺带修复**：`syncFromMailcom` 此前在 `CreateReceivedMessage` 成功、后续 `AddFileAttachment` 失败时未立即写入 `state.json`，而 `syncFromOutlook` 第 7 步对无状态变化的新建消息也不会入库，导致下轮存在**重复建信**风险；现已改为建信成功后立即 `e.store.Set` 并置 `dirty = true`（`RunCycle` 报错前会落盘），并新增 `TestSyncFromMailcomPersistsBeforeAttachmentFailure`。
- [ ] **（备忘，暂不强制修改）**：`CookieJar.Absorb`（`internal/mailcom/auth.go`）仅处理 `Max-Age<=0` 过期，未解析 `Expires=`，短期登录流程一般够用。

---

## 4. 关键实现细节备忘（供排查参考）

- **`mail.com` 会话探测**：未沿用原 SDK 的 `HEAD mobsi.mail.com/rest/MobSI/UserData`，改为只读 `GET .../folders?absoluteURI=false`。
- **`mail.com` OAuth 错误分级**：`postAndroidOAuthToken` 仅将 HTTP `400`/`401`/`403` 归类为 `*AuthError`（触发清除本地会话）；`429`、`5xx` 与网络错误保留磁盘 `refreshToken`。
- **ID 解码与编码**：`mail.com` ID 规范化使用 `url.PathUnescape`（避免 `+` 被转为空格）；Microsoft Graph OData `$filter` / `$expand` / 含特殊字符 Message ID 使用等价 ECMA-262 的 `encodeURIComponent`（空格编为 `%20`）。
- **并发防抖与防级联取消**：`internal/graph/client.go` 的 `doRefresh` 与 `internal/netx/ipv4_cache.go` 的 `singleflight.DoChan` 均使用独立超时 / `context.WithoutCancel`，防止单个请求取消打断同航班的其他等待者；Graph 刷新后先更新内存态再原子写盘，避免磁盘异常丢失轮换后的 `refreshToken`。
- **附件大小限制**：发送（Outbox）校验总上限 `25 MB`；接收同步至 Outlook 简单上传上限 `3 MB`（`MailAttachment.ByteSize()` 优先读 `estimatedSize`，兜底 `size` / `attachmentSize`）。
- **JSON 数字兼容**：`state.json` 与 `mailcom` 响应结构体均通过 `flexInt64` / `FlexInt64` 兼容数字与数字字符串，且均拒绝 `NaN`/`Inf`。

---

## 5. 接手记录（更新处）

- `2026-12-30`：完成 Go 源码、单测、`Dockerfile`、`compose.yaml`、`README.md` 与 `HANDOFF.md` 推送至 `go-refactor`；等待桌面端执行 `go mod tidy`、跑测、替换 CI 工作流与灰度验证。
- `2026-12-30`（审查与单测）：在 `go1.24.3 linux/amd64` 下审阅 `go-refactor` 分支全部 Go 代码并依次执行 `go mod tidy`、`go vet ./...`、`go test -race -count=1 ./...` 及 `CGO_ENABLED=0 go build -trimpath` 验证。
  - 本地修复 3 处编译错误与 1 处正则逻辑 bug，复测全绿；`HANDOFF.md` 推送至 `880e56d`，并附上 P2 审阅清单。
- `2026-12-31 UTC`（核实并修复提交）：逐条核对远端源码确认 `880e56d` 未包含本地的 4 处修复及 `go.mod`/`go.sum`，且 P2 清单全部属实（另发现备忘中附件上传失败可能触发重复建信）。已将 4 处编译/逻辑修复、7 项 P2 修复、防重复建信修复与对应单测推送至 `go-refactor`（`d96e415`、`7974406`）。
- `2026-12-31 UTC`（二次审阅并提交 `go.mod`/`go.sum`）：快进拉取 `7974406` 后逐项复审全部修复（含建信成功后立即 `store.Set` 防重复建信修复），确认无回归。复测 `go vet ./...` 零告警、`go test -race -count=1 ./...` 全绿（`cli` 3.057s、`config` 1.031s、`graph` 1.175s、`mailcom` 1.165s、`netx` 1.081s、`state` 1.264s、`syncer` 1.118s）、`CGO_ENABLED=0 go build -trimpath -ldflags="-s -w"` 输出 `mailcom-outlook-sync 0.5.0`（`6.5M`）。已一并提交并推送 `go.mod`、`go.sum` 与本文件；下一步可推进 `.github/workflows/docker-publish.yml` 更新、`scratch` 镜像构建与 `./data` 灰度验证。
