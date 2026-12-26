-- +goose Up
-- S84 索引与写入放大优化（SQLite 与 PostgreSQL 双库兼容）：
-- 1. 为生图回执表补建终态部分覆盖索引（末尾覆盖 status 列以在 SQLite/PostgreSQL 实现真正零回表覆盖扫描），
--    彻底消除定时裁剪查询的临时排序树与全量回表（OPT-01）。
CREATE INDEX IF NOT EXISTS idx_gateway_image_job_receipts_terminal
    ON gateway_image_job_receipts (updated_at DESC, id DESC, status)
    WHERE status IN ('completed', 'failed', 'cancelled');

-- 2. 为公开运行时映射表补建 (account_id, runtime_id) 复合索引，加速账本对账与人工核对路径。
CREATE INDEX IF NOT EXISTS idx_colab_public_runtime_links_account_runtime
    ON colab_public_runtime_links (account_id, runtime_id);

-- 3. 清理 4 个已被同表更宽复合索引完全覆盖的前导列冗余索引，减轻高频写入放大（OPT-03）：
--    - idx_audit_logs_action (action) 已被 idx_audit_logs_action_status_created (action, status, created_at) 覆盖
--    - idx_audit_logs_created (created_at DESC) 已被 idx_audit_logs_created_status (created_at DESC, status) 覆盖
--    - idx_ledger_account (account_id) 已被 idx_ledger_account_mode_created (account_id, mode, created_at) 覆盖
--    - idx_pool_nodes_account (account_id) 已被 idx_pool_nodes_account_endpoint (account_id, colab_endpoint) 覆盖
DROP INDEX IF EXISTS idx_audit_logs_action;
DROP INDEX IF EXISTS idx_audit_logs_created;
DROP INDEX IF EXISTS idx_ledger_account;
DROP INDEX IF EXISTS idx_pool_nodes_account;

-- 4. 刷新统计信息，确保双引擎查询优化器立即选用新索引。
ANALYZE;

-- +goose Down
DROP INDEX IF EXISTS idx_colab_public_runtime_links_account_runtime;
DROP INDEX IF EXISTS idx_gateway_image_job_receipts_terminal;

CREATE INDEX IF NOT EXISTS idx_pool_nodes_account ON pool_nodes (account_id);
CREATE INDEX IF NOT EXISTS idx_ledger_account ON ledger_records (account_id);
CREATE INDEX IF NOT EXISTS idx_audit_logs_created ON audit_logs (created_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_logs_action ON audit_logs (action);
