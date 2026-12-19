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
-- 防静默截断守卫：存在超过 32 位有符号整型范围（>2 GiB）的权重归档时显式报错中止并回滚事务，绝不静默钳位损坏归档校验。
CREATE TABLE _m0029_down_int32_guard (
    lora_bytes_check INTEGER NOT NULL CHECK (lora_bytes_check BETWEEN -2147483648 AND 2147483647)
);
INSERT INTO _m0029_down_int32_guard (lora_bytes_check) SELECT lora_bytes FROM training_jobs;
DROP TABLE _m0029_down_int32_guard;
ALTER TABLE training_jobs DROP COLUMN owner_heartbeat_at;
ALTER TABLE training_jobs DROP COLUMN owner_id;
ALTER TABLE training_jobs ADD COLUMN lora_bytes_int INTEGER NOT NULL DEFAULT 0;
UPDATE training_jobs SET lora_bytes_int = lora_bytes;
ALTER TABLE training_jobs DROP COLUMN lora_bytes;
ALTER TABLE training_jobs RENAME COLUMN lora_bytes_int TO lora_bytes;
