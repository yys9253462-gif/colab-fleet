# 星穹算力台二代（colab-nexus-v2）多阶段极简静态单文件容器镜像
# 第一阶段：构建 Vue 3 组合式前端静态包
FROM node:24-alpine AS web-builder
WORKDIR /src/web
RUN corepack enable && corepack prepare pnpm@11.25.0 --activate
COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml ./
RUN pnpm install --frozen-lockfile
COPY web/ ./
RUN pnpm run build

# 第二阶段：以零外部依赖模式编译 Go 全原生单二进制（开启 QUIC 与 uTLS 全协议代理标签）
FROM golang:1.26-alpine AS go-builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY web/embed.go ./web/embed.go
COPY --from=web-builder /src/web/dist ./web/dist
RUN CGO_ENABLED=0 GOOS=linux go build -tags "with_quic,with_utls" -trimpath -ldflags="-s -w" -o /out/colab-nexus ./cmd/colab-nexus

# 第三阶段：极简运行时镜像（仅含单一二进制与根证书，体积约 30~50 MB）
FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata && adduser -D -u 10001 nexus
WORKDIR /app
COPY --from=go-builder /out/colab-nexus /usr/local/bin/colab-nexus
RUN mkdir -p /app/data && chown -R nexus:nexus /app
USER nexus

ENV COLAB_NEXUS_HOST=0.0.0.0 \
    COLAB_NEXUS_PORT=8765 \
    COLAB_NEXUS_ROLE=all \
    COLAB_NEXUS_DATA_DIR=/app/data

EXPOSE 8765
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD sh -c 'wget -qO- "http://127.0.0.1:${COLAB_NEXUS_PORT:-8765}/api/health" >/dev/null || exit 1'

ENTRYPOINT ["/usr/local/bin/colab-nexus"]
CMD ["serve"]
