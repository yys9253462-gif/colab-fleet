-- +goose Up
-- 仅登记 OAuth 流程内已核实的身份；历史账号和账务保持原有结构。
CREATE TABLE google_account_bindings (
    account_id TEXT PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    mode TEXT NOT NULL CHECK (mode IN ('simulation', 'live')),
    email_key TEXT NOT NULL UNIQUE,
    google_subject_hash TEXT UNIQUE
);

-- +goose Down
DROP TABLE google_account_bindings;
