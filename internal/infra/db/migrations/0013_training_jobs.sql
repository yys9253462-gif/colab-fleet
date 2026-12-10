-- +goose Up
-- 模型训练任务（当前支持 VoxCPM2 专属音色 LoRA 训练）。录音与结果文件存放在数据目录 training/<id>/。
CREATE TABLE IF NOT EXISTS training_jobs (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL DEFAULT 'voice_lora',
    name TEXT NOT NULL,
    node_id TEXT NOT NULL,
    status TEXT NOT NULL,
    message TEXT NOT NULL DEFAULT '',
    source_seconds DOUBLE PRECISION NOT NULL DEFAULT 0,
    segments_json TEXT NOT NULL DEFAULT '[]',
    steps INTEGER NOT NULL DEFAULT 1000,
    save_server INTEGER NOT NULL DEFAULT 1,
    save_drive INTEGER NOT NULL DEFAULT 0,
    drive_dataset INTEGER NOT NULL DEFAULT 0,
    progress_step INTEGER NOT NULL DEFAULT 0,
    progress_total INTEGER NOT NULL DEFAULT 0,
    loss DOUBLE PRECISION NOT NULL DEFAULT 0,
    error TEXT NOT NULL DEFAULT '',
    voice_id TEXT NOT NULL DEFAULT '',
    drive_path TEXT NOT NULL DEFAULT '',
    lora_bytes INTEGER NOT NULL DEFAULT 0,
    started_at TEXT NOT NULL DEFAULT '',
    finished_at TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_training_jobs_created ON training_jobs (created_at DESC);

-- +goose Down
DROP INDEX IF EXISTS idx_training_jobs_created;
DROP TABLE IF EXISTS training_jobs;
