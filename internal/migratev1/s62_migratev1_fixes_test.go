// 本文件为 S62 一代迁移器四大 P1 与已核实 P2 加固项（PG 布尔类型转换、补齐密文重加密、重复导入不复活吊销态与口令、INI/NUL/空主键/软链安全）的先红后绿回归测试。
package migratev1

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// strictPGBoolState 模拟严格校验 BOOLEAN 参数类型的 PostgreSQL 目标驱动。
type strictPGBoolState struct {
	mu           sync.Mutex
	tableSchemas map[string][]strictPGCol
	recorded     map[string][]map[string]any
}

type strictPGCol struct {
	name   string
	isBool bool
}

type strictPGConnector struct{ state *strictPGBoolState }
type strictPGDriver struct{ state *strictPGBoolState }
type strictPGConn struct{ state *strictPGBoolState }

func (c strictPGConnector) Connect(_ context.Context) (driver.Conn, error) {
	return &strictPGConn{state: c.state}, nil
}
func (c strictPGConnector) Driver() driver.Driver { return &strictPGDriver{state: c.state} }
func (d *strictPGDriver) Open(_ string) (driver.Conn, error) {
	return &strictPGConn{state: d.state}, nil
}
func (c *strictPGConn) Prepare(_ string) (driver.Stmt, error) { return nil, errors.New("not used") }
func (c *strictPGConn) Close() error                          { return nil }
func (c *strictPGConn) Begin() (driver.Tx, error)             { return c, nil }
func (c *strictPGConn) Commit() error                         { return nil }
func (c *strictPGConn) Rollback() error                       { return nil }

func (c *strictPGConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	lower := strings.ToLower(strings.TrimSpace(query))
	if strings.Contains(lower, "information_schema.columns") {
		table := ""
		if len(args) > 0 {
			table, _ = args[0].Value.(string)
		}
		var boolNames []string
		for _, col := range c.state.tableSchemas[table] {
			if col.isBool {
				boolNames = append(boolNames, col.name)
			}
		}
		return &strictPGStringRows{colName: "column_name", vals: boolNames}, nil
	}
	if strings.HasPrefix(lower, "select * from ") {
		rest := strings.TrimSpace(lower[len("select * from "):])
		fields := strings.Fields(rest)
		table := strings.Trim(fields[0], `"`)
		cols, ok := c.state.tableSchemas[table]
		if !ok {
			cols = []strictPGCol{{name: "id"}}
		}
		return &strictPGEmptyTypedRows{cols: cols}, nil
	}
	return nil, fmt.Errorf("unexpected query: %s", query)
}

func (c *strictPGConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	trimmed := strings.TrimSpace(query)
	lower := strings.ToLower(trimmed)
	if !strings.HasPrefix(lower, "insert into ") {
		return driver.RowsAffected(1), nil
	}
	// 解析 INSERT INTO <table> (<col1>, <col2>...) VALUES ...
	afterInto := strings.TrimSpace(trimmed[len("INSERT INTO "):])
	openParen := strings.IndexByte(afterInto, '(')
	closeParen := strings.IndexByte(afterInto, ')')
	if openParen <= 0 || closeParen <= openParen {
		return nil, fmt.Errorf("无法解析 INSERT 语句: %s", query)
	}
	table := strings.Trim(strings.TrimSpace(afterInto[:openParen]), `"`)
	schema, hasSchema := c.state.tableSchemas[table]
	if !hasSchema {
		// 迁移审计与运行记录表（audit_logs / v1_migration_runs）含字面量列，直接放行。
		return driver.RowsAffected(1), nil
	}
	rawCols := strings.Split(afterInto[openParen+1:closeParen], ",")
	boolMap := make(map[string]bool, len(schema))
	for _, col := range schema {
		if col.isBool {
			boolMap[col.name] = true
		}
	}
	row := make(map[string]any, len(rawCols))
	for i, rc := range rawCols {
		colName := strings.Trim(strings.TrimSpace(rc), `"`)
		if i >= len(args) {
			return nil, fmt.Errorf("表 %s 参数不足", table)
		}
		v := args[i].Value
		if boolMap[colName] {
			if _, ok := v.(bool); !ok && v != nil {
				return nil, fmt.Errorf("ERROR: column %q of relation %q is of type boolean but expression is of type %T (SQLSTATE 42804)", colName, table, v)
			}
		}
		row[colName] = v
	}
	c.state.mu.Lock()
	if c.state.recorded == nil {
		c.state.recorded = map[string][]map[string]any{}
	}
	c.state.recorded[table] = append(c.state.recorded[table], row)
	c.state.mu.Unlock()
	return driver.RowsAffected(1), nil
}

