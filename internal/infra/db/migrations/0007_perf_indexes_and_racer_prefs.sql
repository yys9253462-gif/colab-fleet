-- +goose Up
CREATE INDEX IF NOT EXISTS idx_recipe_deployments_node_status ON recipe_deployments (node_id, status);
CREATE INDEX IF NOT EXISTS idx_recipe_deployments_key_status ON recipe_deployments (api_key_id, status);
CREATE INDEX IF NOT EXISTS idx_pool_nodes_mode_status ON pool_nodes (mode, status);
CREATE INDEX IF NOT EXISTS idx_pool_nodes_account_endpoint ON pool_nodes (account_id, colab_endpoint);
CREATE INDEX IF NOT EXISTS idx_gateway_requests_mode_proto_time ON gateway_requests (mode, protocol, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_gateway_requests_mode_status_time ON gateway_requests (mode, status_code, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_admin_sessions_cleanup ON admin_sessions (revoked, expires_at);

ALTER TABLE racer_tasks ADD COLUMN region_probe_concurrency INTEGER NOT NULL DEFAULT 3;
ALTER TABLE racer_tasks ADD COLUMN include_direct_region INTEGER NOT NULL DEFAULT 1;

-- +goose Down
DROP INDEX IF EXISTS idx_admin_sessions_cleanup;
DROP INDEX IF EXISTS idx_gateway_requests_mode_status_time;
DROP INDEX IF EXISTS idx_gateway_requests_mode_proto_time;
DROP INDEX IF EXISTS idx_pool_nodes_account_endpoint;
DROP INDEX IF EXISTS idx_pool_nodes_mode_status;
DROP INDEX IF EXISTS idx_recipe_deployments_key_status;
DROP INDEX IF EXISTS idx_recipe_deployments_node_status;
ALTER TABLE racer_tasks DROP COLUMN include_direct_region;
ALTER TABLE racer_tasks DROP COLUMN region_probe_concurrency;
