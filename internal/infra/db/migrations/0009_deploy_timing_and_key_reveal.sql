-- +goose Up
ALTER TABLE recipe_deployments ADD COLUMN ready_at TEXT NOT NULL DEFAULT '';
ALTER TABLE gateway_keys ADD COLUMN key_encrypted TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE gateway_keys DROP COLUMN key_encrypted;
ALTER TABLE recipe_deployments DROP COLUMN ready_at;
