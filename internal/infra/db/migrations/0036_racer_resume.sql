-- +goose Up
-- owner_id 标识控制面本次启动，悬挂期由非零租约标识，接管前必须核对所有在途申请。
ALTER TABLE racer_tasks ADD COLUMN owner_id TEXT NOT NULL DEFAULT '';
ALTER TABLE racer_tasks ADD COLUMN suspend_requested BIGINT NOT NULL DEFAULT 0;
ALTER TABLE racer_tasks ADD COLUMN review_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE racer_tasks ADD COLUMN auto_lock_holder TEXT NOT NULL DEFAULT '';
ALTER TABLE racer_tasks ADD COLUMN multi_region_enabled INTEGER NOT NULL DEFAULT 0;
UPDATE racer_tasks SET multi_region_enabled=1 WHERE region_codes_json NOT IN ('[]','') OR include_direct_region=0;

-- +goose Down
ALTER TABLE racer_tasks DROP COLUMN multi_region_enabled;
ALTER TABLE racer_tasks DROP COLUMN auto_lock_holder;
ALTER TABLE racer_tasks DROP COLUMN review_json;
ALTER TABLE racer_tasks DROP COLUMN suspend_requested;
ALTER TABLE racer_tasks DROP COLUMN owner_id;
