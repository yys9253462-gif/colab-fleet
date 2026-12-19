# 星穹算力台二代（colab-nexus-v2）多阶段极简静态单文件容器镜像
# 第一阶段：构建 Vue 3 组合式前端静态包
FROM docker.io/library/node:24-alpine@sha256:0b019592717d952c939500c73f855a8441f7b6d0b9ad4b4cdcaf086c7de477c4 AS web-builder
WORKDIR /src/web
RUN corepack enable && corepack prepare pnpm@11.25.0 --activate
COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml ./
RUN pnpm install --frozen-lockfile --ignore-scripts --prefer-offline
COPY web/ ./
RUN pnpm run build

# 第二阶段：以零外部依赖模式编译 Go 全原生单二进制（开启 QUIC 与 uTLS 全协议代理标签）
FROM docker.io/library/golang:1.26-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd AS go-builder
ARG VERSION=dev
ARG BUILD_TIME=
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY web/embed.go ./web/embed.go
COPY --from=web-builder /src/web/dist ./web/dist
RUN CGO_ENABLED=0 GOOS=linux go build -tags "with_quic,with_utls" -trimpath -ldflags="-s -w -X github.com/yys9253462-gif/colab-nexus-v2/internal/core.Version=${VERSION} -X github.com/yys9253462-gif/colab-nexus-v2/internal/core.BuildTime=${BUILD_TIME}" -o /out/colab-nexus ./cmd/colab-nexus

# 真实账号的授权和云端连接由应用调用官方 CLI 及 OpenSSH 完成。
FROM docker.io/library/python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016
COPY deploy/container-apt.sh /tmp/container-apt.sh
RUN sh /tmp/container-apt.sh && rm /tmp/container-apt.sh
RUN pip install --no-cache-dir --disable-pip-version-check 'google-colab-cli==0.8.1' keyrings.alt==5.0.2
RUN useradd --create-home --uid 10001 nexus
WORKDIR /app
COPY --from=go-builder /out/colab-nexus /usr/local/bin/colab-nexus
RUN install -d -o nexus -g nexus -m 0700 /app/data
USER nexus

ENV COLAB_NEXUS_HOST=0.0.0.0 \
    COLAB_NEXUS_PORT=8765 \
    COLAB_NEXUS_ROLE=all \
    COLAB_NEXUS_MODE=live \
    COLAB_NEXUS_DATA_DIR=/app/data

EXPOSE 8765
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD python -I -c "import json,os,urllib.request; port=os.getenv('COLAB_NEXUS_PORT', '8765'); opener=urllib.request.build_opener(urllib.request.ProxyHandler({})); r=opener.open(f'http://127.0.0.1:{port}/api/ready',timeout=3); raise SystemExit(json.load(r).get('ready') is not True)"

ENTRYPOINT ["/usr/local/bin/colab-nexus"]
CMD ["serve"]
