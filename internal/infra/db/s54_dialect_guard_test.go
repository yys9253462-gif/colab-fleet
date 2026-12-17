package db

import (
	"errors"
	"testing"
)

func TestS54P151ValidateDialectRejectsMultiArgMaxMin(t *testing.T) {
	mustReject := []struct {
		name  string
		query string
	}{
		{
			name:  "racer persistTaskState 双参 MAX 回归样本",
			query: `UPDATE racer_tasks SET cancelled_peers_count = CASE WHEN ?=1 AND status='succeeded' THEN MAX(cancelled_peers_count, ?) ELSE ? END WHERE id = ?`,
		},
		{
			name:  "双参标量 MIN",
			query: `SELECT MIN(a, b) FROM accounts`,
		},
		{
			name:  "多参标量 MAX 嵌套函数参数",
			query: `SELECT max(COALESCE(a, 0), COALESCE(b, 0), 1) FROM accounts`,
		},
		{
			name:  "函数名与左括号间含空白的双参 MAX",
			query: `SELECT MAX (a, b) FROM accounts`,
		},
	}

	for _, tc := range mustReject {
		t.Run("拦截/"+tc.name, func(t *testing.T) {
			err := ValidateDialectCompatibility(DialectPostgres, tc.query)
			if !errors.Is(err, ErrDialectIncompatible) {
				t.Fatalf("P1-51 方言守卫应拦截 PostgreSQL 不支持的双参/多参标量 MAX/MIN，实际 err=%v\nSQL=%s", err, tc.query)
			}
			// SQLite 下必须放行。
			if sqliteErr := ValidateDialectCompatibility(DialectSQLite, tc.query); sqliteErr != nil {
				t.Fatalf("SQLite 方言不应被误拦：%v", sqliteErr)
			}
		})
	}

	mustAllow := []struct {
		name  string
		query string
	}{
		{
			name:  "单参聚合 MAX 与 MIN",
			query: `SELECT MAX(id), MIN(created_at) FROM accounts`,
		},
		{
			name:  "单参聚合内嵌套多参函数 COALESCE 与 substr",
			query: `SELECT MAX(COALESCE(cu_balance, 0)), MIN(substr(created_at, 1, 10)) FROM accounts`,
		},
		{
			name:  "标准 CASE 改写后的双库兼容表达式",
			query: `UPDATE racer_tasks SET cancelled_peers_count = CASE WHEN ?=1 AND status='succeeded' AND cancelled_peers_count > ? THEN cancelled_peers_count ELSE ? END WHERE id = ?`,
		},
		{
			name:  "字符串字面量与注释中的 MAX/MIN",
			query: `/* MIN(a, b) */ SELECT 'MAX(a, b)' AS hint FROM accounts`,
		},
		{
			name:  "自定义后缀函数名不误伤",
			query: `SELECT custom_max(a, b), custom_min(a, b) FROM accounts`,
		},
	}

	for _, tc := range mustAllow {
		t.Run("放行/"+tc.name, func(t *testing.T) {
			if err := ValidateDialectCompatibility(DialectPostgres, tc.query); err != nil {
				t.Fatalf("合法 PostgreSQL 查询被误拦截：%v\nSQL=%s", err, tc.query)
			}
		})
	}
}
