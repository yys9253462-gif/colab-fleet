-- +goose Up
-- 已有任务没有试听发布回执；新任务区分本次已发布与未发布，避免误用上次留下的文件。
ALTER TABLE training_jobs ADD COLUMN sample_available BOOLEAN;

-- +goose Down
ALTER TABLE training_jobs DROP COLUMN sample_available;
