-- +goose Up
-- 套餐到账复核按单账号、模式和时间窗口定位实扣，避免扫描全池同一时段的流水。
CREATE INDEX idx_ledger_account_mode_created ON ledger_records (account_id, mode, created_at);

-- 避免已存在的 mode、created_at 统计使计划继续扫描全池。只刷新账本表的统计。
ANALYZE ledger_records;

-- +goose Down
DROP INDEX idx_ledger_account_mode_created;
