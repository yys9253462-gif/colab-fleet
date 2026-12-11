-- +goose Up
-- 数值为零也可能是有效采样，分别记录两个可独立更新的指标。
ALTER TABLE pool_nodes ADD COLUMN vram_used_observed BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE pool_nodes ADD COLUMN gpu_util_observed BOOLEAN NOT NULL DEFAULT FALSE;

-- +goose Down
ALTER TABLE pool_nodes DROP COLUMN gpu_util_observed;
ALTER TABLE pool_nodes DROP COLUMN vram_used_observed;
