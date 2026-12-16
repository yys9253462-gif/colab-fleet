// 本文件验证统一修复波次 2A（审计报告 #1664）账号域全部 12 项缺陷（6 P1 + 6 P2）的行为回归测试。
package accounts

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestA45P1_1_UpdateEmailAndCredsRejectsInflightSync 验证换绑邮箱或覆写凭据时推进同步版本号并校验邮箱一致，拦截在途旧同步回写。
func TestA45P1_1_UpdateEmailAndCredsRejectsInflightSync(t *testing.T) {
	t.Run("换绑邮箱推进同步版本并拦截在途旧同步", func(t *testing.T) {
		ctx := t.Context()
		var svc *Service
		var accID string
		var updateErr error
		var once sync.Once
		fx := stagedSyncResponse{
			balance: 42.5,
			rate:    2.73,
			nodes:   []colab.ListedAssignment{{Endpoint: "ep-old-owner-gpu", Accelerator: "L4"}},
			wait: func(waitCtx context.Context) error {
				once.Do(func() {
					newEmail := "new-owner@example.invalid"
					_, updateErr = svc.UpdateAccount(waitCtx, accID, AccountUpdateInput{Email: &newEmail}, "admin")
				})
				return nil
			},
		}
		var store *db.Store
		svc, store, _, _ = newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) { return fx, nil }))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:           "换绑竞态测试号",
			Email:           "old-owner@example.invalid",
			Tier:            "pro",
			Role:            "compute",
			CUBalance:       100,
			CredentialsJSON: map[string]any{"access_token": "FAKE-OLD-TOK-TEST-ONLY", "expires_at": formatISOUTC(svc.now().Add(time.Hour))},
		}, "admin")
		if err != nil {
			t.Fatalf("创建测试账号失败: %v", err)
		}
		accID = acc.ID

		if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
			t.Fatalf("在途同步返回意外错误: %v", err)
		}
		if updateErr != nil {
			t.Fatalf("同步期间换绑邮箱失败: %v", updateErr)
		}

		var nodeCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE account_id=?`, acc.ID).Scan(&nodeCount); err != nil {
			t.Fatalf("查询节点数失败: %v", err)
		}
		if nodeCount != 0 {
			t.Fatalf("换绑后在途旧同步不得将旧身份云卡写回新账号，实际节点数=%d", nodeCount)
		}

		var bal float64
		var syncRev, appliedRev int64
		var observedAt, invObs sql.NullString
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT cu_balance, sync_revision, sync_applied_revision, last_cu_observed_at, inventory_observation FROM accounts WHERE id=?`,
			acc.ID,
		).Scan(&bal, &syncRev, &appliedRev, &observedAt, &invObs); err != nil {
			t.Fatalf("查询账号状态失败: %v", err)
		}
		if bal != 100 {
			t.Fatalf("在途旧同步不得覆写新身份余额，期望=100 实际=%.4f", bal)
		}
		if observedAt.Valid && strings.TrimSpace(observedAt.String) != "" {
			t.Fatalf("在途旧同步不得写入官方余额观测时间，实际=%q", observedAt.String)
		}
		if invObs.Valid && strings.TrimSpace(invObs.String) != "" {
			t.Fatalf("在途旧同步不得写入库存观测快照，实际=%q", invObs.String)
		}
		if syncRev < 2 || appliedRev != syncRev {
			t.Fatalf("换绑后必须同步推进 sync_revision 与 sync_applied_revision，实际 sync_revision=%d sync_applied_revision=%d", syncRev, appliedRev)
		}
	})

	t.Run("覆写凭据推进同步版本并拦截在途旧同步与错误落盘", func(t *testing.T) {
		ctx := t.Context()
		var svc *Service
		var accID string
		var updateErr error
		var once sync.Once
		fx := stagedSyncResponse{
			balance: 15,
			failure: errors.New("旧凭据上游认证失败"),
			wait: func(waitCtx context.Context) error {
				once.Do(func() {
					_, updateErr = svc.UpdateAccount(waitCtx, accID, AccountUpdateInput{
						CredentialsJSON: map[string]any{"access_token": "FAKE-NEW-TOK-TEST-ONLY", "expires_at": formatISOUTC(svc.now().Add(time.Hour))},
					}, "admin")
				})
				return nil
			},
		}
		var store *db.Store
		svc, store, _, _ = newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) { return fx, nil }))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:           "覆写凭据竞态号",
			Email:           "creds-race@example.invalid",
			Tier:            "pro",
			Role:            "compute",
			CUBalance:       88,
			CredentialsJSON: map[string]any{"access_token": "FAKE-OLD-TOK-TEST-ONLY", "expires_at": formatISOUTC(svc.now().Add(time.Hour))},
		}, "admin")
		if err != nil {
			t.Fatalf("创建测试账号失败: %v", err)
		}
		accID = acc.ID

		_, syncErr := svc.SyncAccount(ctx, acc.ID, "admin")
		if syncErr == nil {
			t.Fatal("预期模拟上游失败返回错误")
		}
		if updateErr != nil {
			t.Fatalf("覆写凭据失败: %v", updateErr)
		}
		var lastErr sql.NullString
		var syncRev, appliedRev int64
		if err := store.Reader().QueryRowContext(ctx, `SELECT last_error, sync_revision, sync_applied_revision FROM accounts WHERE id=?`, acc.ID).Scan(&lastErr, &syncRev, &appliedRev); err != nil {
			t.Fatalf("读取账号失败: %v", err)
		}
		if lastErr.Valid && strings.TrimSpace(lastErr.String) != "" {
			t.Fatalf("旧凭据同步失败不得污染新凭据的 last_error，实际=%q", lastErr.String)
		}
		if syncRev < 2 || appliedRev != syncRev {
			t.Fatalf("覆写凭据必须同步推进版本号，实际 sync_revision=%d sync_applied_revision=%d", syncRev, appliedRev)
		}
	})

	t.Run("主事务兜底校验邮箱一致即使版本号未推进也拒收旧快照", func(t *testing.T) {
		ctx := t.Context()
		var store *db.Store
		var accID string
		var once sync.Once
		fx := stagedSyncResponse{
			balance: 9,
			rate:    1.96,
			nodes:   []colab.ListedAssignment{{Endpoint: "ep-bypass-rev", Accelerator: "T4"}},
			wait: func(waitCtx context.Context) error {
				once.Do(func() {
					_, _ = store.SQL.ExecContext(waitCtx, `UPDATE accounts SET email='tampered-direct@example.invalid' WHERE id=?`, accID)
				})
				return nil
			},
		}
		var svc *Service
		svc, store, _, _ = newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) { return fx, nil }))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:           "兜底邮箱校验号",
			Email:           "origin-direct@example.invalid",
			Tier:            "pro",
			Role:            "compute",
			CUBalance:       77,
			CredentialsJSON: map[string]any{"access_token": "FAKE-TOK-TEST-ONLY", "expires_at": formatISOUTC(svc.now().Add(time.Hour))},
		}, "admin")
		if err != nil {
			t.Fatalf("创建测试账号失败: %v", err)
		}
		accID = acc.ID

		if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
			t.Fatalf("同步返回意外错误: %v", err)
		}
		var nodeCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE account_id=?`, acc.ID).Scan(&nodeCount); err != nil {
			t.Fatalf("查询节点失败: %v", err)
		}
		if nodeCount != 0 {
			t.Fatalf("邮箱已变化时主事务兜底必须拒收旧快照，实际节点数=%d", nodeCount)
		}
		var bal float64
		if err := store.Reader().QueryRowContext(ctx, `SELECT cu_balance FROM accounts WHERE id=?`, acc.ID).Scan(&bal); err != nil {
			t.Fatalf("查询余额失败: %v", err)
		}
		if bal != 77 {
			t.Fatalf("邮箱已变化时余额不得被覆写，期望=77 实际=%.4f", bal)
		}
	})

	t.Run("仅修改备注不推进同步版本且不打断在途正常同步", func(t *testing.T) {
		ctx := t.Context()
		var svc *Service
		var accID string
		var updateErr error
		var once sync.Once
		fx := stagedSyncResponse{
			balance: 66,
			rate:    1.96,
			nodes:   []colab.ListedAssignment{{Endpoint: "ep-note-only", Accelerator: "T4"}},
			wait: func(waitCtx context.Context) error {
				once.Do(func() {
					note := "仅修改备注不涉及身份变化"
					_, updateErr = svc.UpdateAccount(waitCtx, accID, AccountUpdateInput{Note: &note}, "admin")
				})
				return nil
			},
		}
		var store *db.Store
		svc, store, _, _ = newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) { return fx, nil }))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:           "备注对照号",
			Email:           "note-only@example.invalid",
			Tier:            "pro",
			Role:            "compute",
			CUBalance:       100,
			CredentialsJSON: map[string]any{"access_token": "FAKE-NOTE-TOK-TEST-ONLY", "expires_at": formatISOUTC(svc.now().Add(time.Hour))},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		accID = acc.ID

		if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
			t.Fatalf("正常同步失败: %v", err)
		}
		if updateErr != nil {
			t.Fatalf("同步期间修改备注失败: %v", updateErr)
		}
		var nodeCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE account_id=? AND colab_endpoint='ep-note-only'`, acc.ID).Scan(&nodeCount); err != nil {
			t.Fatal(err)
		}
		if nodeCount != 1 {
			t.Fatalf("仅改备注不应打断在途同步写入云卡，实际节点数=%d", nodeCount)
		}
	})
}

