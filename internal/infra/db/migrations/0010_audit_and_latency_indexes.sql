-- +goose Up
-- 后台对账按 action/status/时间窗查询审计；余额观测与授权流程按 resource 查最近一条记录。
CREATE INDEX IF NOT EXISTS idx_audit_logs_action_status_created ON audit_logs (action, status, created_at);
CREATE INDEX IF NOT EXISTS idx_audit_logs_resource_action_created ON audit_logs (resource, action, created_at DESC);
-- 网关路由按节点统计近 24 小时平均延迟：覆盖索引免回表。
CREATE INDEX IF NOT EXISTS idx_gateway_requests_mode_created_lat ON gateway_requests (mode, created_at, node_id, status_code, latency_ms);
-- 协议筛选改为等值匹配后，历史记录统一小写以保持可查。
UPDATE gateway_requests SET protocol = LOWER(protocol) WHERE protocol <> LOWER(protocol);

-- +goose Down
DROP INDEX IF EXISTS idx_gateway_requests_mode_created_lat;
DROP INDEX IF EXISTS idx_audit_logs_resource_action_created;
DROP INDEX IF EXISTS idx_audit_logs_action_status_created;
