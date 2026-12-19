-- +goose Up
-- 同一运行模式、同一模型标识只允许一把固定密钥，沿用原密钥的哈希和加密存储。
ALTER TABLE gateway_keys ADD COLUMN fixed_model TEXT NOT NULL DEFAULT '';
ALTER TABLE gateway_keys ADD COLUMN fixed_mode TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX idx_gateway_fixed_model ON gateway_keys(fixed_mode, fixed_model) WHERE fixed_model <> '';

-- +goose Down
-- 旧库不再识别模式限制。删列前只保留当前模型的权限，并提醒管理员人工复核。
-- 兼容 SQLite 与 PostgreSQL 12~17 全版本：不使用 PG 16+ 专有 json_array，且生成规范 UTC 时间戳避免污染 0044 审计快路径。
INSERT INTO audit_logs (id,actor,action,resource,status,detail,created_at)
SELECT 'audit-0043-' || replace(replace(CAST(random() AS TEXT), '-', ''), '.', ''), 'system', 'gateway.fixed_mode_rollback',
       'gateway_keys', 'ok', '数据库回退后不再支持运行模式隔离。请人工核对活跃部署的密钥权限和模型白名单。',
       replace(substr(CAST(CURRENT_TIMESTAMP AS TEXT), 1, 19), ' ', 'T') || 'Z'
WHERE EXISTS (
    SELECT 1 FROM gateway_keys k JOIN recipe_deployments d ON d.api_key_id=k.id
    WHERE k.fixed_mode<>'' AND d.status IN ('running','deployed','deploying','starting','loading','downloading')
);

-- 已解除固定的独立密钥没有 fixed_model，只能使用该模式下唯一的活跃模型。
-- 没有活跃引用或归属不明确时停用，绝不能以空数组表示没有权限。
WITH targets AS (
    SELECT k.id, CASE
        WHEN COUNT(d.id)>0 AND MIN(d.mode)=k.fixed_mode AND MAX(d.mode)=k.fixed_mode
         AND MIN(d.model_name)=MAX(d.model_name) AND TRIM(MIN(d.model_name))<>''
         AND (k.fixed_model='' OR k.fixed_model=MIN(d.model_name))
         -- 已解绑时不能把旧白名单之外的模型授权给原来的调用方。
         AND (k.fixed_model<>'' OR TRIM(k.allowed_models_json)='[]'
              OR TRIM(k.allowed_models_json)=('["' || replace(replace(MIN(d.model_name), '\', '\\'), '"', '\"') || '"]'))
        THEN COALESCE(NULLIF(k.fixed_model,''),MIN(d.model_name))
    END AS model
    FROM gateway_keys k LEFT JOIN recipe_deployments d ON d.api_key_id=k.id
      AND d.status IN ('running','deployed','deploying','starting','loading','downloading')
    WHERE k.fixed_mode<>'' OR k.fixed_model<>''
    GROUP BY k.id,k.fixed_mode,k.fixed_model,k.allowed_models_json
)
UPDATE gateway_keys
SET enabled=CASE WHEN targets.model IS NULL THEN 0 ELSE gateway_keys.enabled END,
    allowed_models_json=CASE
        WHEN targets.model IS NOT NULL THEN '["' || replace(replace(targets.model, '\', '\\'), '"', '\"') || '"]'
        WHEN TRIM(gateway_keys.fixed_model)<>'' THEN '["' || replace(replace(TRIM(gateway_keys.fixed_model), '\', '\\'), '"', '\"') || '"]'
        ELSE gateway_keys.allowed_models_json
    END
FROM targets WHERE gateway_keys.id=targets.id;
DROP INDEX idx_gateway_fixed_model;
ALTER TABLE gateway_keys DROP COLUMN fixed_mode;
ALTER TABLE gateway_keys DROP COLUMN fixed_model;
