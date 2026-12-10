-- +goose Up
-- 抢卡任务列表每 6 秒轮询一次：已结束任务只读尾部日志，避免每次整列读出并解析最多 500 条日志。
ALTER TABLE racer_tasks ADD COLUMN logs_tail_json TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE racer_tasks DROP COLUMN logs_tail_json;
