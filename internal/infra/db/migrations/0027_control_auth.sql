-- +goose Up
-- 多控制面共享的短期状态。只记录摘要及脱敏来源，过期后清理。
CREATE TABLE IF NOT EXISTS control_stream_tickets (
    ticket_hash TEXT PRIMARY KEY,
    session_hash TEXT NOT NULL,
    purpose TEXT NOT NULL,
    expires_ms BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS control_stream_tickets_expiry ON control_stream_tickets (expires_ms);
CREATE TABLE IF NOT EXISTS control_login_limits (
    source_hash TEXT PRIMARY KEY,
    masked TEXT NOT NULL,
    attempts INTEGER NOT NULL,
    expires_ms BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS control_login_limits_expiry ON control_login_limits (expires_ms);

-- +goose Down
DROP TABLE IF EXISTS control_stream_tickets;
DROP TABLE IF EXISTS control_login_limits;
