-- +goose Up
ALTER TABLE racer_tasks ADD COLUMN zero_cu_t4 INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pool_nodes ADD COLUMN zero_cu_t4 INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE pool_nodes DROP COLUMN zero_cu_t4;
ALTER TABLE racer_tasks DROP COLUMN zero_cu_t4;
