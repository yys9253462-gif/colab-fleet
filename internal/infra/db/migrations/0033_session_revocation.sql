-- +goose Up
-- 旧记录没有可靠吊销时刻，维持旧的创建时间兜底。新吊销按实际时间保留。
ALTER TABLE admin_sessions ADD COLUMN revoked_at TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE admin_sessions DROP COLUMN revoked_at;
