-- +goose Up
-- S65 数据库索引修复、废弃配置清理与统计信息刷新（SQLite 与 PostgreSQL 双库兼容）：
-- 1. 补齐抢卡任务列表（listTasksForMode：ORDER BY created_at DESC, id DESC）尾列 id DESC，
--    彻底消除双引擎局部临时排序树（SE-OPS-09 / DB-05）。
DROP INDEX IF EXISTS idx_racer_tasks_mode_created;
CREATE INDEX IF NOT EXISTS idx_racer_tasks_mode_created
    ON racer_tasks(mode, created_at DESC, id DESC);

-- 2. 将启动态巡检部分覆盖索引扩展至全部 4 态（补齐 watcher.go 真实查询中的 'deploying' 与 node_id 覆盖列），
--    修复 0046 3 态死索引零命中问题（SE-OPS-09 / DB-03），使真实巡检语句实现零回表覆盖扫描。
DROP INDEX IF EXISTS idx_recipe_deployments_starting_cover;
CREATE INDEX IF NOT EXISTS idx_recipe_deployments_starting_cover
    ON recipe_deployments(mode, status, created_at DESC, id DESC, node_id)
    WHERE status IN ('deploying', 'starting', 'loading', 'downloading');

-- 3. 清理已停用的旧版全局路由策略残键（现已统一由 gateway_config.routing_strategy 承载，SE-OPS-10 / DB-07）。
DELETE FROM system_settings WHERE key = 'gateway_routing_strategy';

-- 4. 回填历史 racer.clear_history 审计行中误写的空 resource 列（SE-OPS-10 / DB-07）。
UPDATE audit_logs
SET resource = 'racer_tasks'
WHERE action = 'racer.clear_history'
  AND resource = '';

-- 5. 刷新全库查询优化器统计信息（SQLite 刷新 sqlite_stat1/stat4，PostgreSQL 刷新 pg_statistic），
--    彻底消除陈旧单表统计导致 0046 索引反向劫持 0025 时间线索引的高危回归（SE-OPS-05 / DB-01）。
ANALYZE;

-- +goose Down
-- 回退索引定义至 0046 基线（废弃键删除与空 resource 回填属数据卫生清洗，无需还原脏值）。
DROP INDEX IF EXISTS idx_recipe_deployments_starting_cover;
CREATE INDEX IF NOT EXISTS idx_recipe_deployments_starting_cover
    ON recipe_deployments(mode, status, created_at DESC, id DESC)
    WHERE status IN ('starting', 'loading', 'downloading');

DROP INDEX IF EXISTS idx_racer_tasks_mode_created;
CREATE INDEX IF NOT EXISTS idx_racer_tasks_mode_created
    ON racer_tasks(mode, created_at DESC);
