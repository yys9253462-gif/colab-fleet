-- +goose Up
ALTER TABLE oauth_pkce_sessions ADD COLUMN web_result TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE oauth_pkce_sessions DROP COLUMN web_result;
