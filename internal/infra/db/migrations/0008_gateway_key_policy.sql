-- +goose Up
ALTER TABLE gateway_keys ADD COLUMN allowed_models_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE gateway_keys ADD COLUMN expires_at TEXT;

CREATE INDEX IF NOT EXISTS idx_racer_tasks_mode_status_created ON racer_tasks (mode, status, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_playground_tasks_mode_created ON playground_tasks (mode, created_at DESC);

-- +goose Down
DROP INDEX IF EXISTS idx_playground_tasks_mode_created;
DROP INDEX IF EXISTS idx_racer_tasks_mode_status_created;
ALTER TABLE gateway_keys DROP COLUMN expires_at;
ALTER TABLE gateway_keys DROP COLUMN allowed_models_json;
