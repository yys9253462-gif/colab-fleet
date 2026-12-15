-- +goose Up
-- 官方实例数与燃速可能在清单不完整时取得，不能用来覆盖有效的余额对账快照。
-- 旧版成功同步记录仅作重新调度依据，不把历史消耗直接判作当前漏费。
ALTER TABLE accounts ADD COLUMN inventory_observation TEXT;
UPDATE accounts SET inventory_observation = (
    SELECT metadata_json FROM audit_logs
    WHERE resource = accounts.id AND action = 'account.sync_live' AND status = 'ok'
    ORDER BY created_at DESC, id DESC LIMIT 1
);

-- +goose Down
ALTER TABLE accounts DROP COLUMN inventory_observation;
