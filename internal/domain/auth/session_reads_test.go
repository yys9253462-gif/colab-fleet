package auth

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAuthReadsWithWriterOccupied(t *testing.T) {
	ctx := context.Background()
	svc := openTestAuthService(t)
	token, _, err := svc.SetupAdmin(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.store.SQL.ExecContext(ctx, `INSERT OR REPLACE INTO system_settings (key, value_json, updated_at)
		VALUES ('runtime_mode', '"simulation"', CURRENT_TIMESTAMP), ('site_title', '"演练面板"', CURRENT_TIMESTAMP)`)
	if err != nil {
		t.Fatal(err)
	}
	// 持有 SQLite 唯一的写连接，模拟后台事务。已提交的登录状态仍能从 WAL 的读连接读取。
	tx, err := svc.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	st, err := svc.Status(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Authenticated || st.SessionCount != 1 || st.Mode != "simulation" || st.SiteTitle != "演练面板" {
		t.Fatalf("写连接占用期间的登录状态不完整：%+v", st)
	}
	items, err := svc.ListSessions(ctx, token)
	if err != nil || len(items) != 1 || !items[0].IsCurrent {
		t.Fatalf("查询当前设备失败：数量 %d，错误 %v", len(items), err)
	}
}

func TestLoginReadsSetupStateWithWriterOccupied(t *testing.T) {
	ctx := context.Background()
	svc := openTestAuthService(t)
	tx, err := svc.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, _, _, err = svc.Login(ctx, t.Name(), "local")
	if !errors.Is(err, ErrNotInitialized) {
		t.Fatalf("首次设置前登录应提示尚未初始化，实际错误 %v", err)
	}
}

func TestStatusReportsSessionReadError(t *testing.T) {
	ctx := context.Background()
	svc := openTestAuthService(t)
	token, _, err := svc.SetupAdmin(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.store.SQL.ExecContext(ctx, `ALTER TABLE admin_sessions RENAME TO offline_sessions`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Status(ctx, token); err == nil {
		t.Error("读取会话表失败时应返回错误，以便客户端保留登录态")
	}
	if _, err := svc.store.SQL.ExecContext(ctx, `ALTER TABLE offline_sessions RENAME TO admin_sessions`); err != nil {
		t.Fatal(err)
	}
	if st, err := svc.Status(ctx, token); err != nil || !st.Authenticated || st.SessionCount != 1 {
		t.Fatalf("会话表恢复后应仍保持登录，状态 %+v，错误 %v", st, err)
	}
}

func TestStatusReportsSessionCountError(t *testing.T) {
	ctx := context.Background()
	svc := openTestAuthService(t)
	token, _, err := svc.SetupAdmin(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	// 当前会话可以正常查询，读取另一行时由测试视图报告数据错误。
	for _, stmt := range []string{
		`ALTER TABLE admin_sessions RENAME TO stored_sessions`,
		`CREATE VIEW admin_sessions AS SELECT token_hash, expires_at,
			CASE WHEN token_hash = 'broken-row' THEN json_extract('invalid', '$') ELSE revoked END AS revoked
			FROM stored_sessions`,
		`INSERT INTO stored_sessions (token_hash, created_at, expires_at, revoked)
			VALUES ('broken-row', '2020-01-01T00:00:00Z', '9999-01-01T00:00:00Z', 0)`,
	} {
		if _, err := svc.store.SQL.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := svc.VerifySession(ctx, token); !ok || err != nil {
		t.Fatalf("当前会话应可正常读取，实际错误 %v", err)
	}
	if _, err := svc.Status(ctx, token); err == nil {
		t.Error("有效会话计数失败时应返回错误")
	}
}