// TestA45P1_2_OAuthBoundUpdateBlocksCredentialsJSON 验证已绑定开放授权的非命令行账号局部更新拦截 credentials_json。
func TestA45P1_2_OAuthBoundUpdateBlocksCredentialsJSON(t *testing.T) {
	ctx := t.Context()
	svc, store, _, _ := newTestEnv(t, core.ModeLive)
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:           "普通开放授权号",
		Email:           "oauth-non-cli@example.invalid",
		Tier:            "pro",
		Role:            "compute",
		CredentialsJSON: map[string]any{"access_token": "FAKE-ORIG-OAUTH-TEST-ONLY", "mode": "live"},
	}, "admin")
	if err != nil {
		t.Fatalf("创建测试账号失败: %v", err)
	}
	if _, err := store.SQL.ExecContext(ctx,
		`INSERT INTO google_account_bindings(account_id, mode, email_key, google_subject_hash) VALUES(?, 'live', ?, ?)`,
		acc.ID, strings.ToLower(acc.Email), core.HashToken("fake-sub-oauth-non-cli"),
	); err != nil {
		t.Fatalf("写入开放授权绑定失败: %v", err)
	}
	var beforeEnc string
	if err := store.Reader().QueryRowContext(ctx, `SELECT credentials_encrypted FROM accounts WHERE id=?`, acc.ID).Scan(&beforeEnc); err != nil {
		t.Fatalf("读取原密文失败: %v", err)
	}

	_, err = svc.UpdateAccount(ctx, acc.ID, AccountUpdateInput{
		CredentialsJSON: map[string]any{"access_token": "FAKE-OTHER-USER-TEST-ONLY", "mode": "simulation"},
	}, "admin")
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("已绑定开放授权的非命令行账号局部更新凭据必须返回 ErrConflict，实际=%v", err)
	}

	var afterEnc string
	if err := store.Reader().QueryRowContext(ctx, `SELECT credentials_encrypted FROM accounts WHERE id=?`, acc.ID).Scan(&afterEnc); err != nil {
		t.Fatalf("读取更新后密文失败: %v", err)
	}
	if afterEnc != beforeEnc {
		t.Fatal("拦截失败后账号凭据密文不得被修改")
	}
}

// pgRewriteConnector 在内存测试中包装 SQLite 驱动，用于拦截 PostgreSQL 方言下实际发出的原始 SQL，
// 并将 PostgreSQL 专属行锁与咨询锁子句透明降级后交由底层 SQLite 执行。
type pgRewriteConnector struct {
	base    driver.Connector
	mu      *sync.Mutex
	queries *[]string
}

func (c *pgRewriteConnector) Connect(ctx context.Context) (driver.Conn, error) {
	raw, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &pgRewriteConn{Conn: raw, mu: c.mu, queries: c.queries}, nil
}

func (c *pgRewriteConnector) Driver() driver.Driver { return c.base.Driver() }

type pgRewriteConn struct {
	driver.Conn
	mu      *sync.Mutex
	queries *[]string
}

func (c *pgRewriteConn) rewrite(query string) (string, bool) {
	c.mu.Lock()
	*c.queries = append(*c.queries, query)
	c.mu.Unlock()
	if strings.Contains(query, "pg_advisory_xact_lock") {
		return "SELECT 1", true
	}
	q := strings.ReplaceAll(query, " FOR NO KEY UPDATE OF accounts", "")
	q = strings.ReplaceAll(q, " FOR SHARE", "")
	return q, false
}

func (c *pgRewriteConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	q, isLock := c.rewrite(query)
	if isLock {
		return driver.RowsAffected(0), nil
	}
	if ec, ok := c.Conn.(driver.ExecerContext); ok {
		return ec.ExecContext(ctx, q, args)
	}
	return nil, driver.ErrSkip
}

func (c *pgRewriteConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, isLock := c.rewrite(query)
	if isLock {
		args = nil
	}
	if qc, ok := c.Conn.(driver.QueryerContext); ok {
		return qc.QueryContext(ctx, q, args)
	}
	return nil, driver.ErrSkip
}

func (c *pgRewriteConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	q, _ := c.rewrite(query)
	if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return pc.PrepareContext(ctx, q)
	}
	return c.Conn.Prepare(q)
}

func (c *pgRewriteConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if bt, ok := c.Conn.(driver.ConnBeginTx); ok {
		return bt.BeginTx(ctx, opts)
	}
	return c.Conn.Begin()
}

type stubDriverConnector struct {
	drv driver.Driver
	dsn string
}

func (s stubDriverConnector) Connect(context.Context) (driver.Conn, error) { return s.drv.Open(s.dsn) }
func (s stubDriverConnector) Driver() driver.Driver                      { return s.drv }

