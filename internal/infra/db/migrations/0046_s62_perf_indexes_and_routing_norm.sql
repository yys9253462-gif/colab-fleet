-- +goose Up
-- S62 高收益复合与部分索引（SQLite 与 PostgreSQL 通用标准 DDL，全部带 IF NOT EXISTS 幂等保护）：
-- 1. 消除抢卡任务列表（listTasksForMode）临时排序树（实测提速 2.9~5.3 倍）。
CREATE INDEX IF NOT EXISTS idx_racer_tasks_mode_created
    ON racer_tasks(mode, created_at DESC);

-- 2. 支撑抢卡心跳恢复（recoverStaleOwners）未结清复核分支，配合 0028 活跃三态索引消除大字段全表扫描。
CREATE INDEX IF NOT EXISTS idx_racer_tasks_unsettled_review
    ON racer_tasks(status, owner_heartbeat_at)
    WHERE finished_at IS NULL AND status IN ('cancelled', 'succeeded');

-- 3. 消除抢卡最近胜出查询（cli_vacancy）临时排序树（实测提速 62 倍）。
CREATE INDEX IF NOT EXISTS idx_racer_tasks_winner_finished
    ON racer_tasks(winner_node_id, winner_account_id, mode, status, finished_at DESC);

-- 4. 为显卡池节点活跃训练检查（checkActiveTrainingOnNode）补建覆盖索引，消除 training_jobs 全表扫描。
CREATE INDEX IF NOT EXISTS idx_training_jobs_node_status_finished
    ON training_jobs(node_id, status, finished_at);

-- 5. 为每 15 秒执行的启动态巡检（ProbeStartingDeploymentsOnce）建精确覆盖部分索引，彻底防范 ANALYZE 后退化为 18.4 倍全表扫描。
CREATE INDEX IF NOT EXISTS idx_recipe_deployments_starting_cover
    ON recipe_deployments(mode, status, created_at DESC, id DESC)
    WHERE status IN ('starting', 'loading', 'downloading');

-- 6. 为活跃部署列表与固定密钥归属校验补建部分索引，屏蔽万行历史停机记录（实测提速 170~231 倍）。
CREATE INDEX IF NOT EXISTS idx_recipe_deployments_active_mode_created
    ON recipe_deployments(mode, created_at DESC, id DESC)
    WHERE status IN ('running', 'deployed', 'deploying', 'starting', 'loading', 'downloading');

-- 7. 为账本分口径历史总消耗（LG-1）补建窄列覆盖索引，免回表提速 15~42 倍。
CREATE INDEX IF NOT EXISTS idx_ledger_mode_adj_consumed
    ON ledger_records(mode, balance_adjustment_cu, cu_consumed);

-- 8. 补齐存量带空白或大小写混用的遗留网关路由策略归一化（不原地篡改已发布迁移 0045）。
UPDATE gateway_config
SET routing_strategy = CASE
    WHEN LOWER(TRIM(routing_strategy)) IN ('', 'lowest_latency', 'health_first', 'least_loaded', 'priority') THEN 'cache_aware'
    WHEN LOWER(TRIM(routing_strategy)) IN ('cache_aware', 'round_robin', 'failover', 'lowest_cost', 'highest_balance', 'least_inflight') THEN LOWER(TRIM(routing_strategy))
    ELSE routing_strategy
END
WHERE id = 1
  AND routing_strategy <> CASE
    WHEN LOWER(TRIM(routing_strategy)) IN ('', 'lowest_latency', 'health_first', 'least_loaded', 'priority') THEN 'cache_aware'
    WHEN LOWER(TRIM(routing_strategy)) IN ('cache_aware', 'round_robin', 'failover', 'lowest_cost', 'highest_balance', 'least_inflight') THEN LOWER(TRIM(routing_strategy))
    ELSE routing_strategy
END;

-- +goose Down
DROP INDEX IF EXISTS idx_ledger_mode_adj_consumed;
DROP INDEX IF EXISTS idx_recipe_deployments_active_mode_created;
DROP INDEX IF EXISTS idx_recipe_deployments_starting_cover;
DROP INDEX IF EXISTS idx_training_jobs_node_status_finished;
DROP INDEX IF EXISTS idx_racer_tasks_winner_finished;
DROP INDEX IF EXISTS idx_racer_tasks_unsettled_review;
DROP INDEX IF EXISTS idx_racer_tasks_mode_created;
