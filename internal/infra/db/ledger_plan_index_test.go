package db

import (
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestLedgerPlanWindowIndex(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "ledger-window.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	files, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, st.SQL, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	// 与线上升级一致：先有 0041 的历史流水，再由真实迁移创建索引并更新统计。
	if _, err = provider.DownTo(ctx, 41); err != nil {
		t.Fatal(err)
	}
	if _, err = st.SQL.Exec("INSERT INTO ledger_records(id,account_id,mode,gpu_type,created_at,cu_consumed) VALUES('l','a','live','G4','2026-01-01',3.5)"); err != nil {
		t.Fatal(err)
	}
	// 用多账号、跨模式流水提供统计信息，模拟真实窗口的选择性。
	if _, err = st.SQL.Exec(`WITH RECURSIVE samples(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM samples WHERE i<6000)
	INSERT INTO ledger_records(id,account_id,mode,gpu_type,created_at,cu_consumed)
	SELECT 'cost-'||i,'account-'||(i%80),CASE WHEN i%3=0 THEN 'simulation' ELSE 'live' END,
	'L4',datetime('2025-11-01','+'||i||' hours'),1.25 FROM samples`); err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		var indexes int
		if err := st.Reader().QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE name='idx_ledger_account_mode_created' AND type='index'").Scan(&indexes); err != nil || (indexes == 1) != want {
			t.Errorf("迁移索引数 %d，预期存在=%t，错误=%v", indexes, want, err)
		}
		t.Helper()
		rows, e := st.Reader().QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT created_at,cu_consumed,balance_adjustment_cu,note
 FROM ledger_records WHERE account_id=? AND mode='live' AND created_at>=? AND created_at<?
 AND (balance_adjustment_cu<>0 OR cu_consumed<>0) ORDER BY created_at DESC`, "account-4", "2025-12-01", "2026-02-01")
		if e != nil {
			t.Fatal(e)
		}
		var plan string
		for rows.Next() {
			var a, b, c int
			var detail string
			if e = rows.Scan(&a, &b, &c, &detail); e != nil {
				t.Fatal(e)
			}
			plan += detail
		}
		rows.Close()
		if e = rows.Err(); e != nil {
			t.Fatal(e)
		}
		t.Log(plan)
		if strings.Contains(plan, "idx_ledger_account_mode_created") != want || want && strings.Contains(plan, "TEMP B-TREE") {
			t.Fatalf("账本窗口联合索引预期 %t，查询计划 %s", want, plan)
		}
		var v float64
		if err := st.Reader().QueryRow("SELECT cu_consumed FROM ledger_records WHERE id='l'").Scan(&v); err != nil || v != 3.5 {
			t.Fatal("迁移改变流水", err)
		}
	}
	check(false)
	if err = st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	check(true)
	if _, err = provider.DownTo(ctx, 41); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err = st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	check(true)
}