// TestA45P1_3_StorageBindingUsesForShareOnPostgres 验证存储号绑定校验与导入回填在 PostgreSQL 下加 FOR SHARE 行锁且无聚合函数。
func TestA45P1_3_StorageBindingUsesForShareOnPostgres(t *testing.T) {
	ctx := t.Context()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "pg_dialect_intercept.db")
	// 先借用 db.Open 初始化完整表结构。
	initStore, err := db.Open(ctx, dbPath, "")
	if err != nil {
		t.Fatalf("初始化测试库失败: %v", err)
	}
	sqliteDrv := initStore.SQL.Driver()
	_ = initStore.Close()

	var mu sync.Mutex
	var queries []string
	interceptDB := sql.OpenDB(&pgRewriteConnector{
		base:    stubDriverConnector{drv: sqliteDrv, dsn: dbPath},
		mu:      &mu,
		queries: &queries,
	})
	interceptDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = interceptDB.Close() })

	pgStore := &db.Store{SQL: interceptDB, Dialect: db.DialectPostgres, ReadSQL: interceptDB}
	vault := core.NewVaultWithSecret(filepath.Join(tmpDir, "vault"), "FAKE-VAULT-SECRET-TEST-ONLY")
	b := bus.NewMemoryBus()
	t.Cleanup(func() { _ = b.Close() })
	svc := NewService(pgStore, vault, b, core.Settings{
		Mode:                        core.ModeSimulation,
		DataDir:                     tmpDir,
		BillingReconcileIntervalSec: 900,
	})

	storageAcc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "主存储号",
		Email: "pg-storage@example.invalid",
		Role:  "hybrid",
	}, "admin")
	if err != nil {
		t.Fatalf("创建存储号失败: %v", err)
	}

	resetQueries := func() {
		mu.Lock()
		queries = nil
		mu.Unlock()
	}
	assertStorageForShare := func(stage string) {
		t.Helper()
		mu.Lock()
		snapshot := append([]string(nil), queries...)
		mu.Unlock()
		found := false
		for _, q := range snapshot {
			upper := strings.ToUpper(q)
			if strings.Contains(upper, "ROLE IN ('STORAGE','HYBRID')") {
				if strings.Contains(upper, "COUNT(") {
					t.Fatalf("%s 在 PostgreSQL 下存储号校验不得使用聚合函数 COUNT(): %s", stage, q)
				}
				if !strings.Contains(upper, "FOR SHARE") {
					t.Fatalf("%s 在 PostgreSQL 下存储号校验缺少 FOR SHARE 行锁: %s", stage, q)
				}
				found = true
			}
		}
		if !found {
			t.Fatalf("%s 未捕获到存储号角色校验查询，全部查询=%v", stage, snapshot)
		}
	}

	// 1. CreateAccount 绑定存储号
	resetQueries()
	computeAcc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:            "算力号一",
		Email:            "pg-compute-1@example.invalid",
		Role:             "compute",
		StorageAccountID: &storageAcc.ID,
	}, "admin")
	if err != nil {
		t.Fatalf("CreateAccount 绑定存储号失败: %v", err)
	}
	assertStorageForShare("CreateAccount")

	// 2. UpdateAccount 绑定存储号
	resetQueries()
	if _, err := svc.UpdateAccount(ctx, computeAcc.ID, AccountUpdateInput{StorageAccountID: &storageAcc.ID}, "admin"); err != nil {
		t.Fatalf("UpdateAccount 绑定存储号失败: %v", err)
	}
	assertStorageForShare("UpdateAccount")

	// 3. StartOAuthPKCE 绑定存储号
	resetQueries()
	if _, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{
		Alias:            "授权算力号",
		Email:            "pg-pkce@example.invalid",
		Role:             "compute",
		StorageAccountID: &storageAcc.ID,
	}, "admin"); err != nil {
		t.Fatalf("StartOAuthPKCE 绑定存储号失败: %v", err)
	}
	assertStorageForShare("StartOAuthPKCE")

	// 4. importTransferRows 按 StorageEmail 回填存储绑定
	resetQueries()
	impOut, _, err := svc.importTransferRows(ctx, []transferAccount{{
		Alias:        "导入算力号",
		Email:        "pg-imported@example.invalid",
		Tier:         "free",
		Role:         "compute",
		Status:       "active",
		StorageEmail: storageAcc.Email,
	}})
	if err != nil || impOut.Created != 1 || len(impOut.Warnings) != 0 {
		t.Fatalf("导入回填存储绑定失败: out=%+v err=%v", impOut, err)
	}
	assertStorageForShare("importTransferRows")

	var boundID sql.NullString
	if err := pgStore.Reader().QueryRowContext(ctx, `SELECT storage_account_id FROM accounts WHERE email=?`, "pg-imported@example.invalid").Scan(&boundID); err != nil {
		t.Fatalf("查询导入后存储绑定失败: %v", err)
	}
	if !boundID.Valid || boundID.String != storageAcc.ID {
		t.Fatalf("导入账号存储绑定不正确，期望=%s 实际=%+v", storageAcc.ID, boundID)
	}
}

