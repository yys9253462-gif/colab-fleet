-- +goose Up
ALTER TABLE accounts ADD COLUMN last_cu_observed_at TEXT;
ALTER TABLE accounts ADD COLUMN last_cu_observed_balance DOUBLE PRECISION NOT NULL DEFAULT 0;
ALTER TABLE accounts ADD COLUMN last_cu_observed_rate DOUBLE PRECISION NOT NULL DEFAULT 0;
ALTER TABLE ledger_records ADD COLUMN balance_adjustment_cu DOUBLE PRECISION NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE ledger_records DROP COLUMN balance_adjustment_cu;
ALTER TABLE accounts DROP COLUMN last_cu_observed_rate;
ALTER TABLE accounts DROP COLUMN last_cu_observed_balance;
ALTER TABLE accounts DROP COLUMN last_cu_observed_at;
