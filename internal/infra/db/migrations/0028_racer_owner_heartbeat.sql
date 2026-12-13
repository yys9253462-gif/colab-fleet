-- +goose Up
-- 旧版本创建的任务没有所有者心跳，保留 NULL 以免滚动升级时误回收。
ALTER TABLE racer_tasks ADD COLUMN owner_heartbeat_at TEXT;
CREATE INDEX IF NOT EXISTS idx_racer_owner_heartbeat ON racer_tasks (owner_heartbeat_at)
    WHERE status IN ('pending', 'running', 'queued');

-- +goose Down
DROP INDEX IF EXISTS idx_racer_owner_heartbeat;
ALTER TABLE racer_tasks DROP COLUMN owner_heartbeat_at;
