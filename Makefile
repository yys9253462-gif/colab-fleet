# 星穹算力台二代（colab-nexus-v2）全栈构建与校验指令集

BINARY_NAME := colab-nexus
BUILD_DIR := bin
BUILD_TAGS := with_quic,with_utls

.PHONY: help web-install web-gen-api web-check web-build build verify test test-race clean

help:
	@echo "可用指令："
	@echo "  make web-install   安装前端依赖（pnpm）"
	@echo "  make web-gen-api   由后端契约自动生成前端强类型定义"
	@echo "  make web-build     执行前端类型检查与生产构建"
	@echo "  make build         先构建前端再编出内嵌单二进制程序（默认开启 QUIC 与 uTLS 全协议代理核）"
	@echo "  make test          运行后端全量单元测试（含 QUIC 与 uTLS 标签）"
	@echo "  make verify        串行构建前端、核对接口契约并执行前后端测试"

web-install:
	cd web && pnpm install --frozen-lockfile --ignore-scripts --prefer-offline

web-gen-api:
	go run -tags "$(BUILD_TAGS)" ./cmd/colab-nexus openapi --out web/src/shared/api/openapi.json
	cd web && pnpm run gen:api

web-check:
	cd web && pnpm run typecheck

web-build:
	cd web && pnpm run build

build: web-build
	CGO_ENABLED=0 go build -tags "$(BUILD_TAGS)" -trimpath -ldflags="-s -w" -o $(BUILD_DIR)/$(BINARY_NAME) ./cmd/colab-nexus

verify:
	python -B -X utf8 scripts/verify-project.py

test: web-build
	go test -tags "$(BUILD_TAGS)" -count=1 ./...

test-race: web-build
	go test -tags "$(BUILD_TAGS)" -race ./internal/... ./cmd/...

clean:
	rm -rf $(BUILD_DIR) web/dist
