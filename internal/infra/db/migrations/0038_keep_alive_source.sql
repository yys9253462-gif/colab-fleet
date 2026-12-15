-- +goose Up
-- 手动保活属于用户选择，不能在合并节点或清理历史审计后被任务默认值覆盖。
-- 空值表示未手动设置，0/1 分别表示用户明确关闭或开启。
ALTER TABLE pool_nodes ADD COLUMN keep_alive_manual INTEGER;
UPDATE pool_nodes SET keep_alive_manual=keep_alive_enabled WHERE id IN (
    SELECT resource FROM audit_logs WHERE action='pool.keep_alive_updated' AND status='ok'
);
CREATE INDEX idx_audit_action_time ON audit_logs(action, created_at DESC);

-- +goose Down
DROP INDEX idx_audit_action_time;
ALTER TABLE pool_nodes DROP COLUMN keep_alive_manual;
