-- +goose Up
-- 开卡时间只有在云端会话提供可靠证据时才填写；历史登记时间继续作为原结算基准。
ALTER TABLE pool_nodes ADD COLUMN runtime_started_at TEXT;

-- +goose Down
ALTER TABLE pool_nodes DROP COLUMN runtime_started_at;