// TestA45P1_4_DeleteAccountBlocksCancelledUnfinishedRacerTasks 验证账号删除保护覆盖已取消但尚未收尾的抢卡任务及未结清认领记录。
func TestA45P1_4_DeleteAccountBlocksCancelledUnfinishedRacerTasks(t *testing.T) {
	ctx := t.Context()
	svc, store, _, _ := newTestEnv(t, core.ModeLive)

	mkAcc := func(alias, email string) *AccountOut {
		t.Helper()
		a, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: alias, Email: email, Role: "compute"}, "admin")
		if err != nil {
			t.Fatalf("创建账号失败: %v", err)
		}
		return a
	}

	// 场景 A：指定账号列表的收尾态取消任务（status='cancelled' AND finished_at IS NULL）必须拦截删除。
	accA := mkAcc("收尾指定号", "drain-explicit@example.invalid")
	idsJSON, _ := json.Marshal([]string{accA.ID})
	if _, err := store.SQL.ExecContext(ctx,
		`INSERT INTO racer_tasks(id, name, status, account_ids_json, mode, created_at, finished_at) VALUES('task-drain-a', '收尾测试A', 'cancelled', ?, 'live', '2026-12-15T10:00:00Z', NULL)`,
		string(idsJSON),
	); err != nil {
		t.Fatalf("插入收尾任务失败: %v", err)
	}
	if err := svc.DeleteAccount(ctx, accA.ID, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("存在未收尾已取消抢卡任务时必须拦截删号，实际=%v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET finished_at='2026-12-15T10:05:00Z' WHERE id='task-drain-a'`); err != nil {
		t.Fatalf("标记任务收尾完成失败: %v", err)
	}
	if err := svc.DeleteAccount(ctx, accA.ID, "admin"); err != nil {
		t.Fatalf("收尾完成后应允许删除账号，实际=%v", err)
	}

	// 场景 B：先将账号置为 paused 绕过 eligible，但收尾态全池任务在 winner_account_id 中仍指向该账号。
	accB := mkAcc("收尾胜卡号", "drain-winner@example.invalid")
	paused := "paused"
	if _, err := svc.UpdateAccount(ctx, accB.ID, AccountUpdateInput{Status: &paused}, "admin"); err != nil {
		t.Fatalf("暂停账号 B 失败: %v", err)
	}
	if _, err := store.SQL.ExecContext(ctx,
		`INSERT INTO racer_tasks(id, name, status, account_ids_json, winner_account_id, mode, created_at, finished_at) VALUES('task-drain-b', '收尾测试B', 'cancelled', '[]', ?, 'live', '2026-12-15T10:00:00Z', NULL)`,
		accB.ID,
	); err != nil {
		t.Fatalf("插入 winner_account_id 收尾任务失败: %v", err)
	}
	if err := svc.DeleteAccount(ctx, accB.ID, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("winner_account_id 未结清的收尾任务必须拦截删号（即使账号已暂停），实际=%v", err)
	}
	_, _ = store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET finished_at='2026-12-15T10:05:00Z' WHERE id='task-drain-b'`)
	if err := svc.DeleteAccount(ctx, accB.ID, "admin"); err != nil {
		t.Fatalf("winner 任务结束后应允许删号，实际=%v", err)
	}

	// 场景 C：账号已暂停，收尾态全池任务在 review_json.Owned 或 review_json.Accounts 中存在未结清认领。
	accC1 := mkAcc("待认领胜卡号", "drain-owned@example.invalid")
	accC2 := mkAcc("待复核认领号", "drain-claims@example.invalid")
	for _, a := range []*AccountOut{accC1, accC2} {
		if _, err := svc.UpdateAccount(ctx, a.ID, AccountUpdateInput{Status: &paused}, "admin"); err != nil {
			t.Fatalf("暂停账号失败: %v", err)
		}
	}
	reviewPayload, _ := json.Marshal(map[string]any{
		"Owned": map[string]any{
			"AccountID": accC1.ID,
			"Claim":     map[string]any{"Endpoint": "ep-pending-winner"},
		},
		"Accounts": map[string]any{
			accC2.ID: map[string]any{
				"Claims": []map[string]any{{"Endpoint": "ep-in-review"}},
			},
		},
	})
	if _, err := store.SQL.ExecContext(ctx,
		`INSERT INTO racer_tasks(id, name, status, account_ids_json, review_json, mode, created_at, finished_at) VALUES('task-drain-c', '收尾测试C', 'cancelled', '[]', ?, 'live', '2026-12-15T10:00:00Z', NULL)`,
		string(reviewPayload),
	); err != nil {
		t.Fatalf("插入 review_json 收尾任务失败: %v", err)
	}
	if err := svc.DeleteAccount(ctx, accC1.ID, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("review_json.Owned 未结清时必须拦截删号，实际=%v", err)
	}
	if err := svc.DeleteAccount(ctx, accC2.ID, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("review_json.Accounts 含未结清认领时必须拦截删号，实际=%v", err)
	}
	_, _ = store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET finished_at='2026-12-15T10:05:00Z' WHERE id='task-drain-c'`)
	if err := svc.DeleteAccount(ctx, accC1.ID, "admin"); err != nil {
		t.Fatalf("任务结束后应允许删除 accC1，实际=%v", err)
	}
	if err := svc.DeleteAccount(ctx, accC2.ID, "admin"); err != nil {
		t.Fatalf("任务结束后应允许删除 accC2，实际=%v", err)
	}
}

// TestA45P1_5_ExpiredCLIEnvWithStaleLeaseDoesNotBlockRecreate 验证已过期命令行环境即便仍有残留租约锁也不阻断同名重建，同时真正临期持锁环境仍被保护。
func TestA45P1_5_ExpiredCLIEnvWithStaleLeaseDoesNotBlockRecreate(t *testing.T) {
	ctx := t.Context()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)

	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))

	oldEnv, err := svc.startCLIEnvironment(ctx, "same-alias")
	if err != nil {
		t.Fatalf("首次创建命令行环境失败: %v", err)
	}
	// 将旧环境置为已过期，并模拟外部终端仍持有 .login.lock 租约锁。
	if _, err := store.SQL.ExecContext(ctx,
		`UPDATE cli_account_environments SET expires_at=? WHERE id=?`,
		formatISOUTC(now.Add(-5*time.Minute)), oldEnv.EnvironmentID,
	); err != nil {
		t.Fatalf("设置过期时间失败: %v", err)
	}
	lockPath := filepath.Join(svc.settings.DataDir, "cli_profiles", oldEnv.EnvironmentID+".login.lock")
	staleLease, locked, err := colab.TryCLIEnvironmentLease(lockPath)
	if err != nil || !locked {
		t.Fatalf("持有旧环境租约锁失败: locked=%v err=%v", locked, err)
	}
	defer staleLease.Close()

	recreated, err := svc.startCLIEnvironment(ctx, "same-alias")
	if err != nil {
		t.Fatalf("已过期环境的残留锁不得阻断同名重建，实际报错: %v", err)
	}
	if recreated.EnvironmentID == oldEnv.EnvironmentID {
		t.Fatalf("重建后应生成新环境编号，实际仍复用了旧编号=%s", recreated.EnvironmentID)
	}
	var oldStatus string
	if err := store.Reader().QueryRowContext(ctx, `SELECT result_status FROM cli_account_environments WHERE id=?`, oldEnv.EnvironmentID).Scan(&oldStatus); err != nil {
		t.Fatalf("查询旧环境状态失败: %v", err)
	}
	if oldStatus != "expired" {
		t.Fatalf("旧过期环境状态必须置为 expired 以释放别名，实际=%q", oldStatus)
	}

	// 验证真正临期（0 < 剩余 < 1 分钟）且持锁的环境仍被保护，返回 ErrConflict。
	if _, err := store.SQL.ExecContext(ctx,
		`UPDATE cli_account_environments SET expires_at=? WHERE id=?`,
		formatISOUTC(now.Add(30*time.Second)), recreated.EnvironmentID,
	); err != nil {
		t.Fatalf("设置临期时间失败: %v", err)
	}
	shortLock := filepath.Join(svc.settings.DataDir, "cli_profiles", recreated.EnvironmentID+".login.lock")
	activeLease, locked, err := colab.TryCLIEnvironmentLease(shortLock)
	if err != nil || !locked {
		t.Fatalf("持有临期环境锁失败: locked=%v err=%v", locked, err)
	}
	defer activeLease.Close()
	if _, err := svc.startCLIEnvironment(ctx, "same-alias"); !errors.Is(err, ErrConflict) {
		t.Fatalf("真正临期且正在登录的环境仍须拦截重建，实际=%v", err)
	}
}

type secretCheckingOAuthFixture struct {
	OAuthAPI
	mu            sync.Mutex
	seenSecrets   []string
	requireSecret string
	clock         func() time.Time
	seq           int
}

