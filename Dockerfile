# syntax=docker/dockerfile:1

ARG GO_VERSION=1.24
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS builder

RUN apk add --no-cache ca-certificates

WORKDIR /src

# 先拷贝依赖声明以充分利用构建缓存；若尚未提交 go.sum 则在构建阶段自动补齐校验
COPY go.mod go.sum* ./
RUN if [ -f go.sum ]; then go mod download; fi

COPY cmd ./cmd
COPY internal ./internal

ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG APP_VERSION=dev

# CGO_ENABLED=0 全静态链接；-trimpath 与 -s -w 去除路径与符号表进一步压缩体积
RUN if [ ! -f go.sum ]; then go mod tidy; fi && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath \
    -ldflags="-s -w -X mailcom-outlook-sync/internal/config.Version=${APP_VERSION}" \
    -o /out/mailcom-sync ./cmd/mailcom-sync

# 运行阶段：完全空的 scratch，不含 shell / libc / 包管理器
FROM scratch

# 必须拷贝根证书，否则请求 mail.com / graph.microsoft.com 会报 x509 校验失败
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /out/mailcom-sync /mailcom-sync

# 沿用原镜像 UID/GID 1000:1000，无需 /etc/passwd，直接无缝挂载现有 ./data
USER 1000:1000

ENTRYPOINT ["/mailcom-sync"]
CMD ["run"]
