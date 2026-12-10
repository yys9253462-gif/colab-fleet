# 星穹算力台二代（`colab-nexus-v2`）系统架构说明

## 总体设计理念

星穹算力台二代采用 **「全原生单文件内嵌 + 领域垂直模块化 + 一码双模水平伸缩」** 架构：

1. **零外部依赖单机默认模式**：`Go` 静态单二进制在编译期通过 `//go:embed` 内嵌全部 `Vue 3` 前端产物、`54` 款声明式 `YAML` 模型清单、独立远端推理运行包与版本化数据库迁移脚本；数据落单文件 `SQLite WAL`，代理拨号直接走代码级内嵌 `sing-box`（零子进程），谷歌交互全原生走官方开放协议（零旧运行时依赖）。
2. **高并发双面分离扩展模式**：通过 `COLAB_NEXUS_ROLE`（`all` / `control` / `gateway` / `worker`）将控制面、多副本零拷贝推理网关与后台任务机分离；配置 `COLAB_NEXUS_DATABASE_URL`（`PostgreSQL`）与 `COLAB_NEXUS_REDIS_URL`（`Redis` 发布订阅与安全互斥锁）即可无缝切入集群模式，业务源码零修改。

## 模块分层边界

- `internal/core`：配置、口令哈希（`PBKDF2-HMAC-SHA256`）、加密保险箱（二代 `AES-256-GCM` + 透明兼容一代 `Fernet`）。
- `internal/infra`：双模数据库（`db`）、双模事件与分布式锁总线（`bus`）、全原生谷歌协议与隧道（`colab`）、代码级内嵌全协议代理核与防内网探测（`proxycore`）。
- `internal/catalog` & `internal/runtimes`：内嵌声明式模型目录与远端脚本（推理服务、部署启动、显卡重置、音色训练）。
- `internal/domain`：十一个垂直业务域（`auth`、`accounts`、`proxies`、`pool`、`racer`、`recipes`、`gateway`、`workbench`、`ledger`、`mcp`、`training`），严守单文件上限红线与领域隔离。
- `internal/migratev1`：一代 `22` 张数据库表、`Fernet` 密文与隔离钥匙串只读无损迁移引擎。
- `web/`：`Vue 3.5` + `TypeScript` + `Vite 6` + `Vue Router 4`（按页懒加载）+ `Pinia` + `TanStack Vue Query` + 自动生成 `OpenAPI 3.1` 强类型客户端。
