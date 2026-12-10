-- +goose Up
-- Distinguish overlapping successful cloud observations even in the same UTC second.
ALTER TABLE pool_nodes ADD COLUMN colab_presence_revision BIGINT NOT NULL DEFAULT 0;
UPDATE pool_nodes SET keep_alive_enabled=0 WHERE source_type='colab' AND status='stopped' AND keep_alive_enabled<>0;

-- +goose Down
ALTER TABLE pool_nodes DROP COLUMN colab_presence_revision;