func (f *secretCheckingOAuthFixture) RefreshToken(_ context.Context, refreshToken, tokenURI, clientID, clientSecret string) (*colab.TokenResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seenSecrets = append(f.seenSecrets, clientSecret)
	if f.requireSecret != "" && strings.TrimSpace(clientSecret) != f.requireSecret {
		return nil, fmt.Errorf("%w：缺少客户端密钥（收到=%q）", colab.ErrAuth, clientSecret)
	}
	f.seq++
	return &colab.TokenResponse{
		AccessToken:  fmt.Sprintf("FAKE-REFRESHED-AT-%d-TEST-ONLY", f.seq),
		RefreshToken: refreshToken,
		ExpiresAt:    f.clock().Add(time.Hour),
	}, nil
}

// TestA45P1_6_RefreshKeepsAccountClientSecretWhenSiteSecretEmpty 验证站点密钥为空时刷新令牌保留账号自带的 client_secret。
func TestA45P1_6_RefreshKeepsAccountClientSecretWhenSiteSecretEmpty(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	siteClientID := "FAKE-SITE-CLIENT-ID-TEST-ONLY"
	accountSecret := "FAKE-ACCOUNT-SECRET-TEST-ONLY"

	t.Run("站点密钥为空时连续两次自动刷新均保留账号密钥", func(t *testing.T) {
		curNow := now
		oauthStub := &secretCheckingOAuthFixture{
			requireSecret: accountSecret,
			clock:         func() time.Time { return curNow },
		}
		svc, store, vault, _ := newTestEnv(t, core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithOAuthConfigOverride(colab.OAuthConfig{ClientID: siteClientID, ClientSecret: "", ClientType: "desktop"}),
			WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) { return oauthStub, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "无站点密钥刷新号",
			Email: "keep-secret@example.invalid",
			Role:  "compute",
			CredentialsJSON: map[string]any{
				"client_id":     siteClientID,
				"client_secret": accountSecret,
				"refresh_token": "FAKE-RT-KEEP-TEST-ONLY",
				"access_token":  "FAKE-EXPIRED-AT-TEST-ONLY",
				"expires_at":    formatISOUTC(curNow.Add(-10 * time.Minute)),
			},
		}, "admin")
		if err != nil {
			t.Fatalf("创建测试账号失败: %v", err)
		}

		// 第一次刷新
		tok1, _, _, err := svc.EnsureAccountAccess(ctx, acc.ID)
		if err != nil || tok1 == "" {
			t.Fatalf("第一次刷新失败: tok=%q err=%v", tok1, err)
		}
		var enc string
		if err := store.Reader().QueryRowContext(ctx, `SELECT credentials_encrypted FROM accounts WHERE id=?`, acc.ID).Scan(&enc); err != nil {
			t.Fatalf("读取密文失败: %v", err)
		}
		var stored map[string]any
		if err := vault.DecryptJSON(enc, &stored); err != nil {
			t.Fatalf("解密凭据失败: %v", err)
		}
		if got, _ := stored["client_secret"].(string); got != accountSecret {
			t.Fatalf("站点密钥为空时不得删掉账号自带 client_secret，期望=%q 实际=%q", accountSecret, got)
		}

		// 推进时间超过 1 小时触发第二次自动刷新
		curNow = curNow.Add(2 * time.Hour)
		tok2, _, _, err := svc.EnsureAccountAccess(ctx, acc.ID)
		if err != nil || tok2 == "" || tok2 == tok1 {
			t.Fatalf("第二次自动续期必须继续携带保留的 client_secret 并成功，tok2=%q err=%v", tok2, err)
		}
	})

	t.Run("站点密钥非空时仍清除静态密文密钥以跟随站点轮换", func(t *testing.T) {
		curNow := now
		siteSecret := "FAKE-SITE-SECRET-TEST-ONLY"
		oauthStub := &secretCheckingOAuthFixture{
			requireSecret: siteSecret,
			clock:         func() time.Time { return curNow },
		}
		svc, store, vault, _ := newTestEnv(t, core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithOAuthConfigOverride(colab.OAuthConfig{ClientID: siteClientID, ClientSecret: siteSecret, ClientType: "web"}),
			WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) { return oauthStub, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "有站点密钥刷新号",
			Email: "rotate-secret@example.invalid",
			Role:  "compute",
			CredentialsJSON: map[string]any{
				"client_id":     siteClientID,
				"client_secret": accountSecret,
				"refresh_token": "FAKE-RT-ROTATE-TEST-ONLY",
				"access_token":  "FAKE-EXPIRED-AT-TEST-ONLY",
				"expires_at":    formatISOUTC(curNow.Add(-10 * time.Minute)),
			},
		}, "admin")
		if err != nil {
			t.Fatalf("创建测试账号失败: %v", err)
		}
		if _, _, _, err := svc.EnsureAccountAccess(ctx, acc.ID); err != nil {
			t.Fatalf("刷新失败: %v", err)
		}
		var enc string
		if err := store.Reader().QueryRowContext(ctx, `SELECT credentials_encrypted FROM accounts WHERE id=?`, acc.ID).Scan(&enc); err != nil {
			t.Fatalf("读取密文失败: %v", err)
		}
		var stored map[string]any
		if err := vault.DecryptJSON(enc, &stored); err != nil {
			t.Fatalf("解密凭据失败: %v", err)
		}
		if _, exists := stored["client_secret"]; exists {
			t.Fatalf("站点密钥非空时应移除静态 client_secret 以跟随站点轮换，实际=%v", stored["client_secret"])
		}
	})
}

// TestA45P2_7_EmailChangeCoversUnverifiedStoppedCard 验证换绑邮箱覆盖待复核停机云端卡（status='stopped' AND verified_stopped=0）。
func TestA45P2_7_EmailChangeCoversUnverifiedStoppedCard(t *testing.T) {
	ctx := t.Context()
	svc, store, _, _ := newTestEnv(t, core.ModeLive)
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "待复核停机卡号", Email: "old-stop@example.invalid", Role: "compute"}, "admin")
	if err != nil {
		t.Fatalf("创建测试账号失败: %v", err)
	}
	oldHash := core.HashToken(acc.Email)
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes(id,name,source_type,account_id,gpu_type,colab_endpoint,status,mode,verified_stopped,last_heartbeat_at,created_at,updated_at,account_owner_hash) VALUES
		('node-unverified','未复核停机','colab',?,'T4','ep-unverified','stopped','live',0,'2026-12-15T00:00:00Z','2026-12-15T00:00:00Z','2026-12-15T00:00:00Z',?),
		('node-verified','已确认停机','colab',?,'T4','ep-verified','stopped','live',1,'2026-12-15T00:00:00Z','2026-12-15T00:00:00Z','2026-12-15T00:00:00Z',?)`,
		acc.ID, oldHash, acc.ID, oldHash,
	); err != nil {
		t.Fatalf("插入停机节点失败: %v", err)
	}

	newEmail := "new-stop@example.invalid"
	if _, err := svc.UpdateAccount(ctx, acc.ID, AccountUpdateInput{Email: &newEmail, ConfirmNodeOwnerChange: false}, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("存在 verified_stopped=0 的待复核停机卡时未确认换绑必须拦截，实际=%v", err)
	}
	if _, err := svc.UpdateAccount(ctx, acc.ID, AccountUpdateInput{Email: &newEmail, ConfirmNodeOwnerChange: true}, "admin"); err != nil {
		t.Fatalf("确认换绑后应更新成功，实际=%v", err)
	}

	var gotUnverified, gotVerified string
	if err := store.Reader().QueryRowContext(ctx, `SELECT account_owner_hash FROM pool_nodes WHERE id='node-unverified'`).Scan(&gotUnverified); err != nil {
		t.Fatal(err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT account_owner_hash FROM pool_nodes WHERE id='node-verified'`).Scan(&gotVerified); err != nil {
		t.Fatal(err)
	}
	if gotUnverified != core.HashToken(newEmail) {
		t.Fatalf("待复核停机卡必须同步更新 account_owner_hash，期望=%s 实际=%s", core.HashToken(newEmail), gotUnverified)
	}
	if gotVerified != oldHash {
		t.Fatalf("已确认停机卡不得被改写 account_owner_hash，期望=%s 实际=%s", oldHash, gotVerified)
	}
}

