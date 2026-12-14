-- +goose Up
-- 为 pool_nodes 新增不可变停机时间列，避免 72 小时护账与延迟出账归属复用易变列 updated_at；
-- 同步为共享流票据与共享登录防爆破表补充精准索引，消除全表扫描与高并发锁争用。
-- 以下语句均采用 SQLite 与 PostgreSQL 共同支持的标准结构变更语法，经 Goose 版本追踪保证双库幂等兼容。
ALTER TABLE pool_nodes ADD COLUMN stopped_at TEXT NOT NULL DEFAULT '';
UPDATE pool_nodes SET stopped_at = COALESCE(updated_at, '') WHERE status = 'stopped' AND stopped_at = '';
CREATE INDEX IF NOT EXISTS idx_control_stream_tickets_session_hash ON control_stream_tickets (session_hash);
CREATE INDEX IF NOT EXISTS idx_control_login_limits_attempts_expires ON control_login_limits (attempts, expires_ms);

-- +goose Down
DROP INDEX IF EXISTS idx_control_login_limits_attempts_expires;
DROP INDEX IF EXISTS idx_control_stream_tickets_session_hash;
ALTER TABLE pool_nodes DROP COLUMN stopped_at;