type strictPGEmptyTypedRows struct{ cols []strictPGCol }

func (r *strictPGEmptyTypedRows) Columns() []string {
	out := make([]string, len(r.cols))
	for i, c := range r.cols {
		out[i] = c.name
	}
	return out
}
func (r *strictPGEmptyTypedRows) Close() error              { return nil }
func (r *strictPGEmptyTypedRows) Next([]driver.Value) error { return io.EOF }
func (r *strictPGEmptyTypedRows) ColumnTypeDatabaseTypeName(i int) string {
	if r.cols[i].isBool {
		return "BOOL"
	}
	return "TEXT"
}
func (r *strictPGEmptyTypedRows) ColumnTypeScanType(i int) reflect.Type {
	if r.cols[i].isBool {
		return reflect.TypeOf(true)
	}
	return reflect.TypeOf("")
}

type strictPGStringRows struct {
	colName string
	vals    []string
	idx     int
}

func (r *strictPGStringRows) Columns() []string { return []string{r.colName} }
func (r *strictPGStringRows) Close() error      { return nil }
func (r *strictPGStringRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.vals) {
		return io.EOF
	}
	dest[0] = r.vals[r.idx]
	r.idx++
	return nil
}

func TestS62MigrateV1PostgresBooleanConversion(t *testing.T) {
	ctx := context.Background()
	v1Dir := t.TempDir()
	srcDB, err := sql.Open("sqlite", filepath.Join(v1Dir, "nexus.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srcDB.ExecContext(ctx, `
		CREATE TABLE accounts (
			id TEXT PRIMARY KEY, alias TEXT, sync_balance_unavailable BOOLEAN NOT NULL DEFAULT 0
		);
		INSERT INTO accounts VALUES ('acc-b1', 'B1', 1), ('acc-b2', 'B2', 0);
		CREATE TABLE pool_nodes (
			id TEXT PRIMARY KEY, status TEXT, created_at TEXT, updated_at TEXT,
			vram_used_observed BOOLEAN NOT NULL DEFAULT 0, gpu_util_observed BOOLEAN NOT NULL DEFAULT 0
		);
		INSERT INTO pool_nodes VALUES ('node-b1', 'running', '2026-12-10T00:00:00Z', '2026-12-10T00:00:00Z', 1, 0);
	`); err != nil {
		t.Fatal(err)
	}
	_ = srcDB.Close()

	state := &strictPGBoolState{
		tableSchemas: map[string][]strictPGCol{
			"accounts": {
				{name: "id"},
				{name: "alias"},
				{name: "sync_balance_unavailable", isBool: true},
			},
			"pool_nodes": {
				{name: "id"},
				{name: "status"},
				{name: "created_at"},
				{name: "updated_at"},
				{name: "stopped_at"},
				{name: "vram_used_observed", isBool: true},
				{name: "gpu_util_observed", isBool: true},
			},
		},
	}
	pgSQL := sql.OpenDB(strictPGConnector{state: state})
	defer pgSQL.Close()
	pgStore := &db.Store{SQL: pgSQL, Dialect: db.DialectPostgres}
	dstVault := core.NewVaultWithSecret(t.TempDir(), "FAKE-S62-PG-BOOL-KEY")

	rep, err := Run(ctx, pgStore, dstVault, Options{SourceDataDir: v1Dir})
	if err != nil || !rep.IntegrityOK {
		t.Fatalf("迁移含 0020/0021 布尔列的 SQLite 库至 PostgreSQL 必须成功，实际 err=%v rep=%+v", err, rep)
	}
	if len(state.recorded["accounts"]) != 2 || state.recorded["accounts"][0]["sync_balance_unavailable"] != true || state.recorded["accounts"][1]["sync_balance_unavailable"] != false {
		t.Fatalf("accounts.sync_balance_unavailable 布尔转换结果不符: %+v", state.recorded["accounts"])
	}
	if len(state.recorded["pool_nodes"]) != 1 || state.recorded["pool_nodes"][0]["vram_used_observed"] != true || state.recorded["pool_nodes"][0]["gpu_util_observed"] != false {
		t.Fatalf("pool_nodes 观测布尔列转换结果不符: %+v", state.recorded["pool_nodes"])
	}
}

func TestS62MigrateV1ReencryptsHFTokenGoogleOAuthAndPKCEProxy(t *testing.T) {
	ctx := context.Background()
	v1Dir, v1Vault, v1Store, v2Store, v2Vault := setupR29V1Base(t)
	t.Cleanup(func() { _ = v1Store.Close() })
	now := core.UTCNowISO()

	hfPlain := "hf_FAKEHUGGINGFACETOKEN00001234"
	oauthSecretPlain := "GOCSPX-FAKE-OAUTH-CLIENT-SECRET-0001"
	pkceProxyPlain := "socks5://fakeu:FAKE-PKCE-PASS@127.0.0.1:10808"

	hfEnc, err := v1Vault.EncryptFernet(hfPlain)
	if err != nil {
		t.Fatal(err)
	}
	oauthSecEnc, err := v1Vault.EncryptFernet(oauthSecretPlain)
	if err != nil {
		t.Fatal(err)
	}
	pkceProxyEnc, err := v1Vault.EncryptFernet(pkceProxyPlain)
	if err != nil {
		t.Fatal(err)
	}

	hfJSON, _ := json.Marshal(hfEnc)
	oauthClientJSON, _ := json.Marshal(map[string]any{
		"client_type":             "installed",
		"client_id":               "fake-client-id.apps.googleusercontent.com",
		"client_secret_encrypted": oauthSecEnc,
		"redirect_uri":            "http://127.0.0.1:8765/callback",
		"extra_keep_field":        "keep-me",
	})
	pkcePayloadJSON, _ := json.Marshal(map[string]any{
		"alias":           "OAuth号",
		"proxy_encrypted": pkceProxyEnc,
	})

	if _, err := v1Store.SQL.ExecContext(ctx,
		`INSERT INTO system_settings (key, value_json, updated_at) VALUES ('hf_token_encrypted', ?, ?), ('google_oauth_client', ?, ?)`,
		string(hfJSON), now, string(oauthClientJSON), now,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := v1Store.SQL.ExecContext(ctx,
		`INSERT INTO oauth_pkce_sessions (session_id, state, code_verifier, code_challenge, payload_json, consumed, expires_at, created_at)
		 VALUES ('pkce-1', 'state-1', 'verifier-1', 'challenge-1', ?, 0, ?, ?)`,
		string(pkcePayloadJSON), now, now,
	); err != nil {
		t.Fatal(err)
	}
	_ = v1Store.Close()

	rep, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir})
	if err != nil || !rep.IntegrityOK {
		t.Fatalf("迁移失败: rep=%+v err=%v", rep, err)
	}
	if rep.SecretsReencrypted < 3 {
		t.Fatalf("期望至少重加密 3 处密文（hf_token + google_oauth_client + pkce proxy），实际 %d", rep.SecretsReencrypted)
	}

	// 校验 hf_token_encrypted
	var gotHFJSON string
	if err := v2Store.SQL.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key='hf_token_encrypted'`).Scan(&gotHFJSON); err != nil {
		t.Fatal(err)
	}
	var gotHFEnc string
	if err := json.Unmarshal([]byte(gotHFJSON), &gotHFEnc); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(gotHFEnc, "v2gcm:") {
		t.Fatalf("hf_token_encrypted 未转为二代 v2gcm 密文: %q", gotHFEnc)
	}
	if plain, decErr := v2Vault.Decrypt(gotHFEnc); decErr != nil || plain != hfPlain {
		t.Fatalf("二代保险箱无法还原 hf_token_encrypted: plain=%q err=%v", plain, decErr)
	}

	// 校验 google_oauth_client.client_secret_encrypted 及未知字段保留
	var gotOAuthJSON string
	if err := v2Store.SQL.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key='google_oauth_client'`).Scan(&gotOAuthJSON); err != nil {
		t.Fatal(err)
	}
	var gotOAuth map[string]any
	if err := json.Unmarshal([]byte(gotOAuthJSON), &gotOAuth); err != nil {
		t.Fatal(err)
	}
	gotSecEnc, _ := gotOAuth["client_secret_encrypted"].(string)
	if !strings.HasPrefix(gotSecEnc, "v2gcm:") {
		t.Fatalf("google_oauth_client.client_secret_encrypted 未转为二代密文: %q", gotSecEnc)
	}
	if plain, decErr := v2Vault.Decrypt(gotSecEnc); decErr != nil || plain != oauthSecretPlain {
		t.Fatalf("二代保险箱无法还原 client_secret_encrypted: plain=%q err=%v", plain, decErr)
	}
	if gotOAuth["extra_keep_field"] != "keep-me" {
		t.Fatalf("重加密 google_oauth_client 不应丢失其他字段: %+v", gotOAuth)
	}

	// 校验 oauth_pkce_sessions.payload_json.proxy_encrypted
	var gotPKCEJSON string
	if err := v2Store.SQL.QueryRowContext(ctx, `SELECT payload_json FROM oauth_pkce_sessions WHERE session_id='pkce-1'`).Scan(&gotPKCEJSON); err != nil {
		t.Fatal(err)
	}
	var gotPKCE map[string]any
	if err := json.Unmarshal([]byte(gotPKCEJSON), &gotPKCE); err != nil {
		t.Fatal(err)
	}
	gotPKCEProxyEnc, _ := gotPKCE["proxy_encrypted"].(string)
	if !strings.HasPrefix(gotPKCEProxyEnc, "v2gcm:") {
		t.Fatalf("oauth_pkce_sessions.payload_json.proxy_encrypted 未转为二代密文: %q", gotPKCEProxyEnc)
	}
	if plain, decErr := v2Vault.Decrypt(gotPKCEProxyEnc); decErr != nil || plain != pkceProxyPlain {
		t.Fatalf("二代保险箱无法还原 oauth_pkce_sessions proxy_encrypted: plain=%q err=%v", plain, decErr)
	}
}

func TestS62MigrateV1RepeatImportPreservesRevokedAndNewerSecrets(t *testing.T) {
	ctx := context.Background()
	v1Dir, v1Vault, v1Store, v2Store, v2Vault := setupR29V1Base(t)
	t.Cleanup(func() { _ = v1Store.Close() })
	now := core.UTCNowISO()

	oldPwdHash, oldPwdSalt, err := core.HashPassword("V1-Old-Admin-Pass-123!", "")
	if err != nil {
		t.Fatal(err)
	}
	oldAccCred, _ := v1Vault.EncryptFernet(`{"refresh_token":"FAKE-V1-OLD-TOKEN"}`)
	oldKeyEnc, _ := v1Vault.EncryptFernet("sk-nexus-FAKE-OLD-KEY")

	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{
			`INSERT INTO admin_auth (id, password_hash, password_salt, using_default_password, updated_at) VALUES (1, ?, ?, 0, ?)`,
			[]any{oldPwdHash, oldPwdSalt, now},
		},
		{
			`INSERT INTO admin_sessions (token_hash, created_at, expires_at, revoked) VALUES ('sess-revoked-in-v2', ?, '2027-12-31T00:00:00Z', 0), ('sess-revoked-in-v1', ?, '2027-12-31T00:00:00Z', 1)`,
			[]any{now, now},
		},
		{
			`INSERT INTO gateway_keys (id, name, key_hash, key_prefix, key_encrypted, scopes_json, rate_limit_rpm, enabled, created_at) VALUES ('gk-s62', '旧密钥', 'hash-gk-s62', 'sk-nexus-FAKE', ?, '["chat"]', 60, 1, ?)`,
			[]any{oldKeyEnc, now},
		},
		{
			`INSERT INTO accounts (id, alias, email, tier, role, status, credentials_encrypted, created_at, updated_at) VALUES ('acc-s62', 'OldAcc', 's62@example.invalid', 'pro', 'compute', 'active', ?, ?, ?)`,
			[]any{oldAccCred, now, now},
		},
		{
			`INSERT INTO oauth_pkce_sessions (session_id, state, code_verifier, code_challenge, payload_json, consumed, expires_at, created_at) VALUES ('pkce-s62', 'state-s62', 'ver-s62', 'chal-s62', '{}', 0, '2027-12-31T00:00:00Z', ?)`,
			[]any{now},
		},
	} {
		if _, err := v1Store.SQL.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	_ = v1Store.Close()

	// 首次迁移。
	if rep1, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir}); err != nil || !rep1.IntegrityOK {
		t.Fatalf("首次迁移失败: rep=%+v err=%v", rep1, err)
	}

	// 二代运行期发生安全变更：吊销会话、修改管理员新口令、禁用密钥、轮换账号新令牌、消费 PKCE 会话。
	newPwdHash, newPwdSalt, _ := core.HashPassword("V2-New-Rotated-Pass-999!", "")
	newAccCred, _ := v2Vault.Encrypt(`{"refresh_token":"FAKE-V2-NEW-ROTATED-TOKEN"}`)
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE admin_auth SET password_hash = ?, password_salt = ? WHERE id = 1`, []any{newPwdHash, newPwdSalt}},
		{`UPDATE admin_sessions SET revoked = 1 WHERE token_hash = 'sess-revoked-in-v2'`, nil},
		{`UPDATE admin_sessions SET revoked = 0 WHERE token_hash = 'sess-revoked-in-v1'`, nil},
		{`UPDATE gateway_keys SET enabled = 0 WHERE id = 'gk-s62'`, nil},
		{`UPDATE accounts SET credentials_encrypted = ? WHERE id = 'acc-s62'`, []any{newAccCred}},
		{`UPDATE oauth_pkce_sessions SET consumed = 1 WHERE session_id = 'pkce-s62'`, nil},
	} {
		if _, err := v2Store.SQL.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}

	// 重复执行 migrate-v1。
	rep2, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir})
	if err != nil || !rep2.IntegrityOK {
		t.Fatalf("重复执行 migrate-v1 必须安全幂等通过: rep=%+v err=%v", rep2, err)
	}

	// 1. 已吊销会话绝不可复活；源库已吊销会话单调同步为 1。
	var revV2, revV1 int
	_ = v2Store.SQL.QueryRowContext(ctx, `SELECT revoked FROM admin_sessions WHERE token_hash='sess-revoked-in-v2'`).Scan(&revV2)
	_ = v2Store.SQL.QueryRowContext(ctx, `SELECT revoked FROM admin_sessions WHERE token_hash='sess-revoked-in-v1'`).Scan(&revV1)
	if revV2 != 1 {
		t.Fatalf("安全事故：重复导入复活了二代已吊销管理员会话（revoked=%d）", revV2)
	}
	if revV1 != 1 {
		t.Fatalf("源库已吊销会话应单调同步为 revoked=1，实际 %d", revV1)
	}

	// 2. 新管理员口令绝不可被回退为旧口令。
	authSvc := auth.NewService(v2Store, 24)
	if _, _, _, err := authSvc.Login(ctx, "V2-New-Rotated-Pass-999!", "127.0.0.1"); err != nil {
		t.Fatalf("安全事故：重复导入回退了二代管理员新口令: %v", err)
	}
	if _, _, _, err := authSvc.Login(ctx, "V1-Old-Admin-Pass-123!", "127.0.0.1"); err == nil {
		t.Fatal("安全事故：一代旧管理员口令被重导恢复可用")
	}

	// 3. 已禁用密钥绝不可复启。
	var enabled int
	_ = v2Store.SQL.QueryRowContext(ctx, `SELECT enabled FROM gateway_keys WHERE id='gk-s62'`).Scan(&enabled)
	if enabled != 0 {
		t.Fatalf("安全事故：重复导入复启了已禁用网关密钥（enabled=%d）", enabled)
	}

	// 4. 二代轮换的新账号令牌绝不可被旧令牌覆盖。
	var gotAccCred string
	_ = v2Store.SQL.QueryRowContext(ctx, `SELECT credentials_encrypted FROM accounts WHERE id='acc-s62'`).Scan(&gotAccCred)
	plainAcc, err := v2Vault.Decrypt(gotAccCred)
	if err != nil || !strings.Contains(plainAcc, "FAKE-V2-NEW-ROTATED-TOKEN") {
		t.Fatalf("安全事故：重复导入回退了二代账号新令牌: plain=%q err=%v", plainAcc, err)
	}

	// 5. 已消费 PKCE 会话绝不可复活。
	var consumed int
	_ = v2Store.SQL.QueryRowContext(ctx, `SELECT consumed FROM oauth_pkce_sessions WHERE session_id='pkce-s62'`).Scan(&consumed)
	if consumed != 1 {
		t.Fatalf("安全事故：重复导入复活了已消费 PKCE 会话（consumed=%d）", consumed)
	}
}