// TestA45P2_8_CompleteCLIEnvRereadsAfterLeaseAndCleansOrphanLock 验证 completeCLIEnvironment 拿锁后重读库态、恢复僵尸态及清理孤立锁文件。
func TestA45P2_8_CompleteCLIEnvRereadsAfterLeaseAndCleansOrphanLock(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)

	t.Run("抢锁间隙环境被过期清理删库删目录时释放锁并删除孤立锁文件", func(t *testing.T) {
		ctx := t.Context()
		svc, store, _, _ := newTestEnv(t, core.ModeLive)
		env, err := svc.startCLIEnvironment(ctx, "orphan-lock-alias")
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(svc.settings.DataDir, "cli_profiles", env.EnvironmentID)
		lockPath := dir + ".login.lock"

		prevHook := testBeforeCompleteCLILease
		testBeforeCompleteCLILease = func(id string) {
			if id != env.EnvironmentID {
				return
			}
			// 模拟 424->432 行间隙被过期清理删库并移除环境目录。
			_, _ = store.SQL.ExecContext(ctx, `DELETE FROM cli_account_environments WHERE id=?`, id)
			_ = os.RemoveAll(dir)
		}
		defer func() { testBeforeCompleteCLILease = prevHook }()

		_, err = svc.completeCLIEnvironment(ctx, env.EnvironmentID)
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("表行已被清理删除时应返回 ErrNotFound，实际=%v", err)
		}
		if _, statErr := os.Stat(lockPath); !os.IsNotExist(statErr) {
			t.Fatalf("表行不存在时必须删除孤立 .login.lock 锁文件，实际 statErr=%v", statErr)
		}
	})

	t.Run("抢锁间隙状态推进为僵尸authenticating与新版本号时拿锁后重读并正常恢复登记", func(t *testing.T) {
		ctx := t.Context()
		svc, store, _, _ := newTestEnv(t, core.ModeLive)
		env, err := svc.startCLIEnvironment(ctx, "reread-zombie-alias")
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(svc.settings.DataDir, "cli_profiles", env.EnvironmentID)
		writeCLIReply(t, dir, "whoami", "Email: reread-zombie@example.invalid\nScopes: openid https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/colaboratory\n")

		prevHook := testBeforeCompleteCLILease
		testBeforeCompleteCLILease = func(id string) {
			if id != env.EnvironmentID {
				return
			}
			// 模拟抢锁间隙曾有终端登录递增 login_revision 后异常退出留作僵尸 authenticating。
			_, _ = store.SQL.ExecContext(ctx, `UPDATE cli_account_environments SET result_status='authenticating', login_revision=login_revision+1 WHERE id=?`, id)
		}
		defer func() { testBeforeCompleteCLILease = prevHook }()

		comp, err := svc.completeCLIEnvironment(ctx, env.EnvironmentID)
		if err != nil {
			t.Fatalf("拿锁后重读应自动恢复最新版本的僵尸 authenticating 并完成登记，实际报错: %v", err)
		}
		if comp.Status != "registered" || comp.AccountID == "" {
			t.Fatalf("期望完成注册，实际=%+v", comp)
		}
	})
}

