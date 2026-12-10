-- +goose Up
-- 星穹算力台二代基线库结构（100% 覆盖一代 22 张核心业务表并补齐二代迁移追踪元数据）

CREATE TABLE IF NOT EXISTS admin_auth (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    password_hash TEXT NOT NULL,
    password_salt TEXT NOT NULL,
    using_default_password INTEGER NOT NULL DEFAULT 0,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS admin_sessions (
    token_hash TEXT PRIMARY KEY,
    created_at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    revoked INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_admin_sessions_expires ON admin_sessions (expires_at);

CREATE TABLE IF NOT EXISTS system_settings (
    key TEXT PRIMARY KEY,
    value_json TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS accounts (
    id TEXT PRIMARY KEY,
    alias TEXT NOT NULL,
    email TEXT NOT NULL,
    tier TEXT NOT NULL DEFAULT 'pro',
    role TEXT NOT NULL DEFAULT 'compute',
    storage_account_id TEXT,
    status TEXT NOT NULL DEFAULT 'active',
    note TEXT NOT NULL DEFAULT '',
    proxy_encrypted TEXT NOT NULL DEFAULT '',
    proxy_url_masked TEXT,
    credentials_encrypted TEXT NOT NULL DEFAULT '',
    cli_profile_dir TEXT,
    cu_balance REAL NOT NULL DEFAULT 0.0,
    cu_total_granted REAL NOT NULL DEFAULT 0.0,
    burn_rate_per_hour REAL NOT NULL DEFAULT 0.0,
    cooldown_until TEXT,
    last_error TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_accounts_status ON accounts (status);
CREATE INDEX IF NOT EXISTS idx_accounts_role ON accounts (role);

CREATE TABLE IF NOT EXISTS oauth_pkce_sessions (
    session_id TEXT PRIMARY KEY,
    state TEXT NOT NULL UNIQUE,
    code_verifier TEXT NOT NULL,
    code_challenge TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    consumed INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_oauth_pkce_expires ON oauth_pkce_sessions (expires_at);

CREATE TABLE IF NOT EXISTS cu_batches (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    granted_cu REAL NOT NULL,
    remaining_cu REAL NOT NULL,
    granted_at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_cu_batches_account_exp ON cu_batches (account_id, expires_at);

CREATE TABLE IF NOT EXISTS pool_nodes (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    source_type TEXT NOT NULL DEFAULT 'colab',
    account_id TEXT,
    gpu_type TEXT NOT NULL,
    vram_total_gb REAL NOT NULL DEFAULT 16.0,
    vram_used_gb REAL NOT NULL DEFAULT 0.0,
    disk_total_gb REAL NOT NULL DEFAULT 195.0,
    disk_used_gb REAL NOT NULL DEFAULT 0.0,
    gpu_util_percent REAL NOT NULL DEFAULT 0.0,
    cu_per_hour REAL NOT NULL DEFAULT 0.0,
    status TEXT NOT NULL DEFAULT 'running',
    lock_holder TEXT,
    locked_at TEXT,
    warm_ttl_seconds INTEGER NOT NULL DEFAULT 0,
    idle_seconds INTEGER NOT NULL DEFAULT 0,
    endpoint_url TEXT,
    ssh_host TEXT,
    ssh_port INTEGER NOT NULL DEFAULT 22,
    ssh_user TEXT,
    ssh_auth_type TEXT,
    ssh_credential_encrypted TEXT NOT NULL DEFAULT '',
    colab_endpoint TEXT,
    proxy_url TEXT,
    proxy_token_encrypted TEXT NOT NULL DEFAULT '',
    proxy_token_expires_at TEXT,
    jupyter_kernel_id TEXT,
    notebook_hash TEXT,
    cli_session_name TEXT,
    keep_alive_enabled INTEGER NOT NULL DEFAULT 0,
    keep_alive_interval_seconds INTEGER NOT NULL DEFAULT 300,
    keep_alive_count INTEGER NOT NULL DEFAULT 0,
    last_keep_alive_at TEXT,
    last_keep_alive_error TEXT,
    allocated_region TEXT,
    mode TEXT NOT NULL DEFAULT 'live',
    verified_stopped INTEGER NOT NULL DEFAULT 0,
    last_heartbeat_at TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pool_nodes_status ON pool_nodes (status);
CREATE INDEX IF NOT EXISTS idx_pool_nodes_account ON pool_nodes (account_id);
CREATE INDEX IF NOT EXISTS idx_pool_nodes_source ON pool_nodes (source_type);

CREATE TABLE IF NOT EXISTS racer_tasks (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending',
    account_ids_json TEXT NOT NULL DEFAULT '[]',
    gpu_priority_json TEXT NOT NULL DEFAULT '[]',
    min_vram_gb REAL NOT NULL DEFAULT 16.0,
    max_attempts INTEGER NOT NULL DEFAULT 5,
    interval_seconds REAL NOT NULL DEFAULT 1.0,
    cli_backoff_mode TEXT NOT NULL DEFAULT 'fast',
    region_codes_json TEXT NOT NULL DEFAULT '[]',
    winner_account_id TEXT,
    winner_node_id TEXT,
    winner_gpu_type TEXT,
    winner_vram_gb REAL,
    cancelled_peers_count INTEGER NOT NULL DEFAULT 0,
    released_duplicates_count INTEGER NOT NULL DEFAULT 0,
    downgrade_rejections INTEGER NOT NULL DEFAULT 0,
    cooldown_skips INTEGER NOT NULL DEFAULT 0,
    logs_json TEXT NOT NULL DEFAULT '[]',
    mode TEXT NOT NULL DEFAULT 'live',
    created_at TEXT NOT NULL,
    finished_at TEXT
);
CREATE INDEX IF NOT EXISTS idx_racer_tasks_created ON racer_tasks (created_at DESC);

CREATE TABLE IF NOT EXISTS guard_policies (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    warm_pool_ttl_minutes INTEGER NOT NULL DEFAULT 20,
    idle_shutdown_minutes INTEGER NOT NULL DEFAULT 15,
    session_cu_limit REAL NOT NULL DEFAULT 0.0,
    daily_cu_limit REAL NOT NULL DEFAULT 0.0,
    low_balance_threshold REAL NOT NULL DEFAULT 15.0,
    orphan_scan_interval_seconds INTEGER NOT NULL DEFAULT 300,
    auto_shutdown_enabled INTEGER NOT NULL DEFAULT 0,
    enforce_double_check_stop INTEGER NOT NULL DEFAULT 1,
    last_check_at TEXT,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS ledger_records (
    id TEXT PRIMARY KEY,
    account_id TEXT,
    account_alias TEXT NOT NULL DEFAULT '',
    node_id TEXT,
    gpu_type TEXT NOT NULL,
    duration_minutes REAL NOT NULL DEFAULT 0.0,
    cu_consumed REAL NOT NULL DEFAULT 0.0,
    mode TEXT NOT NULL DEFAULT 'live',
    note TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_ledger_created ON ledger_records (created_at DESC);
CREATE INDEX IF NOT EXISTS idx_ledger_account ON ledger_records (account_id);
CREATE INDEX IF NOT EXISTS idx_ledger_mode_created ON ledger_records (mode, created_at DESC);

CREATE TABLE IF NOT EXISTS gateway_keys (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    key_hash TEXT NOT NULL UNIQUE,
    key_prefix TEXT NOT NULL,
    scopes_json TEXT NOT NULL DEFAULT '["chat","messages","mcp"]',
    rate_limit_rpm INTEGER NOT NULL DEFAULT 60,
    enabled INTEGER NOT NULL DEFAULT 1,
    last_used_at TEXT,
    created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS gateway_config (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    routing_strategy TEXT NOT NULL DEFAULT 'lowest_latency',
    circuit_breaker_threshold INTEGER NOT NULL DEFAULT 3,
    circuit_breaker_cooldown_seconds INTEGER NOT NULL DEFAULT 60,
    max_retries INTEGER NOT NULL DEFAULT 2,
    timeout_seconds INTEGER NOT NULL DEFAULT 300,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS gateway_requests (
    id TEXT PRIMARY KEY,
    protocol TEXT NOT NULL,
    model TEXT NOT NULL,
    node_id TEXT,
    key_id TEXT,
    routing_strategy TEXT NOT NULL,
    status_code INTEGER NOT NULL DEFAULT 200,
    prompt_tokens INTEGER NOT NULL DEFAULT 0,
    completion_tokens INTEGER NOT NULL DEFAULT 0,
    latency_ms INTEGER NOT NULL DEFAULT 0,
    mode TEXT NOT NULL DEFAULT 'live',
    error_message TEXT,
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_gateway_requests_created ON gateway_requests (created_at DESC);
CREATE INDEX IF NOT EXISTS idx_gateway_requests_mode_created ON gateway_requests (mode, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_gateway_requests_mode_key_created ON gateway_requests (mode, key_id, created_at DESC);

CREATE TABLE IF NOT EXISTS workbench_executions (
    id TEXT PRIMARY KEY,
    node_id TEXT NOT NULL,
    language TEXT NOT NULL DEFAULT 'python',
    code TEXT NOT NULL,
    exit_code INTEGER NOT NULL DEFAULT 0,
    stdout TEXT NOT NULL DEFAULT '',
    stderr TEXT NOT NULL DEFAULT '',
    duration_ms INTEGER NOT NULL DEFAULT 0,
    mode TEXT NOT NULL DEFAULT 'live',
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_wb_exec_node ON workbench_executions (node_id, created_at DESC);

CREATE TABLE IF NOT EXISTS recipes (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    category TEXT NOT NULL,
    description TEXT NOT NULL,
    builtin INTEGER NOT NULL DEFAULT 0,
    default_gpu TEXT NOT NULL DEFAULT 'L4-24GB',
    estimated_vram_gb REAL NOT NULL DEFAULT 16.0,
    estimated_disk_gb REAL NOT NULL DEFAULT 30.0,
    model_repo TEXT NOT NULL DEFAULT '',
    license_name TEXT NOT NULL DEFAULT '',
    params_b REAL NOT NULL DEFAULT 0.0,
    default_quant TEXT NOT NULL DEFAULT 'bf16',
    release_label TEXT NOT NULL DEFAULT '',
    source_url TEXT NOT NULL DEFAULT '',
    workflow_json TEXT NOT NULL DEFAULT '{}',
    extracted_params_json TEXT NOT NULL DEFAULT '[]',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_recipes_category ON recipes (category);

CREATE TABLE IF NOT EXISTS recipe_deployments (
    id TEXT PRIMARY KEY,
    recipe_id TEXT NOT NULL,
    recipe_name TEXT NOT NULL,
    node_id TEXT NOT NULL,
    node_name TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'running',
    params_json TEXT NOT NULL DEFAULT '{}',
    access_url TEXT,
    logs_json TEXT NOT NULL DEFAULT '[]',
    model_name TEXT NOT NULL DEFAULT '',
    gateway_base_url TEXT NOT NULL DEFAULT '',
    gateway_endpoint_url TEXT NOT NULL DEFAULT '',
    gateway_protocol TEXT NOT NULL DEFAULT 'openai-chat',
    api_key_id TEXT,
    api_key_prefix TEXT NOT NULL DEFAULT '',
    runtime_tuning_json TEXT NOT NULL DEFAULT '{}',
    mode TEXT NOT NULL DEFAULT 'live',
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_recipe_deployments_created ON recipe_deployments (created_at DESC);
CREATE INDEX IF NOT EXISTS idx_recipe_deployments_mode_status ON recipe_deployments (mode, status);

CREATE TABLE IF NOT EXISTS playground_tasks (
    id TEXT PRIMARY KEY,
    task_type TEXT NOT NULL,
    model TEXT NOT NULL,
    prompt TEXT NOT NULL,
    params_json TEXT NOT NULL DEFAULT '{}',
    status TEXT NOT NULL DEFAULT 'completed',
    output_text TEXT NOT NULL DEFAULT '',
    artifact_meta_json TEXT NOT NULL DEFAULT '{}',
    node_id TEXT,
    mode TEXT NOT NULL DEFAULT 'live',
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_playground_tasks_created ON playground_tasks (created_at DESC);

CREATE TABLE IF NOT EXISTS audit_logs (
    id TEXT PRIMARY KEY,
    actor TEXT NOT NULL DEFAULT 'admin',
    action TEXT NOT NULL,
    resource TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'ok',
    detail TEXT NOT NULL DEFAULT '',
    metadata_json TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_audit_logs_created ON audit_logs (created_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_logs_created_status ON audit_logs (created_at DESC, status);
CREATE INDEX IF NOT EXISTS idx_audit_logs_action ON audit_logs (action);

CREATE TABLE IF NOT EXISTS racer_presets (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    gpu_tiers_json TEXT NOT NULL,
    min_vram_gb REAL NOT NULL DEFAULT 0.0,
    account_ids_json TEXT NOT NULL DEFAULT '[]',
    poll_interval_seconds REAL NOT NULL DEFAULT 15.0,
    max_rounds INTEGER NOT NULL DEFAULT 20,
    continuous INTEGER NOT NULL DEFAULT 1,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_racer_presets_updated ON racer_presets (updated_at DESC);

CREATE TABLE IF NOT EXISTS workbench_snippets (
    id TEXT PRIMARY KEY,
    title TEXT NOT NULL,
    command TEXT NOT NULL,
    category TEXT NOT NULL DEFAULT 'general',
    description TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_workbench_snippets_updated ON workbench_snippets (updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_workbench_snippets_category ON workbench_snippets (category);

CREATE TABLE IF NOT EXISTS proxy_subscriptions (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    source_type TEXT NOT NULL DEFAULT 'url',
    url_encrypted TEXT NOT NULL DEFAULT '',
    node_count INTEGER NOT NULL DEFAULT 0,
    region_count INTEGER NOT NULL DEFAULT 0,
    enabled INTEGER NOT NULL DEFAULT 1,
    last_synced_at TEXT,
    last_error TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS proxy_nodes (
    id TEXT PRIMARY KEY,
    subscription_id TEXT NOT NULL,
    name TEXT NOT NULL,
    protocol TEXT NOT NULL,
    region_code TEXT NOT NULL DEFAULT 'UN',
    region_label TEXT NOT NULL DEFAULT '其他地区',
    region_flag TEXT NOT NULL DEFAULT '🌐',
    colab_recommended INTEGER NOT NULL DEFAULT 1,
    server TEXT NOT NULL DEFAULT '',
    port INTEGER NOT NULL DEFAULT 0,
    config_encrypted TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1,
    local_port INTEGER,
    latency_ms INTEGER,
    last_test_ok INTEGER,
    last_tested_at TEXT,
    last_error TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_proxy_nodes_sub ON proxy_nodes (subscription_id);
CREATE INDEX IF NOT EXISTS idx_proxy_nodes_region ON proxy_nodes (region_code, enabled);

CREATE TABLE IF NOT EXISTS v1_migration_runs (
    id TEXT PRIMARY KEY,
    source_dir TEXT NOT NULL,
    tables_migrated INTEGER NOT NULL DEFAULT 0,
    rows_migrated INTEGER NOT NULL DEFAULT 0,
    secrets_reencrypted INTEGER NOT NULL DEFAULT 0,
    keyring_tokens_recovered INTEGER NOT NULL DEFAULT 0,
    report_json TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL
);

-- +goose Down
DROP TABLE IF EXISTS v1_migration_runs;
DROP TABLE IF EXISTS proxy_nodes;
DROP TABLE IF EXISTS proxy_subscriptions;
DROP TABLE IF EXISTS workbench_snippets;
DROP TABLE IF EXISTS racer_presets;
DROP TABLE IF EXISTS audit_logs;
DROP TABLE IF EXISTS playground_tasks;
DROP TABLE IF EXISTS recipe_deployments;
DROP TABLE IF EXISTS recipes;
DROP TABLE IF EXISTS workbench_executions;
DROP TABLE IF EXISTS gateway_requests;
DROP TABLE IF EXISTS gateway_config;
DROP TABLE IF EXISTS gateway_keys;
DROP TABLE IF EXISTS ledger_records;
DROP TABLE IF EXISTS guard_policies;
DROP TABLE IF EXISTS racer_tasks;
DROP TABLE IF EXISTS pool_nodes;
DROP TABLE IF EXISTS cu_batches;
DROP TABLE IF EXISTS oauth_pkce_sessions;
DROP TABLE IF EXISTS accounts;
DROP TABLE IF EXISTS system_settings;
DROP TABLE IF EXISTS admin_sessions;
DROP TABLE IF EXISTS admin_auth;
