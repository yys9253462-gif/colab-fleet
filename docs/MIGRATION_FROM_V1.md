# 从一代无损迁移至星穹算力台二代指南

星穹算力台二代内置只读无损迁移引擎（`migrate-v1`），可直接承接一代 `data/` 目录中的全部 `22` 张数据库表、管理员口令哈希、网关密钥哈希、`Fernet` 加密字段、独立保险箱文件（`data/vault/*.enc`）以及隔离账号钥匙串（`keyring.enc` / `keyring_pass.cfg`），并原子转加密为二代 `AES-256-GCM` 密文。

> **安全承诺**：迁移过程以只读方式打开一代数据库，**绝不改写一代目录内任何字节**；如一代主密钥不匹配或密文损坏，事务自动整笔回滚，确保二代库零污染。

> **历史 CU 批次到期日**：旧版未区分人工核实与自动推算的到期日，迁移后默认保留“到期日待确认”，不根据参考日期自动清零。若已独立核实真实到期时间，可在账号批次弹窗选择“核实到期日”并明确确认；若日期已过，将立即清零余额。不确定时请保持原状。

## 第一步：只读演练校验（不写入目标库）

```bash
./colab-nexus migrate-v1 --from /path/to/colab-nexus/data --dry-run
```

确认输出中的 `"integrity_ok": true`、`"tables_migrated": 22` 以及预期的 `secrets_reencrypted` / `keyring_tokens_recovered` 数量无误。

> **费用保护验收与数据迁移不同。** 一代 `guard_policies` 中每会话／每日费用或 CU 限额字段可以迁移保存，但仅凭数据完整性并不能证明二代已执行对应自动限额或自动停机。切换真实账号前，请先在演练模式逐项核对限额配置与执行结果，确认提供商侧的消费限制、告警和手动停机方案可用。无法验证时不要将迁移通过视为自动费用保护已生效，也不要开启真实云卡测试。

## 第二步：执行正式原子无损迁移

正式迁移默认写入当前二代配置指定的目标数据目录、数据库与保险箱，支持通过以下环境变量（或同目录 `.env`）指定目标位置与二代主密钥；执行 `--dry-run` 时不会初始化目标目录、数据库或主密钥：

- `COLAB_NEXUS_DATA_DIR`：目标二代数据目录（默认 `./data`）
- `COLAB_NEXUS_DB_PATH`：目标 SQLite 数据库路径（留空默认 `COLAB_NEXUS_DATA_DIR/nexus_v2.db`）
- `COLAB_NEXUS_DATABASE_URL`：目标 PostgreSQL 连接串（留空则写入本地 SQLite）
- `COLAB_NEXUS_MASTER_KEY`：目标二代保险箱主密钥（留空时首次迁移自动生成至 `vault/master.key`）

```bash
./colab-nexus migrate-v1 --from /path/to/colab-nexus/data
```

若一代主密钥由环境变量提供，请在 Bash 中关闭命令跟踪，用隐藏输入和标准输入（`--v1-master-key-stdin`）传递主密钥，避免明文主密钥进入命令行参数与进程表。先加上 `--dry-run` 核对，确认后删除该参数并再次执行。下列子 Shell 结束后自动释放临时变量。

```bash
(
  set +x
  read -r -s -p '请输入一代主密钥：' migration_key || exit 1
  printf '\n' >&2
  printf '%s\n' "$migration_key" | ./colab-nexus migrate-v1 --from /path/to/colab-nexus/data --v1-master-key-stdin --dry-run
)
```

## 第三步：直接启动二代服务

```bash
./colab-nexus serve --host 127.0.0.1 --port 8765
```

使用原有一代管理员口令直接登录即可，历史账号、代理订阅、算力账单与已有客户端网关密钥（`sk-nexus-...`）均可无缝继续使用。