// TestA45P2_9_EnsureAccountAccessTrimAndConcurrentSyncWebADC 验证裁剪账号编号、并发同步 web-adc.json 不冲突及权限自愈。
func TestA45P2_9_EnsureAccountAccessTrimAndConcurrentSyncWebADC(t *testing.T) {
	ctx := t.Context()
	cfg := colab.OAuthConfig{
		ClientID:     "FAKE-WEB-CLIENT-TEST-ONLY",
		ClientSecret: "FAKE-WEB-SECRET-V1-TEST-ONLY",
		ClientType:   "web",
		RedirectURI:  "https://console.example.invalid/oauth/callback",
	}
	svc, store, _, _ := newTestEnv(t, core.ModeLive,
		WithOAuthConfigOverride(cfg),
		WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) { return refreshFixture{}, nil }),
	)
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "网页同步一致性号",
		Email: "web-adc-sync@example.invalid",
		Role:  "compute",
		CredentialsJSON: map[string]any{
			"client_id":     cfg.ClientID,
			"access_token":  "FAKE-OLD-ACCESS-TEST-ONLY",
			"refresh_token": "FAKE-OLD-REFRESH-TEST-ONLY",
			"expires_at":    formatISOUTC(svc.now().Add(-10 * time.Minute)),
		},
	}, "admin")
	if err != nil {
		t.Fatalf("创建账号失败: %v", err)
	}
	profile := "cli-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	dir := filepath.Join(svc.settings.DataDir, "cli_profiles", profile)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := colab.WriteCLIWebADC(dir, cfg.ClientID, "FAKE-STALE-SECRET-TEST-ONLY", "FAKE-OLD-REFRESH-TEST-ONLY"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO cli_account_environments(id,alias,expires_at,result_status,account_id) VALUES('` + profile + `','web','','registered',?)`,
		`UPDATE accounts SET cli_profile_dir='` + profile + `' WHERE id=?`,
		`INSERT INTO google_account_bindings(account_id,mode,email_key) VALUES(?,'live','web-adc-sync@example.invalid')`,
	} {
		if _, err := store.SQL.ExecContext(ctx, q, acc.ID); err != nil {
			t.Fatal(err)
		}
	}

	// 1. 带首尾空白的 accountID 调用 EnsureAccountAccess：刷新落库并同步重写 web-adc.json。
	tok, _, _, err := svc.EnsureAccountAccess(ctx, "  "+acc.ID+"  ")
	if err != nil || tok == "" {
		t.Fatalf("带首尾空白的 accountID 刷新与同步失败: tok=%q err=%v", tok, err)
	}
	rawADC, err := os.ReadFile(filepath.Join(dir, "web-adc.json"))
	if err != nil || !strings.Contains(string(rawADC), cfg.ClientSecret) || !strings.Contains(string(rawADC), "rotated-fixture") {
		t.Fatalf("带首尾空白 accountID 后 web-adc.json 未更新，raw=%q err=%v", string(rawADC), err)
	}

	// 2. 站点密钥轮换后，并发 EnsureAccountAccess 与 ManagedCLIProfile 必须串行复查，不得误报 409 冲突。
	svc.oauthConfigOverride.ClientSecret = "FAKE-WEB-SECRET-V2-TEST-ONLY"
	const workers = 16
	startGate := make(chan struct{})
	var wg sync.WaitGroup
	var errCount atomic.Int32
	var firstErrMu sync.Mutex
	var firstErr error
	for i := 0; i < workers; i++ {
		wg.Add(1)
		idx := i
		go func() {
			defer wg.Done()
			<-startGate
			var callErr error
			if idx%2 == 0 {
				_, _, _, callErr = svc.EnsureAccountAccess(ctx, acc.ID)
			} else {
				_, callErr = svc.ManagedCLIProfile(ctx, acc.ID)
			}
			if callErr != nil {
				errCount.Add(1)
				firstErrMu.Lock()
				if firstErr == nil {
					firstErr = callErr
				}
				firstErrMu.Unlock()
			}
		}()
	}
	close(startGate)
	wg.Wait()
	if errCount.Load() != 0 {
		t.Fatalf("站点密钥轮换后并发同步 web-adc.json 出现 %d 次冲突/错误，首个错误=%v", errCount.Load(), firstErr)
	}
	rawADC, err = os.ReadFile(filepath.Join(dir, "web-adc.json"))
	if err != nil || !strings.Contains(string(rawADC), "FAKE-WEB-SECRET-V2-TEST-ONLY") {
		t.Fatalf("并发同步后 web-adc.json 未写入新密钥，raw=%q err=%v", string(rawADC), err)
	}

	// 3. 校验类 Unix 私有权限判定（0600 放行，组/其他位可读一律拒收触发自愈重写）。
	if !webADCPrivateMode("linux", 0600) {
		t.Fatal("类 Unix 下 0600 应判定为安全私有权限")
	}
	for _, badMode := range []os.FileMode{0644, 0640, 0604, 0660} {
		if webADCPrivateMode("linux", badMode) {
			t.Fatalf("类 Unix 下过宽权限 %04o 不得通过私有权限校验", badMode)
		}
	}
	if !webADCPrivateMode("windows", 0644) {
		t.Fatal("Windows 平台权限模型不同，不应误拦常规模式位")
	}
	if runtime.GOOS != "windows" {
		adcPath := filepath.Join(dir, "web-adc.json")
		if err := os.Chmod(adcPath, 0644); err != nil {
			t.Fatal(err)
		}
		if webADCMatches(dir, *svc.oauthConfigOverride, "rotated-fixture") {
			t.Fatal("类 Unix 下 0644 权限的 web-adc.json 不得判定匹配")
		}
		if _, err := svc.ManagedCLIProfile(ctx, acc.ID); err != nil {
			t.Fatalf("权限放宽后的自愈重写失败: %v", err)
		}
		info, err := os.Lstat(adcPath)
		if err != nil || info.Mode().Perm()&0077 != 0 {
			t.Fatalf("自愈重写后权限应恢复 0600，实际=%v err=%v", info.Mode().Perm(), err)
		}
	}
}

// TestA45P2_10_EmailChangeAuditTimestampLexOrderAndDefaultActor 验证换绑审计时间固定 9 位小数 UTC 字典序单调且空操作者回退 admin。
func TestA45P2_10_EmailChangeAuditTimestampLexOrderAndDefaultActor(t *testing.T) {
	ctx := t.Context()
	base := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC) // 整秒
	curNow := base
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return curNow }))

	acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "审计时序号", Email: "step0@example.invalid", Role: "compute"}, "admin")
	if err != nil {
		t.Fatal(err)
	}

	e1 := "step1@example.invalid"
	if _, err := svc.UpdateAccount(ctx, acc.ID, AccountUpdateInput{Email: &e1}, ""); err != nil {
		t.Fatalf("第一次换绑失败: %v", err)
	}
	// 同秒 500 毫秒后执行第二次换绑。
	curNow = base.Add(500 * time.Millisecond)
	e2 := "step2@example.invalid"
	if _, err := svc.UpdateAccount(ctx, acc.ID, AccountUpdateInput{Email: &e2}, "   "); err != nil {
		t.Fatalf("第二次换绑失败: %v", err)
	}

	rows, err := store.Reader().QueryContext(ctx,
		`SELECT actor, created_at FROM audit_logs WHERE action='account.registered_email_changed' AND resource=? ORDER BY created_at DESC`,
		acc.ID,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var actors, stamps []string
	for rows.Next() {
		var a, ts string
		if err := rows.Scan(&a, &ts); err != nil {
			t.Fatal(err)
		}
		actors = append(actors, a)
		stamps = append(stamps, ts)
	}
	if len(stamps) != 2 {
		t.Fatalf("期望两条换绑审计记录，实际=%d", len(stamps))
	}
	for i, a := range actors {
		if a != "admin" {
			t.Fatalf("第 %d 条审计记录空 actor 未回退为 admin，实际=%q", i+1, a)
		}
	}
	wantFirst := "2026-12-15T10:00:00.500000000Z"
	wantSecond := "2026-12-15T10:00:00.000000000Z"
	if stamps[0] != wantFirst || stamps[1] != wantSecond {
		t.Fatalf("同秒换绑审计时间降序结果倒挂或格式非固定 9 位小数 UTC：实际=%v 期望=[%s %s]", stamps, wantFirst, wantSecond)
	}
}

