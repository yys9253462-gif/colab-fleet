-- +goose Up
-- 每次预留或接管生成新凭据，防止同一实例再次接管后误收上一轮回执。
ALTER TABLE training_jobs ADD COLUMN owner_token TEXT NOT NULL DEFAULT '';

-- 每次节点操作独立登记，避免并发停机的一份回执提前解除其他操作的训练保护。
CREATE TABLE training_node_guards (
    token TEXT PRIMARY KEY,
    node_id TEXT NOT NULL,
    expires_at BIGINT NOT NULL
);
CREATE INDEX idx_training_node_guards_node ON training_node_guards(node_id, expires_at);

-- +goose Down
DROP TABLE training_node_guards;
ALTER TABLE training_jobs DROP COLUMN owner_token;
