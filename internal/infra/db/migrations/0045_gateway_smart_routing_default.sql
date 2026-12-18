-- +goose Up
-- 升级后自动将默认及旧版遗留网关路由策略切换为最优的 cache_aware（缓存亲和 · 忙时溢出）；
-- 若管理员已显式选择 round_robin、failover、lowest_cost、highest_balance 或 least_inflight，则保留原设置不覆写。
UPDATE gateway_config
SET routing_strategy = 'cache_aware'
WHERE id = 1
  AND routing_strategy IN ('', 'lowest_latency', 'health_first', 'least_loaded', 'priority');

-- +goose Down
UPDATE gateway_config
SET routing_strategy = 'lowest_latency'
WHERE id = 1
  AND routing_strategy = 'cache_aware';
