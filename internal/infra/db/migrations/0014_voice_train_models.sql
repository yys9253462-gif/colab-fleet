-- +goose Up
-- 训练音色支持多种模型：voxcpm2（LoRA）、omnivoice（适配器）、qwen3tts（完整微调模型）。
ALTER TABLE voice_profiles ADD COLUMN train_model TEXT NOT NULL DEFAULT '';
UPDATE voice_profiles SET train_model = 'voxcpm2' WHERE kind = 'lora';
ALTER TABLE training_jobs ADD COLUMN model TEXT NOT NULL DEFAULT 'voxcpm2';
ALTER TABLE training_jobs ADD COLUMN language TEXT NOT NULL DEFAULT 'auto';

-- +goose Down
ALTER TABLE training_jobs DROP COLUMN language;
ALTER TABLE training_jobs DROP COLUMN model;
ALTER TABLE voice_profiles DROP COLUMN train_model;
