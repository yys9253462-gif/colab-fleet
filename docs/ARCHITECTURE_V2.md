# 星穹算力台二代（`colab-nexus-v2`）系统架构说明

## 运行方式

Go 程序通过 `go:embed` 内嵌 Vue 3 前端产物、141 款 YAML 配方（14 份模型清单与 5 份选型导购：`llm` 39、`uncensored` 36、`image` 25、`video` 11、`audio` 30）、60 份远端运行时脚本（含 `Strata v0.2.47` 六大家族 `q4_lite`、`Basalt v0.12.0` Blackwell G4 专属单包引擎与 Qwen4 Unsloth Dynamic v3.5 + MTP 适配）和数据库迁移。默认 `all` 角色在一个进程中提供面板、推理网关和后台任务，数据存入 SQLite。代理拨号由内嵌的 sing-box 处理。使用 Colab 云卡还需要官方 CLI。

需要独立扩展时，用 `COLAB_NEXUS_ROLE` 分别启动 `control`、`gateway` 和 `worker`。共享 PostgreSQL 存储和 Redis 消息及互斥锁的配置见[多实例部署说明](../deploy/README.md#从源码构建)。多个实例需要使用同一主密钥。

## 模块分层边界

- `internal/core`：配置、口令哈希（`PBKDF2-HMAC-SHA256`）、加密保险箱（二代 `AES-256-GCM` + 透明兼容一代 `Fernet`）。
- `internal/infra`：双模数据库（`db`）、双模事件与分布式锁总线（`bus`）、全原生谷歌协议与隧道（`colab`）、代码级内嵌全协议代理核与防内网探测（`proxycore`）。
- `internal/catalog` & `internal/runtimes`：内嵌声明式模型目录（14 份清单共 141 款配方 + 5 份导购）与 60 份远端脚本（涵盖 vLLM、llama.cpp Dynamic v3.5、Strata v0.2.47、Basalt v0.12.0、多模态推理服务、部署启动、显卡重置与音色训练）。
- `internal/domain`：十三个垂直业务域（`auth`、`accounts`、`cu`、`deployments`、`proxies`、`pool`、`racer`、`recipes`、`gateway`、`workbench`、`ledger`、`mcp`、`training`）。
- `internal/migratev1`：一代 `22` 张数据库表、`Fernet` 密文与隔离钥匙串只读无损迁移引擎。
- `web/`：`Vue 3.5` + `TypeScript` + `Vite 6` + `Vue Router 4`（按页懒加载）+ `Pinia` + `TanStack Vue Query` + 自动生成 `OpenAPI 3.1` 强类型客户端。

## 模块协作

- `internal/domain/cu` 统一批次到期判断、四位小数计算、先到期先扣与逆序回补。调用方持有账号锁并提供数据库事务。展示、预警和停机结算使用同一时刻，使用带时区的原始时间解析后比较。流水记账阈值和余额最小单位是两项独立规则。
- `internal/domain/deployments` 统一停服与专属密钥回收。显卡回收和部署替换在现有事务内提交目标编号，依据数据库当前状态和绑定回收。仍有活跃部署引用的密钥保留。
- 账号迁移先在事务外校验内容、加密并准备独占目录。事务内按邮箱加锁和查重，逐条写入后恢复存储关联。失败时回滚，写连接释放后清理未采用的目录。
- `internal/domain/gateway` 统一推理网关支持七种路由策略：`cache_aware`（默认最优，基于会话首轮/系统前缀做 Rendezvous 哈希亲和并在亲和卡在途并发高出最闲健康卡 `>= 2` 时自动溢出，无亲和键回退 `least_inflight`）、`least_inflight`（最少在途并发）、`round_robin`（轮询）、`lowest_latency`（最低延迟）、`lowest_cost`（最低成本）、`highest_balance`（最高余额）与 `failover`（主备故障切换）。迁移 `0045` 自动将空值及历史默认/旧版策略（`lowest_latency`、`health_first`、`least_loaded`、`priority`）升级为 `cache_aware`，同时保留管理员显式选择的其余策略。
- 部署列表通过 `web/src/shared/api/deploymentList.ts` 生成查询地址与缓存键。列表大小和筛选条件都参与缓存区分，状态变化按公共前缀通知所有视图。

## 本地持续演练

在源码根目录编译好内嵌面板后，用以下命令在本地临时目录验证。Windows 上将程序路径换为本机的可执行文件路径。

```bash
python -B -X utf8 scripts/soak-panel.py ./bin/colab-nexus --seconds 600
python -B -X utf8 scripts/soak-panel.py ./bin/colab-nexus --seconds 60 --all-pages --workers 12 --interval-ms 200
```

脚本仅接受本地程序，使用回环端口启动演练控制面，自动初始化临时账号和合成余额。默认模拟六种读取，`--all-pages` 增加配方、工作台、训练、网关、引导与体检的读取。每轮核查账号数和余额，按接口统计响应时间，并在结束时复查就绪和 SQLite 完整性。安装了 Python `psutil` 时，额外记录内存、线程与句柄数量。该演练不评估远端显卡、真实推理或外部网络吞吐。
