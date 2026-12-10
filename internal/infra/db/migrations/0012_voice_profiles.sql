-- +goose Up
-- 「我的音色」：用户上传的参考录音（克隆）与训练得到的专属音色。参考录音以 WAV 字节存库，多副本网关可直接读取。
CREATE TABLE IF NOT EXISTS voice_profiles (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    name_key TEXT NOT NULL,
    kind TEXT NOT NULL DEFAULT 'clone',
    ref_text TEXT NOT NULL DEFAULT '',
    ref_audio BYTEA,
    sample_rate INTEGER NOT NULL DEFAULT 0,
    duration_sec DOUBLE PRECISION NOT NULL DEFAULT 0,
    size_bytes INTEGER NOT NULL DEFAULT 0,
    note TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_voice_profiles_name_key ON voice_profiles (name_key);

-- +goose Down
DROP INDEX IF EXISTS idx_voice_profiles_name_key;
DROP TABLE IF EXISTS voice_profiles;
