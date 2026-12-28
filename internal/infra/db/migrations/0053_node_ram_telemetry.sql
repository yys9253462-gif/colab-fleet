-- +goose Up
-- 节点主机系统内存（RAM）遥测字段（SQLite 与 PostgreSQL 双库兼容）：
-- ram_total_gb 与 ram_avail_gb 记录受 cgroup 钳位后的可用系统内存容量（GiB），
-- ram_observed 区分是否已完成远端探针实测（FALSE 表示尚未实测或仅云卡规格估算）。
ALTER TABLE pool_nodes ADD COLUMN ram_total_gb DOUBLE PRECISION NOT NULL DEFAULT 0.0;
ALTER TABLE pool_nodes ADD COLUMN ram_avail_gb DOUBLE PRECISION NOT NULL DEFAULT 0.0;
ALTER TABLE pool_nodes ADD COLUMN ram_observed BOOLEAN NOT NULL DEFAULT FALSE;

-- +goose Down
ALTER TABLE pool_nodes DROP COLUMN ram_observed;
ALTER TABLE pool_nodes DROP COLUMN ram_avail_gb;
ALTER TABLE pool_nodes DROP COLUMN ram_total_gb;
