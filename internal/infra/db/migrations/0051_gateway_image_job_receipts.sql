-- +goose Up
-- Durable async image job receipts. No prompts, credentials, result data or replayable work.
CREATE TABLE IF NOT EXISTS gateway_image_job_receipts (
    id TEXT PRIMARY KEY,
    key_id TEXT NOT NULL,
    model TEXT NOT NULL,
    mode TEXT NOT NULL,
    status TEXT NOT NULL,
    node_id TEXT NOT NULL DEFAULT '',
    delivery TEXT NOT NULL DEFAULT '',
    cached INTEGER NOT NULL DEFAULT 0,
    error_code TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_gateway_image_job_receipts_updated ON gateway_image_job_receipts(updated_at);

-- +goose Down
DROP INDEX IF EXISTS idx_gateway_image_job_receipts_updated;
DROP TABLE IF EXISTS gateway_image_job_receipts;
