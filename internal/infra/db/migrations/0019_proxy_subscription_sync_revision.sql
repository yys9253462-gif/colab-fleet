-- +goose Up
-- 同一订阅同时刷新时，仅允许最近一次请求发布结果。
ALTER TABLE proxy_subscriptions ADD COLUMN sync_revision BIGINT NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE proxy_subscriptions DROP COLUMN sync_revision;
