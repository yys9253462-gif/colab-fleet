-- +goose Up
CREATE TABLE IF NOT EXISTS colab_public_runtime_links (
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    endpoint TEXT NOT NULL,
    runtime_id TEXT NOT NULL,
    owner_hash TEXT NOT NULL,
    released INTEGER NOT NULL DEFAULT 0,
    pending_create INTEGER NOT NULL DEFAULT 0,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (account_id, endpoint)
);
CREATE INDEX IF NOT EXISTS idx_colab_public_pending ON colab_public_runtime_links(account_id,pending_create);

-- +goose Down
DROP TABLE IF EXISTS colab_public_runtime_links;
