-- +goose Up
-- 签发顺序、最近成功采样与最近诊断分别推进，避免并发成功丢计数或瞬时错误覆盖新采样。
ALTER TABLE pool_nodes ADD COLUMN heartbeat_revision BIGINT NOT NULL DEFAULT 0;
ALTER TABLE pool_nodes ADD COLUMN heartbeat_sample_revision BIGINT NOT NULL DEFAULT 0;
ALTER TABLE pool_nodes ADD COLUMN heartbeat_result_revision BIGINT NOT NULL DEFAULT 0;
ALTER TABLE pool_nodes ADD COLUMN heartbeat_failed_at TEXT;
ALTER TABLE pool_nodes ADD COLUMN gpu_temperature_c DOUBLE PRECISION;

-- +goose Down
ALTER TABLE pool_nodes DROP COLUMN gpu_temperature_c;
ALTER TABLE pool_nodes DROP COLUMN heartbeat_failed_at;
ALTER TABLE pool_nodes DROP COLUMN heartbeat_result_revision;
ALTER TABLE pool_nodes DROP COLUMN heartbeat_sample_revision;
ALTER TABLE pool_nodes DROP COLUMN heartbeat_revision;