func TestS62MigrateV1HardeningININullPKAndControlChar(t *testing.T) {
	ctx := context.Background()

	// 1. parseKeyringPassINI 兼容 UTF-8 BOM、冒号分隔符与多行值中间注释行。
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "keyring_pass.cfg")
	iniContent := "\xef\xbb\xbf[google-colab-cli]\noauth_token: PART1\n# 中间注释行\n  PART2\n; 另一注释行\n\tPART3\n"
	if err := os.WriteFile(cfgPath, []byte(iniContent), 0o600); err != nil {
		t.Fatal(err)
	}
	val, ok, err := parseKeyringPassINI(cfgPath, "google-colab-cli", "oauth_token")
	if err != nil || !ok || val != "PART1PART2PART3" {
		t.Fatalf("parseKeyringPassINI 未正确解析 BOM/冒号/多行注释: ok=%v val=%q err=%v", ok, val, err)
	}

	// 2. resolveAccountProfileDir 拒绝 NUL 字节与控制字符。
	if got, err := resolveAccountProfileDir(tmp, "acc-1", "acc1\x00evil"); err == nil {
		t.Fatalf("resolveAccountProfileDir 应拒绝含 NUL 字节的路径，实际返回 %q", got)
	}

	// 3. SQLite 源表主键为 NULL 时明确报错中止，严禁破坏幂等。
	v1Dir := t.TempDir()
	srcDB, err := sql.Open("sqlite", filepath.Join(v1Dir, "nexus.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srcDB.ExecContext(ctx, `
		CREATE TABLE pool_nodes (id TEXT PRIMARY KEY, status TEXT, created_at TEXT, updated_at TEXT);
		INSERT INTO pool_nodes VALUES (NULL, 'stopped', '', '');
	`); err != nil {
		t.Fatal(err)
	}
	_ = srcDB.Close()
	v2Store, err := db.Open(ctx, filepath.Join(t.TempDir(), "v2.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer v2Store.Close()
	v2Vault := core.NewVaultWithSecret(t.TempDir(), "FAKE-S62-NULLPK")
	if _, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir}); err == nil {
		t.Fatal("源表存在 NULL 主键行时必须明确报错中止")
	}
}
