# 从一代无损迁移至星穹算力台二代指南

星穹算力台二代内置只读无损迁移引擎（`migrate-v1`），可直接承接一代 `data/` 目录中的全部 `22` 张数据库表、管理员口令哈希、网关密钥哈希、`Fernet` 加密字段、独立保险箱文件（`data/vault/*.enc`）以及隔离账号钥匙串（`keyring.enc` / `keyring_pass.cfg`），并原子转加密为二代 `AES-256-GCM` 密文。

> **安全承诺**：迁移过程以只读方式打开一代数据库，**绝不改写一代目录内任何字节**；如一代主密钥不匹配或密文损坏，事务自动整笔回滚，确保二代库零污染。

## 第一步：只读演练校验（不写入目标库）

```bash
./colab-nexus migrate-v1 --from /path/to/colab-nexus/data --dry-run
```

确认输出中的 `"integrity_ok": true`、`"tables_migrated": 22` 以及预期的 `secrets_reencrypted` / `keyring_tokens_recovered` 数量无误。

## 第二步：执行正式原子无损迁移

```bash
./colab-nexus migrate-v1 --from /path/to/colab-nexus/data
```

若一代主密钥由环境变量提供，请在 Bash 中关闭命令跟踪，用隐藏输入和标准输入传递主密钥。先加上 `--dry-run` 核对，确认后删除该参数并再次执行。下列子 Shell 结束后自动释放临时变量。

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
