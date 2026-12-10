-- +goose Up
CREATE TABLE cli_account_environments (
    id TEXT PRIMARY KEY,
    alias TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    result_status TEXT NOT NULL DEFAULT 'pending' CHECK (result_status IN ('pending','authenticating','registered','already_registered','expired')),
    account_id TEXT REFERENCES accounts(id) ON DELETE SET NULL,
    balance_synced INTEGER NOT NULL DEFAULT 0,
    login_revision INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_cli_account_environments_account ON cli_account_environments(account_id,result_status);
CREATE INDEX idx_cli_account_environments_expiry ON cli_account_environments(result_status,expires_at);
CREATE UNIQUE INDEX ux_pending_cli_environment_alias ON cli_account_environments(alias) WHERE result_status IN ('pending','authenticating');

-- +goose Down
DROP TABLE cli_account_environments;
