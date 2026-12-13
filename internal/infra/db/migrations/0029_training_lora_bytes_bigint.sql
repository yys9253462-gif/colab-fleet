-- +goose Up
-- 将 training_jobs.lora_bytes 从 32 位整型升级为 64 位整型（BIGINT），
-- 确保 PostgreSQL 下 3.4~8 GiB 的完整音色与模型权重归档绝不发生整型溢出；
-- 同步补充多控制面训练归属实例标识与心跳时间字段，防止多副本重启误杀它机进行中的准备与归档任务。
-- 以下语句均采用 SQLite 与 PostgreSQL 共同支持的标准结构变更语法，双库幂等兼容。
ALTER TABLE training_jobs ADD COLUMN lora_bytes_bigint BIGINT NOT NULL DEFAULT 0;
UPDATE training_jobs SET lora_bytes_bigint = lora_bytes;
ALTER TABLE training_jobs DROP COLUMN lora_bytes;
ALTER TABLE training_jobs RENAME COLUMN lora_bytes_bigint TO lora_bytes;
ALTER TABLE training_jobs ADD COLUMN owner_id TEXT NOT NULL DEFAULT '';
ALTER TABLE training_jobs ADD COLUMN owner_heartbeat_at TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE training_jobs DROP COLUMN owner_heartbeat_at;
ALTER TABLE training_jobs DROP COLUMN owner_id;
ALTER TABLE training_jobs ADD COLUMN lora_bytes_int INTEGER NOT NULL DEFAULT 0;
UPDATE training_jobs SET lora_bytes_int = CASE
    WHEN lora_bytes > 2147483647 THEN 2147483647
    WHEN lora_bytes < -2147483648 THEN -2147483648
    ELSE lora_bytes
END;
ALTER TABLE training_jobs DROP COLUMN lora_bytes;
ALTER TABLE training_jobs RENAME COLUMN lora_bytes_int TO lora_bytes;
