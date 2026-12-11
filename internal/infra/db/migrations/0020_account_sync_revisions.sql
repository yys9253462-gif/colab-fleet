-- +goose Up
-- 同步请求按账号取号；仅成功取得并提交的上游快照推进第二个序号。
ALTER TABLE accounts ADD COLUMN sync_revision BIGINT NOT NULL DEFAULT 0;
ALTER TABLE accounts ADD COLUMN sync_applied_revision BIGINT NOT NULL DEFAULT 0;
ALTER TABLE accounts ADD COLUMN sync_balance_unavailable BOOLEAN NOT NULL DEFAULT FALSE;

-- +goose Down
ALTER TABLE accounts DROP COLUMN sync_balance_unavailable;
ALTER TABLE accounts DROP COLUMN sync_applied_revision;
ALTER TABLE accounts DROP COLUMN sync_revision;