// TestA45P2_11_BareBalanceWithoutBatchesRecordsDropAndAdjustment 验证无批次裸余额账号官方余额下降时正常执行实扣记账与未确认余额调整。
func TestA45P2_11_BareBalanceWithoutBatchesRecordsDropAndAdjustment(t *testing.T) {
	t.Run("无批次裸余额按官方燃速合理下降记录实扣流水", func(t *testing.T) {
		ctx := t.Context()
		now := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
		fx := stagedSyncResponse{
			balance: 80,
			rate:    25,
			nodes:   []colab.ListedAssignment{{Endpoint: "ep-bare-run", Accelerator: "A100"}},
		}
		svc, store, _, _ := newTestEnv(t, core.ModeLive,
			WithClock(func() time.Time { return now }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return fx, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:           "裸余额实扣号",
			Email:           "bare-consume@example.invalid",
			Tier:            "pro",
			Role:            "compute",
			CUBalance:       100,
			CredentialsJSON: map[string]any{"access_token": "FAKE-TOK-TEST-ONLY", "expires_at": formatISOUTC(now.Add(time.Hour))},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		// 清空批次模拟无批次裸余额导入账号，并写入 1 小时前的官方观测基准。
		if _, err := store.SQL.ExecContext(ctx, `DELETE FROM cu_batches WHERE account_id=?`, acc.ID); err != nil {
			t.Fatal(err)
		}
		prevAt := formatISOUTC(now.Add(-1 * time.Hour))
		// 写入 1 小时前已运行的活跃云卡，确保本次 20 CU 降幅落在费率与运行时长的合理区间内。
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, vram_total_gb, vram_used_gb,
				disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
				colab_endpoint, keep_alive_enabled, keep_alive_interval_seconds, keep_alive_count,
				mode, verified_stopped, last_heartbeat_at, created_at, updated_at
			) VALUES (
				'node-bare-run', '裸余额运行卡', 'colab', ?, 'A100-40GB', 40, 0,
				100, 0, 0, 25, 'running',
				'ep-bare-run', 1, 300, 0,
				'live', 0, ?, ?, ?
			)`, acc.ID, prevAt, prevAt, prevAt); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.ExecContext(ctx,
			`UPDATE accounts SET last_cu_observed_at=?, last_cu_observed_balance=100, last_cu_observed_rate=25, last_cu_official_snapshot='{"current_balance":100,"observed_stop_ids":[]}' WHERE id=?`,
			prevAt, acc.ID,
		); err != nil {
			t.Fatal(err)
		}

		res, err := svc.SyncAccount(ctx, acc.ID, "admin")
		if err != nil {
			t.Fatalf("同步裸余额账号失败: %v", err)
		}
		if res.CCUInfo.LoggedCUConsumed != 20 {
			t.Fatalf("无批次裸余额合理下降必须记录实扣 20 CU，实际=%.4f", res.CCUInfo.LoggedCUConsumed)
		}
		var consumedSum float64
		if err := store.Reader().QueryRowContext(ctx, `SELECT COALESCE(SUM(cu_consumed),0) FROM ledger_records WHERE account_id=?`, acc.ID).Scan(&consumedSum); err != nil {
			t.Fatal(err)
		}
		if consumedSum != 20 {
			t.Fatalf("账本实扣流水总额应为 20，实际=%.4f", consumedSum)
		}
	})

	t.Run("无批次裸余额无在用卡直接降至零记录未确认余额调整", func(t *testing.T) {
		ctx := t.Context()
		now := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
		fx := stagedSyncResponse{balance: 0, rate: 0}
		svc, store, _, _ := newTestEnv(t, core.ModeLive,
			WithClock(func() time.Time { return now }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return fx, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:           "裸余额归零号",
			Email:           "bare-zero@example.invalid",
			Tier:            "pro",
			Role:            "compute",
			CUBalance:       50,
			CredentialsJSON: map[string]any{"access_token": "FAKE-TOK-TEST-ONLY", "expires_at": formatISOUTC(now.Add(time.Hour))},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.ExecContext(ctx, `DELETE FROM cu_batches WHERE account_id=?`, acc.ID); err != nil {
			t.Fatal(err)
		}

		if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
			t.Fatalf("同步裸余额归零账号失败: %v", err)
		}
		var adjSum float64
		var count int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(balance_adjustment_cu),0) FROM ledger_records WHERE account_id=?`, acc.ID).Scan(&count, &adjSum); err != nil {
			t.Fatal(err)
		}
		if count != 1 || adjSum != -50 {
			t.Fatalf("无批次裸余额降至 0 必须写入 -50 未确认余额调整流水，实际 count=%d sum=%.4f", count, adjSum)
		}
		var bal float64
		if err := store.Reader().QueryRowContext(ctx, `SELECT cu_balance FROM accounts WHERE id=?`, acc.ID).Scan(&bal); err != nil {
			t.Fatal(err)
		}
		if bal != 0 {
			t.Fatalf("账号余额应更新为 0，实际=%.4f", bal)
		}
	})
}

// TestA45P2_12_WebCLIOAuthAllowsLegacyNullSubjectHashDuplicate 验证历史或导入账号缺少 google_subject_hash 时网页命令行授权重复绑定返回 already_registered。
func TestA45P2_12_WebCLIOAuthAllowsLegacyNullSubjectHashDuplicate(t *testing.T) {
	ctx := t.Context()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)

	cfg := colab.OAuthConfig{
		ClientType:   "web",
		ClientID:     "fixture-id",
		ClientSecret: "fixture-secret",
		RedirectURI:  "https://console.example.invalid/oauth/callback",
	}
	grant := &webGrantFixture{consentFixture: consentFixture{scope: colab.DefaultGoogleScopes, refresh: "fixture-refresh"}}
	svc, store, _, _ := newTestEnv(t, core.ModeLive,
		WithOAuthConfigOverride(cfg),
		WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) { return grant, nil }),
	)
	// 预置一个历史/导入同邮箱账号，其 google_account_bindings.google_subject_hash 为 NULL。
	legacyAcc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "历史空主体号",
		Email: "fixture@example.invalid",
		Role:  "compute",
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx,
		`INSERT INTO google_account_bindings(account_id, mode, email_key, google_subject_hash) VALUES(?, 'live', 'fixture@example.invalid', NULL)`,
		legacyAcc.ID,
	); err != nil {
		t.Fatal(err)
	}

	admin := auth.NewService(store, 24)
	token, _, err := admin.SetupAdmin(ctx, "FAKE-ADMIN-PASS-TEST-ONLY")
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	registerCLIWebOAuth(humachi.New(router, huma.DefaultConfig("cli web", "test")), svc, admin)
	router.Get(colab.OAuthCallbackPath, svc.OAuthCallback)

	runWebFlow := func() url.Values {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/accounts/cli/oauth/start", strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var out CLIWebOAuthStart
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("发起网页命令行授权失败: %d %s", rec.Code, rec.Body.String())
		}
		link, err := url.Parse(out.AuthURL)
		if err != nil {
			t.Fatal(err)
		}
		cookies := rec.Result().Cookies()
		cbReq := httptest.NewRequest(http.MethodGet, colab.OAuthCallbackPath+"?state="+url.QueryEscape(link.Query().Get("state"))+"&code=fixture-code", nil)
		cbReq.AddCookie(cookies[0])
		cbRec := httptest.NewRecorder()
		router.ServeHTTP(cbRec, cbReq)
		loc := cbRec.Header().Get("Location")
		vals, err := url.ParseQuery(strings.TrimPrefix(loc, "/#/accounts?"))
		if err != nil {
			t.Fatalf("解析回调重定向失败: %s %v", loc, err)
		}
		return vals
	}

	// 1. google_subject_hash 为 NULL 时，应判定为 already_registered 而非失败。
	if vals := runWebFlow(); vals.Get("cli_oauth") != "already_registered" {
		t.Fatalf("历史绑定行缺失 google_subject_hash 时重复授权应返回 already_registered，实际=%v", vals)
	}

	// 2. 若已存在不同的非空 google_subject_hash，仍必须拦截返回 failed。
	if _, err := store.SQL.ExecContext(ctx,
		`UPDATE google_account_bindings SET google_subject_hash=? WHERE account_id=?`,
		core.HashToken("different-subject-id"), legacyAcc.ID,
	); err != nil {
		t.Fatal(err)
	}
	if vals := runWebFlow(); vals.Get("cli_oauth") != "failed" {
		t.Fatalf("已有不同非空 google_subject_hash 时必须继续拦截返回 failed，实际=%v", vals)
	}
}
