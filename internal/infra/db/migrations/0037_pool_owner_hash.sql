-- +goose Up
-- 账号编号保留但登录身份变化时，仍须能核对入池时的身份。旧行等待真实清单确认，不推断旧归属。
ALTER TABLE pool_nodes ADD COLUMN account_owner_hash TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE pool_nodes DROP COLUMN account_owner_hash;
