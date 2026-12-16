-- +goose Up
-- 同一运行模式、同一模型标识只允许一把固定密钥，沿用原密钥的哈希和加密存储。
ALTER TABLE gateway_keys ADD COLUMN fixed_model TEXT NOT NULL DEFAULT '';
ALTER TABLE gateway_keys ADD COLUMN fixed_mode TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX idx_gateway_fixed_model ON gateway_keys(fixed_mode, fixed_model) WHERE fixed_model <> '';

-- +goose Down
-- 旧版本无法管理离线绑定，回退时停用没有活跃部署的固定密钥。
UPDATE gateway_keys SET enabled=0 WHERE fixed_model<>'' AND NOT EXISTS (
    SELECT 1 FROM recipe_deployments d WHERE d.api_key_id=gateway_keys.id
      AND d.status IN ('running','deployed','deploying','starting','loading','downloading')
);
DROP INDEX idx_gateway_fixed_model;
ALTER TABLE gateway_keys DROP COLUMN fixed_mode;
ALTER TABLE gateway_keys DROP COLUMN fixed_model;
