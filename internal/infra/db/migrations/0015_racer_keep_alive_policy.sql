-- +goose Up
-- 老任务未记录保活策略，沿用旧版重试的默认值。周期 0 表示跟随系统设置。
ALTER TABLE racer_tasks ADD COLUMN auto_keep_alive INTEGER NOT NULL DEFAULT 1;
ALTER TABLE racer_tasks ADD COLUMN keep_alive_interval_seconds INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE racer_tasks DROP COLUMN keep_alive_interval_seconds;
ALTER TABLE racer_tasks DROP COLUMN auto_keep_alive;
