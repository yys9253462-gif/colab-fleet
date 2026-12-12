-- +goose Up
-- 部署启动失败、重配失败或账号同步发现云端实例消失时，旧版本只改部署状态，未停用部署专属密钥。
-- 停用所有仅被已结束部署引用的专属密钥；手工创建的通用密钥（没有任何部署引用）不受影响。
UPDATE gateway_keys
SET enabled = 0
WHERE enabled = 1
  AND id IN (SELECT api_key_id FROM recipe_deployments WHERE api_key_id IS NOT NULL AND api_key_id <> '')
  AND NOT EXISTS (
      SELECT 1 FROM recipe_deployments d
      WHERE d.api_key_id = gateway_keys.id
        AND d.status IN ('running', 'deployed', 'deploying', 'starting', 'loading', 'downloading')
  );

-- +goose Down
-- 停用是安全修正，回退时不重新启用这些密钥。
SELECT 1;
