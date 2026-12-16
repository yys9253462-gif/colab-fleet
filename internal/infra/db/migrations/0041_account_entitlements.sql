-- +goose Up
-- 只保留官方权益白名单字段。手工套餐独立保存，不与官方信息、计费或调度授权混用。
ALTER TABLE accounts ADD COLUMN colab_entitlements TEXT NOT NULL DEFAULT '{}';
ALTER TABLE accounts ADD COLUMN google_ai_plan TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE accounts DROP COLUMN google_ai_plan;
ALTER TABLE accounts DROP COLUMN colab_entitlements;
