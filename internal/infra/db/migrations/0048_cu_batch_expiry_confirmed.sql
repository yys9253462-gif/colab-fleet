-- +goose Up
-- S68 决策 2 方案 A：为 cu_batches 增加到期日确认标记（0=官方自动同步盲写参考值不清零，1=管理员手工确认可到期清零与硬截断）。
ALTER TABLE cu_batches ADD COLUMN expiry_confirmed INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE cu_batches DROP COLUMN expiry_confirmed;
