-- +goose Up
-- 批次删除会重校对账基准，展示用官方采样需单独保存。同秒有多条回执时等待下次同步。
ALTER TABLE accounts ADD COLUMN last_cu_official_snapshot TEXT;
UPDATE accounts
SET last_cu_official_snapshot = (
    SELECT MIN(a.metadata_json) FROM audit_logs AS a
    WHERE a.resource = accounts.id AND a.action = 'account.sync_live' AND a.status = 'ok'
      AND a.created_at = accounts.last_cu_observed_at
    HAVING COUNT(*) = 1
)
WHERE last_cu_observed_at IS NOT NULL;

-- +goose Down
ALTER TABLE accounts DROP COLUMN last_cu_official_snapshot;
