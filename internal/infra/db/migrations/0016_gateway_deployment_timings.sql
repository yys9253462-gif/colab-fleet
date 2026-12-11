-- +goose Up
-- 引擎有阶段耗时才记录部署采样，其余请求与升级前的流水保持空值。
ALTER TABLE gateway_requests ADD COLUMN timings_deployment_id TEXT;
ALTER TABLE gateway_requests ADD COLUMN timings_prompt_tps DOUBLE PRECISION;
ALTER TABLE gateway_requests ADD COLUMN timings_generation_tps DOUBLE PRECISION;
ALTER TABLE gateway_requests ADD COLUMN timings_observed_at TEXT;
CREATE INDEX idx_gateway_requests_deployment_timings ON gateway_requests(timings_deployment_id, timings_observed_at DESC)
    WHERE timings_deployment_id IS NOT NULL;

-- +goose Down
DROP INDEX idx_gateway_requests_deployment_timings;
ALTER TABLE gateway_requests DROP COLUMN timings_observed_at;
ALTER TABLE gateway_requests DROP COLUMN timings_generation_tps;
ALTER TABLE gateway_requests DROP COLUMN timings_prompt_tps;
ALTER TABLE gateway_requests DROP COLUMN timings_deployment_id;
